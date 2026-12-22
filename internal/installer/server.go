package installer

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

//go:embed static/*
var staticFS embed.FS

const (
	sessionCookieName = "piu_installer_session"
	oauthScopes       = "openid email profile https://www.googleapis.com/auth/cloud-platform"
)

// Config configures the web installer server.
type Config struct {
	Version            string
	PublicBaseURL      string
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
}

// Server serves the stateless browser-based GCP installer wizard.
type Server struct {
	cfg         Config
	logger      *slog.Logger
	sessions    *SessionStore
	provisioner *Provisioner
	oauthCfg    *oauth2.Config
	httpClient  *http.Client
	mux         *http.ServeMux
	secure      bool
}

// NewServer builds an installer HTTP server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	if cfg.GitHubRepo == "" {
		cfg.GitHubRepo = defaultGitHubRepo
	}
	if cfg.DefaultRegion == "" {
		cfg.DefaultRegion = defaultRegion
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Provisioner == nil {
		cfg.Provisioner = NewProvisioner(cfg.HTTPClient, DefaultEndpoints())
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

	s := &Server{
		cfg:         cfg,
		logger:      cfg.Logger,
		sessions:    NewSessionStore(),
		provisioner: cfg.Provisioner,
		httpClient:  cfg.HTTPClient,
		mux:         http.NewServeMux(),
		secure:      strings.HasPrefix(strings.ToLower(cfg.PublicBaseURL), "https://"),
	}
	if cfg.GoogleClientID != "" && cfg.GoogleClientSecret != "" {
		s.oauthCfg = &oauth2.Config{
			ClientID:     cfg.GoogleClientID,
			ClientSecret: cfg.GoogleClientSecret,
			RedirectURL:  cfg.PublicBaseURL + "/auth/google/callback",
			Scopes:       strings.Fields(oauthScopes),
			Endpoint:     cfg.OAuthEndpoint,
		}
	}

	s.routes()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' https://*.googleusercontent.com data:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'self'; form-action 'self'")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/me", s.handleMe)
	s.mux.HandleFunc("GET /auth/google/login", s.handleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleCallback)
	s.mux.HandleFunc("POST /api/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/projects", s.handleProjects)
	s.mux.HandleFunc("GET /api/billing", s.handleBilling)
	s.mux.HandleFunc("POST /api/deploy", s.handleDeploy)
	s.mux.HandleFunc("POST /api/oauth", s.handleConfigureOAuth)

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	s.mux.Handle("GET /", http.FileServer(http.FS(sub)))
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.cfg.Version,
		"oauth_configured": s.oauthCfg != nil,
	})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": s.oauthCfg != nil,
			"default_region":   s.cfg.DefaultRegion,
			"github_repo":      s.cfg.GitHubRepo,
			"version":          s.cfg.Version,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":    true,
		"oauth_configured": s.oauthCfg != nil,
		"default_region":   s.cfg.DefaultRegion,
		"github_repo":      s.cfg.GitHubRepo,
		"version":          s.cfg.Version,
		"email":            sess.Email,
		"name":             sess.Name,
		"picture":          sess.Picture,
		"expires_at":       sess.ExpiresAt.UTC().Format(time.RFC3339),
		"deploying":        sess.Deploying,
		"last_deploy":      sess.LastDeploy,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.oauthCfg == nil {
		http.Error(w, "Installer Google OAuth credentials are not configured yet.", http.StatusServiceUnavailable)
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
		http.Error(w, "Installer Google OAuth credentials are not configured yet.", http.StatusServiceUnavailable)
		return
	}
	if errMsg := r.URL.Query().Get("error"); errMsg != "" {
		http.Redirect(w, r, "/?auth_error="+url.QueryEscape(errMsg), http.StatusFound)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	verifier, ok := s.sessions.ConsumeState(state)
	if !ok || code == "" {
		http.Redirect(w, r, "/?auth_error=invalid_state", http.StatusFound)
		return
	}

	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, s.httpClient)
	tok, err := s.oauthCfg.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		s.logger.Error("OAuth token exchange failed", "err", err)
		http.Redirect(w, r, "/?auth_error=exchange_failed", http.StatusFound)
		return
	}

	info, err := s.fetchUserInfo(r.Context(), tok.AccessToken)
	if err != nil {
		s.logger.Error("Failed to fetch Google user profile", "err", err)
		_ = RevokeGoogleToken(r.Context(), s.httpClient, s.cfg.RevokeURL, tok.AccessToken)
		http.Redirect(w, r, "/?auth_error=profile_failed", http.StatusFound)
		return
	}

	sess, err := s.sessions.CreateSession(info.Email, info.Name, info.Picture, tok.AccessToken, tok.Expiry)
	if err != nil {
		s.logger.Error("Failed to create session", "err", err)
		http.Redirect(w, r, "/?auth_error=session_failed", http.StatusFound)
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
	s.logger.Info("Installer session started", "email", info.Email)
	http.Redirect(w, r, "/", http.StatusFound)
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
	req.GitHubRepo = s.cfg.GitHubRepo
	if req.Region == "" {
		req.Region = s.cfg.DefaultRegion
	}
	if err := req.NormalizeAndValidate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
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
			"project", req.ProjectID,
			"err", err,
		)
		sendEvent("error", map[string]any{"error": err.Error()})
		return
	}
	finalRes = res
	s.logger.Info("Remote GCP deploy succeeded",
		"email", sess.Email,
		"project", req.ProjectID,
		"url", res.PublicURL,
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
