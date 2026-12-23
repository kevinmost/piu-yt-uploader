package cloudserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/webui"
)

// StaticFS returns the embedded web UI filesystem (rooted at dist/).
func StaticFS() fs.FS {
	return webui.FS()
}

const (
	sessionCookieName    = "stream_cab_session"
	oauthStateCookieName = "stream_cab_oauth"
	maxMultipartBytes    = 25 << 20 // 25 MiB cap for thumb + 5-min time-lapse MP4
	defaultReleaseRepo   = "kevinmost/stream-cab"
	defaultTitlePrefix   = "Cab Replay"
	defaultTimezone      = "UTC"
	robotsTxtBody        = "User-agent: *\nAllow: /$\nAllow: /privacy\nAllow: /terms\nAllow: /favicon.svg\nDisallow: /\n"
	oauthStateTTL        = 10 * time.Minute
	presignPutTTL        = 10 * time.Minute
	presignGetTTL        = 15 * time.Minute
	releaseCacheTTL      = 10 * time.Minute
	releaseErrCacheTTL   = 5 * time.Minute
)

var validCabIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)

// Config holds runtime configuration for the multi-tenant Stream Cab server.
type Config struct {
	SuperAdmins     []string
	PublicBaseURL   string
	SigningSecret   []byte
	SessionTTL      time.Duration
	SecureCookies   bool
	ReplayMaxAge    time.Duration
	ReplayMaxFiles  int
	IdlePollSec     int
	ActivePollSec   int
	ActiveWindow    time.Duration
	Logger          *slog.Logger
	ServerVersion   string
	ReleaseRepo     string
	ReleaseAPIBase  string
	ReleaseCheckTTL time.Duration
}

// Server is the single multi-tenant control plane & web UI for Stream Cab.
type Server struct {
	store       cloudstore.Store
	blobs       cloudstore.BlobStore
	google      *auth.GoogleClient
	cfg         Config
	mux         *http.ServeMux
	stateMACKey []byte

	releaseMu        sync.Mutex
	cachedLatestTag  string
	cachedLatestTime time.Time
	cachedLatestTTL  time.Duration
}

// New constructs a multi-tenant Server.
func New(st cloudstore.Store, blobs cloudstore.BlobStore, g *auth.GoogleClient, cfg Config) *Server {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 90 * 24 * time.Hour
	}
	if cfg.ReplayMaxAge <= 0 {
		cfg.ReplayMaxAge = 48 * time.Hour
	}
	if cfg.ReplayMaxFiles <= 0 {
		cfg.ReplayMaxFiles = 20
	}
	if cfg.IdlePollSec <= 0 {
		cfg.IdlePollSec = 15
	}
	if cfg.ActivePollSec <= 0 {
		cfg.ActivePollSec = 2
	}
	if cfg.ActiveWindow <= 0 {
		cfg.ActiveWindow = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if strings.TrimSpace(cfg.ReleaseRepo) == "" {
		cfg.ReleaseRepo = defaultReleaseRepo
	}
	if cfg.ReleaseCheckTTL <= 0 {
		cfg.ReleaseCheckTTL = releaseCacheTTL
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	if len(cfg.SigningSecret) == 0 {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			panic("generate signing secret: " + err.Error())
		}
		cfg.SigningSecret = secret
	} else {
		cp := make([]byte, len(cfg.SigningSecret))
		copy(cp, cfg.SigningSecret)
		cfg.SigningSecret = cp
	}
	cfg.SuperAdmins = cloudstore.NormalizeEmails(cfg.SuperAdmins)

	mac := hmac.New(sha256.New, cfg.SigningSecret)
	_, _ = mac.Write([]byte("oauth-state-cookie-v1"))
	stateKey := mac.Sum(nil)

	s := &Server{
		store:       st,
		blobs:       blobs,
		google:      g,
		cfg:         cfg,
		mux:         http.NewServeMux(),
		stateMACKey: stateKey,
	}
	s.registerRoutes()
	return s
}

func (s *Server) r2Configured() bool {
	ps, ok := s.blobs.(cloudstore.PresigningBlobStore)
	return ok && strings.TrimSpace(ps.PublicHost()) != ""
}

func (s *Server) oauthConfigured() bool {
	return clientConfigured(s.google)
}

func clientConfigured(c *auth.GoogleClient) bool {
	return c != nil &&
		strings.TrimSpace(c.ClientID) != "" &&
		strings.TrimSpace(c.ClientSecret) != ""
}

func (s *Server) callbackURL() string {
	if s.cfg.PublicBaseURL != "" {
		return s.cfg.PublicBaseURL + "/auth/google/callback"
	}
	if s.google != nil && strings.TrimSpace(s.google.RedirectURL) != "" {
		return s.google.RedirectURL
	}
	return "/auth/google/callback"
}

func (s *Server) clientForArcade(a *cloudstore.Arcade) *auth.GoogleClient {
	if a == nil || !a.HasCustomOAuth() {
		return s.google
	}
	cl := auth.NewGoogleClient(strings.TrimSpace(a.OAuthClientID), strings.TrimSpace(a.OAuthClientSecret), s.callbackURL())
	if s.google != nil {
		if s.google.RedirectURL != "" {
			cl.RedirectURL = s.google.RedirectURL
		}
		if s.google.HTTPClient != nil {
			cl.HTTPClient = s.google.HTTPClient
		}
		if s.google.AuthURL != "" {
			cl.AuthURL = s.google.AuthURL
		}
		if s.google.TokenURL != "" {
			cl.TokenURL = s.google.TokenURL
		}
		if s.google.UserInfoURL != "" {
			cl.UserInfoURL = s.google.UserInfoURL
		}
	}
	return cl
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.applySecurityHeaders(w)
	s.mux.ServeHTTP(w, r)
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")

	imgSrc := "'self' data: https://lh3.googleusercontent.com"
	mediaSrc := "'self' blob:"
	if ps, ok := s.blobs.(cloudstore.PresigningBlobStore); ok {
		if host := strings.TrimSpace(ps.PublicHost()); host != "" {
			imgSrc += " " + host
			mediaSrc += " " + host
		}
	}
	csp := fmt.Sprintf(
		"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src %s; media-src %s; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'",
		imgSrc, mediaSrc,
	)
	w.Header().Set("Content-Security-Policy", csp)
}

func (s *Server) registerRoutes() {
	sub := webui.FS()

	// Page & static asset routes.
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "users.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "admin-home.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "admin-home.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin/{slug}", func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		arcade, err := s.store.GetArcade(r.Context(), slug)
		if err != nil {
			s.serveNotFound(w, slug)
			return
		}
		s.serveHTMLWithConfig(w, r, sub, "index.html", s.arcadePageConfig(r, arcade, "admin"))
	})
	s.mux.HandleFunc("GET /{slug}", func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		if cloudstore.IsReservedSlug(slug) {
			s.serveNotFound(w, slug)
			return
		}
		arcade, err := s.store.GetArcade(r.Context(), slug)
		if err != nil {
			s.serveNotFound(w, slug)
			return
		}
		s.serveHTMLWithConfig(w, r, sub, "index.html", s.arcadePageConfig(r, arcade, "player"))
	})
	s.mux.HandleFunc("GET /privacy", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbedded(w, sub, "privacy.html", "text/html; charset=utf-8")
	})
	s.mux.HandleFunc("GET /terms", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbedded(w, sub, "terms.html", "text/html; charset=utf-8")
	})
	s.mux.HandleFunc("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		s.serveEmbedded(w, sub, "favicon.svg", "image/svg+xml")
	})
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/favicon.svg", http.StatusFound)
	})
	s.mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, robotsTxtBody)
	})
	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	s.mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		staticHandler.ServeHTTP(w, r)
	}))
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"version":          s.cfg.ServerVersion,
			"oauth_configured": s.oauthConfigured(),
			"r2_configured":    s.r2Configured(),
		})
	})

	// Google OAuth routes.
	s.mux.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)

	// Public unlisted directory route (single slug lookup only; no list-all endpoint).
	s.mux.HandleFunc("GET /api/directory/{slug}", s.handleDirectoryLookup)

	// Platform / Admin Hub APIs.
	s.mux.HandleFunc("GET /api/platform/me", s.handlePlatformMe)
	s.mux.HandleFunc("GET /api/platform/slug-check", s.handlePlatformSlugCheck)
	s.mux.HandleFunc("POST /api/platform/arcades", s.handlePlatformCreateArcade)
	s.mux.HandleFunc("PUT /api/platform/approved-creators", s.handlePlatformSetApprovedCreators)
	s.mux.HandleFunc("DELETE /api/platform/arcades/{slug}", s.handlePlatformDeleteArcade)

	// Arcade Player APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/me", s.handleArcadeMe)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/replays", s.handleCabReplays)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/replays/{replayId}/thumb", s.handleReplayThumb)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/replays/{replayId}/timelapse", s.handleReplayTimelapse)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/replays/{replayId}/upload", s.handleUploadReplay)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/trigger-save", s.handleTriggerSave)
	s.mux.HandleFunc("GET /api/arcades/{slug}/commands/{cmdId}", s.handleGetCommand)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/retry", s.handleRetryJob)

	// Arcade Admin APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/admin/overview", s.handleAdminOverview)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/settings", s.handleAdminUpdateSettings)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs", s.handleAdminCreateCab)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminUpdateCab)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/rotate-token", s.handleAdminRotateToken)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminDeleteCab)

	// Outbound Cab Daemon APIs (authenticated via per-cab Bearer token).
	s.mux.HandleFunc("POST /daemon/v1/heartbeat", s.handleDaemonHeartbeat)
	s.mux.HandleFunc("POST /daemon/v1/replays/{replayId}/presign", s.handleDaemonPresignReplay)
	s.mux.HandleFunc("POST /daemon/v1/replays/{replayId}", s.handleDaemonUploadReplay)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/claim", s.handleDaemonClaimJob)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/progress", s.handleDaemonJobProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/complete", s.handleDaemonJobComplete)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/fail", s.handleDaemonJobFail)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}/result", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}", s.handleDaemonCommandResult)
}

