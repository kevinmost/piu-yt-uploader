package hub

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/kevinmost/stream-cab/internal/cloudserver"
)

//go:embed static/*
var staticFS embed.FS

const (
	sessionCookieName = "stream_cab_hub_session"
	oauthScopes       = "openid email profile https://www.googleapis.com/auth/cloud-platform"
	defaultHubCSP     = "default-src 'self'; img-src 'self' https://*.googleusercontent.com data:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'self'; form-action 'self'"
)

// Config configures the unified Stream Cab hub server.
type Config struct {
	Version            string
	UsersBaseURL       string
	AdminBaseURL       string
	PublicBaseURL      string // Optional fallback alias for AdminBaseURL.
	HubAdminEmails     []string
	Directory          DirectoryStore
	GoogleClientID     string
	GoogleClientSecret string
	GitHubRepo         string
	DefaultRegion      string
	Logger             *slog.Logger
	Provisioner        *Provisioner
	OAuthEndpoint      oauth2.Endpoint
	UserInfoURL        string
	RevokeURL          string
	HTTPClient         *http.Client
	HealthCheckClient  *http.Client
}

// Server serves the unified host-routed Stream Cab hub and embedded arcade frontend.
type Server struct {
	cfg          Config
	logger       *slog.Logger
	sessions     *SessionStore
	directory    DirectoryStore
	provisioner  *Provisioner
	oauthCfg     *oauth2.Config
	httpClient   *http.Client
	healthClient *http.Client
	hubAdmins    map[string]bool
	usersHost    string
	adminHost    string
	singleHost   bool
	secure       bool

	usersMux  *http.ServeMux
	adminMux  *http.ServeMux
	singleMux *http.ServeMux

	hubStatic   fs.FS
	cloudStatic fs.FS
	cloudIndex  string
}

type hubPageConfig struct {
	UsersBaseURL  string `json:"users_base_url"`
	AdminBaseURL  string `json:"admin_base_url"`
	UsersHost     string `json:"users_host"`
	AdminHost     string `json:"admin_host"`
	SingleHost    bool   `json:"single_host"`
	GitHubRepo    string `json:"github_repo"`
	DefaultRegion string `json:"default_region"`
	Version       string `json:"version"`
}

type hubArcadeMeta struct {
	APIBase      string `json:"api_base"`
	ArcadeSlug   string `json:"arcade_slug"`
	ArcadeName   string `json:"arcade_name"`
	Mode         string `json:"mode"`
	UsersBaseURL string `json:"users_base_url"`
	AdminBaseURL string `json:"admin_base_url"`
}

