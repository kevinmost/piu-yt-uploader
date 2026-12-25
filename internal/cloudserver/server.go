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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/tunnel"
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
	defaultReleaseRepo   = "kevinmost/stream-cab"
	defaultTitlePrefix   = "Cab Clip"
	defaultTimezone      = "UTC"
	robotsTxtBody        = "User-agent: *\nAllow: /$\nAllow: /privacy\nAllow: /terms\nAllow: /favicon.svg\nAllow: /.well-known/security.txt\nDisallow: /\n"
	oauthStateTTL        = 10 * time.Minute
	presignPutTTL        = 10 * time.Minute
	presignGetTTL        = 15 * time.Minute
	presignMultipartTTL  = 2 * time.Hour
	directSinglePutLimit = 64 << 20
	multipartPartSize    = 32 << 20
	maxMultipartParts    = 10000
	splitCooldown           = 15 * time.Second
	autoFlushCooldown       = 45 * time.Second
	autoFlushStaleThreshold = 20 * time.Second
	clipRetention           = 24 * time.Hour
	inviteTTL            = 14 * 24 * time.Hour
	maxSpriteBytes       = 24 << 20
	maxFallbackReadBytes = 64 << 20
	releaseCacheTTL      = 10 * time.Minute
	releaseErrCacheTTL   = 5 * time.Minute
	inviteCodeAlphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

var (
	validCabIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)
	validSegmentIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	safeFilenameRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
)

// Config holds runtime configuration for the multi-tenant Stream Cab server.
type Config struct {
	PublicBaseURL   string
	SigningSecret   []byte
	SessionTTL      time.Duration
	SecureCookies   bool
	IdlePollSec     int
	ActivePollSec   int
	ActiveWindow    time.Duration
	Logger          *slog.Logger
	ServerVersion   string
	ReleaseRepo     string
	ReleaseAPIBase  string
	ReleaseCheckTTL time.Duration
	TunnelRecheck   time.Duration // how often a live cab tunnel's token is re-validated
	ContactEmail    string
}

// Server is the single multi-tenant control plane & web UI for Stream Cab.
type Server struct {
	store       cloudstore.Store
	blobs       cloudstore.BlobStore
	google      *auth.GoogleClient
	cfg         Config
	mux         *http.ServeMux
	stateMACKey []byte
	tunnels     *tunnel.Hub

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
	if cfg.TunnelRecheck <= 0 {
		cfg.TunnelRecheck = defaultTunnelRecheck
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	cfg.ContactEmail = strings.TrimSpace(cfg.ContactEmail)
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
		tunnels:     tunnel.NewHub(tunnel.HubConfig{Logger: cfg.Logger}),
	}
	s.registerRoutes()
	return s
}

func inviteCodePrefix(kind cloudstore.InviteKind) string {
	switch kind {
	case cloudstore.InviteSuperAdmin:
		return "SA-"
	case cloudstore.InviteArcadeCreate:
		return "AR-"
	case cloudstore.InviteArcadeCoAdmin:
		return "CO-"
	default:
		return "SC-"
	}
}

func generateInviteCode(kind cloudstore.InviteKind) (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	prefix := inviteCodePrefix(kind)
	var out strings.Builder
	out.Grow(len(prefix) + 9)
	out.WriteString(prefix)
	for i := range buf {
		if i == 4 {
			out.WriteByte('-')
		}
		out.WriteByte(inviteCodeAlphabet[int(buf[i])%len(inviteCodeAlphabet)])
	}
	return out.String(), nil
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

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.applySecurityHeaders(w)
	s.mux.ServeHTTP(w, r)
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if s.cfg.SecureCookies {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}

	imgSrc := "'self' data:"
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
	s.mux.HandleFunc("GET /super-admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "super-admin.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /super-admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "super-admin.html", s.hubPageConfig(r))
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
	serveArcadePlayer := func(w http.ResponseWriter, r *http.Request) {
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
	}
	s.mux.HandleFunc("GET /a/{slug}", serveArcadePlayer)
	s.mux.HandleFunc("GET /a/{slug}/{$}", serveArcadePlayer)
	s.mux.HandleFunc("GET /arcade/{slug}", serveArcadePlayer)
	s.mux.HandleFunc("GET /arcade/{slug}/{$}", serveArcadePlayer)
	s.mux.HandleFunc("GET /privacy", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "privacy.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /terms", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "terms.html", s.hubPageConfig(r))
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
	s.mux.HandleFunc("GET /.well-known/security.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		var b strings.Builder
		if s.cfg.ContactEmail != "" {
			fmt.Fprintf(&b, "Contact: mailto:%s\n", s.cfg.ContactEmail)
		} else if s.cfg.ReleaseRepo != "" {
			fmt.Fprintf(&b, "Contact: https://github.com/%s/security/advisories/new\n", s.cfg.ReleaseRepo)
		}
		if base := s.requestBaseURL(r); base != "" {
			fmt.Fprintf(&b, "Canonical: %s/.well-known/security.txt\n", base)
		}
		b.WriteString("Preferred-Languages: en\n")
		expires := time.Now().UTC().AddDate(1, 0, 0).Format(time.RFC3339)
		fmt.Fprintf(&b, "Expires: %s\n", expires)
		_, _ = io.WriteString(w, b.String())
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

	// Google OAuth routes (single central client, zero-PII openid sign-in).
	s.mux.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)

	// Public unlisted directory route (single slug lookup only; no list-all endpoint).
	s.mux.HandleFunc("GET /api/directory/{slug}", s.handleDirectoryLookup)

	// Platform / Super-Admin APIs.
	s.mux.HandleFunc("GET /api/platform/me", s.handlePlatformMe)
	s.mux.HandleFunc("GET /api/platform/slug-check", s.handlePlatformSlugCheck)
	s.mux.HandleFunc("POST /api/platform/arcades", s.handlePlatformCreateArcade)
	s.mux.HandleFunc("POST /api/platform/invites", s.handlePlatformCreateInvite)
	s.mux.HandleFunc("DELETE /api/platform/invites/{code}", s.handlePlatformDeleteInvite)
	s.mux.HandleFunc("POST /api/platform/redeem-invite", s.handlePlatformRedeemInvite)
	s.mux.HandleFunc("POST /api/platform/redeem-coadmin", s.handlePlatformRedeemCoAdmin)
	s.mux.HandleFunc("DELETE /api/platform/super-admins/{sub}", s.handlePlatformRemoveSuperAdmin)
	s.mux.HandleFunc("DELETE /api/platform/arcades/{slug}", s.handlePlatformDeleteArcade)

	// Arcade Player APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/me", s.handleArcadeMe)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/profile", s.handleUpdateArcadeProfile)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/youtube", s.handleDisconnectArcadeYouTube)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/join", s.handleCabJoin)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/timeline", s.handleDVRTimeline)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/chunks/{chunkId}/sprite", s.handleDVRChunkSprite)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/chunks/{chunkId}/frames/{frameIdx}", s.handleDVRChunkFrame)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/dvr/split", s.handleDVRSplit)
	s.mux.HandleFunc("GET /api/arcades/{slug}/commands/{cmdId}", s.handleGetCommand)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/clips", s.handleCreateClip)
	s.mux.HandleFunc("GET /api/arcades/{slug}/clips/{clipId}/video", s.handleClipVideo)
	s.mux.HandleFunc("POST /api/arcades/{slug}/clips/{clipId}/upload", s.handleUploadClip)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/clips/{clipId}", s.handleDeleteClip)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/retry", s.handleRetryJob)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/archive", s.handleSetJobArchived)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/archive-all", s.handleArchiveAllJobs)

	// Arcade Admin APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/admin/overview", s.handleAdminOverview)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/settings", s.handleAdminUpdateSettings)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/coadmin-invites", s.handleAdminCreateCoAdminInvite)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/coadmin-invites/{code}", s.handleAdminDeleteCoAdminInvite)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/admins", s.handleAdminAddArcadeAdmin)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/admins/{userSub}", s.handleAdminRemoveArcadeAdmin)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs", s.handleAdminCreateCab)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminUpdateCab)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/test-detection", s.handleAdminTestCabDetection)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/game-tags", s.handleAdminSetGameTag)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}/members/{userSub}", s.handleAdminUpdateCabMember)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/cabs/{cabId}/members/{userSub}", s.handleAdminDeleteCabMember)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/rotate-token", s.handleAdminRotateToken)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminDeleteCab)

	// Outbound Cab Daemon APIs (authenticated via per-cab Bearer token).
	s.mux.HandleFunc("POST /daemon/v1/heartbeat", s.handleDaemonHeartbeat)
	s.mux.HandleFunc("GET "+tunnel.Path, s.handleDaemonTunnel)
	s.mux.HandleFunc("POST /daemon/v1/dvr/chunks/{chunkId}/presign", s.handleDaemonPresignDVRChunk)
	s.mux.HandleFunc("PUT /daemon/v1/dvr/chunks/{chunkId}/sprite", s.handleDaemonUploadDVRChunkSprite)
	s.mux.HandleFunc("POST /daemon/v1/dvr/timeline", s.handleDaemonUploadDVRTimeline)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}/result", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/claim", s.handleDaemonClaimClip)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/presign", s.handleDaemonPresignClip)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/complete-multipart", s.handleDaemonCompleteClipMultipart)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/abort-multipart", s.handleDaemonAbortClipMultipart)
	s.mux.HandleFunc("PUT /daemon/v1/clips/{clipId}/blob", s.handleDaemonUploadClipBlob)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/progress", s.handleDaemonClipProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/claim", s.handleDaemonClaimJob)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/progress", s.handleDaemonJobProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/complete", s.handleDaemonJobComplete)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/fail", s.handleDaemonJobFail)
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
		"host":          host,
		"base_url":      base,
		"version":       s.cfg.ServerVersion,
		"github_repo":   s.cfg.ReleaseRepo,
		"contact_email": s.cfg.ContactEmail,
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
      <p>No arcade is registered at <code>/a/%s</code>. Double-check the link with your arcade organizer.</p>
      <a class="btn" href="/">Find your arcade</a>
    </main>
  </body>