func (s *Server) requestBaseURL(r *http.Request) string {
	if s.cfg.PublicBaseURL != "" {
		return s.cfg.PublicBaseURL
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host
	}
	return ""
}

func (s *Server) hubPageConfig(r *http.Request) map[string]any {
	base := s.requestBaseURL(r)
	host := r.Host
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		host = u.Host
	}
	return map[string]any{
		"host":        host,
		"base_url":    base,
		"version":     s.cfg.ServerVersion,
		"github_repo": s.cfg.ReleaseRepo,
	}
}

func (s *Server) arcadePageConfig(r *http.Request, a cloudstore.Arcade, mode string) map[string]any {
	return map[string]any{
		"slug":        a.Slug,
		"name":        a.Name,
		"mode":        mode,
		"base_url":    s.requestBaseURL(r),
		"version":     s.cfg.ServerVersion,
		"github_repo": s.cfg.ReleaseRepo,
	}
}

func (s *Server) serveEmbedded(w http.ResponseWriter, fsys fs.FS, name, ct string) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(raw)
}

func (s *Server) serveHTMLWithConfig(w http.ResponseWriter, _ *http.Request, fsys fs.FS, name string, cfg any) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	injected := injectPageConfig(raw, cfg)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(injected)
}

func injectPageConfig(raw []byte, cfg any) []byte {
	data, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	snippet := []byte(`<script id="stream-cab-config" type="application/json">` + string(data) + `</script>`)
	lower := bytes.ToLower(raw)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(raw)+len(snippet)+1)
		out = append(out, raw[:idx]...)
		out = append(out, snippet...)
		out = append(out, '\n')
		out = append(out, raw[idx:]...)
		return out
	}
	return append(snippet, raw...)
}