// NewServer builds a unified host-routed hub HTTP server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	cfg.AdminBaseURL = strings.TrimRight(strings.TrimSpace(cfg.AdminBaseURL), "/")
	if cfg.AdminBaseURL == "" {
		cfg.AdminBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	}
	cfg.UsersBaseURL = strings.TrimRight(strings.TrimSpace(cfg.UsersBaseURL), "/")
	if cfg.UsersBaseURL == "" {
		cfg.UsersBaseURL = cfg.AdminBaseURL
	}
	if cfg.GitHubRepo == "" {
		cfg.GitHubRepo = defaultGitHubRepo
	}
	if cfg.DefaultRegion == "" {
		cfg.DefaultRegion = defaultRegion
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.HealthCheckClient == nil {
		cfg.HealthCheckClient = &http.Client{
			Timeout:   5 * time.Second,
			Transport: cfg.HTTPClient.Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if cfg.Provisioner == nil {
		cfg.Provisioner = NewProvisioner(cfg.HTTPClient, DefaultEndpoints())
	}
	if cfg.Directory == nil {
		cfg.Directory = NewMemoryDirectoryStore()
	}
	if cfg.OAuthEndpoint.AuthURL == "" {
		cfg.OAuthEndpoint = google.Endpoint
	}
	if cfg.UserInfoURL == "" {
		cfg.UserInfoURL = "https://www.googleapis.com/oauth2/v2/userinfo"
	}
	if cfg.RevokeURL == "" {
		cfg.RevokeURL = "https://oauth2.googleapis.com/revoke"
	}

	hubSub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	cloudSub := cloudserver.StaticFS()
	indexBytes, err := fs.ReadFile(cloudSub, "index.html")
	if err != nil {
		return nil, fmt.Errorf("read cloudserver index.html: %w", err)
	}

	admins := make(map[string]bool, len(cfg.HubAdminEmails))
	for _, raw := range cfg.HubAdminEmails {
		if e := strings.ToLower(strings.TrimSpace(raw)); e != "" && strings.Contains(e, "@") {
			admins[e] = true
		}
	}

	usersHost := extractHostname(cfg.UsersBaseURL)
	adminHost := extractHostname(cfg.AdminBaseURL)

	s := &Server{
		cfg:          cfg,
		logger:       cfg.Logger,
		sessions:     NewSessionStore(),
		directory:    cfg.Directory,
		provisioner:  cfg.Provisioner,
		httpClient:   cfg.HTTPClient,
		healthClient: cfg.HealthCheckClient,
		hubAdmins:    admins,
		usersHost:    usersHost,
		adminHost:    adminHost,
		singleHost:   usersHost == adminHost,
		secure:       strings.HasPrefix(strings.ToLower(cfg.AdminBaseURL), "https://"),
		hubStatic:    hubSub,
		cloudStatic:  cloudSub,
		cloudIndex:   string(indexBytes),
		usersMux:     http.NewServeMux(),
		adminMux:     http.NewServeMux(),
		singleMux:    http.NewServeMux(),
	}
	if cfg.GoogleClientID != "" && cfg.GoogleClientSecret != "" {
		s.oauthCfg = &oauth2.Config{
			ClientID:     cfg.GoogleClientID,
			ClientSecret: cfg.GoogleClientSecret,
			RedirectURL:  cfg.AdminBaseURL + "/auth/google/callback",
			Scopes:       strings.Fields(oauthScopes),
			Endpoint:     cfg.OAuthEndpoint,
		}
	}

	s.registerRoutes()
	return s, nil
}

func extractHostname(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		return stripPort(s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return stripPort(s)
	}
	return stripPort(u.Host)
}

func stripPort(host string) string {
	h := strings.TrimSpace(host)
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		h = parsed
	}
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func (s *Server) isHubAdmin(email string) bool {
	return s.hubAdmins[strings.ToLower(strings.TrimSpace(email))]
}

func (s *Server) playerURL(slug string) string {
	return s.cfg.UsersBaseURL + "/" + slug
}

func (s *Server) adminURL(slug string) string {
	if s.singleHost {
		return s.cfg.AdminBaseURL + "/admin/" + slug
	}
	return s.cfg.AdminBaseURL + "/" + slug
}

func (s *Server) allowedFrontendOrigins() []string {
	return dedupeOrigins([]string{s.cfg.UsersBaseURL, s.cfg.AdminBaseURL})
}

func (s *Server) pageConfig() hubPageConfig {
	return hubPageConfig{
		UsersBaseURL:  s.cfg.UsersBaseURL,
		AdminBaseURL:  s.cfg.AdminBaseURL,
		UsersHost:     s.usersHost,
		AdminHost:     s.adminHost,
		SingleHost:    s.singleHost,
		GitHubRepo:    s.cfg.GitHubRepo,
		DefaultRegion: s.cfg.DefaultRegion,
		Version:       s.cfg.Version,
	}
}

func (s *Server) registerSharedAssets(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /robots.txt", s.handleRobots)
	mux.HandleFunc("GET /privacy", s.handlePrivacy)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(s.cloudStatic))))
	mux.Handle("GET /hub-static/", http.StripPrefix("/hub-static/", http.FileServer(http.FS(s.hubStatic))))
}

func (s *Server) registerAdminAPIs(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/directory/check", s.handleDirectoryCheck)
	mux.HandleFunc("GET /api/directory/{slug}", s.handleDirectoryGet)
	mux.HandleFunc("POST /api/directory", s.handleDirectoryRegister)
	mux.HandleFunc("DELETE /api/directory/{slug}", s.handleDirectoryDelete)

	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("GET /auth/google/login", s.handleLogin)
	mux.HandleFunc("GET /auth/google/callback", s.handleCallback)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /api/projects", s.handleProjects)
	mux.HandleFunc("GET /api/billing", s.handleBilling)
	mux.HandleFunc("POST /api/deploy", s.handleDeploy)
	mux.HandleFunc("POST /api/oauth", s.handleConfigureOAuth)
}