</html>`, safeSlug)
}

// --- Auth & membership helpers ---

func (s *Server) superAdminSubs(ctx context.Context) []string {
	subs, err := s.store.ListSuperAdminSubs(ctx)
	if err != nil {
		s.cfg.Logger.Warn("ListSuperAdminSubs failed", "err", err)
		return nil
	}
	return subs
}

func (s *Server) isSuperAdmin(ctx context.Context, sub string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return slices.ContainsFunc(s.superAdminSubs(ctx), func(id string) bool {
		return strings.TrimSpace(id) == target
	})
}

func (s *Server) isArcadeOwner(ctx context.Context, a cloudstore.Arcade, sub string) bool {
	return a.IsOwner(sub, s.superAdminSubs(ctx))
}

func (s *Server) isArcadeAdmin(ctx context.Context, a cloudstore.Arcade, sub string) bool {
	return a.CanAdmin(sub, s.superAdminSubs(ctx))
}

// EnsureBootstrapSuperAdminInvite ensures an active one-time super_admin bootstrap invite code exists
// and logs it whenever no super-admin is configured in the store.
func (s *Server) EnsureBootstrapSuperAdminInvite(ctx context.Context) (string, bool, error) {
	return s.ensureBootstrapSuperAdminInvite(ctx, true)
}

func (s *Server) ensureBootstrapSuperAdminInvite(ctx context.Context, logIfExisting bool) (string, bool, error) {
	subs, err := s.store.ListSuperAdminSubs(ctx)
	if err != nil {
		return "", false, fmt.Errorf("list super-admins: %w", err)
	}
	if len(subs) > 0 {
		return "", false, nil
	}

	now := time.Now().UTC()
	existing, err := s.store.ListInviteCodes(ctx, cloudstore.InviteSuperAdmin, "")
	if err != nil {
		return "", false, fmt.Errorf("list super-admin invites: %w", err)
	}
	for _, inv := range existing {
		if strings.TrimSpace(inv.RedeemedBySub) == "" && (inv.ExpiresAt.IsZero() || inv.ExpiresAt.After(now)) {
			if logIfExisting {
				s.logBootstrapInvite(inv)
			}
			return inv.Code, false, nil
		}
	}

	inv, err := s.createUniqueInvite(ctx, cloudstore.InviteCode{
		Kind:         cloudstore.InviteSuperAdmin,
		Label:        "Initial bootstrap super-admin",
		CreatedBySub: "system",
	})
	if err != nil {
		return "", false, fmt.Errorf("create bootstrap super-admin invite: %w", err)
	}
	s.logBootstrapInvite(inv)
	return inv.Code, true, nil
}

func (s *Server) logBootstrapInvite(inv cloudstore.InviteCode) {
	adminURL := "/super-admin"
	if s.cfg.PublicBaseURL != "" {
		adminURL = s.cfg.PublicBaseURL + "/super-admin"
	}
	args := []any{
		"bootstrap_invite_code", inv.Code,
		"admin_url", adminURL,
	}
	if !inv.ExpiresAt.IsZero() {
		args = append(args, "expires_at", inv.ExpiresAt.UTC().Format(time.RFC3339))
	}
	s.cfg.Logger.Warn("NO SUPER-ADMIN CONFIGURED — sign in at /super-admin and redeem this one-time bootstrap invite code", args...)
}

func (s *Server) cabAccess(ctx context.Context, arcade cloudstore.Arcade, cab cloudstore.Cab, sub string) (member cloudstore.CabMember, hasMember bool, isApproved bool, isCabAdmin bool) {
	m, err := s.store.GetCabMember(ctx, cab.ID, sub)
	if err == nil {
		member = m
		hasMember = true
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Warn("GetCabMember failed during access check", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	if s.isArcadeAdmin(ctx, arcade, sub) {
		return member, hasMember, true, true
	}
	if hasMember && member.Status == cloudstore.MemberApproved {
		return member, true, true, false
	}
	return member, hasMember, false, false
}

func cabBlobPrefix(cab cloudstore.Cab) string {
	slug := strings.TrimSpace(cab.ArcadeSlug)
	if slug == "" {
		slug = "default"
	}
	return slug + "/" + cab.ID
}

func isValidSegmentID(id string) bool {
	return validSegmentIDRe.MatchString(id)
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

func slugifyFilename(title string) string {
	s := strings.TrimSpace(title)
	s = safeFilenameRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 80 {
		s = strings.Trim(s[:80], "-_")
	}
	if s == "" {
		return "stream-cab-clip"
	}
	return s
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

// --- Google OAuth (single central client, openid-only sign-in) ---

type oauthStatePayload struct {
	Nonce        string `json:"nonce"`
	PKCEVerifier string `json:"pkce_verifier"`
	ReturnTo     string `json:"return_to"`
	ScopeMode    string `json:"scope_mode"` // "signin" or "youtube"
	LinkUserSub  string `json:"link_user_sub,omitempty"`
	ArcadeSlug   string `json:"arcade_slug,omitempty"`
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
	scopeMode := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scopeMode == "" {
		scopeMode = "signin"
	}
	if scopeMode != "signin" && scopeMode != "youtube" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid scope parameter (expected signin or youtube)."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured yet. Set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET.",
		})
		return
	}

	var (
		linkUserSub string
		arcadeSlug  string
	)
	scopes := auth.ScopeSignIn
	forceConsent := false
	if scopeMode == "youtube" {
		u, authed := s.currentUser(r)
		if !authed {
			s.redirectAuthError(w, r, returnTo, "signin_required")
			return
		}
		arcadeSlug = strings.ToLower(strings.TrimSpace(q.Get("arcade")))
		if arcadeSlug == "" {
			if uParsed, parseErr := url.Parse(returnTo); parseErr == nil {
				parts := strings.Split(strings.Trim(uParsed.Path, "/"), "/")
				if len(parts) >= 2 && (parts[0] == "a" || parts[0] == "arcade" || parts[0] == "admin") {
					if cand := strings.ToLower(strings.TrimSpace(parts[1])); cand != "" && !cloudstore.IsReservedSlug(cand) {
						arcadeSlug = cand
					}
				} else if len(parts) >= 1 {
					if cand := strings.ToLower(strings.TrimSpace(parts[0])); cand != "" && !cloudstore.IsReservedSlug(cand) {
						arcadeSlug = cand
					}
				}
			}
		}
		if arcadeSlug == "" || cloudstore.IsReservedSlug(arcadeSlug) {
			s.redirectAuthError(w, r, returnTo, "invalid_arcade")
			return
		}
		if _, err := s.store.GetArcade(r.Context(), arcadeSlug); err != nil {
			if errors.Is(err, cloudstore.ErrNotFound) {
				s.redirectAuthError(w, r, returnTo, "invalid_arcade")
				return
			}
			s.cfg.Logger.Error("GetArcade failed during YouTube OAuth start", "arcade", arcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
		linkUserSub = u.GoogleSub
		scopes = auth.ScopeYouTubeUploadOnly
		forceConsent = true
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
		ScopeMode:    scopeMode,
		LinkUserSub:  linkUserSub,
		ArcadeSlug:   arcadeSlug,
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

	http.Redirect(w, r, s.google.AuthCodeURLWithScopes(nonce, verifier, scopes, forceConsent), http.StatusFound)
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
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured.",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	tokens, err := s.google.Exchange(ctx, code, saved.PKCEVerifier)
	if err != nil {
		s.cfg.Logger.Warn("OAuth token exchange failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "exchange_failed")
		return
	}

	if saved.ScopeMode == "youtube" {
		if saved.LinkUserSub == "" || saved.ArcadeSlug == "" {
			s.redirectAuthError(w, r, returnTo, "invalid_state")
			return
		}
		u, authed := s.currentUser(r)
		if !authed || u.GoogleSub != saved.LinkUserSub {
			s.redirectAuthError(w, r, returnTo, "session_mismatch")
			return
		}
		expiry := time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		if err := s.store.UpdateArcadeProfileYouTubeTokens(ctx, saved.ArcadeSlug, saved.LinkUserSub, tokens.AccessToken, tokens.RefreshToken, expiry); err != nil {
			s.cfg.Logger.Error("Failed to persist per-arcade YouTube OAuth token", "arcade", saved.ArcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
		http.Redirect(w, r, returnTo, http.StatusFound)
		return
	}

	info, err := s.google.FetchUserInfo(ctx, tokens.AccessToken)
	if err != nil {
		s.cfg.Logger.Warn("OAuth userinfo failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "userinfo_failed")
		return
	}

	if err := s.store.UpsertUser(ctx, cloudstore.User{
		GoogleSub: info.Sub,
	}); err != nil {
		s.cfg.Logger.Error("Failed to upsert user", "err", err)
		s.redirectAuthError(w, r, returnTo, "store_failed")
		return
	}

	rawSession, err := s.store.CreateSession(ctx, info.Sub, s.cfg.SessionTTL)
	if err != nil {
		s.cfg.Logger.Error("Failed to create session", "err", err)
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
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Timezone    string    `json:"timezone"`
	TitlePrefix string    `json:"title_prefix"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
}

func (s *Server) toArcadeSummary(a cloudstore.Arcade) arcadeSummaryView {
	return arcadeSummaryView{
		Slug:        a.Slug,
		Name:        a.Name,
		Timezone:    a.Timezone,
		TitlePrefix: a.TitlePrefix,
		CreatedAt:   a.CreatedAt,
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
	superSubs, err := s.store.ListSuperAdminSubs(r.Context())
	if err != nil {
		s.cfg.Logger.Error("ListSuperAdminSubs failed in platform/me", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load platform configuration."})
		return
	}
	needsBootstrap := len(superSubs) == 0
	if needsBootstrap {
		if _, _, bootErr := s.ensureBootstrapSuperAdminInvite(r.Context(), false); bootErr != nil {
			s.cfg.Logger.Warn("ensureBootstrapSuperAdminInvite failed in platform/me", "err", bootErr)
		}
	}

	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": s.oauthConfigured(),
			"needs_bootstrap":  needsBootstrap,
		})
		return
	}

	isSuper := slices.ContainsFunc(superSubs, func(id string) bool {
		return strings.TrimSpace(id) == strings.TrimSpace(u.GoogleSub)
	})
	myArcadesRaw, err := s.store.ListArcadesByAdminSub(r.Context(), u.GoogleSub)
	if err != nil {
		s.cfg.Logger.Error("ListArcadesByAdminSub failed in platform/me", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcades."})
		return
	}
	myArcades := make([]arcadeSummaryView, 0, len(myArcadesRaw))
	for _, a := range myArcadesRaw {
		myArcades = append(myArcades, s.toArcadeSummary(a))
	}

	resp := map[string]any{
		"authenticated":    true,
		"oauth_configured": s.oauthConfigured(),
		"needs_bootstrap":  needsBootstrap,
		"user": map[string]any{
			"sub": u.GoogleSub,
		},
		"is_super_admin": isSuper,
		"my_arcades":     myArcades,
	}
	if isSuper {
		allRaw, err := s.store.ListArcades(r.Context())
		if err != nil {
			s.cfg.Logger.Error("ListArcades failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load all arcades."})
			return
		}
		allArcades := make([]arcadeSummaryView, 0, len(allRaw))
		for _, a := range allRaw {
			allArcades = append(allArcades, s.toArcadeSummary(a))
		}
		resp["all_arcades"] = allArcades
		resp["super_admin_subs"] = superSubs

		createInvites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteArcadeCreate, "")
		if err != nil {
			s.cfg.Logger.Error("ListInviteCodes(arcade_create) failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite codes."})
			return
		}
		superInvites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteSuperAdmin, "")
		if err != nil {
			s.cfg.Logger.Error("ListInviteCodes(super_admin) failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite codes."})
			return
		}
		invites := make([]cloudstore.InviteCode, 0, len(createInvites)+len(superInvites))
		invites = append(invites, createInvites...)
		invites = append(invites, superInvites...)
		slices.SortFunc(invites, func(a, b cloudstore.InviteCode) int {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				if a.CreatedAt.After(b.CreatedAt) {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Code, b.Code)
		})
		resp["invite_codes"] = invites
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

	var req struct {
		InviteCode  string `json:"invite_code"`
		Name        string `json:"name"`
		Slug        string `json:"slug"`
		Timezone    string `json:"timezone"`
		TitlePrefix string `json:"title_prefix"`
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

	// Pre-check slug availability before redeeming a single-use invite code.
	if _, err := s.store.GetArcade(r.Context(), slug); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "An arcade with that slug already exists."})
		return
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcade failed before create arcade", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check slug availability."})
		return
	}

	isSuper := s.isSuperAdmin(r.Context(), u.GoogleSub)
	if !isSuper {
		code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
		if code == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "An invite code is required to create an arcade."})
			return
		}
		if _, err := s.store.RedeemInviteCode(r.Context(), code, u.GoogleSub, cloudstore.InviteArcadeCreate, ""); err != nil {
			if errors.Is(err, cloudstore.ErrInviteInvalid) {
				if existing, lookupErr := s.store.GetInviteCode(r.Context(), code); lookupErr == nil {
					switch existing.Kind {
					case cloudstore.InviteSuperAdmin:
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "This is a Super-Admin invite code (SA-) — redeem it at /super-admin."})
						return
					case cloudstore.InviteArcadeCoAdmin:
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "This is an arcade co-admin code (CO-) — redeem it under 'Join as Co-Admin'."})
						return
					}
				}
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
				return
			}
			s.cfg.Logger.Error("RedeemInviteCode failed in create arcade", "slug", slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to verify invite code."})
			return
		}
	}

	now := time.Now().UTC()
	arcade := cloudstore.Arcade{
		Slug:        slug,
		Name:        name,
		OwnerSub:    u.GoogleSub,
		AdminSubs:   []string{},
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
		s.cfg.Logger.Error("CreateArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create arcade."})
		return
	}
	_ = s.resolveArcadeDisplayName(r.Context(), slug, u.GoogleSub, nil, true)
	s.cfg.Logger.Info("Created arcade", "slug", slug)
	writeJSON(w, http.StatusCreated, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) createUniqueInvite(ctx context.Context, inv cloudstore.InviteCode) (cloudstore.InviteCode, error) {
	now := time.Now().UTC()
	inv.CreatedAt = now
	if inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = now.Add(inviteTTL)
	}
	for attempt := 0; attempt < 5; attempt++ {
		code, err := generateInviteCode(inv.Kind)
		if err != nil {
			return cloudstore.InviteCode{}, err
		}
		inv.Code = code
		err = s.store.CreateInviteCode(ctx, inv)
		if err == nil {
			return inv, nil
		}
		if !errors.Is(err, cloudstore.ErrAlreadyExists) {
			return cloudstore.InviteCode{}, err
		}
	}
	return cloudstore.InviteCode{}, errors.New("could not generate unique invite code")
}

