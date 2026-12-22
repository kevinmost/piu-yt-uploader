package cloudserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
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
)

var validCabIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)

// CloudRunUpdater checks GitHub Releases for newer tags and updates the running Cloud Run service.
type CloudRunUpdater interface {
	CheckLatest(ctx context.Context, force bool) (string, error)
	UpdateToTag(ctx context.Context, tag string) (string, error)
}

// Config holds Cloud Run server runtime configuration.
type Config struct {
	GlobalAdmins           []string
	AllowedFrontendOrigins []string
	SigningSecret          []byte
	SessionTTL             time.Duration
	SecureCookies          bool
	ReplayMaxAge           time.Duration
	ReplayMaxFiles         int
	TitlePrefix            string
	Location               *time.Location
	IdlePollSec            int
	ActivePollSec          int
	ActiveWindow           time.Duration
	Logger                 *slog.Logger
	ServerVersion          string
	ReleaseRepo            string
	AutoUpdateSecret       string
	CloudRunUpdater        CloudRunUpdater
}

// Server is the multi-cab GCP Cloud Run control plane & web UI.
type Server struct {
	store          cloudstore.Store
	blobs          cloudstore.BlobStore
	google         *auth.GoogleClient
	cfg            Config
	mux            *http.ServeMux
	allowedOrigins map[string]struct{}
	authCodeBox    *crypto.Box
	mediaHMACKey   []byte
}

// New constructs a Cloud Run Server.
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
	if cfg.TitlePrefix == "" {
		cfg.TitlePrefix = "Cab Replay"
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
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
	cfg.GlobalAdmins = cloudstore.NormalizeEmails(cfg.GlobalAdmins)
	cfg.AllowedFrontendOrigins = normalizeAllowedOrigins(cfg.AllowedFrontendOrigins)

	allowedMap := make(map[string]struct{}, len(cfg.AllowedFrontendOrigins))
	for _, o := range cfg.AllowedFrontendOrigins {
		allowedMap[o] = struct{}{}
	}

	s := &Server{
		store:          st,
		blobs:          blobs,
		google:         g,
		cfg:            cfg,
		mux:            http.NewServeMux(),
		allowedOrigins: allowedMap,
	}
	if err := s.initFederationKeys(); err != nil {
		panic("init federation keys: " + err.Error())
	}
	s.registerRoutes()
	return s
}

func (s *Server) desiredDaemonVersion() string {
	if updater.IsValidTag(s.cfg.ServerVersion) {
		return s.cfg.ServerVersion
	}
	return ""
}

func (s *Server) oauthConfigured() bool {
	return s.google != nil &&
		strings.TrimSpace(s.google.ClientID) != "" &&
		strings.TrimSpace(s.google.ClientSecret) != ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.applyCORS(w, r) {
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	sub := webui.FS()

	// Public pages & assets.
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbedded(w, sub, "index.html", "text/html; charset=utf-8")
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
		})
	})

	// Google OAuth routes.
	s.mux.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)
	s.mux.HandleFunc("POST /api/auth/exchange", s.handleAuthExchange)

	// Player APIs (session authenticated + per-cab allowlist enforced).
	s.mux.HandleFunc("GET /api/me", s.handleMe)
	s.mux.HandleFunc("GET /api/cabs/{cabId}/replays", s.handleCabReplays)
	s.mux.HandleFunc("GET /api/cabs/{cabId}/replays/{replayId}/thumb", s.handleReplayThumb)
	s.mux.HandleFunc("GET /api/cabs/{cabId}/replays/{replayId}/timelapse", s.handleReplayTimelapse)
	s.mux.HandleFunc("POST /api/cabs/{cabId}/replays/{replayId}/upload", s.handleUploadReplay)
	s.mux.HandleFunc("POST /api/cabs/{cabId}/trigger-save", s.handleTriggerSave)
	s.mux.HandleFunc("GET /api/commands/{cmdId}", s.handleGetCommand)
	s.mux.HandleFunc("POST /api/jobs/{jobId}/retry", s.handleRetryJob)

	// Admin APIs (global admin or cab admin).
	s.mux.HandleFunc("GET /api/admin/overview", s.handleAdminOverview)
	s.mux.HandleFunc("GET /api/admin/version", s.handleAdminVersion)
	s.mux.HandleFunc("POST /api/admin/server-update", s.handleAdminServerUpdate)
	s.mux.HandleFunc("POST /api/admin/cabs", s.handleAdminCreateCab)
	s.mux.HandleFunc("PUT /api/admin/cabs/{cabId}", s.handleAdminUpdateCab)
	s.mux.HandleFunc("DELETE /api/admin/cabs/{cabId}", s.handleAdminDeleteCab)
	s.mux.HandleFunc("POST /api/admin/cabs/{cabId}/rotate-token", s.handleAdminRotateToken)

	// Internal scheduled auto-update endpoint (Cloud Scheduler bearer secret).
	s.mux.HandleFunc("POST /internal/auto-update", s.handleInternalAutoUpdate)

	// Outbound Cab Daemon APIs (authenticated via per-cab Bearer token).
	s.mux.HandleFunc("POST /daemon/v1/heartbeat", s.handleDaemonHeartbeat)
	s.mux.HandleFunc("POST /daemon/v1/replays/{replayId}", s.handleDaemonUploadReplayMeta)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/claim", s.handleDaemonClaimJob)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/progress", s.handleDaemonJobProgress)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}/result", s.handleDaemonCommandResult)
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