func (s *Server) registerRoutes() {
	// Users host (distinct from admin host): strictly player-facing and unlisted-only.
	s.registerSharedAssets(s.usersMux)
	s.usersMux.HandleFunc("GET /api/directory/{slug}", s.handleDirectoryGet)
	s.usersMux.HandleFunc("GET /{$}", s.handleUsersHome)
	s.usersMux.HandleFunc("GET /{slug}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArcadeApp(w, r, r.PathValue("slug"), "player")
	})

	// Admin host (distinct from users host): admin home, /deploy wizard, and /{slug} manage view.
	s.registerSharedAssets(s.adminMux)
	s.registerAdminAPIs(s.adminMux)
	s.adminMux.HandleFunc("GET /deploy", s.handleDeployPage)
	s.adminMux.HandleFunc("GET /{$}", s.handleAdminHome)
	s.adminMux.HandleFunc("GET /{slug}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArcadeApp(w, r, r.PathValue("slug"), "admin")
	})

	// Single-host mode (e.g. localhost:8080): mount everything cleanly on one host.
	s.registerSharedAssets(s.singleMux)
	s.registerAdminAPIs(s.singleMux)
	s.singleMux.HandleFunc("GET /deploy", s.handleDeployPage)
	s.singleMux.HandleFunc("GET /admin", s.handleAdminHome)
	s.singleMux.HandleFunc("GET /admin/{$}", s.handleAdminHome)
	s.singleMux.HandleFunc("GET /admin/{slug}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArcadeApp(w, r, r.PathValue("slug"), "admin")
	})
	s.singleMux.HandleFunc("GET /{$}", s.handleUsersHome)
	s.singleMux.HandleFunc("GET /{slug}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArcadeApp(w, r, r.PathValue("slug"), "player")
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", defaultHubCSP)

	if s.singleHost {
		s.singleMux.ServeHTTP(w, r)
		return
	}
	reqHost := stripPort(r.Host)
	if reqHost == s.adminHost {
		s.adminMux.ServeHTTP(w, r)
		return
	}
	s.usersMux.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.cfg.Version,
		"oauth_configured": s.oauthCfg != nil,
	})
}

func (s *Server) handleRobots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "User-agent: *\nDisallow: /\n")
}