func (s *Server) handlePlatformCreateInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	var req struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	var kind cloudstore.InviteKind
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case "", string(cloudstore.InviteArcadeCreate):
		kind = cloudstore.InviteArcadeCreate
	case string(cloudstore.InviteSuperAdmin):
		kind = cloudstore.InviteSuperAdmin
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid invite kind. Expected arcade_create or super_admin."})
		return
	}
	label := strings.TrimSpace(req.Label)
	if len([]rune(label)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite label must be 80 characters or fewer."})
		return
	}
	inv, err := s.createUniqueInvite(r.Context(), cloudstore.InviteCode{
		Kind:         kind,
		Label:        label,
		CreatedBySub: u.GoogleSub,
	})
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed", "kind", kind, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create invite code."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handlePlatformDeleteInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	if err := s.store.DeleteInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
			return
		}
		s.cfg.Logger.Error("DeleteInviteCode failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke invite code."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePlatformRedeemInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		InviteCode   string `json:"invite_code"`
		ExpectedKind string `json:"expected_kind"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite code is required."})
		return
	}
	expectedKind := strings.ToLower(strings.TrimSpace(req.ExpectedKind))

	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed during redeem", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up invite code."})
		return
	}

	if expectedKind == string(cloudstore.InviteSuperAdmin) && inv.Kind != cloudstore.InviteSuperAdmin {
		switch inv.Kind {
		case cloudstore.InviteArcadeCreate:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade creation code (AR-) — use it at /admin under 'Create a New Arcade'."})
		case cloudstore.InviteArcadeCoAdmin:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade co-admin code (CO-) — use it at /admin under 'Join as Co-Admin'."})
		default:
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used super-admin invite code."})
		}
		return
	}

	switch inv.Kind {
	case cloudstore.InviteSuperAdmin:
		if inv.CreatedBySub == "system" {
			subs, err := s.store.ListSuperAdminSubs(r.Context())
			if err != nil {
				s.cfg.Logger.Error("ListSuperAdminSubs failed during bootstrap redeem", "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to verify platform state."})
				return
			}
			if len(subs) > 0 {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "This bootstrap code is no longer valid because a super-admin is already configured."})
				return
			}
		}
		if _, err := s.store.RedeemInviteCode(r.Context(), code, u.GoogleSub, cloudstore.InviteSuperAdmin, ""); err != nil {
			if errors.Is(err, cloudstore.ErrInviteInvalid) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
				return
			}
			s.cfg.Logger.Error("RedeemInviteCode failed during super-admin redeem", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to redeem invite code."})
			return
		}
		if err := s.store.AddSuperAdmin(r.Context(), u.GoogleSub); err != nil {
			s.cfg.Logger.Error("AddSuperAdmin failed during redeem", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to grant super-admin access."})
			return
		}
		if inv.CreatedBySub == "system" {
			if others, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteSuperAdmin, ""); err == nil {
				for _, other := range others {
					if other.Code != inv.Code && other.CreatedBySub == "system" && strings.TrimSpace(other.RedeemedBySub) == "" {
						_ = s.store.DeleteInviteCode(r.Context(), other.Code)
					}
				}
			}
		}
		s.cfg.Logger.Info("Redeemed super-admin invite", "bootstrap", inv.CreatedBySub == "system")
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":           cloudstore.InviteSuperAdmin,
			"is_super_admin": true,
		})

	case cloudstore.InviteArcadeCoAdmin:
		arcade, statusCode, errMsg := s.redeemCoAdminCode(r.Context(), code, inv, u.GoogleSub)
		if statusCode != 0 {
			writeJSON(w, statusCode, map[string]any{"error": errMsg})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":   cloudstore.InviteArcadeCoAdmin,
			"arcade": s.toArcadeSummary(arcade),
		})

	case cloudstore.InviteArcadeCreate:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade creation code (AR-) — use it at /admin under 'Create a New Arcade'."})

	default:
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
	}
}

func (s *Server) handlePlatformRedeemCoAdmin(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		InviteCode string `json:"invite_code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite code is required."})
		return
	}

	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed during co-admin redeem", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up invite code."})
		return
	}
	arcade, statusCode, errMsg := s.redeemCoAdminCode(r.Context(), code, inv, u.GoogleSub)
	if statusCode != 0 {
		writeJSON(w, statusCode, map[string]any{"error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) redeemCoAdminCode(ctx context.Context, code string, inv cloudstore.InviteCode, userSub string) (cloudstore.Arcade, int, string) {
	if inv.Kind == cloudstore.InviteSuperAdmin {
		return cloudstore.Arcade{}, http.StatusBadRequest, "This is a Super-Admin invite code (SA-) — redeem it at /super-admin."
	}
	if inv.Kind == cloudstore.InviteArcadeCreate {
		return cloudstore.Arcade{}, http.StatusBadRequest, "This is an arcade creation code (AR-) — use it under 'Create a New Arcade'."
	}
	if inv.Kind != cloudstore.InviteArcadeCoAdmin || strings.TrimSpace(inv.ArcadeSlug) == "" {
		return cloudstore.Arcade{}, http.StatusForbidden, "This invite code is not a co-admin invite."
	}

	arcade, err := s.store.GetArcade(ctx, inv.ArcadeSlug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cloudstore.Arcade{}, http.StatusNotFound, "Target arcade no longer exists."
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed during co-admin redeem", "arcade", inv.ArcadeSlug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to load arcade."
	}

	if _, err := s.store.RedeemInviteCode(ctx, code, userSub, cloudstore.InviteArcadeCoAdmin, arcade.Slug); err != nil {
		if errors.Is(err, cloudstore.ErrInviteInvalid) {
			return cloudstore.Arcade{}, http.StatusForbidden, "Invalid, expired, or already-used invite code."
		}
		s.cfg.Logger.Error("RedeemInviteCode failed during co-admin redeem", "arcade", arcade.Slug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to redeem invite code."
	}

	if fresh, err := s.store.GetArcade(ctx, arcade.Slug); err == nil {
		arcade = fresh
	}
	arcade.AdminSubs = cloudstore.NormalizeIDs(append(arcade.AdminSubs, userSub))
	arcade.UpdatedAt = time.Now().UTC()
	if err := s.store.UpsertArcade(ctx, arcade); err != nil {
		s.cfg.Logger.Error("UpsertArcade failed during co-admin redeem", "arcade", arcade.Slug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to add co-admin to arcade."
	}
	_ = s.resolveArcadeDisplayName(ctx, arcade.Slug, userSub, nil, true)
	s.cfg.Logger.Info("Redeemed co-admin invite", "arcade", arcade.Slug)
	return arcade, 0, ""
}

func (s *Server) handlePlatformRemoveSuperAdmin(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("sub"))
	if err := s.store.RemoveSuperAdmin(r.Context(), targetSub); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Super-admin not found."})
			return
		}
		if errors.Is(err, cloudstore.ErrLastSuperAdmin) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cannot remove the last super-admin."})
			return
		}
		s.cfg.Logger.Error("RemoveSuperAdmin failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove super-admin."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
		s.cfg.Logger.Error("GetArcade failed on delete", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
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
			continue
		}
		s.tunnels.Disconnect(c.ID)
	}
	if err := s.store.DeleteArcade(r.Context(), slug); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
			return
		}
		s.cfg.Logger.Error("DeleteArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete arcade."})
		return
	}
	s.cfg.Logger.Info("Deleted arcade", "slug", slug)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Arcade Player APIs ---

var (
	handleAdjectives = []string{
		"Cosmic", "Neon", "Turbo", "Hyper", "Pixel", "Retro", "Sonic", "Amber",
		"Velvet", "Crimson", "Golden", "Silver", "Cobalt", "Stellar", "Rapid", "Lucky",
	}
	handleNouns = []string{
		"Step", "Arrow", "Beat", "Pulse", "Arcade", "Combo", "Groove", "Rhythm",
		"Dash", "Spark", "Drift", "Flash", "Tempo", "Sync", "Chord", "Wave",
	}
)

func generateRandomDisplayName() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	adj := handleAdjectives[int(b[0])%len(handleAdjectives)]
	noun := handleNouns[int(b[1])%len(handleNouns)]
	num := 10 + (int(b[2]) % 90)
	return fmt.Sprintf("%s%s-%d", adj, noun, num)
}

func validateDisplayName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := len([]rune(name))
	if n < 1 || n > 40 {
		return "", errors.New("Display name must be between 1 and 40 characters.")
	}
	return name, nil
}

func (s *Server) resolveArcadeDisplayName(ctx context.Context, arcadeSlug, userSub string, fallbackMembers []cloudstore.CabMember, autoCreate bool) string {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	sub := strings.TrimSpace(userSub)
	if slug == "" || sub == "" {
		return ""
	}
	if p, err := s.store.GetArcadeProfile(ctx, slug, sub); err == nil && strings.TrimSpace(p.DisplayName) != "" {
		return strings.TrimSpace(p.DisplayName)
	}
	for _, m := range fallbackMembers {
		if dn := strings.TrimSpace(m.DisplayName); dn != "" {
			if err := s.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
				ArcadeSlug:  slug,
				UserSub:     sub,
				DisplayName: dn,
			}); err != nil {
				s.cfg.Logger.Warn("Failed to backfill arcade profile from cab membership", "arcade", slug, "err", err)
			}
			return dn
		}
	}
	if autoCreate {
		dn := generateRandomDisplayName()
		if err := s.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
			ArcadeSlug:  slug,
			UserSub:     sub,
			DisplayName: dn,
		}); err != nil {
			s.cfg.Logger.Warn("Failed to persist auto-generated arcade display name", "arcade", slug, "err", err)
		}
		return dn
	}
	return ""
}

func (s *Server) setArcadeDisplayName(ctx context.Context, arcadeSlug, userSub, rawName string) (cloudstore.ArcadeProfile, error) {
	name, err := validateDisplayName(rawName)
	if err != nil {
		return cloudstore.ArcadeProfile{}, err
	}
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	sub := strings.TrimSpace(userSub)
	profile := cloudstore.ArcadeProfile{
		ArcadeSlug:  slug,
		UserSub:     sub,
		DisplayName: name,
	}
	if err := s.store.UpsertArcadeProfile(ctx, profile); err != nil {
		return cloudstore.ArcadeProfile{}, err
	}
	memberships, err := s.store.ListCabMembershipsByUserAndArcade(ctx, sub, slug)
	if err != nil {
		s.cfg.Logger.Warn("ListCabMembershipsByUserAndArcade failed syncing display name", "arcade", slug, "err", err)
		return profile, nil
	}
	now := time.Now().UTC()
	for _, m := range memberships {
		if m.DisplayName == name {
			continue
		}
		m.DisplayName = name
		m.UpdatedAt = now
		if err := s.store.UpsertCabMember(ctx, m); err != nil {
			s.cfg.Logger.Warn("Failed syncing cab member display name", "arcade", slug, "cab_id", m.CabID, "err", err)
		}
	}
	return profile, nil
}

type cabView struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	GameType          string    `json:"game_type,omitempty"`
	OBSCaptureSource  string    `json:"obs_capture_source,omitempty"`
	OBSSources        []string  `json:"obs_sources,omitempty"`
	AutoSaveDisabled  bool      `json:"auto_save_disabled,omitempty"`
	Online            bool      `json:"online"`
	OBSConnected      bool      `json:"obs_connected"`
	RecordingActive   bool      `json:"recording_active"`
	SplitSupported    bool      `json:"split_supported"`
	RecordingError    string    `json:"recording_error,omitempty"`
	DVRChunkCount     int       `json:"dvr_chunk_count"`
	DVRRetentionHours int       `json:"dvr_retention_hours"`
	DVRSpanSec        float64   `json:"dvr_span_sec"`
	LastSeenAt        time.Time `json:"last_seen_at"`
	MembershipStatus  string    `json:"membership_status"`
	MembershipRole    string    `json:"membership_role"`
	DisplayName       string    `json:"display_name"`
	CanAdmin          bool      `json:"can_admin"`
}

type dvrAnnotationPlayerView struct {
	Label   string `json:"label"`
	UserSub string `json:"user_sub,omitempty"`
	RawTag  string `json:"raw_tag"`
	Mapped  bool   `json:"mapped"`
	IsMe    bool   `json:"is_me"`
}

type dvrAnnotationView struct {
	StartTime time.Time                 `json:"start_time"`
	EndTime   time.Time                 `json:"end_time"`
	Side      int                       `json:"side,omitempty"`
	Players   []dvrAnnotationPlayerView `json:"players"`
}

type dvrSongPlayerView struct {
	Label   string `json:"label"`
	UserSub string `json:"user_sub,omitempty"`
	RawTag  string `json:"raw_tag,omitempty"`
	Side    int    `json:"side,omitempty"`
	Chart   string `json:"chart,omitempty"`
	Score   int    `json:"score,omitempty"`
	Mapped  bool   `json:"mapped"`
	IsMe    bool   `json:"is_me"`
}

type dvrSongView struct {
	StartTime time.Time           `json:"start_time"`
	EndTime   time.Time           `json:"end_time"`
	Title     string              `json:"title"`
	Players   []dvrSongPlayerView `json:"players"`
}

type dvrChunkView struct {
	cloudstore.DVRChunkMeta
	SpriteURL        string `json:"sprite_url,omitempty"`
	FrameURLTemplate string `json:"frame_url_template,omitempty"`
	HDFrames         int    `json:"hd_frames,omitempty"`
}