func (s *Server) isGlobalAdmin(email string) bool {
	target := strings.ToLower(strings.TrimSpace(email))
	for _, a := range s.cfg.GlobalAdmins {
		if a == target {
			return true
		}
	}
	return false
}

// --- Google OAuth ---

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured yet. Finish the deploy script OAuth setup or set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET.",
		})
		return
	}
	state, err := crypto.RandomToken(24)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth state token", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	verifier, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth PKCE verifier", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	returnTo := s.validateReturnTo(r.URL.Query().Get("return_to"))
	cookieVal, err := encodeOAuthCookie(oauthCookiePayload{
		State:    state,
		Verifier: verifier,
		ReturnTo: returnTo,
	})
	if err != nil {
		s.cfg.Logger.Error("Failed to encode OAuth state cookie", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    cookieVal,
		Path:     "/auth/google",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
	http.Redirect(w, r, s.google.AuthCodeURL(state, verifier), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured yet. Finish the deploy script OAuth setup or set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET.",
		})
		return
	}

	var (
		saved    oauthCookiePayload
		hasState bool
	)
	if cookie, err := r.Cookie(oauthStateCookieName); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name:     oauthStateCookieName,
			Value:    "",
			Path:     "/auth/google",
			HttpOnly: true,
			Secure:   s.cfg.SecureCookies,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
		if decoded, decErr := decodeOAuthCookie(cookie.Value); decErr == nil {
			saved = decoded
			hasState = true
		}
	}
	returnTo := s.validateReturnTo(saved.ReturnTo)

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
		s.cfg.Logger.Warn("OAuth callback missing or unreadable state cookie")
		s.redirectAuthError(w, r, returnTo, "expired_state")
		return
	}
	if saved.State == "" || saved.State != state || saved.Verifier == "" {
		s.cfg.Logger.Warn("OAuth callback state mismatch")
		s.redirectAuthError(w, r, returnTo, "invalid_state")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	tokens, err := s.google.Exchange(ctx, code, saved.Verifier)
	if err != nil {
		s.cfg.Logger.Warn("OAuth token exchange failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "exchange_failed")
		return
	}
	info, err := s.google.FetchUserInfo(ctx, tokens.AccessToken)
	if err != nil {
		s.cfg.Logger.Warn("OAuth userinfo failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "userinfo_failed")
		return
	}

	userEmail := strings.ToLower(strings.TrimSpace(info.Email))
	expiry := time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	err = s.store.UpsertUser(ctx, cloudstore.User{
		GoogleSub:    info.Sub,
		Email:        userEmail,
		Name:         info.Name,
		Picture:      info.Picture,
		RefreshToken: tokens.RefreshToken,
		AccessToken:  tokens.AccessToken,
		TokenExpiry:  expiry,
	})
	if err != nil {
		s.cfg.Logger.Error("Failed to upsert user", "user", userEmail, "err", err)
		s.redirectAuthError(w, r, returnTo, "store_failed")
		return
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
	if returnTo != "" {
		authCode, err := s.encryptAuthCode(rawSession, normalizeOrigin(returnTo), time.Now())
		if err != nil {
			s.cfg.Logger.Error("Failed to encrypt auth code", "user", userEmail, "err", err)
			s.redirectAuthError(w, r, returnTo, "session_failed")
			return
		}
		target, err := url.Parse(returnTo)
		if err == nil {
			target.Fragment = "auth_code=" + authCode
			http.Redirect(w, r, target.String(), http.StatusFound)
			return
		}
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

func sessionTokenFromRequest(r *http.Request) string {
	if hdr := r.Header.Get("Authorization"); hdr != "" {
		if tok, ok := strings.CutPrefix(hdr, "Bearer "); ok {
			if tok = strings.TrimSpace(tok); tok != "" {
				return tok
			}
		}
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if tok := sessionTokenFromRequest(r); tok != "" {
		if delErr := s.store.DeleteSession(r.Context(), tok); delErr != nil {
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
	tok := sessionTokenFromRequest(r)
	if tok == "" {
		return cloudstore.User{}, false
	}
	u, err := s.store.GetUserBySession(r.Context(), tok, s.cfg.SessionTTL)
	if err != nil {
		return cloudstore.User{}, false
	}
	return u, true
}

// --- Player APIs ---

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

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": s.oauthConfigured(),
		})
		return
	}

	allCabs, err := s.store.ListCabs(r.Context())
	if err != nil {
		s.cfg.Logger.Error("ListCabs failed", "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs"})
		return
	}

	now := time.Now().UTC()
	var myCabs []cabView
	hasAdmin := s.isGlobalAdmin(u.Email)
	for _, c := range allCabs {
		if !c.CanAccess(u.Email, s.cfg.GlobalAdmins) {
			continue
		}
		canAdmin := c.CanAdmin(u.Email, s.cfg.GlobalAdmins)
		if canAdmin {
			hasAdmin = true
		}
		myCabs = append(myCabs, cabView{
			ID:                 c.ID,
			Name:               c.Name,
			Online:             c.Online(now),
			OBSConnected:       c.OBSConnected,
			ReplayBufferActive: c.ReplayBufferActive,
			LastSeenAt:         c.LastSeenAt,
			CanTrigger:         c.CanTrigger(u.Email, s.cfg.GlobalAdmins),
			CanAdmin:           canAdmin,
		})
	}
	if myCabs == nil {
		myCabs = []cabView{}
	}

	userJobs, err := s.store.ListJobsByUser(r.Context(), u.GoogleSub, 25)
	if err != nil {
		s.cfg.Logger.Error("ListJobsByUser failed", "user", u.Email, "err", err)
		userJobs = []cloudstore.Job{}
	}
	if userJobs == nil {
		userJobs = []cloudstore.Job{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":    true,
		"oauth_configured": s.oauthConfigured(),
		"user": map[string]any{
			"name":            u.Name,
			"email":           u.Email,
			"picture":         u.Picture,
			"is_admin":        hasAdmin,
			"is_global_admin": s.isGlobalAdmin(u.Email),
			"needs_reconnect": u.RefreshToken == "" && now.After(u.TokenExpiry),
		},
		"cabs": myCabs,
		"jobs": userJobs,
	})
}

func (s *Server) authorizeCab(r *http.Request, requireTrigger bool) (cloudstore.User, cloudstore.Cab, int, string) {
	u, ok := s.currentUser(r)
	if !ok {
		return cloudstore.User{}, cloudstore.Cab{}, http.StatusUnauthorized, "Please sign in with Google first."
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return u, cloudstore.Cab{}, http.StatusNotFound, "Cab not found."
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during authorization", "cab_id", cabID, "user", u.Email, "err", err)
		return u, cloudstore.Cab{}, http.StatusInternalServerError, "Failed to load cab."
	}
	if requireTrigger {
		if !cab.CanTrigger(u.Email, s.cfg.GlobalAdmins) {
			return u, cab, http.StatusForbidden, "Your account is not on this cab's trigger allowlist."
		}
	} else if !cab.CanAccess(u.Email, s.cfg.GlobalAdmins) {
		return u, cab, http.StatusForbidden, "Your account is not on this cab's allowlist."
	}
	return u, cab, http.StatusOK, ""
}

func (s *Server) handleCabReplays(w http.ResponseWriter, r *http.Request) {
	u, cab, code, msg := s.authorizeCab(r, false)
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "cab_id", cab.ID, "user", u.Email, "err", err)
	}

	replays, err := s.store.ListReplaysByCab(r.Context(), cab.ID, s.cfg.ReplayMaxAge, s.cfg.ReplayMaxFiles)
	if err != nil {
		s.cfg.Logger.Error("ListReplaysByCab failed", "cab_id", cab.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load replays"})
		return
	}

	now := time.Now().UTC()
	views := make([]replayView, 0, len(replays))
	for _, m := range replays {
		v := replayView{ReplayMeta: m}
		if m.HasThumb {
			v.ThumbURL = s.signMediaURL("thumb", cab.ID, m.ID, now)
		}
		if m.HasTimelapse {
			v.TimelapseURL = s.signMediaURL("timelapse", cab.ID, m.ID, now)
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
			CanTrigger:         cab.CanTrigger(u.Email, s.cfg.GlobalAdmins),
			CanAdmin:           cab.CanAdmin(u.Email, s.cfg.GlobalAdmins),
		},
		"replays": views,
	})
}

func (s *Server) authorizeMedia(r *http.Request, kind string) (string, int, string) {
	cabID := r.PathValue("cabId")
	replayID := r.PathValue("replayId")
	q := r.URL.Query()
	if s.verifyMediaSignature(kind, cabID, replayID, q.Get("exp"), q.Get("sig"), time.Now()) {
		return cabID, http.StatusOK, ""
	}
	_, cab, code, msg := s.authorizeCab(r, false)
	if code != http.StatusOK {
		return "", code, msg
	}
	return cab.ID, http.StatusOK, ""
}

func (s *Server) handleReplayThumb(w http.ResponseWriter, r *http.Request) {
	cabID, code, msg := s.authorizeMedia(r, "thumb")
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	meta, err := s.store.GetReplay(r.Context(), cabID, r.PathValue("replayId"))
	if err != nil || !meta.HasThumb || meta.ThumbBlobKey == "" {
		http.NotFound(w, r)
		return
	}
	s.serveBlob(w, r, meta.ThumbBlobKey, "image/jpeg", meta.RecordedAt)
}

func (s *Server) handleReplayTimelapse(w http.ResponseWriter, r *http.Request) {
	cabID, code, msg := s.authorizeMedia(r, "timelapse")
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	meta, err := s.store.GetReplay(r.Context(), cabID, r.PathValue("replayId"))
	if err != nil || !meta.HasTimelapse || meta.PreviewBlobKey == "" {
		http.NotFound(w, r)
		return
	}
	s.serveBlob(w, r, meta.PreviewBlobKey, "video/mp4", meta.RecordedAt)
}

func (s *Server) serveBlob(w http.ResponseWriter, r *http.Request, key, fallbackCT string, modTime time.Time) {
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
	// Small time-lapse MP4s (~1 MB) / thumbnails (~30 KB) buffered cleanly so iOS Safari Range requests work over GCS.
	buf, err := io.ReadAll(io.LimitReader(rc, maxMultipartBytes))
	if err != nil {
		s.cfg.Logger.Error("Failed to read preview blob", "key", key, "err", err)
		http.Error(w, "failed to read preview", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, key, modTime, bytes.NewReader(buf))
}

func (s *Server) handleUploadReplay(w http.ResponseWriter, r *http.Request) {
	u, cab, code, msg := s.authorizeCab(r, false)
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}

	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	if _, err := s.google.ValidAccessTokenCloud(r.Context(), s.store, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate Google token for upload", "cab_id", cab.ID, "user", u.Email, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "reauth_required",
				"error":      "Your Google authorization expired. Please sign in again.",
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
			s.cfg.Logger.Error("GetReplay failed", "cab_id", cab.ID, "replay_id", replayID, "user", u.Email, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Replay not found."})
		return
	}

	recordedAt := meta.RecordedAt
	if recordedAt.IsZero() {
		recordedAt = time.Now()
	}
	title := fmt.Sprintf("%s — %s", s.cfg.TitlePrefix, recordedAt.In(s.cfg.Location).Format("2006-01-02 3:04 PM"))

	now := time.Now().UTC()
	job := cloudstore.Job{
		ID:           uuid.NewString(),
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
		s.cfg.Logger.Error("CreateJob failed", "cab_id", cab.ID, "job_id", job.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue upload"})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "cab_id", cab.ID, "job_id", job.ID, "user", u.Email, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleTriggerSave(w http.ResponseWriter, r *http.Request) {
	u, cab, code, msg := s.authorizeCab(r, true)
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}

	now := time.Now().UTC()
	if !cab.Online(now) {
		s.cfg.Logger.Warn("Trigger save rejected: cab offline", "cab_id", cab.ID, "user", u.Email)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !cab.OBSConnected || !cab.ReplayBufferActive {
		s.cfg.Logger.Warn("Trigger save rejected: OBS replay buffer inactive", "cab_id", cab.ID, "user", u.Email, "obs_connected", cab.OBSConnected, "replay_buffer_active", cab.ReplayBufferActive)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS Replay Buffer is not active on this cab."})
		return
	}

	cmd := cloudstore.Command{
		ID:          uuid.NewString(),
		CabID:       cab.ID,
		Type:        "save_replay",
		RequestedBy: u.Email,
		Status:      cloudstore.CommandPending,
		CreatedAt:   now,
		UpdatedAt:   now,
		ExpiresAt:   now.Add(60 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue save command"})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", u.Email, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": cmd})
}

func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cmd, err := s.store.GetCommand(r.Context(), r.PathValue("cmdId"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found"})
		return
	}
	cab, err := s.store.GetCab(r.Context(), cmd.CabID)
	if err != nil || !cab.CanTrigger(u.Email, s.cfg.GlobalAdmins) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Forbidden"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil || job.UserSub != u.GoogleSub {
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
	if _, err := s.google.ValidAccessTokenCloud(r.Context(), s.store, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate Google token for retry", "cab_id", job.CabID, "job_id", job.ID, "user", u.Email, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "reauth_required",
				"error":      "Your Google authorization expired. Please sign in again.",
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
		s.cfg.Logger.Error("UpdateJob failed during retry", "cab_id", job.CabID, "job_id", job.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to retry job"})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), job.CabID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed during retry", "cab_id", job.CabID, "job_id", job.ID, "user", u.Email, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

// --- Admin APIs ---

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

func nonNilEmails(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	allCabs, err := s.store.ListCabs(r.Context())
	if err != nil {
		s.cfg.Logger.Error("ListCabs failed in admin overview", "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs"})
		return
	}

	isGlobal := s.isGlobalAdmin(u.Email)
	now := time.Now().UTC()
	activeUntil := now.Add(s.cfg.ActiveWindow)

	var adminCabs []adminCabView
	for _, c := range allCabs {
		if !isGlobal && !c.CanAdmin(u.Email, s.cfg.GlobalAdmins) {
			continue
		}
		if err := s.store.TouchCabActivity(r.Context(), c.ID, activeUntil); err != nil {
			s.cfg.Logger.Warn("TouchCabActivity failed in admin overview", "cab_id", c.ID, "user", u.Email, "err", err)
		}
		replays, err := s.store.ListReplaysByCab(r.Context(), c.ID, s.cfg.ReplayMaxAge, s.cfg.ReplayMaxFiles)
		if err != nil {
			s.cfg.Logger.Warn("ListReplaysByCab failed in admin overview", "cab_id", c.ID, "user", u.Email, "err", err)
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
			CanDelete:          isGlobal,
		})
	}
	if !isGlobal && len(adminCabs) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required"})
		return
	}
	if adminCabs == nil {
		adminCabs = []adminCabView{}
	}

	recentUsers, err := s.store.ListRecentUsers(r.Context(), 50)
	if err != nil {
		s.cfg.Logger.Warn("ListRecentUsers failed in admin overview", "user", u.Email, "err", err)
	}
	if recentUsers == nil {
		recentUsers = []cloudstore.User{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"is_global_admin":        isGlobal,
		"server_version":         s.cfg.ServerVersion,
		"desired_daemon_version": s.desiredDaemonVersion(),
		"release_repo":           s.cfg.ReleaseRepo,
		"can_self_update":        isGlobal && s.cfg.CloudRunUpdater != nil,
		"cabs":                   adminCabs,
		"recent_users":           recentUsers,
	})
}

func (s *Server) isAnyAdmin(ctx context.Context, email string) (bool, bool, error) {
	if s.isGlobalAdmin(email) {
		return true, true, nil
	}
	cabs, err := s.store.ListCabs(ctx)
	if err != nil {
		return false, false, err
	}
	for _, c := range cabs {
		if c.CanAdmin(email, s.cfg.GlobalAdmins) {
			return true, false, nil
		}
	}
	return false, false, nil
}

func (s *Server) handleAdminVersion(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	isAdm, isGlobal, err := s.isAnyAdmin(r.Context(), u.Email)
	if err != nil {
		s.cfg.Logger.Error("Failed to check admin role for version check", "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check permissions"})
		return
	}
	if !isAdm {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required"})
		return
	}

	force := r.URL.Query().Get("force") == "1" || strings.EqualFold(r.URL.Query().Get("force"), "true")
	var (
		latest   string
		checkErr string
	)
	if s.cfg.CloudRunUpdater != nil {
		tag, err := s.cfg.CloudRunUpdater.CheckLatest(r.Context(), force)
		if err != nil {
			checkErr = err.Error()
			s.cfg.Logger.Warn("Failed to check latest GitHub release tag", "user", u.Email, "err", err)
		} else {
			latest = tag
		}
	} else {
		gh := &updater.Updater{Repo: s.cfg.ReleaseRepo}
		tag, err := gh.FetchLatestTag(r.Context())
		if err != nil {
			checkErr = err.Error()
			s.cfg.Logger.Warn("Failed to check latest GitHub release tag", "user", u.Email, "err", err)
		} else {
			latest = tag
		}
	}

	updateAvailable := updater.IsValidTag(latest) && latest != s.cfg.ServerVersion
	writeJSON(w, http.StatusOK, map[string]any{
		"server_version":         s.cfg.ServerVersion,
		"desired_daemon_version": s.desiredDaemonVersion(),
		"latest_version":        latest,
		"update_available":      updateAvailable,
		"can_self_update":       isGlobal && s.cfg.CloudRunUpdater != nil,
		"release_repo":          s.cfg.ReleaseRepo,
		"check_error":           checkErr,
	})
}

func (s *Server) handleAdminServerUpdate(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isGlobalAdmin(u.Email) {
		s.cfg.Logger.Warn("Non-global admin attempted server update", "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Global admin access required"})
		return
	}
	if s.cfg.CloudRunUpdater == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "Cloud Run self-update is not configured in this environment"})
		return
	}

	var req struct {
		Tag string `json:"tag"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}

	target := strings.TrimSpace(req.Tag)
	if target == "" {
		latest, err := s.cfg.CloudRunUpdater.CheckLatest(r.Context(), true)
		if err != nil {
			s.cfg.Logger.Error("Failed to fetch latest tag for admin server update", "user", u.Email, "err", err)
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Failed to fetch latest GitHub release: " + err.Error()})
			return
		}
		target = latest
	}
	if !updater.IsValidTag(target) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid release tag %q", target)})
		return
	}
	if target == s.cfg.ServerVersion {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"updated":      false,
			"from_version": s.cfg.ServerVersion,
			"to_version":   target,
		})
		return
	}

	image, err := s.cfg.CloudRunUpdater.UpdateToTag(r.Context(), target)
	if err != nil {
		s.cfg.Logger.Error("Admin server update failed", "user", u.Email, "target_tag", target, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Failed to update Cloud Run service: " + err.Error()})
		return
	}
	s.cfg.Logger.Info("Admin triggered Cloud Run server update", "user", u.Email, "from_version", s.cfg.ServerVersion, "to_version", target, "image", image)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"updated":      true,
		"from_version": s.cfg.ServerVersion,
		"to_version":   target,
		"image":        image,
	})
}

func (s *Server) handleInternalAutoUpdate(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AutoUpdateSecret == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AUTO_UPDATE_SECRET is not configured"})
		return
	}
	hdr := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(hdr, "Bearer ")
	tok = strings.TrimSpace(tok)
	if !ok || subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.AutoUpdateSecret)) != 1 {
		s.cfg.Logger.Warn("Unauthorized /internal/auto-update request")
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if s.cfg.CloudRunUpdater == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "Cloud Run self-update is not configured"})
		return
	}

	latest, err := s.cfg.CloudRunUpdater.CheckLatest(r.Context(), true)
	if err != nil {
		s.cfg.Logger.Error("Scheduled auto-update failed to check latest release", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Failed to check latest release: " + err.Error()})
		return
	}
	if !updater.IsValidTag(latest) || latest == s.cfg.ServerVersion {
		s.cfg.Logger.Info("Scheduled auto-update check: already up to date", "version", s.cfg.ServerVersion, "latest_version", latest)
		writeJSON(w, http.StatusOK, map[string]any{
			"updated":        false,
			"version":        s.cfg.ServerVersion,
			"latest_version": latest,
		})
		return
	}

	image, err := s.cfg.CloudRunUpdater.UpdateToTag(r.Context(), latest)
	if err != nil {
		s.cfg.Logger.Error("Scheduled auto-update failed to patch Cloud Run", "from_version", s.cfg.ServerVersion, "to_version", latest, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Failed to update Cloud Run: " + err.Error()})
		return
	}
	s.cfg.Logger.Info("Scheduled auto-update rolling Cloud Run to new tag", "from_version", s.cfg.ServerVersion, "to_version", latest, "image", image)
	writeJSON(w, http.StatusOK, map[string]any{
		"updated":      true,
		"from_version": s.cfg.ServerVersion,
		"to_version":   latest,
		"image":        image,
	})
}

func (s *Server) handleAdminCreateCab(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok || !s.isGlobalAdmin(u.Email) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Global admin access required"})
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
		s.cfg.Logger.Warn("Invalid JSON in create cab", "user", u.Email, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}
	req.ID = strings.ToLower(strings.TrimSpace(req.ID))
	req.Name = strings.TrimSpace(req.Name)
	if !validCabIDRe.MatchString(req.ID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab ID must be 2–49 lowercase letters, numbers, or hyphens (e.g. club-cab-1)"})
		return
	}
	if req.Name == "" {
		req.Name = req.ID
	}
	if _, err := s.store.GetCab(r.Context(), req.ID); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A cab with that ID already exists"})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate cab token", "cab_id", req.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate cab token"})
		return
	}

	cab := cloudstore.Cab{
		ID:             req.ID,
		Name:           req.Name,
		DaemonTokenHash: crypto.HashToken(rawToken),
		AllowedEmails:   cloudstore.NormalizeEmails(req.AllowedEmails),
		TriggerEmails:   cloudstore.NormalizeEmails(req.TriggerEmails),
		AdminEmails:     cloudstore.NormalizeEmails(append(req.AdminEmails, u.Email)),
	}
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on create", "cab_id", cab.ID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save cab"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"cab":       cab,
		"cab_token": rawToken, // Shown once!
	})
}

func (s *Server) handleAdminUpdateCab(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found"})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on update", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab"})
		return
	}
	if !cab.CanAdmin(u.Email, s.cfg.GlobalAdmins) {
		s.cfg.Logger.Warn("Unauthorized cab update attempt", "cab_id", cabID, "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required for this cab"})
		return
	}

	var req struct {
		Name          string   `json:"name"`
		AllowedEmails []string `json:"allowed_emails"`
		TriggerEmails []string `json:"trigger_emails"`
		AdminEmails   []string `json:"admin_emails"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in update cab", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}
	if strings.TrimSpace(req.Name) != "" {
		cab.Name = strings.TrimSpace(req.Name)
	}
	cab.AllowedEmails = cloudstore.NormalizeEmails(req.AllowedEmails)
	cab.TriggerEmails = cloudstore.NormalizeEmails(req.TriggerEmails)
	cab.AdminEmails = cloudstore.NormalizeEmails(req.AdminEmails)

	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on update", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update cab"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab": cab})
}

func (s *Server) handleAdminDeleteCab(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cabID := r.PathValue("cabId")
	if !s.isGlobalAdmin(u.Email) {
		s.cfg.Logger.Warn("Non-global admin attempted to delete cab", "cab_id", cabID, "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Global admin access required"})
		return
	}
	err := s.store.DeleteCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found"})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("DeleteCab failed", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete cab"})
		return
	}
	s.cfg.Logger.Info("Deleted cab", "cab_id", cabID, "user", u.Email)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRotateToken(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found"})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on rotate token", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab"})
		return
	}
	if !cab.CanAdmin(u.Email, s.cfg.GlobalAdmins) {
		s.cfg.Logger.Warn("Unauthorized cab token rotation attempt", "cab_id", cabID, "user", u.Email)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required"})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate rotated cab token", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate token"})
		return
	}
	cab.DaemonTokenHash = crypto.HashToken(rawToken)
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on rotate token", "cab_id", cabID, "user", u.Email, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to rotate token"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab_token": rawToken})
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
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token"})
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
		"desired_version":  s.desiredDaemonVersion(),
		"release_repo":     s.cfg.ReleaseRepo,
		"pending_jobs":     pendingJobs,
		"pending_commands": pendingCmds,
	})
}