func (s *Server) serveNotFound(w http.ResponseWriter, slug string) {
	safeSlug := html.EscapeString(slug)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en" class="dark">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <meta name="theme-color" content="#0b0e14" />
    <link rel="icon" type="image/svg+xml" href="/static/favicon.svg" />
    <link rel="stylesheet" href="/static/notfound.css" />
    <title>Arcade Not Found — Stream Cab</title>
  </head>
  <body>
    <main class="card">
      <h1>Arcade not found</h1>
      <p>No arcade is registered at <code>/%s</code>. Double-check the link with your arcade organizer.</p>
      <a class="btn" href="/">Find your arcade</a>
    </main>
  </body>
</html>`, safeSlug)
}

func (s *Server) isSuperAdmin(email string) bool {
	return containsEmail(s.cfg.SuperAdmins, email)
}

func (s *Server) arcadePrivilegedEmails(a cloudstore.Arcade) []string {
	merged := make([]string, 0, len(a.OwnerEmails)+len(a.AdminEmails)+len(s.cfg.SuperAdmins))
	merged = append(merged, a.OwnerEmails...)
	merged = append(merged, a.AdminEmails...)
	merged = append(merged, s.cfg.SuperAdmins...)
	return cloudstore.NormalizeEmails(merged)
}

func containsEmail(list []string, email string) bool {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" {
		return false
	}
	return slices.ContainsFunc(list, func(s string) bool {
		return strings.ToLower(strings.TrimSpace(s)) == target
	})
}

func nonNilEmails(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func replayBlobPrefix(cab cloudstore.Cab) string {
	slug := strings.TrimSpace(cab.ArcadeSlug)
	if slug == "" {
		slug = "default"
	}
	return slug + "/" + cab.ID
}

func isValidReplayID(replayID string) bool {
	return replayID != "" && !strings.ContainsAny(replayID, `/\.`)
}

// --- Release tag cache ---

func (s *Server) desiredDaemonVersion(ctx context.Context) string {
	s.releaseMu.Lock()
	if !s.cachedLatestTime.IsZero() && time.Since(s.cachedLatestTime) < s.cachedLatestTTL {
		cached := s.cachedLatestTag
		s.releaseMu.Unlock()
		return cached
	}
	s.releaseMu.Unlock()

	fallback := ""
	if updater.IsValidTag(s.cfg.ServerVersion) {
		fallback = s.cfg.ServerVersion
	}

	// Only contact GitHub when an explicit API base is set (tests) or we are running a tagged release build.
	if s.cfg.ReleaseAPIBase == "" && fallback == "" {
		return ""
	}

	fetchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	gh := &updater.Updater{
		Repo:       s.cfg.ReleaseRepo,
		APIBaseURL: s.cfg.ReleaseAPIBase,
		HTTPClient: &http.Client{Timeout: 2 * time.Second},
	}
	tag, err := gh.FetchLatestTag(fetchCtx)

	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	s.cachedLatestTime = time.Now()
	if err == nil && updater.IsValidTag(tag) {
		s.cachedLatestTag = tag
		s.cachedLatestTTL = s.cfg.ReleaseCheckTTL
		return tag
	}
	if err != nil {
		s.cfg.Logger.Debug("Failed to refresh latest GitHub release tag; using fallback", "repo", s.cfg.ReleaseRepo, "fallback", fallback, "err", err)
	}
	s.cachedLatestTag = fallback
	s.cachedLatestTTL = releaseErrCacheTTL
	return fallback
}

// --- Google OAuth ---

type oauthStatePayload struct {
	Nonce        string `json:"nonce"`
	PKCEVerifier string `json:"pkce_verifier"`
	ReturnTo     string `json:"return_to"`
	ArcadeSlug   string `json:"arcade_slug,omitempty"`
	ScopeMode    string `json:"scope_mode"` // "signin" or "youtube"
	ExpiresAt    int64  `json:"exp"`
}

func (s *Server) encodeOAuthState(p oauthStatePayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.stateMACKey)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (s *Server) decodeOAuthState(token string) (oauthStatePayload, error) {
	encoded, sigB64, ok := strings.Cut(token, ".")
	if !ok || encoded == "" || sigB64 == "" {
		return oauthStatePayload{}, errors.New("malformed oauth state")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state signature encoding")
	}
	mac := hmac.New(sha256.New, s.stateMACKey)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return oauthStatePayload{}, errors.New("invalid oauth state signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state payload encoding")
	}
	var p oauthStatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state payload json")
	}
	if time.Now().UTC().Unix() > p.ExpiresAt {
		return oauthStatePayload{}, errors.New("oauth state expired")
	}
	return p, nil
}

func validateReturnTo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return "/"
	}
	if strings.ContainsAny(s, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.Path, "/") {
		return "/"
	}
	return u.RequestURI()
}

func (s *Server) redirectAuthError(w http.ResponseWriter, r *http.Request, returnTo, code string) {
	target := validateReturnTo(returnTo)
	u, err := url.Parse(target)
	if err != nil {
		http.Redirect(w, r, "/?auth_error="+url.QueryEscape(code), http.StatusFound)
		return
	}
	q := u.Query()
	q.Set("auth_error", code)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.RequestURI(), http.StatusFound)
}

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	returnTo := validateReturnTo(q.Get("return_to"))
	arcadeSlug := strings.ToLower(strings.TrimSpace(q.Get("arcade")))
	scopeMode := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scopeMode == "" {
		scopeMode = "signin"
	}
	if scopeMode != "signin" && scopeMode != "youtube" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid scope parameter (expected signin or youtube)."})
		return
	}

	var arcadePtr *cloudstore.Arcade
	if arcadeSlug != "" {
		arcade, err := s.store.GetArcade(r.Context(), arcadeSlug)
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
			return
		}
		if err != nil {
			s.cfg.Logger.Error("GetArcade failed during OAuth login", "arcade", arcadeSlug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
			return
		}
		arcadePtr = &arcade
	}

	client := s.clientForArcade(arcadePtr)
	if !clientConfigured(client) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured yet. Set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET.",
		})
		return
	}

	nonce, err := crypto.RandomToken(24)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth state nonce", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	verifier, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth PKCE verifier", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	cookieVal, err := s.encodeOAuthState(oauthStatePayload{
		Nonce:        nonce,
		PKCEVerifier: verifier,
		ReturnTo:     returnTo,
		ArcadeSlug:   arcadeSlug,
		ScopeMode:    scopeMode,
		ExpiresAt:    time.Now().UTC().Add(oauthStateTTL).Unix(),
	})
	if err != nil {
		s.cfg.Logger.Error("Failed to encode OAuth state cookie", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    cookieVal,
		Path:     "/auth/google/callback",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oauthStateTTL.Seconds()),
	})

	scopes := auth.ScopeSignIn
	forceConsent := false
	if scopeMode == "youtube" {
		scopes = auth.ScopeYouTubeUpload
		forceConsent = true
	}
	http.Redirect(w, r, client.AuthCodeURLWithScopes(nonce, verifier, scopes, forceConsent), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	var (
		saved    oauthStatePayload
		hasState bool
	)
	if cookie, err := r.Cookie(oauthStateCookieName); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name:     oauthStateCookieName,
			Value:    "",
			Path:     "/auth/google/callback",
			HttpOnly: true,
			Secure:   s.cfg.SecureCookies,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
		if decoded, decErr := s.decodeOAuthState(cookie.Value); decErr == nil {
			saved = decoded
			hasState = true
		}
	}
	returnTo := validateReturnTo(saved.ReturnTo)

	if errParam := r.URL.Query().Get("error"); errParam != "" {
		s.cfg.Logger.Warn("OAuth callback returned error", "oauth_error", errParam)
		s.redirectAuthError(w, r, returnTo, errParam)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		s.cfg.Logger.Warn("OAuth callback missing code or state")
		s.redirectAuthError(w, r, returnTo, "missing_code")
		return
	}
	if !hasState {
		s.cfg.Logger.Warn("OAuth callback missing, invalid, or expired state cookie")
		s.redirectAuthError(w, r, returnTo, "expired_state")
		return
	}
	if saved.Nonce == "" || subtle.ConstantTimeCompare([]byte(saved.Nonce), []byte(state)) != 1 || saved.PKCEVerifier == "" {
		s.cfg.Logger.Warn("OAuth callback state mismatch")
		s.redirectAuthError(w, r, returnTo, "invalid_state")
		return
	}

	var arcadePtr *cloudstore.Arcade
	scopeKey := "shared"
	if saved.ArcadeSlug != "" {
		arcade, err := s.store.GetArcade(r.Context(), saved.ArcadeSlug)
		if err != nil {
			s.cfg.Logger.Warn("OAuth callback arcade lookup failed", "arcade", saved.ArcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "arcade_not_found")
			return
		}
		arcadePtr = &arcade
		scopeKey = arcade.OAuthScopeKey()
	}
	client := s.clientForArcade(arcadePtr)
	if !clientConfigured(client) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured.",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	tokens, err := client.Exchange(ctx, code, saved.PKCEVerifier)
	if err != nil {
		s.cfg.Logger.Warn("OAuth token exchange failed", "arcade", saved.ArcadeSlug, "err", err)
		s.redirectAuthError(w, r, returnTo, "exchange_failed")
		return
	}
	info, err := client.FetchUserInfo(ctx, tokens.AccessToken)
	if err != nil {
		s.cfg.Logger.Warn("OAuth userinfo failed", "arcade", saved.ArcadeSlug, "err", err)
		s.redirectAuthError(w, r, returnTo, "userinfo_failed")
		return
	}

	userEmail := strings.ToLower(strings.TrimSpace(info.Email))
	if err := s.store.UpsertUser(ctx, cloudstore.User{
		GoogleSub: info.Sub,
		Email:     userEmail,
		Name:      info.Name,
		Picture:   info.Picture,
	}); err != nil {
		s.cfg.Logger.Error("Failed to upsert user", "user", userEmail, "err", err)
		s.redirectAuthError(w, r, returnTo, "store_failed")
		return
	}

	if saved.ScopeMode == "youtube" {
		expiry := time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		if err := s.store.UpsertUserOAuthToken(ctx, cloudstore.UserOAuthToken{
			GoogleSub:    info.Sub,
			ScopeKey:     scopeKey,
			RefreshToken: tokens.RefreshToken,
			AccessToken:  tokens.AccessToken,
			TokenExpiry:  expiry,
		}); err != nil {
			s.cfg.Logger.Error("Failed to persist scoped YouTube OAuth token", "user", userEmail, "scope_key", scopeKey, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
	}

	rawSession, err := s.store.CreateSession(ctx, info.Sub, s.cfg.SessionTTL)
	if err != nil {
		s.cfg.Logger.Error("Failed to create session", "user", userEmail, "err", err)
		s.redirectAuthError(w, r, returnTo, "session_failed")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawSession,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
	http.Redirect(w, r, returnTo, http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if delErr := s.store.DeleteSession(r.Context(), c.Value); delErr != nil {
			s.cfg.Logger.Warn("DeleteSession failed", "err", delErr)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) currentUser(r *http.Request) (cloudstore.User, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return cloudstore.User{}, false
	}
	u, err := s.store.GetUserBySession(r.Context(), c.Value, s.cfg.SessionTTL)
	if err != nil {
		return cloudstore.User{}, false
	}
	return u, true
}

// --- Directory & Platform APIs ---

type arcadeSummaryView struct {
	Slug           string    `json:"slug"`
	Name           string    `json:"name"`
	Timezone       string    `json:"timezone"`
	TitlePrefix    string    `json:"title_prefix"`
	HasCustomOAuth bool      `json:"has_custom_oauth"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
}

func (s *Server) toArcadeSummary(a cloudstore.Arcade) arcadeSummaryView {
	return arcadeSummaryView{
		Slug:           a.Slug,
		Name:           a.Name,
		Timezone:       a.Timezone,
		TitlePrefix:    a.TitlePrefix,
		HasCustomOAuth: a.HasCustomOAuth(),
		CreatedAt:      a.CreatedAt,
	}
}

func (s *Server) handleDirectoryLookup(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	a, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed in directory lookup", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up arcade."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"slug": a.Slug,
		"name": a.Name,
	})
}

func (s *Server) handlePlatformMe(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": s.oauthConfigured(),
		})
		return
	}

	isSuper := s.isSuperAdmin(u.Email)
	platCfg, err := s.store.GetPlatformConfig(r.Context())
	if err != nil {
		s.cfg.Logger.Warn("GetPlatformConfig failed in platform/me", "user", u.Email, "err", err)
	}
	canCreate := isSuper || containsEmail(platCfg.ApprovedCreators, u.Email)

	myArcadesRaw, err := s.store.ListArcadesByAdmin(r.Context(), u.Email)
	if err != nil {
		s.cfg.Logger.Error("ListArcadesByAdmin failed in platform/me", "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcades."})
		return
	}
	myArcades := make([]arcadeSummaryView, 0, len(myArcadesRaw))
	for _, a := range myArcadesRaw {
		myArcades = append(myArcades, s.toArcadeSummary(a))
	}

	resp := map[string]any{
		"authenticated":     true,
		"oauth_configured":  s.oauthConfigured(),
		"user": map[string]any{
			"email":   u.Email,
			"name":    u.Name,
			"picture": u.Picture,
		},
		"is_super_admin":    isSuper,
		"can_create_arcade": canCreate,
		"my_arcades":        myArcades,
	}
	if isSuper {
		resp["approved_creators"] = nonNilEmails(platCfg.ApprovedCreators)
		allRaw, err := s.store.ListArcades(r.Context())
		if err != nil {
			s.cfg.Logger.Error("ListArcades failed in platform/me", "user", u.Email, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load all arcades."})
			return
		}
		allArcades := make([]arcadeSummaryView, 0, len(allRaw))
		for _, a := range allRaw {
			allArcades = append(allArcades, s.toArcadeSummary(a))
		}
		resp["all_arcades"] = allArcades
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePlatformSlugCheck(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentUser(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	slug, err := cloudstore.ValidateSlug(r.URL.Query().Get("slug"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     err.Error(),
		})
		return
	}
	_, err = s.store.GetArcade(r.Context(), slug)
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     "That slug is already taken.",
		})
		return
	}
	if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcade failed in slug-check", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check slug availability."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": true})
}