type clipView struct {
	cloudstore.Clip
	VideoURL    string `json:"video_url,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
}

func (s *Server) toCabView(c cloudstore.Cab, member cloudstore.CabMember, hasMember bool, isCabAdmin bool, now time.Time) cabView {
	status := "none"
	role := ""
	displayName := ""
	if hasMember {
		status = string(member.Status)
		role = string(member.Role)
		displayName = member.DisplayName
	}
	return cabView{
		ID:                c.ID,
		Name:              c.Name,
		GameType:          c.GameType,
		OBSCaptureSource:  c.OBSCaptureSource,
		OBSSources:        c.OBSSources,
		AutoSaveDisabled:  c.AutoSaveDisabled,
		Online:            c.Online(now),
		OBSConnected:      c.OBSConnected,
		RecordingActive:   c.RecordingActive,
		SplitSupported:    c.SplitSupported,
		RecordingError:    c.RecordingError,
		DVRChunkCount:     c.DVRChunkCount,
		DVRRetentionHours: c.DVRRetentionHours,
		DVRSpanSec:        c.DVRSpanSec,
		LastSeenAt:        c.LastSeenAt,
		MembershipStatus:  status,
		MembershipRole:    role,
		DisplayName:       displayName,
		CanAdmin:          isCabAdmin,
	}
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

func youtubeStatusFromProfile(p cloudstore.ArcadeProfile, now time.Time) (connected bool, needsReconnect bool) {
	if p.YouTubeRefreshToken != "" {
		return true, false
	}
	if p.YouTubeAccessToken != "" && now.Before(p.YouTubeTokenExpiry) {
		return true, false
	}
	if p.YouTubeAccessToken != "" {
		return false, true
	}
	return false, false
}

func (s *Server) youtubeTokenStatus(ctx context.Context, arcadeSlug, googleSub string, now time.Time) (connected bool, needsReconnect bool) {
	p, err := s.store.GetArcadeProfile(ctx, arcadeSlug, googleSub)
	if err != nil {
		return false, false
	}
	return youtubeStatusFromProfile(p, now)
}

func (s *Server) handleArcadeMe(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	arcadeInfo := map[string]any{
		"slug":         arcade.Slug,
		"name":         arcade.Name,
		"timezone":     arcade.Timezone,
		"title_prefix": arcade.TitlePrefix,
	}
	oauthReady := s.oauthConfigured()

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
		s.cfg.Logger.Error("ListCabsByArcade failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
		return
	}
	memberships, err := s.store.ListCabMembershipsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug)
	if err != nil {
		s.cfg.Logger.Warn("ListCabMembershipsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
	}
	memberByCab := make(map[string]cloudstore.CabMember, len(memberships))
	for _, m := range memberships {
		memberByCab[m.CabID] = m
	}

	now := time.Now().UTC()
	isArcadeAdmin := s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub)
	displayName := s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, memberships, isArcadeAdmin)
	isAnyCabAdmin := isArcadeAdmin
	cabViews := make([]cabView, 0, len(cabs))
	for _, c := range cabs {
		m, hasMember := memberByCab[c.ID]
		if hasMember && displayName != "" {
			m.DisplayName = displayName
		}
		isCabAdmin := isArcadeAdmin
		cabViews = append(cabViews, s.toCabView(c, m, hasMember, isCabAdmin, now))
	}

	rawClips, err := s.store.ListClipsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 150)
	if err != nil {
		s.cfg.Logger.Error("ListClipsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
		rawClips = nil
	}
	clips := make([]clipView, 0, len(rawClips))
	for _, cl := range rawClips {
		if !cl.ExpiresAt.After(now) {
			continue
		}
		cv := clipView{Clip: cl}
		if cl.Status == cloudstore.ClipStatusReady {
			base := fmt.Sprintf("/api/arcades/%s/clips/%s/video", url.PathEscape(arcade.Slug), url.PathEscape(cl.ID))
			cv.VideoURL = base
			cv.DownloadURL = base + "?download=1"
		}
		clips = append(clips, cv)
	}

	userJobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 100)
	if err != nil {
		s.cfg.Logger.Error("ListJobsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
		userJobs = nil
	}
	if userJobs == nil {
		userJobs = []cloudstore.Job{}
	}

	var ytConnected, needsReconnect bool
	profile, profErr := s.store.GetArcadeProfile(r.Context(), arcade.Slug, u.GoogleSub)
	if profErr == nil {
		ytConnected, needsReconnect = youtubeStatusFromProfile(profile, now)
	} else if !errors.Is(profErr, cloudstore.ErrNotFound) {
		s.cfg.Logger.Warn("GetArcadeProfile failed in handleArcadeMe", "arcade", arcade.Slug, "err", profErr)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":    true,
		"oauth_configured": oauthReady,
		"arcade":           arcadeInfo,
		"supported_games":  gamedetect.SupportedGames(),
		"user": map[string]any{
			"sub":                u.GoogleSub,
			"display_name":       displayName,
			"is_arcade_admin":    isArcadeAdmin,
			"is_any_cab_admin":   isAnyCabAdmin,
			"youtube_connected":  ytConnected,
			"needs_reconnect":    needsReconnect,
			"auto_save_sessions": profile.AutoSaveSessions,
			"game_tags":          profile.GameTags,
		},
		"cabs":  cabViews,
		"clips": clips,
		"jobs":  userJobs,
	})
}

type cabAuthResult struct {
	arcade     cloudstore.Arcade
	user       cloudstore.User
	cab        cloudstore.Cab
	member     cloudstore.CabMember
	hasMember  bool
	isApproved bool
	isCabAdmin bool
	statusCode int
	errMsg     string
}

func (s *Server) authorizeCabAccess(r *http.Request) cabAuthResult {
	u, ok := s.currentUser(r)
	if !ok {
		return cabAuthResult{statusCode: http.StatusUnauthorized, errMsg: "Please sign in with Google first."}
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Arcade not found."}
	}
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Arcade not found."}
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed during cab authorization", "arcade", slug, "err", err)
		return cabAuthResult{statusCode: http.StatusInternalServerError, errMsg: "Failed to load arcade."}
	}

	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Cab not found."}
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during cab authorization", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		return cabAuthResult{statusCode: http.StatusInternalServerError, errMsg: "Failed to load cab."}
	}

	member, hasMember, isApproved, isCabAdmin := s.cabAccess(r.Context(), arcade, cab, u.GoogleSub)
	if !isApproved {
		if hasMember && member.Status == cloudstore.MemberBlocked {
			return cabAuthResult{statusCode: http.StatusForbidden, errMsg: "Your access to this cabinet has been blocked."}
		}
		if hasMember && member.Status == cloudstore.MemberPending {
			return cabAuthResult{statusCode: http.StatusForbidden, errMsg: "Your join request for this cabinet is awaiting admin approval."}
		}
		return cabAuthResult{statusCode: http.StatusForbidden, errMsg: "Join this cabinet and wait for admin approval first."}
	}
	return cabAuthResult{
		arcade:     arcade,
		user:       u,
		cab:        cab,
		member:     member,
		hasMember:  hasMember,
		isApproved: isApproved,
		isCabAdmin: isCabAdmin,
		statusCode: http.StatusOK,
	}
}

func (s *Server) handleUpdateArcadeProfile(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		DisplayName      *string `json:"display_name"`
		AutoSaveSessions *bool   `json:"auto_save_sessions"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if req.DisplayName == nil && req.AutoSaveSessions == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Provide display_name or auto_save_sessions to update."})
		return
	}

	existing, err := s.store.GetArcadeProfile(r.Context(), arcade.Slug, u.GoogleSub)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcadeProfile failed during profile update", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load profile."})
		return
	}

	finalDisplayName := existing.DisplayName
	finalAutoSave := existing.AutoSaveSessions

	if req.DisplayName != nil {
		profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, *req.DisplayName)
		if err != nil {
			if strings.Contains(err.Error(), "Display name must be") {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			s.cfg.Logger.Error("setArcadeDisplayName failed", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update display name."})
			return
		}
		finalDisplayName = profile.DisplayName
	}

	if req.AutoSaveSessions != nil {
		enabled := *req.AutoSaveSessions
		var enabledAt time.Time
		if enabled {
			if existing.AutoSaveSessions && !existing.AutoSaveEnabledAt.IsZero() {
				enabledAt = existing.AutoSaveEnabledAt
			} else {
				enabledAt = time.Now().UTC()
			}
		}
		if err := s.store.SetArcadeProfileAutoSave(r.Context(), arcade.Slug, u.GoogleSub, enabled, enabledAt); err != nil {
			s.cfg.Logger.Error("SetArcadeProfileAutoSave failed", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update auto-save setting."})
			return
		}
		finalAutoSave = enabled
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"display_name":       finalDisplayName,
		"auto_save_sessions": finalAutoSave,
	})
}

func (s *Server) handleDisconnectArcadeYouTube(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if err := s.store.ClearArcadeProfileYouTubeTokens(r.Context(), arcade.Slug, u.GoogleSub); err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("ClearArcadeProfileYouTubeTokens failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to disconnect YouTube."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCabJoin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during join", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}

	var req struct {
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	rawDisplayName := strings.TrimSpace(req.DisplayName)
	if rawDisplayName == "" {
		rawDisplayName = s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, nil, false)
	}
	displayName, err := validateDisplayName(rawDisplayName)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	var (
		existing    cloudstore.CabMember
		hasExisting bool
	)
	if m, err := s.store.GetCabMember(r.Context(), cab.ID, u.GoogleSub); err == nil {
		existing = m
		hasExisting = true
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetCabMember failed during join", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check membership."})
		return
	}

	now := time.Now().UTC()
	if hasExisting {
		if existing.Status == cloudstore.MemberBlocked {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Your access to this cabinet has been blocked."})
			return
		}
		if existing.Status == cloudstore.MemberApproved {
			profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, displayName)
			if err != nil {
				s.cfg.Logger.Error("setArcadeDisplayName failed updating approved display name", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update display name."})
				return
			}
			existing.DisplayName = profile.DisplayName
			existing.UpdatedAt = now
			writeJSON(w, http.StatusOK, map[string]any{"membership": existing})
			return
		}
	}

	profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, displayName)
	if err != nil {
		s.cfg.Logger.Error("setArcadeDisplayName failed during join", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save display name."})
		return
	}

	createdAt := now
	role := cloudstore.RoleMember
	if hasExisting {
		if !existing.CreatedAt.IsZero() {
			createdAt = existing.CreatedAt
		}
		if existing.Role != "" {
			role = existing.Role
		}
	}
	member := cloudstore.CabMember{
		CabID:       cab.ID,
		ArcadeSlug:  arcade.Slug,
		UserSub:     u.GoogleSub,
		DisplayName: profile.DisplayName,
		Status:      cloudstore.MemberPending,
		Role:        role,
		CreatedAt:   createdAt,
		UpdatedAt:   now,
	}
	if err := s.store.UpsertCabMember(r.Context(), member); err != nil {
		s.cfg.Logger.Error("UpsertCabMember failed during join", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to submit join request."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"membership": member})
}

func (s *Server) handleDVRTimeline(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeCabAccess(r)
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}
	now := time.Now().UTC()
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
	}

	tl, err := s.store.GetCabTimeline(r.Context(), authRes.cab.ID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetCabTimeline failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load DVR timeline."})
		return
	}

	chunks := make([]dvrChunkView, 0, len(tl.Chunks))
	for _, ch := range tl.Chunks {
		v := dvrChunkView{DVRChunkMeta: ch}
		if ch.SpriteBlobKey != "" {
			v.SpriteURL = fmt.Sprintf("/api/arcades/%s/cabs/%s/dvr/chunks/%s/sprite",
				url.PathEscape(authRes.arcade.Slug),
				url.PathEscape(authRes.cab.ID),
				url.PathEscape(ch.ID),
			)
			if ch.SpriteByteLen > 0 && len(ch.FrameSizes) > 0 {
				v.FrameURLTemplate = fmt.Sprintf("/api/arcades/%s/cabs/%s/dvr/chunks/%s/frames/{index}",
					url.PathEscape(authRes.arcade.Slug),
					url.PathEscape(authRes.cab.ID),
					url.PathEscape(ch.ID),
				)
				v.HDFrames = len(ch.FrameSizes)
			}
		}
		chunks = append(chunks, v)
	}

	annotations := resolveTimelineAnnotations(r.Context(), s.store, authRes.arcade.Slug, authRes.cab.GameType, authRes.user.GoogleSub, tl.Annotations)
	songs := resolveTimelineSongs(r.Context(), s.store, authRes.arcade.Slug, authRes.cab.GameType, authRes.user.GoogleSub, tl.Songs)

	resp := map[string]any{
		"cab":         s.toCabView(authRes.cab, authRes.member, authRes.hasMember, authRes.isCabAdmin, now),
		"chunks":      chunks,
		"annotations": annotations,
		"songs":       songs,
	}
	if r.URL.Query().Get("auto_flush") == "1" || strings.EqualFold(r.URL.Query().Get("auto_flush"), "true") {
		if cmd := s.maybeAutoFlushDVR(r.Context(), authRes, tl.Chunks, now); cmd != nil {
			resp["auto_flush_command"] = cmd
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func resolveTimelineAnnotations(ctx context.Context, store cloudstore.Store, arcadeSlug, gameType, viewerSub string, raw []cloudstore.DVRAnnotation) []dvrAnnotationView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrAnnotationView{}
	}
	profiles, _ := store.ListArcadeProfiles(ctx, arcadeSlug)
	out := make([]dvrAnnotationView, 0, len(raw))
	for _, ann := range raw {
		if len(ann.RawTags) == 0 {
			continue
		}
		players := make([]dvrAnnotationPlayerView, 0, len(ann.RawTags))
		for _, rt := range ann.RawTags {
			normTag := gamedetect.NormalizeGameTag(rt)
			if normTag == "" {
				continue
			}
			pv := dvrAnnotationPlayerView{
				Label:  normTag,
				RawTag: normTag,
			}
			for _, p := range profiles {
				cfgTag := p.GameTags[gameType]
				if cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
					name := strings.TrimSpace(p.DisplayName)
					if name == "" {
						name = normTag
					}
					pv.Label = name
					pv.UserSub = p.UserSub
					pv.Mapped = true
					pv.IsMe = p.UserSub == viewerSub
					break
				}
			}
			players = append(players, pv)
		}
		if len(players) > 0 {
			out = append(out, dvrAnnotationView{
				StartTime: ann.StartTime.UTC(),
				EndTime:   ann.EndTime.UTC(),
				Side:      ann.Side,
				Players:   players,
			})
		}
	}
	return out
}

func resolveTimelineSongs(ctx context.Context, store cloudstore.Store, arcadeSlug, gameType, viewerSub string, raw []cloudstore.DVRSongAnnotation) []dvrSongView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrSongView{}
	}
	profiles, _ := store.ListArcadeProfiles(ctx, arcadeSlug)
	out := make([]dvrSongView, 0, len(raw))
	for _, song := range raw {
		players := make([]dvrSongPlayerView, 0, len(song.Players))
		for _, sp := range song.Players {
			normTag := gamedetect.NormalizeGameTag(sp.RawTag)
			pv := dvrSongPlayerView{
				Label:  normTag,
				RawTag: normTag,
				Side:   sp.Side,
				Chart:  strings.ToUpper(strings.TrimSpace(sp.Chart)),
				Score:  sp.Score,
			}
			if normTag != "" {
				for _, p := range profiles {
					cfgTag := p.GameTags[gameType]
					if cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
						name := strings.TrimSpace(p.DisplayName)
						if name == "" {
							name = normTag
						}
						pv.Label = name
						pv.UserSub = p.UserSub
						pv.Mapped = true
						pv.IsMe = p.UserSub == viewerSub
						break
					}
				}
			}
			if pv.Label == "" && sp.Side > 0 {
				pv.Label = fmt.Sprintf("P%d", sp.Side)
			}
			players = append(players, pv)
		}
		if strings.TrimSpace(song.Title) != "" || len(players) > 0 {
			out = append(out, dvrSongView{
				StartTime: song.StartTime.UTC(),
				EndTime:   song.EndTime.UTC(),
				Title:     strings.TrimSpace(song.Title),
				Players:   players,
			})
		}
	}
	return out
}