func (s *Server) handleDaemonUploadReplayMeta(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token"})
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

	replayID := strings.TrimSpace(r.PathValue("replayId"))
	if replayID == "" || strings.ContainsAny(replayID, "/\\.") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid replay ID"})
		return
	}

	var meta cloudstore.ReplayMeta
	if err := json.Unmarshal([]byte(r.FormValue("meta")), &meta); err != nil {
		s.cfg.Logger.Warn("Daemon replay upload invalid metadata JSON", "cab_id", cab.ID, "replay_id", replayID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid replay metadata JSON"})
		return
	}
	meta.ID = replayID
	meta.CabID = cab.ID
	if meta.RecordedAt.IsZero() {
		meta.RecordedAt = time.Now().UTC()
	}

	if thumbFile, _, err := r.FormFile("thumb"); err == nil {
		key := fmt.Sprintf("cabs/%s/thumbs/%s.jpg", cab.ID, replayID)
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
		key := fmt.Sprintf("cabs/%s/timelapses/%s.mp4", cab.ID, replayID)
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
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save replay metadata"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"replay": meta})
}

func (s *Server) handleDaemonClaimJob(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token"})
		return
	}

	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon claim", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found"})
		return
	}
	if job.Status != cloudstore.JobStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Job is not queued"})
		return
	}

	// Mint a short-lived (1-hour) YouTube access token on GCP; refresh token & client secret NEVER leave GCP.
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet"})
		return
	}
	accessToken, err := s.google.ValidAccessTokenCloud(r.Context(), s.store, job.UserSub)
	if err != nil {
		s.cfg.Logger.Warn("Failed to mint YouTube access token for daemon claim", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		job.Status = cloudstore.JobStatusFailed
		if errors.Is(err, auth.ErrReauthRequired) {
			job.ErrorCode = "reauth_required"
			job.ErrorMessage = "Your Google sign-in expired or was revoked. Sign in again and tap Retry."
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
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim job"})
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
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token"})
		return
	}
	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon progress", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found"})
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
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in daemon job progress", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON"})
		return
	}

	if req.Status != "" {
		job.Status = req.Status
	}
	job.StatusDetail = req.StatusDetail
	job.BytesUploaded = req.BytesUploaded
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
	job.ErrorCode = req.ErrorCode
	job.ErrorMessage = req.ErrorMessage

	if job.Status == cloudstore.JobStatusFailed {
		s.cfg.Logger.Warn("Upload job reported failed by cab daemon", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "error_code", job.ErrorCode, "error_message", job.ErrorMessage)
	}

	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon progress", "cab_id", cab.ID, "job_id", job.ID, "user", job.UserEmail, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update job"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonCommandResult(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token"})
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if err != nil || cmd.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmdID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found"})
		return
	}
	var req struct {
		Status         cloudstore.CommandStatus `json:"status"`
		ResultReplayID string                   `json:"result_replay_id"`
		ErrorMessage   string                   `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", cmd.RequestedBy, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON"})
		return
	}
	cmd.Status = req.Status
	cmd.ResultReplayID = req.ResultReplayID
	cmd.ErrorMessage = req.ErrorMessage
	if cmd.Status == cloudstore.CommandFailed {
		s.cfg.Logger.Warn("Cab command reported failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", cmd.RequestedBy, "error_message", cmd.ErrorMessage)
	}
	if err := s.store.UpdateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("UpdateCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "user", cmd.RequestedBy, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update command"})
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