func (s *Server) handlePlatformCreateArcade(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	isSuper := s.isSuperAdmin(u.Email)
	platCfg, err := s.store.GetPlatformConfig(r.Context())
	if err != nil {
		s.cfg.Logger.Error("GetPlatformConfig failed in create arcade", "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check creator permissions."})
		return
	}
	if !isSuper && !containsEmail(platCfg.ApprovedCreators, u.Email) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Your account is not approved to create arcades."})
		return
	}

	var req struct {
		Name        string   `json:"name"`
		Slug        string   `json:"slug"`
		Timezone    string   `json:"timezone"`
		TitlePrefix string   `json:"title_prefix"`
		AdminEmails []string `json:"admin_emails"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	slug, err := cloudstore.ValidateSlug(req.Slug)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if len([]rune(name)) < 1 || len([]rune(name)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be between 1 and 80 characters."})
		return
	}
	tz := strings.TrimSpace(req.Timezone)
	if tz == "" {
		tz = defaultTimezone
	}
	if _, err := time.LoadLocation(tz); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid timezone %q.", tz)})
		return
	}
	titlePrefix := strings.TrimSpace(req.TitlePrefix)
	if titlePrefix == "" {
		titlePrefix = defaultTitlePrefix
	}
	if len([]rune(titlePrefix)) > 60 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title prefix must be 60 characters or fewer."})
		return
	}

	now := time.Now().UTC()
	arcade := cloudstore.Arcade{
		Slug:        slug,
		Name:        name,
		OwnerEmails: cloudstore.NormalizeEmails([]string{u.Email}),
		AdminEmails: cloudstore.NormalizeEmails(append(req.AdminEmails, u.Email)),
		Timezone:    tz,
		TitlePrefix: titlePrefix,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.store.CreateArcade(r.Context(), arcade); err != nil {
		if errors.Is(err, cloudstore.ErrAlreadyExists) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "An arcade with that slug already exists."})
			return
		}
		s.cfg.Logger.Error("CreateArcade failed", "slug", slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create arcade."})
		return
	}
	s.cfg.Logger.Info("Created arcade", "slug", slug, "user", u.Email)
	writeJSON(w, http.StatusCreated, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) handlePlatformSetApprovedCreators(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(u.Email) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	var req struct {
		Emails []string `json:"emails"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	normalized := cloudstore.NormalizeEmails(req.Emails)
	if err := s.store.SetApprovedCreators(r.Context(), normalized); err != nil {
		s.cfg.Logger.Error("SetApprovedCreators failed", "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update approved creators."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"approved_creators": nonNilEmails(normalized),
	})
}

func (s *Server) handlePlatformDeleteArcade(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed on delete", "slug", slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return
	}
	if !s.isSuperAdmin(u.Email) && !containsEmail(arcade.OwnerEmails, u.Email) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only arcade owners or super-admins can delete an arcade."})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), slug)
	if err != nil {
		s.cfg.Logger.Warn("ListCabsByArcade failed while deleting arcade", "slug", slug, "err", err)
	}
	for _, c := range cabs {
		if delErr := s.store.DeleteCab(r.Context(), c.ID); delErr != nil && !errors.Is(delErr, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("DeleteCab failed while deleting arcade", "slug", slug, "cab_id", c.ID, "err", delErr)
		}
	}
	if err := s.store.DeleteArcade(r.Context(), slug); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
			return
		}
		s.cfg.Logger.Error("DeleteArcade failed", "slug", slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete arcade."})
		return
	}
	s.cfg.Logger.Info("Deleted arcade", "slug", slug, "user", u.Email)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Arcade Player APIs ---

type cabView struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Online             bool      `json:"online"`
	OBSConnected       bool      `json:"obs_connected"`
	ReplayBufferActive bool      `json:"replay_buffer_active"`
	LastSeenAt         time.Time `json:"last_seen_at"`
	CanTrigger         bool      `json:"can_trigger"`
	CanAdmin           bool      `json:"can_admin"`
}

type replayView struct {
	cloudstore.ReplayMeta
	ThumbURL     string `json:"thumb_url,omitempty"`
	TimelapseURL string `json:"timelapse_url,omitempty"`
}

func (s *Server) loadArcade(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, bool) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return cloudstore.Arcade{}, false
	}
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return cloudstore.Arcade{}, false
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return cloudstore.Arcade{}, false
	}
	return arcade, true
}

func (s *Server) youtubeTokenStatus(ctx context.Context, googleSub, scopeKey string, now time.Time) (connected bool, needsReconnect bool) {
	tok, err := s.store.GetUserOAuthToken(ctx, googleSub, scopeKey)
	if err != nil {
		return false, false
	}
	if tok.RefreshToken != "" {
		return true, false
	}
	if tok.AccessToken != "" && now.Before(tok.TokenExpiry) {
		return true, false
	}
	if tok.AccessToken != "" {
		return false, true
	}
	return false, false
}

func (s *Server) handleArcadeMe(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	arcadeInfo := map[string]any{
		"slug":             arcade.Slug,
		"name":             arcade.Name,
		"timezone":         arcade.Timezone,
		"title_prefix":     arcade.TitlePrefix,
		"has_custom_oauth": arcade.HasCustomOAuth(),
	}
	oauthReady := clientConfigured(s.clientForArcade(&arcade))

	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": oauthReady,
			"arcade":           arcadeInfo,
		})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), arcade.Slug)
	if err != nil {
		s.cfg.Logger.Error("ListCabsByArcade failed", "arcade", arcade.Slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
		return
	}

	now := time.Now().UTC()
	priv := s.arcadePrivilegedEmails(arcade)
	isArcadeAdmin := arcade.CanAdmin(u.Email, s.cfg.SuperAdmins)
	isAnyCabAdmin := isArcadeAdmin
	myCabs := make([]cabView, 0)
	for _, c := range cabs {
		if !c.CanAccess(u.Email, priv) {
			continue
		}
		canAdmin := c.CanAdmin(u.Email, priv)
		if canAdmin {
			isAnyCabAdmin = true
		}
		myCabs = append(myCabs, cabView{
			ID:                 c.ID,
			Name:               c.Name,
			Online:             c.Online(now),
			OBSConnected:       c.OBSConnected,
			ReplayBufferActive: c.ReplayBufferActive,
			LastSeenAt:         c.LastSeenAt,
			CanTrigger:         c.CanTrigger(u.Email, priv),
			CanAdmin:           canAdmin,
		})
	}

	userJobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 25)
	if err != nil {
		s.cfg.Logger.Error("ListJobsByUserAndArcade failed", "arcade", arcade.Slug, "user", u.Email, "err", err)
		userJobs = []cloudstore.Job{}
	}
	if userJobs == nil {
		userJobs = []cloudstore.Job{}
	}

	ytConnected, needsReconnect := s.youtubeTokenStatus(r.Context(), u.GoogleSub, arcade.OAuthScopeKey(), now)

	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":    true,
		"oauth_configured": oauthReady,
		"arcade":           arcadeInfo,
		"user": map[string]any{
			"email":             u.Email,
			"name":              u.Name,
			"picture":           u.Picture,
			"is_global_admin":   isArcadeAdmin,
			"is_any_cab_admin":  isAnyCabAdmin,
			"youtube_connected": ytConnected,
			"needs_reconnect":   needsReconnect,
		},
		"cabs": myCabs,
		"jobs": userJobs,
	})
}

func (s *Server) authorizeArcadeCab(r *http.Request, requireTrigger bool) (cloudstore.Arcade, cloudstore.User, cloudstore.Cab, int, string) {
	u, ok := s.currentUser(r)
	if !ok {
		return cloudstore.Arcade{}, cloudstore.User{}, cloudstore.Cab{}, http.StatusUnauthorized, "Please sign in with Google first."
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cloudstore.Arcade{}, u, cloudstore.Cab{}, http.StatusNotFound, "Arcade not found."
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed during cab authorization", "arcade", slug, "user", u.Email, "err", err)
		return cloudstore.Arcade{}, u, cloudstore.Cab{}, http.StatusInternalServerError, "Failed to load arcade."
	}

	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		return arcade, u, cloudstore.Cab{}, http.StatusNotFound, "Cab not found."
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during authorization", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		return arcade, u, cloudstore.Cab{}, http.StatusInternalServerError, "Failed to load cab."
	}

	priv := s.arcadePrivilegedEmails(arcade)
	if requireTrigger {
		if !cab.CanTrigger(u.Email, priv) {
			s.cfg.Logger.Warn("Cab trigger access denied", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "require_trigger", true)
			return arcade, u, cab, http.StatusForbidden, fmt.Sprintf("Your signed-in account (%s) is not on this cab's trigger allowlist.", u.Email)
		}
	} else if !cab.CanAccess(u.Email, priv) {
		s.cfg.Logger.Warn("Cab access denied", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "require_trigger", false)
		return arcade, u, cab, http.StatusForbidden, fmt.Sprintf("Your signed-in account (%s) is not on this cab's allowlist.", u.Email)
	}
	return arcade, u, cab, http.StatusOK, ""
}