func (s *Server) maybeAutoFlushDVR(ctx context.Context, authRes cabAuthResult, chunks []cloudstore.DVRChunkMeta, now time.Time) *cloudstore.Command {
	if !authRes.cab.Online(now) || !authRes.cab.RecordingActive || !authRes.cab.SplitSupported {
		return nil
	}
	var latestEnd time.Time
	for _, ch := range chunks {
		if ch.EndTime.After(latestEnd) {
			latestEnd = ch.EndTime
		}
	}
	if !latestEnd.IsZero() && now.Sub(latestEnd) < autoFlushStaleThreshold {
		return nil
	}
	if !authRes.cab.LastSplitAt.IsZero() && now.Sub(authRes.cab.LastSplitAt) < autoFlushCooldown {
		return nil
	}
	if err := s.store.TouchCabSplit(ctx, authRes.cab.ID, now); err != nil {
		s.cfg.Logger.Warn("TouchCabSplit failed for auto-flush", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		return nil
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     authRes.arcade.Slug,
		CabID:          authRes.cab.ID,
		Type:           "split_now",
		RequestedBySub: authRes.user.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Syncing latest live footage…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(60 * time.Second),
	}
	if err := s.store.CreateCommand(ctx, cmd); err != nil {
		s.cfg.Logger.Warn("CreateCommand failed for auto-flush", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
		return nil
	}
	return &cmd
}

func (s *Server) handleDVRChunkSprite(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeCabAccess(r)
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	chunkID := r.PathValue("chunkId")
	tl, err := s.store.GetCabTimeline(r.Context(), authRes.cab.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	for _, ch := range tl.Chunks {
		if ch.ID == chunkID && ch.SpriteBlobKey != "" {
			if ch.SpriteByteLen > 0 {
				s.serveBlobRange(w, r, ch.SpriteBlobKey, "image/jpeg", 0, ch.SpriteByteLen-1)
				return
			}
			s.serveOrRedirectBlob(w, r, ch.SpriteBlobKey, "image/jpeg", ch.EndTime, "")
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) handleDVRChunkFrame(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeCabAccess(r)
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	chunkID := r.PathValue("chunkId")
	frameIdx, err := strconv.Atoi(r.PathValue("frameIdx"))
	if err != nil || frameIdx < 0 {
		http.NotFound(w, r)
		return
	}
	tl, err := s.store.GetCabTimeline(r.Context(), authRes.cab.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	for _, ch := range tl.Chunks {
		if ch.ID != chunkID {
			continue
		}
		if ch.SpriteBlobKey == "" || ch.SpriteByteLen <= 0 || frameIdx >= len(ch.FrameSizes) {
			http.NotFound(w, r)
			return
		}
		frameLen := int64(ch.FrameSizes[frameIdx])
		if frameLen <= 0 {
			http.NotFound(w, r)
			return
		}
		offset := ch.SpriteByteLen
		for i := 0; i < frameIdx; i++ {
			offset += int64(ch.FrameSizes[i])
		}
		s.serveBlobRange(w, r, ch.SpriteBlobKey, "image/jpeg", offset, offset+frameLen-1)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) serveBlobRange(w http.ResponseWriter, r *http.Request, key, contentType string, start, end int64) {
	if start < 0 || end < start {
		http.NotFound(w, r)
		return
	}
	length := end - start + 1
	if rs, ok := s.blobs.(cloudstore.RangeBlobStore); ok {
		rc, _, n, err := rs.OpenRange(r.Context(), key, start, end)
		if err != nil {
			if errors.Is(err, cloudstore.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			s.cfg.Logger.Error("OpenRange failed for preview blob", "key", key, "start", start, "end", end, "err", err)
			http.Error(w, "failed to load media", http.StatusInternalServerError)
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", contentType)
		if n > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		} else {
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		}
		w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
		_, _ = io.Copy(w, rc)
		return
	}

	rc, _, _, err := s.blobs.Open(r.Context(), key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rc.Close()
	if start > 0 {
		if _, err := io.CopyN(io.Discard, rc, start); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	_, _ = io.CopyN(w, rc, length)
}

func (s *Server) handleDVRSplit(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeCabAccess(r)
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}

	now := time.Now().UTC()
	if !authRes.cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !authRes.cab.RecordingActive {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS recording is not active on this cab."})
		return
	}
	if !authRes.cab.LastSplitAt.IsZero() {
		elapsed := now.Sub(authRes.cab.LastSplitAt)
		if elapsed < splitCooldown {
			retryAfter := int((splitCooldown - elapsed + time.Second - 1) / time.Second)
			if retryAfter < 1 {
				retryAfter = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": fmt.Sprintf("Please wait %d seconds before splitting again.", retryAfter),
			})
			return
		}
	}

	if err := s.store.TouchCabSplit(r.Context(), authRes.cab.ID, now); err != nil {
		s.cfg.Logger.Error("TouchCabSplit failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to record split cooldown."})
		return
	}

	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     authRes.arcade.Slug,
		CabID:          authRes.cab.ID,
		Type:           "split_now",
		RequestedBySub: authRes.user.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Queued — waiting for cab daemon…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(60 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for split_now", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue split command."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after split_now", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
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
		s.cfg.Logger.Error("GetCommand failed", "arcade", arcade.Slug, "cmd_id", cmdID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load command."})
		return
	}
	cab, err := s.store.GetCab(r.Context(), cmd.CabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed in handleGetCommand", "arcade", arcade.Slug, "cab_id", cmd.CabID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	_, _, isApproved, _ := s.cabAccess(r.Context(), arcade, cab, u.GoogleSub)
	if !isApproved && cmd.RequestedBySub != u.GoogleSub {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "You do not have access to this command."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
}

func (s *Server) serveOrRedirectBlob(w http.ResponseWriter, r *http.Request, key, fallbackCT string, modTime time.Time, contentDisposition string) {
	if contentDisposition != "" {
		if mb, ok := s.blobs.(cloudstore.MultipartBlobStore); ok {
			signedURL, err := mb.PresignGetWithDisposition(r.Context(), key, contentDisposition, presignGetTTL)
			if err != nil {
				s.cfg.Logger.Error("Failed to presign GET blob URL with disposition", "key", key, "err", err)
				http.Error(w, "failed to load media", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Cache-Control", "private, no-store")
			http.Redirect(w, r, signedURL, http.StatusFound)
			return
		}
	}
	if ps, ok := s.blobs.(cloudstore.PresigningBlobStore); ok {
		signedURL, err := ps.PresignGet(r.Context(), key, presignGetTTL)
		if err != nil {
			s.cfg.Logger.Error("Failed to presign GET blob URL", "key", key, "err", err)
			http.Error(w, "failed to load media", http.StatusInternalServerError)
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
	if contentDisposition != "" {
		w.Header().Set("Content-Disposition", contentDisposition)
		w.Header().Set("Cache-Control", "private, no-store")
	} else {
		w.Header().Set("Cache-Control", "private, max-age=3600")
	}

	if rs, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(w, r, key, modTime, rs)
		return
	}
	buf, err := io.ReadAll(io.LimitReader(rc, maxFallbackReadBytes))
	if err != nil {
		s.cfg.Logger.Error("Failed to read blob", "key", key, "err", err)
		http.Error(w, "failed to read media", http.StatusInternalServerError)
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

func parseRFC3339Flexible(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("timestamp is required")
	}
	return time.Parse(time.RFC3339Nano, s)
}

func (s *Server) handleCreateClip(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeCabAccess(r)
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}

	var req struct {
		StartTime string `json:"start_time"`
		EndTime   string `json:"end_time"`
		Title     string `json:"title"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	start, err := parseRFC3339Flexible(req.StartTime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid start_time (expected RFC3339)."})
		return
	}
	end, err := parseRFC3339Flexible(req.EndTime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid end_time (expected RFC3339)."})
		return
	}
	if end.Sub(start) < time.Second {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip range must be at least 1 second long."})
		return
	}

	now := time.Now().UTC()
	if !authRes.cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("%s — %s",
			s.arcadeTitlePrefix(authRes.arcade),
			start.In(s.arcadeLocation(authRes.arcade)).Format("2006-01-02 3:04 PM"),
		)
	}
	if len([]rune(title)) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip title must be 120 characters or fewer."})
		return
	}

	clip := cloudstore.Clip{
		ID:           uuid.NewString(),
		ArcadeSlug:   authRes.arcade.Slug,
		CabID:        authRes.cab.ID,
		CabName:      authRes.cab.Name,
		UserSub:      authRes.user.GoogleSub,
		Title:        title,
		StartTime:    start.UTC(),
		EndTime:      end.UTC(),
		DurationSec:  end.Sub(start).Seconds(),
		Status:       cloudstore.ClipStatusQueued,
		StatusDetail: "Queued — waiting for cab daemon…",
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(clipRetention),
	}
	if err := s.store.CreateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("CreateClip failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue clip extraction."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after CreateClip", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", clip.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"clip": clip})
}

func (s *Server) handleClipVideo(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	clip, err := s.store.GetClip(r.Context(), r.PathValue("clipId"))
	now := time.Now().UTC()
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug || clip.Status != cloudstore.ClipStatusReady || !now.Before(clip.ExpiresAt) || clip.VideoBlobKey == "" {
		http.NotFound(w, r)
		return
	}

	disposition := ""
	if r.URL.Query().Get("download") == "1" {
		disposition = fmt.Sprintf(`attachment; filename="%s.mp4"`, slugifyFilename(clip.Title))
	}
	s.serveOrRedirectBlob(w, r, clip.VideoBlobKey, "video/mp4", clip.UpdatedAt, disposition)
}

func (s *Server) handleDeleteClip(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if clip.VideoBlobKey != "" {
		if del, ok := s.blobs.(cloudstore.DeletingBlobStore); ok {
			if delErr := del.Delete(r.Context(), clip.VideoBlobKey); delErr != nil && !errors.Is(delErr, cloudstore.ErrNotFound) {
				s.cfg.Logger.Warn("Blob delete failed while deleting clip", "arcade", arcade.Slug, "clip_id", clip.ID, "err", delErr)
			}
		}
	}
	if err := s.store.DeleteClip(r.Context(), clip.ID); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
			return
		}
		s.cfg.Logger.Error("DeleteClip failed", "arcade", arcade.Slug, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete clip."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUploadClip(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	clip, err := s.store.GetClip(r.Context(), r.PathValue("clipId"))
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	now := time.Now().UTC()
	if !now.Before(clip.ExpiresAt) {
		writeJSON(w, http.StatusGone, map[string]any{"error": "This clip has expired."})
		return
	}
	if clip.Status != cloudstore.ClipStatusReady {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip is not ready for YouTube upload yet."})
		return
	}

	var req struct {
		Title string `json:"title"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = clip.Title
	}
	if len([]rune(title)) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title must be 120 characters or fewer."})
		return
	}

	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	connected, _ := s.youtubeTokenStatus(r.Context(), arcade.Slug, u.GoogleSub, now)
	if !connected {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "youtube_not_connected",
			"error":      "Connect your YouTube account for this arcade before uploading clips.",
		})
		return
	}
	if _, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, arcade.Slug, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for clip upload", "arcade", arcade.Slug, "cab_id", clip.CabID, "clip_id", clip.ID, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization for this arcade expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not refresh Google token: " + err.Error()})
		return
	}

	job := cloudstore.Job{
		ID:           uuid.NewString(),
		ArcadeSlug:   arcade.Slug,
		CabID:        clip.CabID,
		CabName:      clip.CabName,
		ClipID:       clip.ID,
		UserSub:      u.GoogleSub,
		Title:        title,
		Status:       cloudstore.JobStatusQueued,
		StatusDetail: "Waiting for cab daemon to upload to YouTube…",
		BytesTotal:   clip.SizeBytes,
		DurationSec:  clip.DurationSec,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.store.CreateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("CreateJob failed", "arcade", arcade.Slug, "cab_id", clip.CabID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue YouTube upload."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), clip.CabID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after CreateJob", "arcade", arcade.Slug, "cab_id", clip.CabID, "job_id", job.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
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
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	if _, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, arcade.Slug, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization for this arcade expired. Please reconnect YouTube.",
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
		s.cfg.Logger.Error("UpdateJob failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to retry job."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), job.CabID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleSetJobArchived(w http.ResponseWriter, r *http.Request) {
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
	var req struct {
		Archived *bool `json:"archived"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	}
	archived := true
	if req.Archived != nil {
		archived = *req.Archived
	}
	if archived && job.Status != cloudstore.JobStatusDone {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only completed uploads can be archived."})
		return
	}
	job.Archived = archived
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during archive toggle", "arcade", arcade.Slug, "job_id", job.ID, "archived", archived, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update upload archive state."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (s *Server) handleArchiveAllJobs(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	jobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 100)
	if err != nil {
		s.cfg.Logger.Error("ListJobsByUserAndArcade failed during archive-all", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to list uploads."})
		return
	}
	archivedCount := 0
	for _, job := range jobs {
		if job.Status != cloudstore.JobStatusDone || job.Archived {
			continue
		}
		job.Archived = true
		if err := s.store.UpdateJob(r.Context(), job); err != nil {
			s.cfg.Logger.Error("UpdateJob failed during archive-all", "arcade", arcade.Slug, "job_id", job.ID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to archive uploads."})
			return
		}
		archivedCount++
	}
	writeJSON(w, http.StatusOK, map[string]any{"archived_count": archivedCount})
}

// --- Arcade Admin APIs ---

type adminArcadeView struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Timezone     string `json:"timezone"`
	TitlePrefix  string `json:"title_prefix"`
	CoAdminCount int    `json:"coadmin_count"`
}

func (s *Server) toAdminArcadeView(a cloudstore.Arcade) adminArcadeView {
	return adminArcadeView{
		Slug:         a.Slug,
		Name:         a.Name,
		Timezone:     a.Timezone,
		TitlePrefix:  a.TitlePrefix,
		CoAdminCount: len(cloudstore.NormalizeIDs(a.AdminSubs)),
	}
}

type adminCabView struct {
	ID                string                 `json:"id"`
	Name              string                 `json:"name"`
	GameType          string                 `json:"game_type,omitempty"`
	OBSCaptureSource  string                 `json:"obs_capture_source,omitempty"`
	OBSSources        []string               `json:"obs_sources,omitempty"`
	AutoSaveDisabled  bool                   `json:"auto_save_disabled,omitempty"`
	TunnelEnabled     bool                   `json:"tunnel_enabled,omitempty"`
	Online            bool                   `json:"online"`
	OBSConnected      bool                   `json:"obs_connected"`
	RecordingActive   bool                   `json:"recording_active"`
	SplitSupported    bool                   `json:"split_supported"`
	RecordingError    string                 `json:"recording_error,omitempty"`
	DVRChunkCount     int                    `json:"dvr_chunk_count"`
	DVRRetentionHours int                    `json:"dvr_retention_hours"`
	DVRSpanSec        float64                `json:"dvr_span_sec"`
	OBSVersion        string                 `json:"obs_version,omitempty"`
	DaemonVersion     string                 `json:"daemon_version,omitempty"`
	LastSeenAt        time.Time              `json:"last_seen_at"`
	CanDelete         bool                   `json:"can_delete"`
	Members           []cloudstore.CabMember `json:"members"`
}

type adminGameTagMember struct {
	UserSub     string            `json:"user_sub"`
	DisplayName string            `json:"display_name"`
	GameTags    map[string]string `json:"game_tags,omitempty"`
}

type adminUnmappedTagView struct {
	GameType   string    `json:"game_type"`
	Tag        string    `json:"tag"`
	LastSeenAt time.Time `json:"last_seen_at"`
	CabName    string    `json:"cab_name"`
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
		s.cfg.Logger.Error("ListCabsByArcade failed in admin overview", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
		return
	}

	isArcadeAdmin := s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub)
	isArcadeOwner := s.isArcadeOwner(r.Context(), arcade, u.GoogleSub)
	_ = s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, nil, isArcadeAdmin)
	profileBySub := make(map[string]string)
	var profiles []cloudstore.ArcadeProfile
	if pList, pErr := s.store.ListArcadeProfiles(r.Context(), arcade.Slug); pErr != nil {
		s.cfg.Logger.Warn("ListArcadeProfiles failed in admin overview", "arcade", arcade.Slug, "err", pErr)
	} else {
		profiles = pList
		for _, p := range profiles {
			if dn := strings.TrimSpace(p.DisplayName); dn != "" {
				profileBySub[p.UserSub] = dn
			}
		}
	}
	now := time.Now().UTC()
	activeUntil := now.Add(s.cfg.ActiveWindow)

	adminCabs := make([]adminCabView, 0)
	unmappedByKey := map[string]adminUnmappedTagView{}
	for _, c := range cabs {
		_, _, _, isCabAdmin := s.cabAccess(r.Context(), arcade, c, u.GoogleSub)
		if !isArcadeAdmin && !isCabAdmin {
			continue
		}
		if err := s.store.TouchCabActivity(r.Context(), c.ID, activeUntil); err != nil {
			s.cfg.Logger.Warn("TouchCabActivity failed in admin overview", "arcade", arcade.Slug, "cab_id", c.ID, "err", err)
		}
		members, err := s.store.ListCabMembers(r.Context(), c.ID)
		if err != nil {
			s.cfg.Logger.Warn("ListCabMembers failed in admin overview", "arcade", arcade.Slug, "cab_id", c.ID, "err", err)
			members = nil
		}
		if members == nil {
			members = []cloudstore.CabMember{}
		}
		for i := range members {
			if dn := profileBySub[members[i].UserSub]; dn != "" {
				members[i].DisplayName = dn
			}
		}
		if isArcadeAdmin && c.GameType != "" {
			if tl, tlErr := s.store.GetCabTimeline(r.Context(), c.ID); tlErr == nil {
				for _, ann := range tl.Annotations {
					for _, rt := range ann.RawTags {
						normTag := gamedetect.NormalizeGameTag(rt)
						if normTag == "" {
							continue
						}
						matched := false
						for _, p := range profiles {
							if cfgTag := p.GameTags[c.GameType]; cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
								matched = true
								break
							}
						}
						if matched {
							continue
						}
						key := c.GameType + "|" + normTag
						existing, ok := unmappedByKey[key]
						if !ok || ann.EndTime.After(existing.LastSeenAt) {
							unmappedByKey[key] = adminUnmappedTagView{
								GameType:   c.GameType,
								Tag:        normTag,
								LastSeenAt: ann.EndTime.UTC(),
								CabName:    c.Name,
							}
						}
					}
				}
			}
		}
		adminCabs = append(adminCabs, adminCabView{
			ID:                c.ID,
			Name:              c.Name,
			GameType:          c.GameType,
			OBSCaptureSource:  c.OBSCaptureSource,
			OBSSources:        c.OBSSources,
			AutoSaveDisabled:  c.AutoSaveDisabled,
			TunnelEnabled:     c.TunnelEnabled,
			Online:            c.Online(now),
			OBSConnected:      c.OBSConnected,
			RecordingActive:   c.RecordingActive,
			SplitSupported:    c.SplitSupported,
			RecordingError:    c.RecordingError,
			DVRChunkCount:     c.DVRChunkCount,
			DVRRetentionHours: c.DVRRetentionHours,
			DVRSpanSec:        c.DVRSpanSec,
			OBSVersion:        c.OBSVersion,
			DaemonVersion:     c.DaemonVersion,
			LastSeenAt:        c.LastSeenAt,
			CanDelete:         isArcadeAdmin,
			Members:           members,
		})
	}
	if !isArcadeAdmin && len(adminCabs) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required."})
		return
	}

	recentUnmapped := make([]adminUnmappedTagView, 0, len(unmappedByKey))
	for _, item := range unmappedByKey {
		recentUnmapped = append(recentUnmapped, item)
	}
	sort.Slice(recentUnmapped, func(i, j int) bool {
		return recentUnmapped[i].LastSeenAt.After(recentUnmapped[j].LastSeenAt)
	})

	gameTagMembers := make([]adminGameTagMember, 0, len(profiles))
	for _, p := range profiles {
		name := strings.TrimSpace(p.DisplayName)
		if name == "" {
			name = "Arcade Member"
		}
		gameTagMembers = append(gameTagMembers, adminGameTagMember{
			UserSub:     p.UserSub,
			DisplayName: name,
			GameTags:    p.GameTags,
		})
	}

	resp := map[string]any{
		"arcade":                 s.toAdminArcadeView(arcade),
		"is_arcade_admin":        isArcadeAdmin,
		"is_arcade_owner":        isArcadeOwner,
		"is_super_admin":         s.isSuperAdmin(r.Context(), u.GoogleSub),
		"server_version":         s.cfg.ServerVersion,
		"desired_daemon_version": s.desiredDaemonVersion(r.Context()),
		"public_url":             s.cfg.PublicBaseURL,
		"supported_games":        gamedetect.SupportedGames(),
		"cabs":                   adminCabs,
	}
	if isArcadeAdmin {
		resp["admin_users"] = buildArcadeAdminUsers(arcade, profileBySub)
		resp["game_tag_members"] = gameTagMembers
		resp["recent_unmapped_tags"] = recentUnmapped
		invites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteArcadeCoAdmin, arcade.Slug)
		if err != nil {
			s.cfg.Logger.Warn("ListInviteCodes failed in admin overview", "arcade", arcade.Slug, "err", err)
			invites = nil
		}
		if invites == nil {
			invites = []cloudstore.InviteCode{}
		}
		resp["coadmin_invites"] = invites
	}
	writeJSON(w, http.StatusOK, resp)
}

type adminUserView struct {
	UserSub     string `json:"user_sub"`
	DisplayName string `json:"display_name"`
	IsOwner     bool   `json:"is_owner"`
}

func buildArcadeAdminUsers(arcade cloudstore.Arcade, profileBySub map[string]string) []adminUserView {
	out := make([]adminUserView, 0, 1+len(arcade.AdminSubs))
	seen := make(map[string]struct{}, 1+len(arcade.AdminSubs))
	add := func(sub string, isOwner bool) {
		sub = strings.TrimSpace(sub)
		if sub == "" {
			return
		}
		if _, dup := seen[sub]; dup {
			return
		}
		seen[sub] = struct{}{}
		name := strings.TrimSpace(profileBySub[sub])
		if name == "" {
			if isOwner {
				name = "Arcade Owner"
			} else {
				name = "Arcade Admin"
			}
		}
		out = append(out, adminUserView{
			UserSub:     sub,
			DisplayName: name,
			IsOwner:     isOwner,
		})
	}
	add(arcade.OwnerSub, true)
	for _, sub := range cloudstore.NormalizeIDs(arcade.AdminSubs) {
		add(sub, false)
	}
	return out
}

func (s *Server) arcadeProfileMap(ctx context.Context, slug string) map[string]string {
	m := make(map[string]string)
	profiles, err := s.store.ListArcadeProfiles(ctx, slug)
	if err != nil {
		s.cfg.Logger.Warn("ListArcadeProfiles failed", "arcade", slug, "err", err)
		return m
	}
	for _, p := range profiles {
		if dn := strings.TrimSpace(p.DisplayName); dn != "" {
			m[p.UserSub] = dn
		}
	}
	return m
}

func (s *Server) handleAdminAddArcadeAdmin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	var req struct {
		UserSub string `json:"user_sub"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	targetSub := strings.TrimSpace(req.UserSub)
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if targetSub != strings.TrimSpace(arcade.OwnerSub) {
		arcade.AdminSubs = cloudstore.NormalizeIDs(append(arcade.AdminSubs, targetSub))
		arcade.UpdatedAt = time.Now().UTC()
		if err := s.store.UpsertArcade(r.Context(), arcade); err != nil {
			s.cfg.Logger.Error("UpsertArcade failed adding admin", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to add arcade admin."})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"admin_users": buildArcadeAdminUsers(arcade, s.arcadeProfileMap(r.Context(), arcade.Slug)),
	})
}

func (s *Server) handleAdminRemoveArcadeAdmin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("userSub"))
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if targetSub == strings.TrimSpace(arcade.OwnerSub) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cannot remove the arcade owner."})
		return
	}
	next := make([]string, 0, len(arcade.AdminSubs))
	for _, sub := range cloudstore.NormalizeIDs(arcade.AdminSubs) {
		if sub != targetSub {
			next = append(next, sub)
		}
	}
	arcade.AdminSubs = next
	arcade.UpdatedAt = time.Now().UTC()
	if err := s.store.UpsertArcade(r.Context(), arcade); err != nil {
		s.cfg.Logger.Error("UpsertArcade failed removing admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove arcade admin."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"admin_users": buildArcadeAdminUsers(arcade, s.arcadeProfileMap(r.Context(), arcade.Slug)),
	})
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
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		Name        string  `json:"name"`
		Timezone    string  `json:"timezone"`
		TitlePrefix *string `json:"title_prefix"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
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

	arcade.UpdatedAt = time.Now().UTC()
	if err := s.store.UpsertArcade(r.Context(), arcade); err != nil {
		s.cfg.Logger.Error("UpsertArcade failed in update settings", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save arcade settings."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toAdminArcadeView(arcade),
	})
}

func (s *Server) handleAdminCreateCoAdminInvite(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	label := strings.TrimSpace(req.Label)
	if len([]rune(label)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite label must be 80 characters or fewer."})
		return
	}
	inv, err := s.createUniqueInvite(r.Context(), cloudstore.InviteCode{
		Kind:         cloudstore.InviteArcadeCoAdmin,
		ArcadeSlug:   arcade.Slug,
		Label:        label,
		CreatedBySub: u.GoogleSub,
	})
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed for co-admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create co-admin invite."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handleAdminDeleteCoAdminInvite(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && (inv.Kind != cloudstore.InviteArcadeCoAdmin || !strings.EqualFold(inv.ArcadeSlug, arcade.Slug))) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed on co-admin delete", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite code."})
		return
	}
	if err := s.store.DeleteInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
			return
		}
		s.cfg.Logger.Error("DeleteInviteCode failed for co-admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke co-admin invite."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in create cab", "arcade", arcade.Slug, "err", err)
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
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetCab failed on create check", "arcade", arcade.Slug, "cab_id", req.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check cab ID."})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate cab token", "arcade", arcade.Slug, "cab_id", req.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate cab token."})
		return
	}

	cab := cloudstore.Cab{
		ID:              req.ID,
		ArcadeSlug:      arcade.Slug,
		Name:            req.Name,
		DaemonTokenHash: crypto.HashToken(rawToken),
	}
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on create", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save cab."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"cab":       cab,
		"cab_token": rawToken,
	})
}

func (s *Server) authorizeCabAdmin(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, cloudstore.Cab, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return cloudstore.Arcade{}, cloudstore.Cab{}, false
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return arcade, cloudstore.Cab{}, false
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return arcade, cloudstore.Cab{}, false
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during cab admin auth", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return arcade, cloudstore.Cab{}, false
	}
	_, _, _, isCabAdmin := s.cabAccess(r.Context(), arcade, cab, u.GoogleSub)
	if !isCabAdmin {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return arcade, cab, false
	}
	return arcade, cab, true
}

func (s *Server) handleAdminUpdateCab(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		Name             string  `json:"name"`
		GameType         *string `json:"game_type"`
		OBSCaptureSource *string `json:"obs_capture_source"`
		AutoSaveDisabled *bool   `json:"auto_save_disabled"`
		TunnelEnabled    *bool   `json:"tunnel_enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in update cab", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	// Save only the submitted fields: cab may be stale by now, and writing it back whole could undo
	// a tunnel switch change or restore a rotated token.
	settings := cloudstore.CabSettings{AutoSaveDisabled: req.AutoSaveDisabled, TunnelEnabled: req.TunnelEnabled}
	if name := strings.TrimSpace(req.Name); name != "" {
		if len([]rune(name)) > 80 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab name must be 80 characters or fewer."})
			return
		}
		cab.Name = name
		settings.Name = &name
	}
	if req.GameType != nil {
		gt := strings.ToLower(strings.TrimSpace(*req.GameType))
		if !gamedetect.IsValidGameType(gt) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unsupported game detection profile."})
			return
		}
		cab.GameType = gt
		settings.GameType = &gt
	}
	if req.OBSCaptureSource != nil {
		src := strings.TrimSpace(*req.OBSCaptureSource)
		if len([]rune(src)) > 128 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "OBS capture source name must be 128 characters or fewer."})
			return
		}
		cab.OBSCaptureSource = src
		settings.OBSCaptureSource = &src
	}
	if req.AutoSaveDisabled != nil {
		cab.AutoSaveDisabled = *req.AutoSaveDisabled
	}
	if req.TunnelEnabled != nil {
		// An open tunnel adds hosting cost for the whole hub, so arcade admins cannot change it.
		if u, _ := s.currentUser(r); !s.isSuperAdmin(r.Context(), u.GoogleSub) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only a super-admin can change the cab tunnel."})
			return
		}
		cab.TunnelEnabled = *req.TunnelEnabled
	}
	err := s.store.UpdateCabSettings(r.Context(), cab.ID, settings)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("UpdateCabSettings failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update cab."})
		return
	}
	if req.TunnelEnabled != nil && !*req.TunnelEnabled {
		s.tunnels.Disconnect(cab.ID)
	}
	// The save already succeeded, so a failed re-read falls back to the loaded cab plus the edits.
	if stored, err := s.store.GetCab(r.Context(), cab.ID); err != nil {
		s.cfg.Logger.Warn("GetCab failed after update", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	} else {
		cab = stored
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab": cab})
}

func (s *Server) handleAdminTestCabDetection(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	u, _ := s.currentUser(r)
	now := time.Now().UTC()
	if !cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !cab.OBSConnected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS is not connected on this cab."})
		return
	}
	if cab.GameType == "" || cab.OBSCaptureSource == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Select both a game profile and an OBS capture source first."})
		return
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     arcade.Slug,
		CabID:          cab.ID,
		Type:           "test_detection",
		RequestedBySub: u.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Waiting for cab daemon to sample OBS source…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(45 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for test_detection", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue detection test."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed for test_detection", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": cmd})
}

func (s *Server) handleAdminSetGameTag(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	var req struct {
		UserSub  string `json:"user_sub"`
		GameType string `json:"game_type"`
		Tag      string `json:"tag"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	userSub := strings.TrimSpace(req.UserSub)
	gameType := strings.ToLower(strings.TrimSpace(req.GameType))
	if userSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if gameType == "" || !gamedetect.IsValidGameType(gameType) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unsupported game_type."})
		return
	}
	tag := gamedetect.NormalizeGameTag(req.Tag)
	if len([]rune(tag)) > 32 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Game tag must be 32 characters or fewer."})
		return
	}
	if err := s.store.SetArcadeProfileGameTag(r.Context(), arcade.Slug, userSub, gameType, tag); err != nil {
		s.cfg.Logger.Error("SetArcadeProfileGameTag failed", "arcade", arcade.Slug, "user_sub", userSub, "game_type", gameType, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save game tag mapping."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag": tag})
}

func (s *Server) handleAdminUpdateCabMember(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("userSub"))
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Member user_sub is required."})
		return
	}
	var req struct {
		Status string `json:"status"`
		Role   string `json:"role"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	status := cloudstore.MemberStatus(strings.ToLower(strings.TrimSpace(req.Status)))
	if status != cloudstore.MemberApproved && status != cloudstore.MemberBlocked {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Status must be approved or blocked."})
		return
	}

	m, err := s.store.GetCabMember(r.Context(), cab.ID, targetSub)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Member not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCabMember failed on update", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load member."})
		return
	}
	m.Status = status
	m.Role = cloudstore.RoleMember
	m.UpdatedAt = time.Now().UTC()
	if err := s.store.UpsertCabMember(r.Context(), m); err != nil {
		s.cfg.Logger.Error("UpsertCabMember failed on admin update", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update member."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"membership": m})
}

func (s *Server) handleAdminDeleteCabMember(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("userSub"))
	if err := s.store.DeleteCabMember(r.Context(), cab.ID, targetSub); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Member not found."})
			return
		}
		s.cfg.Logger.Error("DeleteCabMember failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove member."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRotateToken(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate rotated cab token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate token."})
		return
	}
	err = s.store.SetCabTokenHash(r.Context(), cab.ID, crypto.HashToken(rawToken))
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("SetCabTokenHash failed on rotate token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to rotate token."})
		return
	}
	s.tunnels.Disconnect(cab.ID)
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
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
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
		s.cfg.Logger.Error("GetCab failed on delete", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if err := s.store.DeleteCab(r.Context(), cabID); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
			return
		}
		s.cfg.Logger.Error("DeleteCab failed", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete cab."})
		return
	}
	s.tunnels.Disconnect(cabID)
	s.cfg.Logger.Info("Deleted cab", "arcade", arcade.Slug, "cab_id", cabID)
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

	var hb cloudstore.CabHeartbeat
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&hb); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Failed to decode daemon heartbeat body", "cab_id", cab.ID, "err", err)
	}
	now := time.Now().UTC()
	hb.SeenAt = now
	if err := s.store.UpdateCabHeartbeat(r.Context(), cab.ID, hb); err != nil {
		s.cfg.Logger.Warn("UpdateCabHeartbeat failed", "cab_id", cab.ID, "err", err)
	}

	pendingCmds, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingCommandsByCab failed", "cab_id", cab.ID, "err", err)
		pendingCmds = nil
	}
	if pendingCmds == nil {
		pendingCmds = []cloudstore.Command{}
	}
	pendingClips, err := s.store.ListPendingClipsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingClipsByCab failed", "cab_id", cab.ID, "err", err)
		pendingClips = nil
	}
	if pendingClips == nil {
		pendingClips = []cloudstore.Clip{}
	}
	pendingJobs, err := s.store.ListPendingJobsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingJobsByCab failed", "cab_id", cab.ID, "err", err)
		pendingJobs = nil
	}
	if pendingJobs == nil {
		pendingJobs = []cloudstore.Job{}
	}

	nextPoll := s.cfg.IdlePollSec
	if now.Before(cab.ActiveUntil) || len(pendingCmds) > 0 || len(pendingClips) > 0 || len(pendingJobs) > 0 {
		nextPoll = s.cfg.ActivePollSec
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cab_id":             cab.ID,
		"cab_name":           cab.Name,
		"game_type":          cab.GameType,
		"obs_capture_source": cab.OBSCaptureSource,
		"tunnel_enabled":     cab.TunnelEnabled,
		"next_poll_sec":      nextPoll,
		"server_version":     s.cfg.ServerVersion,
		"desired_version":    s.desiredDaemonVersion(r.Context()),
		"release_repo":       s.cfg.ReleaseRepo,
		"pending_commands":   pendingCmds,
		"pending_clips":      pendingClips,
		"pending_jobs":       pendingJobs,
	})
}

