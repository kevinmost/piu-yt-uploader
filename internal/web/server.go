package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/auth"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
	"github.com/kevinmost/piu-yt-uploader/internal/jobs"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/store"
)

//go:embed static/*
var staticFS embed.FS

const (
	sessionCookieName    = "piu_yt_session"
	oauthStateCookieName = "piu_yt_oauth"
)

// Server serves the mobile-first web UI, Google OAuth flow, replay preview/upload APIs, and SSE stream.
type Server struct {
	store         *store.Store
	google        *auth.GoogleClient
	jobs          *jobs.Manager
	library       *media.Library
	obs           jobs.OBSStatusProvider
	sessionTTL    time.Duration
	secureCookies bool
	logger        *slog.Logger
	mux           *http.ServeMux
}

// NewServer builds an HTTP handler wired to the store, OAuth client, replay library, OBS status, and job manager.
func NewServer(
	st *store.Store,
	g *auth.GoogleClient,
	jm *jobs.Manager,
	lib *media.Library,
	obsStatus jobs.OBSStatusProvider,
	sessionTTL time.Duration,
	secureCookies bool,
	logger *slog.Logger,
) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		store:         st,
		google:        g,
		jobs:          jm,
		library:       lib,
		obs:           obsStatus,
		sessionTTL:    sessionTTL,
		secureCookies: secureCookies,
		logger:        logger,
		mux:           http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	sub, _ := fs.Sub(staticFS, "static")

	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbeddedFile(w, sub, "index.html", "text/html; charset=utf-8")
	})
	s.mux.HandleFunc("GET /privacy", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbeddedFile(w, sub, "privacy.html", "text/html; charset=utf-8")
	})
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(sub))))
	s.mux.HandleFunc("GET /healthz", s.handleHealth)

	// Google OAuth routes.
	s.mux.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)

	// Authenticated JSON, media preview, and SSE routes.
	// Note: intentionally no remote OBS SaveReplayBuffer endpoint — only the physical cab button saves replays.
	s.mux.HandleFunc("GET /api/me", s.handleMe)
	s.mux.HandleFunc("GET /api/replays", s.handleListReplays)
	s.mux.HandleFunc("GET /api/replays/{id}/thumb", s.handleReplayThumb)
	s.mux.HandleFunc("GET /api/replays/{id}/video", s.handleReplayVideo)
	s.mux.HandleFunc("POST /api/replays/{id}/upload", s.handleUploadReplay)
	s.mux.HandleFunc("POST /api/jobs/{id}/retry", s.handleRetryJob)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
}

func (s *Server) serveEmbeddedFile(w http.ResponseWriter, fsys fs.FS, name, contentType string) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "asset not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(raw)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"obs":              s.obs.Status(),
		"replay_dir_ready": s.library.Dir() != "",
	})
}

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	state, err := crypto.RandomToken(24)
	if err != nil {
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	verifier, err := crypto.RandomToken(32)
	if err != nil {
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    state + "." + verifier,
		Path:     "/auth/google",
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})

	http.Redirect(w, r, s.google.AuthCodeURL(state, verifier), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		http.Redirect(w, r, "/?auth_error="+errParam, http.StatusFound)
		return
	}

	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		http.Redirect(w, r, "/?auth_error=missing_code", http.StatusFound)
		return
	}

	cookie, err := r.Cookie(oauthStateCookieName)
	if err != nil {
		http.Redirect(w, r, "/?auth_error=expired_state", http.StatusFound)
		return
	}
	// Clear one-time state cookie immediately.
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    "",
		Path:     "/auth/google",
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	savedState, verifier, ok := strings.Cut(cookie.Value, ".")
	if !ok || savedState != state || verifier == "" {
		http.Redirect(w, r, "/?auth_error=invalid_state", http.StatusFound)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	tokens, err := s.google.Exchange(ctx, code, verifier)
	if err != nil {
		s.logger.Warn("Google OAuth token exchange failed", "err", err)
		http.Redirect(w, r, "/?auth_error=exchange_failed", http.StatusFound)
		return
	}

	info, err := s.google.FetchUserInfo(ctx, tokens.AccessToken)
	if err != nil {
		s.logger.Warn("Google userinfo fetch failed", "err", err)
		http.Redirect(w, r, "/?auth_error=userinfo_failed", http.StatusFound)
		return
	}

	expiry := time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	err = s.store.UpsertUser(ctx, store.User{
		GoogleSub:    info.Sub,
		Email:        info.Email,
		Name:         info.Name,
		Picture:      info.Picture,
		RefreshToken: tokens.RefreshToken,
		AccessToken:  tokens.AccessToken,
		TokenExpiry:  expiry,
	})
	if err != nil {
		s.logger.Error("Failed to save user after OAuth callback", "err", err)
		http.Redirect(w, r, "/?auth_error=store_failed", http.StatusFound)
		return
	}

	rawSession, err := s.store.CreateSession(ctx, info.Sub, s.sessionTTL)
	if err != nil {
		s.logger.Error("Failed to create session", "err", err)
		http.Redirect(w, r, "/?auth_error=session_failed", http.StatusFound)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawSession,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.sessionTTL.Seconds()),
	})

	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		_ = s.store.DeleteSession(r.Context(), cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) currentUser(r *http.Request) (store.User, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return store.User{}, false
	}
	u, err := s.store.GetUserBySession(r.Context(), cookie.Value, s.sessionTTL)
	if err != nil {
		return store.User{}, false
	}
	return u, true
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": false,
			"obs":           s.obs.Status(),
		})
		return
	}

	userJobs, err := s.store.ListJobsByUser(r.Context(), u.GoogleSub, 25)
	if err != nil {
		s.logger.Error("Failed to list jobs", "user", u.GoogleSub, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load upload history"})
		return
	}
	if userJobs == nil {
		userJobs = []store.Job{}
	}

	replays, err := s.library.List(r.Context())
	if err != nil {
		s.logger.Warn("Failed to list saved replays", "err", err)
		replays = []media.Replay{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"user": map[string]any{
			"name":            u.Name,
			"email":           u.Email,
			"picture":         u.Picture,
			"needs_reconnect": u.RefreshToken == "" && time.Now().UTC().After(u.TokenExpiry),
		},
		"obs":              s.obs.Status(),
		"replay_dir_ready": s.library.Dir() != "",
		"replays":          replays,
		"jobs":             userJobs,
	})
}