func (s *Server) handleCabReplays(w http.ResponseWriter, r *http.Request) {
	arcade, u, cab, code, msg := s.authorizeArcadeCab(r, false)
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "err", err)
	}

	replays, err := s.store.ListReplaysByCab(r.Context(), cab.ID, s.cfg.ReplayMaxAge, s.cfg.ReplayMaxFiles)
	if err != nil {
		s.cfg.Logger.Error("ListReplaysByCab failed", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load replays."})
		return
	}

	now := time.Now().UTC()
	priv := s.arcadePrivilegedEmails(arcade)
	views := make([]replayView, 0, len(replays))
	for _, m := range replays {
		v := replayView{ReplayMeta: m}
		base := fmt.Sprintf("/api/arcades/%s/cabs/%s/replays/%s", url.PathEscape(arcade.Slug), url.PathEscape(cab.ID), url.PathEscape(m.ID))
		if m.HasThumb {
			v.ThumbURL = base + "/thumb"
		}
		if m.HasTimelapse {
			v.TimelapseURL = base + "/timelapse"
		}
		views = append(views, v)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cab": cabView{
			ID:                 cab.ID,
			Name:               cab.Name,
			Online:             cab.Online(now),
			OBSConnected:       cab.OBSConnected,
			ReplayBufferActive: cab.ReplayBufferActive,
			LastSeenAt:         cab.LastSeenAt,
			CanTrigger:         cab.CanTrigger(u.Email, priv),
			CanAdmin:           cab.CanAdmin(u.Email, priv),
		},
		"replays": views,
	})
}

func (s *Server) handleReplayThumb(w http.ResponseWriter, r *http.Request) {
	_, _, cab, code, msg := s.authorizeArcadeCab(r, false)
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	meta, err := s.store.GetReplay(r.Context(), cab.ID, r.PathValue("replayId"))
	if err != nil || !meta.HasThumb || meta.ThumbBlobKey == "" {
		http.NotFound(w, r)
		return
	}
	s.serveOrRedirectBlob(w, r, meta.ThumbBlobKey, "image/jpeg", meta.RecordedAt)
}

func (s *Server) handleReplayTimelapse(w http.ResponseWriter, r *http.Request) {
	_, _, cab, code, msg := s.authorizeArcadeCab(r, false)
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	meta, err := s.store.GetReplay(r.Context(), cab.ID, r.PathValue("replayId"))
	if err != nil || !meta.HasTimelapse || meta.PreviewBlobKey == "" {
		http.NotFound(w, r)
		return
	}
	s.serveOrRedirectBlob(w, r, meta.PreviewBlobKey, "video/mp4", meta.RecordedAt)
}

func (s *Server) serveOrRedirectBlob(w http.ResponseWriter, r *http.Request, key, fallbackCT string, modTime time.Time) {
	if ps, ok := s.blobs.(cloudstore.PresigningBlobStore); ok {
		signedURL, err := ps.PresignGet(r.Context(), key, presignGetTTL)
		if err != nil {
			s.cfg.Logger.Error("Failed to presign GET blob URL", "key", key, "err", err)
			http.Error(w, "failed to load preview", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		http.Redirect(w, r, signedURL, http.StatusFound)
		return
	}

	rc, ct, _, err := s.blobs.Open(r.Context(), key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rc.Close()

	if ct == "" {
		ct = fallbackCT
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")

	if rs, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(w, r, key, modTime, rs)
		return
	}
	buf, err := io.ReadAll(io.LimitReader(rc, maxMultipartBytes))
	if err != nil {
		s.cfg.Logger.Error("Failed to read preview blob", "key", key, "err", err)
		http.Error(w, "failed to read preview", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, key, modTime, bytes.NewReader(buf))
}

func (s *Server) arcadeLocation(a cloudstore.Arcade) *time.Location {
	if tz := strings.TrimSpace(a.Timezone); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	return time.UTC
}

func (s *Server) arcadeTitlePrefix(a cloudstore.Arcade) string {
	if p := strings.TrimSpace(a.TitlePrefix); p != "" {
		return p
	}
	return defaultTitlePrefix
}

func (s *Server) handleUploadReplay(w http.ResponseWriter, r *http.Request) {
	arcade, u, cab, code, msg := s.authorizeArcadeCab(r, false)
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}

	client := s.clientForArcade(&arcade)
	if !clientConfigured(client) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}

	now := time.Now().UTC()
	scopeKey := arcade.OAuthScopeKey()
	connected, _ := s.youtubeTokenStatus(r.Context(), u.GoogleSub, scopeKey, now)
	if !connected {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "youtube_not_connected",
			"error":      "Connect your YouTube account before uploading replays.",
		})
		return
	}
	if _, err := client.ValidAccessTokenScoped(r.Context(), s.store, u.GoogleSub, scopeKey); err != nil {
		s.cfg.Logger.Warn("Failed to validate scoped YouTube token for upload", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not refresh Google token: " + err.Error()})
		return
	}

	replayID := r.PathValue("replayId")
	meta, err := s.store.GetReplay(r.Context(), cab.ID, replayID)
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetReplay failed", "arcade", arcade.Slug, "cab_id", cab.ID, "replay_id", replayID, "user", u.Email, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Replay not found."})
		return
	}

	recordedAt := meta.RecordedAt
	if recordedAt.IsZero() {
		recordedAt = now
	}
	title := fmt.Sprintf("%s — %s", s.arcadeTitlePrefix(arcade), recordedAt.In(s.arcadeLocation(arcade)).Format("2006-01-02 3:04 PM"))

	job := cloudstore.Job{
		ID:           uuid.NewString(),
		ArcadeSlug:   arcade.Slug,
		CabID:        cab.ID,
		CabName:      cab.Name,
		ReplayID:     meta.ID,
		UserSub:      u.GoogleSub,
		UserEmail:    u.Email,
		Title:        title,
		Status:       cloudstore.JobStatusQueued,
		StatusDetail: "Waiting for cab daemon to start upload…",
		BytesTotal:   meta.SizeBytes,
		DurationSec:  meta.DurationSec,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.store.CreateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("CreateJob failed", "arcade", arcade.Slug, "cab_id", cab.ID, "job_id", job.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue upload."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", arcade.Slug, "cab_id", cab.ID, "job_id", job.ID, "user", u.Email, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleTriggerSave(w http.ResponseWriter, r *http.Request) {
	arcade, u, cab, code, msg := s.authorizeArcadeCab(r, true)
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}

	now := time.Now().UTC()
	if !cab.Online(now) {
		s.cfg.Logger.Warn("Trigger save rejected: cab offline", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !cab.OBSConnected || !cab.ReplayBufferActive {
		s.cfg.Logger.Warn("Trigger save rejected: OBS replay buffer inactive", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "obs_connected", cab.OBSConnected, "replay_buffer_active", cab.ReplayBufferActive)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS Replay Buffer is not active on this cab."})
		return
	}

	cmd := cloudstore.Command{
		ID:           uuid.NewString(),
		ArcadeSlug:   arcade.Slug,
		CabID:        cab.ID,
		Type:         "save_replay",
		RequestedBy:  u.Email,
		Status:       cloudstore.CommandPending,
		StatusDetail: "Queued — waiting for cab daemon…",
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(60 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed", "arcade", arcade.Slug, "cab_id", cab.ID, "cmd_id", cmd.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue save command."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", arcade.Slug, "cab_id", cab.ID, "cmd_id", cmd.ID, "user", u.Email, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": cmd})
}

func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cmd.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCommand failed", "arcade", arcade.Slug, "cmd_id", cmdID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load command."})
		return
	}
	cab, err := s.store.GetCab(r.Context(), cmd.CabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed in handleGetCommand", "arcade", arcade.Slug, "cab_id", cmd.CabID, "cmd_id", cmd.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if !cab.CanTrigger(u.Email, s.arcadePrivilegedEmails(arcade)) && !strings.EqualFold(cmd.RequestedBy, u.Email) {
		s.cfg.Logger.Warn("Command status access denied", "arcade", arcade.Slug, "cab_id", cab.ID, "cmd_id", cmd.ID, "user", u.Email, "requested_by", cmd.RequestedBy)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": fmt.Sprintf("Your signed-in account (%s) does not have trigger access on this cab.", u.Email)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil || job.ArcadeSlug != arcade.Slug || job.UserSub != u.GoogleSub {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload job not found."})
		return
	}
	if job.Status != cloudstore.JobStatusFailed {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only failed jobs can be retried."})
		return
	}
	client := s.clientForArcade(&arcade)
	if !clientConfigured(client) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	if _, err := client.ValidAccessTokenScoped(r.Context(), s.store, u.GoogleSub, arcade.OAuthScopeKey()); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "user", u.Email, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	job.Status = cloudstore.JobStatusQueued
	job.StatusDetail = "Queued for retry…"
	job.BytesUploaded = 0
	job.ErrorCode = ""
	job.ErrorMessage = ""
	job.CanRetry = false
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to retry job."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), job.CabID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "user", u.Email, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