func (s *Server) handleDaemonPresignDVRChunk(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	chunkID := strings.TrimSpace(r.PathValue("chunkId"))
	if !isValidSegmentID(chunkID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid chunk ID."})
		return
	}
	ext := "jpg"
	contentType := "image/jpeg"
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "pack") {
		ext = "pack"
		contentType = "application/octet-stream"
	}
	key := fmt.Sprintf("%s/sprites/%s.%s", cabBlobPrefix(cab), chunkID, ext)
	ps, ok := s.blobs.(cloudstore.PresigningBlobStore)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"direct_upload":   false,
			"sprite_blob_key": key,
		})
		return
	}
	putURL, err := ps.PresignPut(r.Context(), key, contentType, presignPutTTL)
	if err != nil {
		s.cfg.Logger.Error("PresignPut failed for DVR sprite", "cab_id", cab.ID, "chunk_id", chunkID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to presign sprite upload."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"direct_upload":   true,
		"sprite_put_url":  putURL,
		"sprite_blob_key": key,
	})
}

func (s *Server) handleDaemonUploadDVRChunkSprite(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	chunkID := strings.TrimSpace(r.PathValue("chunkId"))
	if !isValidSegmentID(chunkID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid chunk ID."})
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxSpriteBytes+1))
	if err != nil {
		s.cfg.Logger.Warn("Failed to read DVR sprite body", "cab_id", cab.ID, "chunk_id", chunkID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Failed to read sprite body."})
		return
	}
	if len(data) > maxSpriteBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "Preview blob exceeds 24 MiB limit."})
		return
	}
	ext := "jpg"
	contentType := "image/jpeg"
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "pack") {
		ext = "pack"
		contentType = "application/octet-stream"
	}
	key := fmt.Sprintf("%s/sprites/%s.%s", cabBlobPrefix(cab), chunkID, ext)
	if err := s.blobs.Put(r.Context(), key, contentType, bytes.NewReader(data)); err != nil {
		s.cfg.Logger.Error("Failed to store DVR sprite", "cab_id", cab.ID, "chunk_id", chunkID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to store sprite."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sprite_blob_key": key})
}