func (s *Server) handlePrivacy(w http.ResponseWriter, _ *http.Request) {
	data, err := fs.ReadFile(s.cloudStatic, "privacy.html")
	if err != nil {
		s.serveNotFound(w, "Page not found", "The privacy policy could not be loaded.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) serveHubPage(w http.ResponseWriter, filename string) {
	raw, err := fs.ReadFile(s.hubStatic, filename)
	if err != nil {
		s.logger.Error("Failed to read embedded hub page", "file", filename, "err", err)
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	cfgJSON, err := json.Marshal(s.pageConfig())
	if err != nil {
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	metaTag := fmt.Sprintf(`<meta name="stream-cab-hub-config" content="%s">`, html.EscapeString(string(cfgJSON)))
	page := injectIntoHead(string(raw), metaTag)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, page)
}

func (s *Server) handleUsersHome(w http.ResponseWriter, _ *http.Request) {
	s.serveHubPage(w, "users.html")
}

func (s *Server) handleAdminHome(w http.ResponseWriter, _ *http.Request) {
	s.serveHubPage(w, "admin-home.html")
}

func (s *Server) handleDeployPage(w http.ResponseWriter, _ *http.Request) {
	s.serveHubPage(w, "deploy.html")
}

func (s *Server) handleArcadeApp(w http.ResponseWriter, r *http.Request, rawSlug, mode string) {
	slug, err := ValidateSlug(rawSlug)
	if err != nil {
		s.serveNotFound(w, "Arcade not found", fmt.Sprintf("No arcade is registered at /%s.", rawSlug))
		return
	}
	entry, err := s.directory.Get(r.Context(), slug)
	if err != nil {
		if !errors.Is(err, ErrSlugNotFound) {
			s.logger.Error("Directory lookup failed", "slug", slug, "err", err)
		}
		s.serveNotFound(w, "Arcade not found", fmt.Sprintf("No arcade is registered at /%s. Double-check the link with your arcade organizer.", slug))
		return
	}
	apiOrigin, err := URLOrigin(entry.APIURL)
	if err != nil {
		s.logger.Error("Invalid API URL stored for arcade", "slug", slug, "api_url", entry.APIURL, "err", err)
		http.Error(w, "Arcade configuration error", http.StatusBadGateway)
		return
	}

	meta := hubArcadeMeta{
		APIBase:      entry.APIURL,
		ArcadeSlug:   entry.Slug,
		ArcadeName:   entry.Name,
		Mode:         mode,
		UsersBaseURL: s.cfg.UsersBaseURL,
		AdminBaseURL: s.cfg.AdminBaseURL,
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	metaTag := fmt.Sprintf(`<meta name="stream-cab-hub" content="%s" />`, html.EscapeString(string(metaJSON)))
	page := injectIntoHead(s.cloudIndex, metaTag)
	if entry.Name != "" {
		page = replaceHTMLTitle(page, fmt.Sprintf("%s — Stream Cab", entry.Name))
	}

	w.Header().Set("Content-Security-Policy", arcadeAppCSP(apiOrigin))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, page)
}

func arcadeAppCSP(apiOrigin string) string {
	return fmt.Sprintf(
		"default-src 'self'; img-src 'self' %s https://*.googleusercontent.com data:; media-src 'self' %s blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self' %s; base-uri 'self'; form-action 'self'",
		apiOrigin, apiOrigin, apiOrigin,
	)
}

func injectIntoHead(doc, tag string) string {
	idx := strings.Index(strings.ToLower(doc), "</head>")
	if idx == -1 {
		return tag + "\n" + doc
	}
	return doc[:idx] + "  " + tag + "\n" + doc[idx:]
}

func replaceHTMLTitle(doc, newTitle string) string {
	lower := strings.ToLower(doc)
	start := strings.Index(lower, "<title>")
	end := strings.Index(lower, "</title>")
	if start == -1 || end == -1 || end < start {
		return doc
	}
	return doc[:start+len("<title>")] + html.EscapeString(newTitle) + doc[end:]
}

func (s *Server) serveNotFound(w http.ResponseWriter, heading, message string) {
	homeHref := "/"
	homeLabel := "Back to Home"
	if !s.singleHost {
		homeLabel = "Go to Arcade Finder"
	}
	body := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>%s — Stream Cab</title>
  <link rel="stylesheet" href="/hub-static/styles.css">
</head>
<body>
  <main class="shell">
    <section class="card hero-card">
      <h1>%s</h1>
      <p class="muted">%s</p>
      <div class="actions">
        <a class="btn btn-primary" href="%s">%s</a>
      </div>
    </section>
  </main>
</body>
</html>`, html.EscapeString(heading), html.EscapeString(heading), html.EscapeString(message), html.EscapeString(homeHref), html.EscapeString(homeLabel))

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, body)
}

func (s *Server) handleDirectoryGet(w http.ResponseWriter, r *http.Request) {
	slug, err := ValidateSlug(r.PathValue("slug"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	entry, err := s.directory.Get(r.Context(), slug)
	if err != nil {
		if errors.Is(err, ErrSlugNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found"})
			return
		}
		s.logger.Error("Directory lookup failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Internal error"})
		return
	}
	writeJSON(w, http.StatusOK, entry.Public())
}

func (s *Server) handleDirectoryCheck(w http.ResponseWriter, r *http.Request) {
	slug, err := ValidateSlug(r.URL.Query().Get("slug"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available":    false,
			"owned_by_you": false,
			"error":        err.Error(),
		})
		return
	}
	entry, err := s.directory.Get(r.Context(), slug)
	if err != nil {
		if errors.Is(err, ErrSlugNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{
				"available":    true,
				"owned_by_you": false,
			})
			return
		}
		s.logger.Error("Directory check failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"available":    false,
			"owned_by_you": false,
			"error":        "Could not check slug availability",
		})
		return
	}
	ownedByYou := false
	if sess, ok := s.currentSession(r); ok {
		ownedByYou = entry.HasOwner(sess.Email) || s.isHubAdmin(sess.Email)
	}
	resp := map[string]any{
		"available":    false,
		"owned_by_you": ownedByYou,
	}
	if !ownedByYou {
		resp["error"] = "This slug is already taken."
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDirectoryRegister(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Sign in on /deploy first to register or update a slug."})
		return
	}
	var req struct {
		Slug        string   `json:"slug"`
		Name        string   `json:"name"`
		APIURL      string   `json:"api_url"`
		OwnerEmails []string `json:"owner_emails,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}
	slug, err := ValidateSlug(req.Slug)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name is required"})
		return
	}
	if len(name) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be 80 characters or fewer"})
		return
	}
	apiURL, err := NormalizeAPIURL(req.APIURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	isAdmin := s.isHubAdmin(sess.Email)
	if existing, err := s.directory.Get(r.Context(), slug); err == nil {
		if !isAdmin && !existing.HasOwner(sess.Email) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": ErrSlugTaken.Error()})
			return
		}
	} else if !errors.Is(err, ErrSlugNotFound) {
		s.logger.Error("Directory preflight lookup failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Internal error"})
		return
	}

	if err := s.verifyBackendHealthz(r.Context(), apiURL); err != nil {
		s.logger.Warn("Rejected backend registration due to failed healthz", "slug", slug, "api_url", apiURL, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Backend health check failed (%s/healthz): %v", apiURL, err)})
		return
	}

	owners := mergeOwnerEmails(req.OwnerEmails, sess.Email)
	saved, err := s.directory.Upsert(r.Context(), ArcadeEntry{
		Slug:        slug,
		Name:        name,
		APIURL:      apiURL,
		OwnerEmails: owners,
	}, sess.Email, isAdmin)
	if err != nil {
		if errors.Is(err, ErrSlugTaken) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		s.logger.Error("Directory upsert failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save directory entry"})
		return
	}

	s.logger.Info("Registered arcade slug manually", "slug", saved.Slug, "api_url", saved.APIURL, "actor", sess.Email)
	writeJSON(w, http.StatusOK, map[string]any{
		"slug":       saved.Slug,
		"name":       saved.Name,
		"api_url":    saved.APIURL,
		"player_url": s.playerURL(saved.Slug),
		"admin_url":  s.adminURL(saved.Slug),
	})
}