// --- Arcade Admin APIs ---

type adminArcadeView struct {
	Slug           string   `json:"slug"`
	Name           string   `json:"name"`
	OwnerEmails    []string `json:"owner_emails"`
	AdminEmails    []string `json:"admin_emails"`
	Timezone       string   `json:"timezone"`
	TitlePrefix    string   `json:"title_prefix"`
	HasCustomOAuth bool     `json:"has_custom_oauth"`
	OAuthClientID  string   `json:"oauth_client_id,omitempty"`
	CallbackURL    string   `json:"callback_url"`
}

func (s *Server) toAdminArcadeView(a cloudstore.Arcade) adminArcadeView {
	return adminArcadeView{
		Slug:           a.Slug,
		Name:           a.Name,
		OwnerEmails:    nonNilEmails(a.OwnerEmails),
		AdminEmails:    nonNilEmails(a.AdminEmails),
		Timezone:       a.Timezone,
		TitlePrefix:    a.TitlePrefix,
		HasCustomOAuth: a.HasCustomOAuth(),
		OAuthClientID:  a.OAuthClientID,
		CallbackURL:    s.callbackURL(),
	}
}

type adminCabView struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	AllowedEmails      []string  `json:"allowed_emails"`
	TriggerEmails      []string  `json:"trigger_emails"`
	AdminEmails        []string  `json:"admin_emails"`
	Online             bool      `json:"online"`
	OBSConnected       bool      `json:"obs_connected"`
	ReplayBufferActive bool      `json:"replay_buffer_active"`
	OBSVersion         string    `json:"obs_version,omitempty"`
	DaemonVersion      string    `json:"daemon_version,omitempty"`
	LastSeenAt         time.Time `json:"last_seen_at"`
	RecentReplaysCount int       `json:"recent_replays_count"`
	CanDelete          bool      `json:"can_delete"`
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), arcade.Slug)
	if err != nil {
		s.cfg.Logger.Error("ListCabsByArcade failed in admin overview", "arcade", arcade.Slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
		return
	}

	isArcadeAdmin := arcade.CanAdmin(u.Email, s.cfg.SuperAdmins)
	priv := s.arcadePrivilegedEmails(arcade)
	now := time.Now().UTC()
	activeUntil := now.Add(s.cfg.ActiveWindow)

	knownEmails := make(map[string]struct{})
	for _, e := range arcade.EffectiveAdmins() {
		knownEmails[e] = struct{}{}
	}

	adminCabs := make([]adminCabView, 0)
	for _, c := range cabs {
		if !isArcadeAdmin && !c.CanAdmin(u.Email, priv) {
			continue
		}
		for _, e := range c.AllowedEmails {
			knownEmails[strings.ToLower(strings.TrimSpace(e))] = struct{}{}
		}
		for _, e := range c.TriggerEmails {
			knownEmails[strings.ToLower(strings.TrimSpace(e))] = struct{}{}
		}
		for _, e := range c.AdminEmails {
			knownEmails[strings.ToLower(strings.TrimSpace(e))] = struct{}{}
		}

		if err := s.store.TouchCabActivity(r.Context(), c.ID, activeUntil); err != nil {
			s.cfg.Logger.Warn("TouchCabActivity failed in admin overview", "arcade", arcade.Slug, "cab_id", c.ID, "user", u.Email, "err", err)
		}
		replays, err := s.store.ListReplaysByCab(r.Context(), c.ID, s.cfg.ReplayMaxAge, s.cfg.ReplayMaxFiles)
		if err != nil {
			s.cfg.Logger.Warn("ListReplaysByCab failed in admin overview", "arcade", arcade.Slug, "cab_id", c.ID, "user", u.Email, "err", err)
		}
		adminCabs = append(adminCabs, adminCabView{
			ID:                 c.ID,
			Name:               c.Name,
			AllowedEmails:      nonNilEmails(c.AllowedEmails),
			TriggerEmails:      nonNilEmails(c.TriggerEmails),
			AdminEmails:        nonNilEmails(c.AdminEmails),
			Online:             c.Online(now),
			OBSConnected:       c.OBSConnected,
			ReplayBufferActive: c.ReplayBufferActive,
			OBSVersion:         c.OBSVersion,
			DaemonVersion:      c.DaemonVersion,
			LastSeenAt:         c.LastSeenAt,
			RecentReplaysCount: len(replays),
			CanDelete:          isArcadeAdmin,
		})
	}
	if !isArcadeAdmin && len(adminCabs) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required."})
		return
	}

	// Strictly scope recent_users to emails belonging to this arcade so tenants never leak emails across arcades.
	recentUsers := make([]cloudstore.User, 0)
	if allRecent, err := s.store.ListRecentUsers(r.Context(), 200); err != nil {
		s.cfg.Logger.Warn("ListRecentUsers failed in admin overview", "arcade", arcade.Slug, "user", u.Email, "err", err)
	} else {
		isSuper := s.isSuperAdmin(u.Email)
		for _, ru := range allRecent {
			email := strings.ToLower(strings.TrimSpace(ru.Email))
			if isSuper {
				recentUsers = append(recentUsers, ru)
				continue
			}
			if _, ok := knownEmails[email]; ok {
				recentUsers = append(recentUsers, ru)
			}
		}
		if len(recentUsers) > 50 {
			recentUsers = recentUsers[:50]
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"arcade":                 s.toAdminArcadeView(arcade),
		"is_arcade_admin":        isArcadeAdmin,
		"server_version":         s.cfg.ServerVersion,
		"desired_daemon_version": s.desiredDaemonVersion(r.Context()),
		"public_url":             s.cfg.PublicBaseURL,
		"cabs":                   adminCabs,
		"recent_users":           recentUsers,
	})
}

// ParseOAuthClientJSON extracts client_id and client_secret from Google's downloaded
// OAuth client JSON (web, installed, or flat format).
func ParseOAuthClientJSON(raw []byte) (clientID, clientSecret string, err error) {
	type oauthCreds struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	var doc struct {
		Web          *oauthCreds `json:"web"`
		Installed    *oauthCreds `json:"installed"`
		ClientID     string      `json:"client_id"`
		ClientSecret string      `json:"client_secret"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", "", fmt.Errorf("invalid OAuth JSON: %w", err)
	}
	switch {
	case doc.Web != nil:
		clientID = strings.TrimSpace(doc.Web.ClientID)
		clientSecret = strings.TrimSpace(doc.Web.ClientSecret)
	case doc.Installed != nil:
		clientID = strings.TrimSpace(doc.Installed.ClientID)
		clientSecret = strings.TrimSpace(doc.Installed.ClientSecret)
	default:
		clientID = strings.TrimSpace(doc.ClientID)
		clientSecret = strings.TrimSpace(doc.ClientSecret)
	}
	if clientID == "" || clientSecret == "" {
		return "", "", errors.New("OAuth JSON must contain both client_id and client_secret")
	}
	return clientID, clientSecret, nil
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !arcade.CanAdmin(u.Email, s.cfg.SuperAdmins) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		Name              string    `json:"name"`
		AdminEmails       *[]string `json:"admin_emails"`
		Timezone          string    `json:"timezone"`
		TitlePrefix       *string   `json:"title_prefix"`
		OAuthClientID     string    `json:"oauth_client_id"`
		OAuthClientSecret string    `json:"oauth_client_secret"`
		OAuthJSON         string    `json:"oauth_json"`
		ClearCustomOAuth  bool      `json:"clear_custom_oauth"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	if name := strings.TrimSpace(req.Name); name != "" {
		if len([]rune(name)) > 80 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be 80 characters or fewer."})
			return
		}
		arcade.Name = name
	}
	if req.AdminEmails != nil {
		arcade.AdminEmails = cloudstore.NormalizeEmails(*req.AdminEmails)
	}
	if tz := strings.TrimSpace(req.Timezone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid timezone %q.", tz)})
			return
		}
		arcade.Timezone = tz
	}
	if req.TitlePrefix != nil {
		prefix := strings.TrimSpace(*req.TitlePrefix)
		if prefix == "" {
			prefix = defaultTitlePrefix
		}
		if len([]rune(prefix)) > 60 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title prefix must be 60 characters or fewer."})
			return
		}
		arcade.TitlePrefix = prefix
	}

	switch {
	case req.ClearCustomOAuth:
		arcade.OAuthClientID = ""
		arcade.OAuthClientSecret = ""
	case strings.TrimSpace(req.OAuthJSON) != "":
		cid, csec, err := ParseOAuthClientJSON([]byte(req.OAuthJSON))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		arcade.OAuthClientID = cid
		arcade.OAuthClientSecret = csec
	case strings.TrimSpace(req.OAuthClientID) != "" || strings.TrimSpace(req.OAuthClientSecret) != "":
		cid := strings.TrimSpace(req.OAuthClientID)
		csec := strings.TrimSpace(req.OAuthClientSecret)
		if cid == "" || csec == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Both oauth_client_id and oauth_client_secret are required."})
			return
		}
		arcade.OAuthClientID = cid
		arcade.OAuthClientSecret = csec
	}

	arcade.UpdatedAt = time.Now().UTC()
	if err := s.store.UpsertArcade(r.Context(), arcade); err != nil {
		s.cfg.Logger.Error("UpsertArcade failed in update settings", "arcade", arcade.Slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save arcade settings."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toAdminArcadeView(arcade),
	})
}