type daemonChunkInput struct {
	ID                 string    `json:"id"`
	Filename           string    `json:"filename"`
	StartTime          time.Time `json:"start_time"`
	EndTime            time.Time `json:"end_time"`
	DurationSec        float64   `json:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes"`
	SpriteBlobKey      string    `json:"sprite_blob_key"`
	SpriteCols         int       `json:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames"`
	SpriteByteLen      int64     `json:"sprite_byte_len,omitempty"`
	FrameSizes         []int     `json:"frame_sizes,omitempty"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty"`
}

func (s *Server) handleDaemonUploadDVRTimeline(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	var req struct {
		Chunks      []daemonChunkInput             `json:"chunks"`
		Annotations []cloudstore.DVRAnnotation     `json:"annotations,omitempty"`
		Songs       []cloudstore.DVRSongAnnotation `json:"songs,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	expectedPrefix := cabBlobPrefix(cab) + "/sprites/"
	chunks := make([]cloudstore.DVRChunkMeta, 0, len(req.Chunks))
	for _, in := range req.Chunks {
		id := strings.TrimSpace(in.ID)
		if !isValidSegmentID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid chunk ID in timeline."})
			return
		}
		spriteKey := strings.TrimSpace(in.SpriteBlobKey)
		if !validBlobKeyForPrefix(spriteKey, expectedPrefix) {
			s.cfg.Logger.Warn("Rejected invalid or cross-tenant sprite blob key from daemon", "cab_id", cab.ID, "arcade", cab.ArcadeSlug)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid sprite_blob_key prefix."})
			return
		}
		waveformPeaks := strings.TrimSpace(in.WaveformPeaks)
		waveformIntervalMs := in.WaveformIntervalMs
		if len(waveformPeaks) > 8192 {
			waveformPeaks = ""
			waveformIntervalMs = 0
		} else if waveformPeaks != "" && waveformIntervalMs <= 0 {
			waveformIntervalMs = 500
		}
		spriteByteLen := in.SpriteByteLen
		frameSizes := in.FrameSizes
		if spriteByteLen <= 0 || len(frameSizes) == 0 || len(frameSizes) > 300 {
			spriteByteLen = 0
			frameSizes = nil
		} else {
			validFrames := true
			for _, sz := range frameSizes {
				if sz <= 0 || sz > 4<<20 {
					validFrames = false
					break
				}
			}
			if !validFrames {
				spriteByteLen = 0
				frameSizes = nil
			}
		}
		chunks = append(chunks, cloudstore.DVRChunkMeta{
			ID:                 id,
			Filename:           in.Filename,
			StartTime:          in.StartTime.UTC(),
			EndTime:            in.EndTime.UTC(),
			DurationSec:        in.DurationSec,
			SizeBytes:          in.SizeBytes,
			SpriteBlobKey:      spriteKey,
			SpriteCols:         in.SpriteCols,
			SpriteRows:         in.SpriteRows,
			SpriteTileW:        in.SpriteTileW,
			SpriteTileH:        in.SpriteTileH,
			SpriteIntervalSec:  in.SpriteIntervalSec,
			SpriteFrames:       in.SpriteFrames,
			SpriteByteLen:      spriteByteLen,
			FrameSizes:         frameSizes,
			WaveformPeaks:      waveformPeaks,
			WaveformIntervalMs: waveformIntervalMs,
		})
	}
	var annotations []cloudstore.DVRAnnotation
	if len(req.Annotations) > 0 {
		rawAnns := req.Annotations
		if len(rawAnns) > 500 {
			rawAnns = rawAnns[len(rawAnns)-500:]
		}
		for _, a := range rawAnns {
			if a.StartTime.IsZero() || a.EndTime.IsZero() || len(a.RawTags) == 0 {
				continue
			}
			tags := make([]string, 0, min(4, len(a.RawTags)))
			for _, rt := range a.RawTags {
				if len(tags) >= 4 {
					break
				}
				if norm := gamedetect.NormalizeGameTag(rt); norm != "" && len([]rune(norm)) <= 32 {
					tags = append(tags, norm)
				}
			}
			if len(tags) == 0 {
				continue
			}
			start := a.StartTime.UTC()
			end := a.EndTime.UTC()
			if end.Before(start) {
				end = start
			}
			side := a.Side
			if side != 1 && side != 2 {
				side = 0
			}
			annotations = append(annotations, cloudstore.DVRAnnotation{
				StartTime: start,
				EndTime:   end,
				Side:      side,
				RawTags:   tags,
			})
		}
	}
	var songs []cloudstore.DVRSongAnnotation
	if len(req.Songs) > 0 {
		rawSongs := req.Songs
		if len(rawSongs) > 500 {
			rawSongs = rawSongs[len(rawSongs)-500:]
		}
		for _, sng := range rawSongs {
			if sng.StartTime.IsZero() || sng.EndTime.IsZero() {
				continue
			}
			title := strings.TrimSpace(sng.Title)
			if r := []rune(title); len(r) > 120 {
				title = string(r[:120])
			}
			players := make([]cloudstore.DVRSongPlayer, 0, min(2, len(sng.Players)))
			for _, sp := range sng.Players {
				if len(players) >= 2 {
					break
				}
				normTag := gamedetect.NormalizeGameTag(sp.RawTag)
				if len([]rune(normTag)) > 32 {
					normTag = ""
				}
				chart := strings.ToUpper(strings.TrimSpace(sp.Chart))
				if len([]rune(chart)) > 16 {
					chart = ""
				}
				score := sp.Score
				if score < 0 || score > 1_000_000 {
					score = 0
				}
				side := sp.Side
				if side != 1 && side != 2 {
					side = 0
				}
				if normTag == "" && chart == "" && score == 0 {
					continue
				}
				players = append(players, cloudstore.DVRSongPlayer{
					RawTag: normTag,
					Side:   side,
					Chart:  chart,
					Score:  score,
				})
			}
			if title == "" && len(players) == 0 {
				continue
			}
			start := sng.StartTime.UTC()
			end := sng.EndTime.UTC()
			if end.Before(start) {
				end = start
			}
			songs = append(songs, cloudstore.DVRSongAnnotation{
				StartTime: start,
				EndTime:   end,
				Title:     title,
				Players:   players,
			})
		}
	}
	tl := cloudstore.CabTimeline{
		CabID:       cab.ID,
		ArcadeSlug:  cab.ArcadeSlug,
		Chunks:      chunks,
		Annotations: annotations,
		Songs:       songs,
		UpdatedAt:   time.Now().UTC(),
	}
	if err := s.store.UpsertCabTimeline(r.Context(), tl); err != nil {
		s.cfg.Logger.Error("UpsertCabTimeline failed", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save DVR timeline."})
		return
	}
	s.processAutoSaveSongs(r.Context(), cab, tl, tl.UpdatedAt)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(chunks)})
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
		Status       cloudstore.CommandStatus `json:"status"`
		StatusDetail string                   `json:"status_detail"`
		ErrorMessage string                   `json:"error_message"`
		ResultJSON   string                   `json:"result_json"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	cmd.Status = req.Status
	detail := strings.TrimSpace(req.StatusDetail)
	if detail == "" {
		switch req.Status {
		case cloudstore.CommandRunning:
			detail = "Running command…"
		case cloudstore.CommandDone:
			if cmd.Type == "test_detection" {
				detail = "Detection test completed."
			} else {
				detail = "Live chunk flushed to timeline."
			}
		case cloudstore.CommandFailed:
			detail = req.ErrorMessage
		}
	}
	cmd.StatusDetail = detail
	cmd.ErrorMessage = req.ErrorMessage
	if len(req.ResultJSON) <= 500<<10 {
		cmd.ResultJSON = req.ResultJSON
	}
	if cmd.Status == cloudstore.CommandFailed {
		s.cfg.Logger.Warn("Cab command reported failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "error_message", cmd.ErrorMessage)
	}
	if err := s.store.UpdateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("UpdateCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update command."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonClaimClip(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetClip failed during daemon claim", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if clip.Status != cloudstore.ClipStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Clip is not queued."})
		return
	}
	clip.Status = cloudstore.ClipStatusExtracting
	clip.StatusDetail = "Claimed by cab daemon · preparing extraction…"
	if err := s.store.UpdateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("UpdateClip failed during daemon claim", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim clip."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"clip_id":    clip.ID,
		"start_time": clip.StartTime,
		"end_time":   clip.EndTime,
		"title":      clip.Title,
	})
}