func (s *Server) verifyBackendHealthz(ctx context.Context, apiURL string) error {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/healthz", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.healthClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return errors.New("response was not valid JSON")
	}
	return nil
}

func (s *Server) handleDirectoryDelete(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Sign in required"})
		return
	}
	slug, err := ValidateSlug(r.PathValue("slug"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.directory.Delete(r.Context(), slug, sess.Email, s.isHubAdmin(sess.Email)); err != nil {
		switch {
		case errors.Is(err, ErrSlugNotFound):
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found"})
		case errors.Is(err, ErrForbidden):
			writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
		default:
			s.logger.Error("Directory delete failed", "slug", slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Internal error"})
		}
		return
	}
	s.logger.Info("Deleted arcade slug", "slug", slug, "actor", sess.Email)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	base := map[string]any{
		"authenticated":    false,
		"oauth_configured": s.oauthCfg != nil,
		"default_region":   s.cfg.DefaultRegion,
		"github_repo":      s.cfg.GitHubRepo,
		"version":          s.cfg.Version,
		"users_base_url":   s.cfg.UsersBaseURL,
		"admin_base_url":   s.cfg.AdminBaseURL,
		"single_host":      s.singleHost,
	}
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusOK, base)
		return
	}
	base["authenticated"] = true
	base["email"] = sess.Email
	base["name"] = sess.Name
	base["picture"] = sess.Picture
	base["expires_at"] = sess.ExpiresAt.UTC().Format(time.RFC3339)
	base["deploying"] = sess.Deploying
	base["last_deploy"] = sess.LastDeploy
	base["is_hub_admin"] = s.isHubAdmin(sess.Email)
	writeJSON(w, http.StatusOK, base)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.oauthCfg == nil {
		http.Error(w, "Hub Google OAuth credentials are not configured yet.", http.StatusServiceUnavailable)
		return
	}
	state, verifier, err := s.sessions.CreateState()
	if err != nil {
		s.logger.Error("Failed to create OAuth state", "err", err)
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	authURL := s.oauthCfg.AuthCodeURL(
		state,
		oauth2.SetAuthURLParam("access_type", "online"),
		oauth2.SetAuthURLParam("prompt", "consent"),
		oauth2.SetAuthURLParam("code_challenge", pkceChallenge(verifier)),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	if s.oauthCfg == nil {
		http.Error(w, "Hub Google OAuth credentials are not configured yet.", http.StatusServiceUnavailable)
		return
	}
	if errMsg := r.URL.Query().Get("error"); errMsg != "" {
		http.Redirect(w, r, "/deploy?auth_error="+url.QueryEscape(errMsg), http.StatusFound)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	verifier, ok := s.sessions.ConsumeState(state)
	if !ok || code == "" {
		http.Redirect(w, r, "/deploy?auth_error=invalid_state", http.StatusFound)
		return
	}

	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, s.httpClient)
	tok, err := s.oauthCfg.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		s.logger.Error("OAuth token exchange failed", "err", err)
		http.Redirect(w, r, "/deploy?auth_error=exchange_failed", http.StatusFound)
		return
	}

	info, err := s.fetchUserInfo(r.Context(), tok.AccessToken)
	if err != nil {
		s.logger.Error("Failed to fetch Google user profile", "err", err)
		_ = RevokeGoogleToken(r.Context(), s.httpClient, s.cfg.RevokeURL, tok.AccessToken)
		http.Redirect(w, r, "/deploy?auth_error=profile_failed", http.StatusFound)
		return
	}

	sess, err := s.sessions.CreateSession(info.Email, info.Name, info.Picture, tok.AccessToken, tok.Expiry)
	if err != nil {
		s.logger.Error("Failed to create session", "err", err)
		http.Redirect(w, r, "/deploy?auth_error=session_failed", http.StatusFound)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sess.ID,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	s.logger.Info("Hub deploy session started", "email", info.Email)
	http.Redirect(w, r, "/deploy", http.StatusFound)
}

type googleUserInfo struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture"`
}

func (s *Server) fetchUserInfo(ctx context.Context, accessToken string) (googleUserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.UserInfoURL, nil)
	if err != nil {
		return googleUserInfo{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return googleUserInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return googleUserInfo{}, fmt.Errorf("userinfo HTTP %d", resp.StatusCode)
	}
	var info googleUserInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return googleUserInfo{}, err
	}
	info.Email = strings.ToLower(strings.TrimSpace(info.Email))
	if info.Email == "" {
		return googleUserInfo{}, fmt.Errorf("userinfo missing email")
	}
	return info, nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		tok := s.sessions.Delete(c.Value)
		if tok != "" {
			revokeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := RevokeGoogleToken(revokeCtx, s.httpClient, s.cfg.RevokeURL, tok); err != nil {
				s.logger.Warn("Token revoke failed during logout", "err", err)
			}
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) currentSession(r *http.Request) (*Session, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return nil, false
	}
	return s.sessions.Get(c.Value)
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Sign in required"})
		return
	}
	projects, err := s.provisioner.ListProjects(r.Context(), sess.AccessToken)
	if err != nil {
		s.logger.Warn("Failed to list GCP projects", "email", sess.Email, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "Could not list GCP projects automatically. You can type your Project ID manually.",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

func (s *Server) handleBilling(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Sign in required"})
		return
	}
	projectID := r.URL.Query().Get("project_id")
	writeJSON(w, http.StatusOK, s.provisioner.CheckBilling(r.Context(), sess.AccessToken, projectID))
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Sign in required"})
		return
	}
	var req DeployRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}
	slug, err := ValidateSlug(req.Slug)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	req.Slug = slug
	if strings.TrimSpace(req.ArcadeName) == "" {
		req.ArcadeName = slug
	}
	req.GitHubRepo = s.cfg.GitHubRepo
	if req.Region == "" {
		req.Region = s.cfg.DefaultRegion
	}
	req.AllowedFrontendOrigins = s.allowedFrontendOrigins()
	if err := req.NormalizeAndValidate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	isAdmin := s.isHubAdmin(sess.Email)
	if existing, err := s.directory.Get(r.Context(), req.Slug); err == nil {
		if !isAdmin && !existing.HasOwner(sess.Email) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": ErrSlugTaken.Error()})
			return
		}
	} else if !errors.Is(err, ErrSlugNotFound) {
		s.logger.Error("Directory ownership pre-check failed", "slug", req.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Could not verify slug availability"})
		return
	}

	if !s.sessions.BeginDeploy(sess.ID) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A deployment is already running for your session."})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.sessions.EndDeploy(sess.ID, nil)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Streaming not supported"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	sendEvent := func(eventName string, payload any) {
		b, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b)
		flusher.Flush()
	}

	s.logger.Info("Starting remote GCP deploy",
		"email", sess.Email,
		"slug", req.Slug,
		"project", req.ProjectID,
		"region", req.Region,
		"service", req.ServiceName,
	)

	var finalRes *DeployResult
	defer func() {
		s.sessions.EndDeploy(sess.ID, finalRes)
	}()

	res, err := s.provisioner.Deploy(r.Context(), sess.AccessToken, req, func(ev ProgressEvent) {
		sendEvent("progress", ev)
	})
	if err != nil {
		s.logger.Error("Remote GCP deploy failed",
			"email", sess.Email,
			"slug", req.Slug,
			"project", req.ProjectID,
			"err", err,
		)
		sendEvent("error", map[string]any{"error": err.Error()})
		return
	}

	sendEvent("progress", ProgressEvent{Step: "directory", Status: "running", Message: fmt.Sprintf("Registering slug /%s…", req.Slug)})
	owners := mergeOwnerEmails(normalizeEmailList(req.AdminEmails), sess.Email)
	if _, err := s.directory.Upsert(r.Context(), ArcadeEntry{
		Slug:        req.Slug,
		Name:        req.ArcadeName,
		APIURL:      res.ServiceURL,
		OwnerEmails: owners,
		ProjectID:   req.ProjectID,
		Region:      req.Region,
		ServiceName: req.ServiceName,
	}, sess.Email, isAdmin); err != nil {
		s.logger.Error("Failed to register arcade slug after deploy", "slug", req.Slug, "err", err)
		sendEvent("progress", ProgressEvent{Step: "directory", Status: "error", Message: err.Error()})
		sendEvent("error", map[string]any{"error": fmt.Sprintf("Backend deployed, but failed to register slug /%s: %v", req.Slug, err)})
		return
	}
	sendEvent("progress", ProgressEvent{Step: "directory", Status: "done", Message: fmt.Sprintf("Registered /%s", req.Slug)})

	res.Slug = req.Slug
	res.ArcadeName = req.ArcadeName
	res.PlayerURL = s.playerURL(req.Slug)
	res.AdminURL = s.adminURL(req.Slug)
	finalRes = res

	s.logger.Info("Remote GCP deploy succeeded",
		"email", sess.Email,
		"slug", res.Slug,
		"project", req.ProjectID,
		"api_url", res.ServiceURL,
		"player_url", res.PlayerURL,
		"release", res.ReleaseTag,
		"oauth_ready", res.OAuthReady,
	)
	sendEvent("complete", res)
}