func (s *Server) handleAdminCreateCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !arcade.CanAdmin(u.Email, s.cfg.SuperAdmins) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		AllowedEmails []string `json:"allowed_emails"`
		TriggerEmails []string `json:"trigger_emails"`
		AdminEmails   []string `json:"admin_emails"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in create cab", "arcade", arcade.Slug, "user", u.Email, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	req.ID = strings.ToLower(strings.TrimSpace(req.ID))
	req.Name = strings.TrimSpace(req.Name)
	if !validCabIDRe.MatchString(req.ID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab ID must be 2–49 lowercase letters, numbers, or hyphens (e.g. club-cab-1)."})
		return
	}
	if req.Name == "" {
		req.Name = req.ID
	}
	if _, err := s.store.GetCab(r.Context(), req.ID); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A cab with that ID already exists."})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate cab token", "arcade", arcade.Slug, "cab_id", req.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate cab token."})
		return
	}

	cab := cloudstore.Cab{
		ID:              req.ID,
		ArcadeSlug:      arcade.Slug,
		Name:            req.Name,
		DaemonTokenHash: crypto.HashToken(rawToken),
		AllowedEmails:   cloudstore.NormalizeEmails(req.AllowedEmails),
		TriggerEmails:   cloudstore.NormalizeEmails(req.TriggerEmails),
		AdminEmails:     cloudstore.NormalizeEmails(append(req.AdminEmails, u.Email)),
	}
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on create", "arcade", arcade.Slug, "cab_id", cab.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save cab."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"cab":       cab,
		"cab_token": rawToken,
	})
}

func (s *Server) handleAdminUpdateCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on update", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if !cab.CanAdmin(u.Email, s.arcadePrivilegedEmails(arcade)) {
		s.cfg.Logger.Warn("Unauthorized cab update attempt", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required for this cab."})
		return
	}

	var req struct {
		Name          string   `json:"name"`
		AllowedEmails []string `json:"allowed_emails"`
		TriggerEmails []string `json:"trigger_emails"`
		AdminEmails   []string `json:"admin_emails"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in update cab", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if strings.TrimSpace(req.Name) != "" {
		cab.Name = strings.TrimSpace(req.Name)
	}
	cab.AllowedEmails = cloudstore.NormalizeEmails(req.AllowedEmails)
	cab.TriggerEmails = cloudstore.NormalizeEmails(req.TriggerEmails)
	cab.AdminEmails = cloudstore.NormalizeEmails(req.AdminEmails)

	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on update", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update cab."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab": cab})
}

func (s *Server) handleAdminRotateToken(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on rotate token", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if !cab.CanAdmin(u.Email, s.arcadePrivilegedEmails(arcade)) {
		s.cfg.Logger.Warn("Unauthorized cab token rotation attempt", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required."})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate rotated cab token", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate token."})
		return
	}
	cab.DaemonTokenHash = crypto.HashToken(rawToken)
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on rotate token", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to rotate token."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab_token": rawToken})
}

func (s *Server) handleAdminDeleteCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !arcade.CanAdmin(u.Email, s.cfg.SuperAdmins) {
		s.cfg.Logger.Warn("Unauthorized cab delete attempt", "arcade", arcade.Slug, "cab_id", r.PathValue("cabId"), "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on delete", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if err := s.store.DeleteCab(r.Context(), cabID); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
			return
		}
		s.cfg.Logger.Error("DeleteCab failed", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete cab."})
		return
	}
	s.cfg.Logger.Info("Deleted cab", "arcade", arcade.Slug, "cab_id", cabID, "user", u.Email)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Outbound Cab Daemon APIs ---

func (s *Server) authenticateDaemon(r *http.Request) (cloudstore.Cab, bool) {
	hdr := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(hdr, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		s.cfg.Logger.Warn("Daemon request missing Bearer token", "path", r.URL.Path)
		return cloudstore.Cab{}, false
	}
	cab, err := s.store.GetCabByTokenHash(r.Context(), crypto.HashToken(strings.TrimSpace(token)))
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCabByTokenHash failed", "path", r.URL.Path, "err", err)
		} else {
			s.cfg.Logger.Warn("Daemon authentication failed: unknown cab token", "path", r.URL.Path)
		}
		return cloudstore.Cab{}, false
	}
	return cab, true
}