func (s *Server) handleDaemonPresignClip(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	clipID := strings.TrimSpace(r.PathValue("clipId"))
	if !isValidSegmentID(clipID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid clip ID."})
		return
	}
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}

	var req struct {
		SizeBytes int64 `json:"size_bytes"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if req.SizeBytes < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "size_bytes must be non-negative."})
		return
	}

	key := fmt.Sprintf("%s/clips/%s.mp4", cabBlobPrefix(cab), clipID)
	if mb, ok := s.blobs.(cloudstore.MultipartBlobStore); ok {
		if req.SizeBytes <= directSinglePutLimit {
			putURL, err := mb.PresignPut(r.Context(), key, "video/mp4", presignPutTTL)
			if err != nil {
				s.cfg.Logger.Error("PresignPut failed for clip", "cab_id", cab.ID, "clip_id", clipID, "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to presign clip upload."})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"direct_upload": true,
				"multipart":     false,
				"put_url":       putURL,
				"blob_key":      key,
			})
			return
		}

		partSize := int64(multipartPartSize)
		for (req.SizeBytes+partSize-1)/partSize > maxMultipartParts {
			partSize += multipartPartSize
		}
		numParts := int((req.SizeBytes + partSize - 1) / partSize)
		uploadID, err := mb.CreateMultipartUpload(r.Context(), key, "video/mp4")
		if err != nil {
			s.cfg.Logger.Error("CreateMultipartUpload failed for clip", "cab_id", cab.ID, "clip_id", clipID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to initiate multipart clip upload."})
			return
		}
		partURLs := make([]string, numParts)
		for i := 1; i <= numParts; i++ {
			u, err := mb.PresignUploadPart(r.Context(), key, uploadID, i, presignMultipartTTL)
			if err != nil {
				_ = mb.AbortMultipartUpload(r.Context(), key, uploadID)
				s.cfg.Logger.Error("PresignUploadPart failed for clip", "cab_id", cab.ID, "clip_id", clipID, "part", i, "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to presign multipart upload part."})
				return
			}
			partURLs[i-1] = u
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"direct_upload": true,
			"multipart":     true,
			"upload_id":     uploadID,
			"blob_key":      key,
			"part_size":     partSize,
			"part_urls":     partURLs,
		})
		return
	}

	if ps, ok := s.blobs.(cloudstore.PresigningBlobStore); ok {
		putURL, err := ps.PresignPut(r.Context(), key, "video/mp4", presignPutTTL)
		if err != nil {
			s.cfg.Logger.Error("PresignPut failed for clip", "cab_id", cab.ID, "clip_id", clipID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to presign clip upload."})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"direct_upload": true,
			"multipart":     false,
			"put_url":       putURL,
			"blob_key":      key,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"direct_upload": false,
		"blob_key":      key,
	})
}

func (s *Server) handleDaemonCompleteClipMultipart(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	mb, ok := s.blobs.(cloudstore.MultipartBlobStore)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Multipart uploads are not enabled on this server."})
		return
	}
	var req struct {
		UploadID string                     `json:"upload_id"`
		BlobKey  string                     `json:"blob_key"`
		Parts    []cloudstore.CompletedPart `json:"parts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	expectedPrefix := cabBlobPrefix(cab) + "/clips/"
	blobKey := strings.TrimSpace(req.BlobKey)
	if blobKey == "" || !validBlobKeyForPrefix(blobKey, expectedPrefix) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid blob_key prefix."})
		return
	}
	if strings.TrimSpace(req.UploadID) == "" || len(req.Parts) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "upload_id and parts are required."})
		return
	}
	if err := mb.CompleteMultipartUpload(r.Context(), blobKey, req.UploadID, req.Parts); err != nil {
		s.cfg.Logger.Error("CompleteMultipartUpload failed for clip", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Failed to complete multipart upload: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonAbortClipMultipart(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	mb, ok := s.blobs.(cloudstore.MultipartBlobStore)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Multipart uploads are not enabled on this server."})
		return
	}
	var req struct {
		UploadID string `json:"upload_id"`
		BlobKey  string `json:"blob_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	expectedPrefix := cabBlobPrefix(cab) + "/clips/"
	blobKey := strings.TrimSpace(req.BlobKey)
	if blobKey == "" || !validBlobKeyForPrefix(blobKey, expectedPrefix) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid blob_key prefix."})
		return
	}
	if strings.TrimSpace(req.UploadID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "upload_id is required."})
		return
	}
	if err := mb.AbortMultipartUpload(r.Context(), blobKey, req.UploadID); err != nil {
		s.cfg.Logger.Error("AbortMultipartUpload failed for clip", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Failed to abort multipart upload: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonUploadClipBlob(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	clipID := strings.TrimSpace(r.PathValue("clipId"))
	if !isValidSegmentID(clipID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid clip ID."})
		return
	}
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	key := fmt.Sprintf("%s/clips/%s.mp4", cabBlobPrefix(cab), clipID)
	if err := s.blobs.Put(r.Context(), key, "video/mp4", r.Body); err != nil {
		s.cfg.Logger.Error("Failed to store clip blob", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to store clip video."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"video_blob_key": key})
}

func (s *Server) handleDaemonClipProgress(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetClip failed during daemon progress", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}

	var req struct {
		Status        cloudstore.ClipStatus `json:"status"`
		StatusDetail  string                `json:"status_detail"`
		BytesUploaded int64                 `json:"bytes_uploaded"`
		SizeBytes     int64                 `json:"size_bytes"`
		DurationSec   float64               `json:"duration_sec"`
		VideoBlobKey  string                `json:"video_blob_key"`
		ErrorMessage  string                `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	expectedPrefix := cabBlobPrefix(cab) + "/clips/"
	videoKey := strings.TrimSpace(req.VideoBlobKey)
	if !validBlobKeyForPrefix(videoKey, expectedPrefix) {
		s.cfg.Logger.Warn("Rejected invalid or cross-tenant clip blob key from daemon", "cab_id", cab.ID, "clip_id", clipID)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid video_blob_key prefix."})
		return
	}

	if req.Status != "" {
		clip.Status = req.Status
	}
	if req.StatusDetail != "" {
		clip.StatusDetail = req.StatusDetail
	}
	if req.BytesUploaded > 0 {
		clip.BytesUploaded = req.BytesUploaded
	}
	if req.SizeBytes > 0 {
		clip.SizeBytes = req.SizeBytes
	}
	if req.DurationSec > 0 {
		clip.DurationSec = req.DurationSec
	}
	if videoKey != "" {
		clip.VideoBlobKey = videoKey
	}
	if req.ErrorMessage != "" {
		clip.ErrorMessage = req.ErrorMessage
	}
	if clip.Status == cloudstore.ClipStatusReady && clip.ExpiresAt.IsZero() {
		clip.ExpiresAt = time.Now().UTC().Add(clipRetention)
	}
	if clip.Status == cloudstore.ClipStatusFailed {
		s.cfg.Logger.Warn("Clip extraction reported failed by cab daemon", "cab_id", cab.ID, "clip_id", clip.ID, "error_message", clip.ErrorMessage)
	}
	if err := s.store.UpdateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("UpdateClip failed during daemon progress", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update clip."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}

	accessToken, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, job.ArcadeSlug, job.UserSub)
	if err != nil {
		s.cfg.Logger.Warn("Failed to mint YouTube access token for daemon claim", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "job_id", job.ID, "err", err)
		job.Status = cloudstore.JobStatusFailed
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			job.ErrorCode = "youtube_not_connected"
			job.ErrorMessage = "Your YouTube authorization for this arcade expired or was revoked. Reconnect YouTube and tap Retry."
		} else {
			job.ErrorCode = "auth_error"
			job.ErrorMessage = "Could not refresh Google access token: " + err.Error()
		}
		if updErr := s.store.UpdateJob(r.Context(), job); updErr != nil {
			s.cfg.Logger.Error("UpdateJob failed after token error", "cab_id", cab.ID, "job_id", job.ID, "err", updErr)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": job.ErrorMessage})
		return
	}

	job.Status = cloudstore.JobStatusUploading
	job.StatusDetail = "Claimed by cab daemon · uploading to YouTube…"
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon claim", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim job."})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"job_id":       job.ID,
		"clip_id":      job.ClipID,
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
		DurationSec    float64              `json:"duration_sec"`
		YouTubeVideoID string               `json:"youtube_video_id"`
		ErrorCode      string               `json:"error_code"`
		ErrorMessage   string               `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Invalid JSON in daemon job update", "cab_id", cab.ID, "job_id", job.ID, "err", err)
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
		s.cfg.Logger.Warn("Upload job reported failed by cab daemon", "cab_id", cab.ID, "job_id", job.ID, "error_code", job.ErrorCode, "error_message", job.ErrorMessage)
	}

	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon update", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update job."})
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