func (s *Server) handleConfigureOAuth(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Sign in required"})
		return
	}
	var req struct {
		ProjectID    string `json:"project_id"`
		Region       string `json:"region"`
		ServiceName  string `json:"service_name"`
		PublicURL    string `json:"public_url"`
		OAuthJSON    string `json:"oauth_json"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}
	cid := strings.TrimSpace(req.ClientID)
	csec := strings.TrimSpace(req.ClientSecret)
	if strings.TrimSpace(req.OAuthJSON) != "" {
		parsedID, parsedSec, err := ParseOAuthClientJSON([]byte(req.OAuthJSON))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cid = parsedID
		csec = parsedSec
	}
	if cid == "" || csec == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Provide client_secret_*.json or both Client ID and Client Secret."})
		return
	}

	if err := s.provisioner.ConfigureOAuth(r.Context(), sess.AccessToken, req.ProjectID, req.Region, req.ServiceName, cid, csec, req.PublicURL); err != nil {
		s.logger.Error("Failed to configure target project OAuth secrets",
			"email", sess.Email,
			"project", req.ProjectID,
			"err", err,
		)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	s.logger.Info("Configured target project OAuth credentials",
		"email", sess.Email,
		"project", req.ProjectID,
		"service", req.ServiceName,
	)
	if sess.LastDeploy != nil && sess.LastDeploy.ProjectID == strings.ToLower(strings.TrimSpace(req.ProjectID)) {
		cp := *sess.LastDeploy
		cp.OAuthReady = true
		s.sessions.EndDeploy(sess.ID, &cp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "oauth_ready": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