func (s *Server) handleListReplays(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentUser(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "unauthorized",
			"error":      "Please sign in with Google first.",
		})
		return
	}

	replays, err := s.library.List(r.Context())
	if err != nil {
		s.logger.Warn("Failed to list saved replays", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Could not read saved replays folder."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"replay_dir_ready": s.library.Dir() != "",
		"replays":          replays,
	})
}

func (s *Server) handleReplayThumb(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentUser(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	replay, err := s.library.Resolve(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}

	thumbPath, err := s.library.EnsureThumbnail(r.Context(), replay)
	if err != nil {
		s.logger.Debug("Thumbnail unavailable", "replay_id", replay.ID, "err", err)
		http.NotFound(w, r)
		return
	}

	// Private cache only: allow the user's phone to cache the thumbnail without allowing CDN caching.
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeFile(w, r, thumbPath)
}

func (s *Server) handleReplayVideo(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentUser(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	replay, err := s.library.Resolve(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}

	videoPath, contentType, err := s.library.EnsurePreviewVideo(r.Context(), replay)
	if err != nil {
		s.logger.Warn("Failed to prepare preview video", "replay_id", replay.ID, "err", err)
		http.Error(w, "preview unavailable", http.StatusInternalServerError)
		return
	}

	f, err := os.Open(videoPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, replay.ID, info.ModTime(), f)
}

func (s *Server) handleUploadReplay(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "unauthorized",
			"error":      "Please sign in with Google first.",
		})
		return
	}

	replay, err := s.library.Resolve(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, media.ErrReplayNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Replay is no longer available."})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to locate replay file."})
		return
	}

	job, err := s.jobs.StartUpload(r.Context(), u, replay)
	if err != nil {
		if errors.Is(err, auth.ErrReauthRequired) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "reauth_required",
				"error":      "Your Google authorization expired. Please sign in again.",
			})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error_code": "upload_start_failed",
			"error":      err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "unauthorized",
			"error":      "Please sign in with Google first.",
		})
		return
	}

	jobID := r.PathValue("id")
	job, err := s.jobs.RetryJob(r.Context(), u, jobID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload not found."})
			return
		}
		if errors.Is(err, auth.ErrReauthRequired) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "reauth_required",
				"error":      "Your Google authorization expired. Please sign in again.",
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// Prevent reverse proxies / Cloudflare buffering SSE chunks.
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsubscribe := s.jobs.Subscribe(u.GoogleSub)
	defer unsubscribe()

	// Send initial OBS status immediately.
	if b, err := jobs.MarshalEvent(jobs.Event{Type: "obs_status", Data: s.obs.Status()}); err == nil {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case ev := <-ch:
			b, err := jobs.MarshalEvent(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