func (s *Server) handleDaemonHeartbeat(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}

	var req struct {
		OBSConnected       bool   `json:"obs_connected"`
		ReplayBufferActive bool   `json:"replay_buffer_active"`
		OBSVersion         string `json:"obs_version"`
		DaemonVersion      string `json:"daemon_version"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Failed to decode daemon heartbeat body", "cab_id", cab.ID, "err", err)
	}

	now := time.Now().UTC()
	if err := s.store.UpdateCabHeartbeat(r.Context(), cab.ID, req.OBSConnected, req.ReplayBufferActive, req.OBSVersion, req.DaemonVersion, now); err != nil {
		s.cfg.Logger.Warn("UpdateCabHeartbeat failed", "cab_id", cab.ID, "err", err)
	}

	pendingJobs, err := s.store.ListPendingJobsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingJobsByCab failed", "cab_id", cab.ID, "err", err)
		pendingJobs = []cloudstore.Job{}
	}
	pendingCmds, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingCommandsByCab failed", "cab_id", cab.ID, "err", err)
		pendingCmds = []cloudstore.Command{}
	}

	nextPoll := s.cfg.IdlePollSec
	if now.Before(cab.ActiveUntil) || len(pendingJobs) > 0 || len(pendingCmds) > 0 {
		nextPoll = s.cfg.ActivePollSec
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cab_id":           cab.ID,
		"cab_name":         cab.Name,
		"next_poll_sec":    nextPoll,
		"server_version":   s.cfg.ServerVersion,
		"desired_version":  s.desiredDaemonVersion(r.Context()),
		"release_repo":     s.cfg.ReleaseRepo,
		"pending_jobs":     pendingJobs,
		"pending_commands": pendingCmds,
	})
}

func (s *Server) handleDaemonPresignReplay(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	replayID := strings.TrimSpace(r.PathValue("replayId"))
	if !isValidReplayID(replayID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid replay ID."})
		return
	}
	ps, ok := s.blobs.(cloudstore.PresigningBlobStore)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"direct_upload": false})
		return
	}

	var req struct {
		HasThumb     bool `json:"has_thumb"`
		HasTimelapse bool `json:"has_timelapse"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	prefix := replayBlobPrefix(cab)
	resp := map[string]any{"direct_upload": true}
	if req.HasThumb {
		key := fmt.Sprintf("%s/%s/thumb.jpg", prefix, replayID)
		putURL, err := ps.PresignPut(r.Context(), key, "image/jpeg", presignPutTTL)
		if err != nil {
			s.cfg.Logger.Error("PresignPut failed for thumbnail", "cab_id", cab.ID, "replay_id", replayID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to presign thumbnail upload."})
			return
		}
		resp["thumb_put_url"] = putURL
		resp["thumb_blob_key"] = key
	}
	if req.HasTimelapse {
		key := fmt.Sprintf("%s/%s/timelapse.mp4", prefix, replayID)
		putURL, err := ps.PresignPut(r.Context(), key, "video/mp4", presignPutTTL)
		if err != nil {
			s.cfg.Logger.Error("PresignPut failed for timelapse", "cab_id", cab.ID, "replay_id", replayID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to presign timelapse upload."})
			return
		}
		resp["timelapse_put_url"] = putURL
		resp["timelapse_blob_key"] = key
	}
	writeJSON(w, http.StatusOK, resp)
}

func validBlobKeyForPrefix(key, expectedPrefix string) bool {
	if key == "" {
		return true
	}
	if strings.Contains(key, "..") || strings.Contains(key, `\`) {
		return false
	}
	return strings.HasPrefix(key, expectedPrefix)
}

func (s *Server) handleDaemonUploadReplay(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	replayID := strings.TrimSpace(r.PathValue("replayId"))
	if !isValidReplayID(replayID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid replay ID."})
		return
	}

	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "application/json") {
		var req struct {
			Meta           cloudstore.ReplayMeta `json:"meta"`
			ThumbBlobKey   string                `json:"thumb_blob_key"`
			PreviewBlobKey string                `json:"preview_blob_key"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		expectedPrefix := replayBlobPrefix(cab) + "/"
		thumbKey := strings.TrimSpace(req.ThumbBlobKey)
		previewKey := strings.TrimSpace(req.PreviewBlobKey)
		if !validBlobKeyForPrefix(thumbKey, expectedPrefix) || !validBlobKeyForPrefix(previewKey, expectedPrefix) {
			s.cfg.Logger.Warn("Rejected invalid or cross-tenant blob key from daemon", "cab_id", cab.ID, "arcade", cab.ArcadeSlug, "replay_id", replayID)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid blob key prefix."})
			return
		}
		meta := req.Meta
		meta.ID = replayID
		meta.ArcadeSlug = cab.ArcadeSlug
		meta.CabID = cab.ID
		if meta.RecordedAt.IsZero() {
			meta.RecordedAt = time.Now().UTC()
		}
		if thumbKey != "" {
			meta.HasThumb = true
			meta.ThumbBlobKey = thumbKey
		}
		if previewKey != "" {
			meta.HasTimelapse = true
			meta.PreviewBlobKey = previewKey
		}
		if err := s.store.UpsertReplay(r.Context(), meta); err != nil {
			s.cfg.Logger.Error("UpsertReplay failed", "cab_id", cab.ID, "replay_id", replayID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save replay metadata."})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"replay": meta})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		s.cfg.Logger.Warn("Daemon replay upload invalid multipart form", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid multipart form: " + err.Error()})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	var meta cloudstore.ReplayMeta
	if err := json.Unmarshal([]byte(r.FormValue("meta")), &meta); err != nil {
		s.cfg.Logger.Warn("Daemon replay upload invalid metadata JSON", "cab_id", cab.ID, "replay_id", replayID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid replay metadata JSON."})
		return
	}
	meta.ID = replayID
	meta.ArcadeSlug = cab.ArcadeSlug
	meta.CabID = cab.ID
	if meta.RecordedAt.IsZero() {
		meta.RecordedAt = time.Now().UTC()
	}

	prefix := replayBlobPrefix(cab)
	if thumbFile, _, err := r.FormFile("thumb"); err == nil {
		key := fmt.Sprintf("%s/%s/thumb.jpg", prefix, replayID)
		putErr := s.blobs.Put(r.Context(), key, "image/jpeg", thumbFile)
		_ = thumbFile.Close()
		if putErr != nil {
			s.cfg.Logger.Warn("Failed to store replay thumbnail", "cab_id", cab.ID, "replay_id", replayID, "err", putErr)
		} else {
			meta.HasThumb = true
			meta.ThumbBlobKey = key
		}
	}

	if tlFile, _, err := r.FormFile("timelapse"); err == nil {
		key := fmt.Sprintf("%s/%s/timelapse.mp4", prefix, replayID)
		putErr := s.blobs.Put(r.Context(), key, "video/mp4", tlFile)
		_ = tlFile.Close()
		if putErr != nil {
			s.cfg.Logger.Warn("Failed to store replay timelapse", "cab_id", cab.ID, "replay_id", replayID, "err", putErr)
		} else {
			meta.HasTimelapse = true
			meta.PreviewBlobKey = key
		}
	}

	if err := s.store.UpsertReplay(r.Context(), meta); err != nil {
		s.cfg.Logger.Error("UpsertReplay failed", "cab_id", cab.ID, "replay_id", replayID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save replay metadata."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"replay": meta})
}

func (s *Server) handleDaemonClaimJob(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}

	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon claim", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found."})
		return
	}
	if job.Status != cloudstore.JobStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Job is not queued."})
		return
	}

	var arcadePtr *cloudstore.Arcade
	scopeKey := "shared"
	if cab.ArcadeSlug != "" {
		if arcade, err := s.store.GetArcade(r.Context(), cab.ArcadeSlug); err == nil {
			arcadePtr = &arcade
			scopeKey = arcade.OAuthScopeKey()
		}
	}
	client := s.clientForArcade(arcadePtr)
	if !clientConfigured(client) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}

	accessToken, err := client.ValidAccessTokenScoped(r.Context(), s.store, job.UserSub, scopeKey)
	if err != nil {
		s.cfg.Logger.Warn("Failed to mint YouTube access token for daemon claim", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		job.Status = cloudstore.JobStatusFailed
		if errors.Is(err, auth.ErrReauthRequired) {
			job.ErrorCode = "youtube_not_connected"
			job.ErrorMessage = "Your YouTube authorization expired or was revoked. Reconnect YouTube and tap Retry."
		} else {
			job.ErrorCode = "auth_error"
			job.ErrorMessage = "Could not refresh Google access token: " + err.Error()
		}
		if updErr := s.store.UpdateJob(r.Context(), job); updErr != nil {
			s.cfg.Logger.Error("UpdateJob failed after token error", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", updErr)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": job.ErrorMessage})
		return
	}

	job.Status = cloudstore.JobStatusTrimming
	job.StatusDetail = "Claimed by cab daemon · preparing replay…"
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon claim", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim job."})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"job_id":       job.ID,
		"replay_id":    job.ReplayID,
		"title":        job.Title,
		"access_token": accessToken,
	})
}

func (s *Server) handleDaemonJobProgress(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, "")
}

func (s *Server) handleDaemonJobComplete(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, cloudstore.JobStatusDone)
}

func (s *Server) handleDaemonJobFail(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, cloudstore.JobStatusFailed)
}

func (s *Server) updateDaemonJob(w http.ResponseWriter, r *http.Request, forcedStatus cloudstore.JobStatus) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon update", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found."})
		return
	}

	var req struct {
		Status         cloudstore.JobStatus `json:"status"`
		StatusDetail   string               `json:"status_detail"`
		BytesUploaded  int64                `json:"bytes_uploaded"`
		BytesTotal     int64                `json:"bytes_total"`
		Trimmed        bool                 `json:"trimmed"`
		DurationSec    float64              `json:"duration_sec"`
		YouTubeVideoID string               `json:"youtube_video_id"`
		ErrorCode      string               `json:"error_code"`
		ErrorMessage   string               `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Invalid JSON in daemon job update", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	if forcedStatus != "" {
		job.Status = forcedStatus
	} else if req.Status != "" {
		job.Status = req.Status
	}
	if req.StatusDetail != "" || forcedStatus == "" {
		job.StatusDetail = req.StatusDetail
	}
	if req.BytesUploaded > 0 || forcedStatus == "" {
		job.BytesUploaded = req.BytesUploaded
	}
	if req.BytesTotal > 0 {
		job.BytesTotal = req.BytesTotal
	}
	if req.Trimmed {
		job.Trimmed = true
	}
	if req.DurationSec > 0 {
		job.DurationSec = req.DurationSec
	}
	if req.YouTubeVideoID != "" {
		job.YouTubeVideoID = req.YouTubeVideoID
	}
	if req.ErrorCode != "" || forcedStatus == "" {
		job.ErrorCode = req.ErrorCode
	}
	if req.ErrorMessage != "" || forcedStatus == "" {
		job.ErrorMessage = req.ErrorMessage
	}

	if job.Status == cloudstore.JobStatusFailed {
		s.cfg.Logger.Warn("Upload job reported failed by cab daemon", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "error_code", job.ErrorCode, "error_message", job.ErrorMessage)
	}

	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon update", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update job."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonCommandResult(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if err != nil || cmd.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmdID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found."})
		return
	}
	var req struct {
		Status         cloudstore.CommandStatus `json:"status"`
		StatusDetail   string                   `json:"status_detail"`
		ResultReplayID string                   `json:"result_replay_id"`
		ErrorMessage   string                   `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", cmd.RequestedBy, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	cmd.Status = req.Status
	detail := strings.TrimSpace(req.StatusDetail)
	if detail == "" {
		switch req.Status {
		case cloudstore.CommandRunning:
			detail = "Cab daemon is saving replay…"
		case cloudstore.CommandDone:
			detail = "Replay saved & synced."
		case cloudstore.CommandFailed:
			detail = req.ErrorMessage
		}
	}
	cmd.StatusDetail = detail
	cmd.ResultReplayID = req.ResultReplayID
	cmd.ErrorMessage = req.ErrorMessage
	if cmd.Status == cloudstore.CommandFailed {
		s.cfg.Logger.Warn("Cab command reported failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", cmd.RequestedBy, "error_message", cmd.ErrorMessage)
	}
	if err := s.store.UpdateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("UpdateCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", cmd.RequestedBy, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update command."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
