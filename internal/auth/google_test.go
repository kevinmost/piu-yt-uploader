package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

func TestAuthCodeURLWithScopes(t *testing.T) {
	cl := NewGoogleClient("cid", "csec", "https://example.test/auth/callback")

	defaultURL := cl.AuthCodeURL("state-1", "verifier-1")
	u, err := url.Parse(defaultURL)
	if err != nil {
		t.Fatalf("parse default URL: %v", err)
	}
	if got := u.Query().Get("scope"); got != ScopeYouTubeUpload {
		t.Fatalf("default scope = %q, want %q", got, ScopeYouTubeUpload)
	}
	if got := u.Query().Get("prompt"); got != "consent select_account" {
		t.Fatalf("default prompt = %q, want consent select_account", got)
	}

	signInURL := cl.AuthCodeURLWithScopes("state-2", "verifier-2", ScopeSignIn, false)
	u2, err := url.Parse(signInURL)
	if err != nil {
		t.Fatalf("parse sign-in URL: %v", err)
	}
	if got := u2.Query().Get("scope"); got != ScopeSignIn {
		t.Fatalf("sign-in scope = %q, want %q", got, ScopeSignIn)
	}
	if got := u2.Query().Get("prompt"); got != "select_account" {
		t.Fatalf("sign-in prompt = %q, want select_account", got)
	}
}

func TestValidAccessTokenScoped(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(t.TempDir(), "auth.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	var tokenMode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.FormValue("grant_type") != "refresh_token" {
			http.Error(w, "bad grant", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if tokenMode == "invalid_grant" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant",
				"error_description": "Token has been revoked",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "refreshed-access",
			"expires_in":   3600,
		})
	}))
	defer srv.Close()

	cl := NewGoogleClient("cid", "csec", "https://example.test/cb")
	cl.TokenURL = srv.URL
	cl.HTTPClient = srv.Client()

	// Missing token -> ErrReauthRequired
	if _, err := cl.ValidAccessTokenScoped(ctx, st, "sub-1", "shared"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("missing token = %v, want ErrReauthRequired", err)
	}

	// Valid cached token returned without hitting TokenURL
	if err := st.UpsertUserOAuthToken(ctx, cloudstore.UserOAuthToken{
		GoogleSub:    "sub-1",
		ScopeKey:     "shared",
		RefreshToken: "refresh-1",
		AccessToken:  "cached-access",
		TokenExpiry:  time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUserOAuthToken: %v", err)
	}
	got, err := cl.ValidAccessTokenScoped(ctx, st, "sub-1", "shared")
	if err != nil || got != "cached-access" {
		t.Fatalf("cached token = (%q, %v), want cached-access", got, err)
	}

	// Expiring token triggers refresh and preserves refresh token when Google omits it
	if err := st.UpsertUserOAuthToken(ctx, cloudstore.UserOAuthToken{
		GoogleSub:    "sub-1",
		ScopeKey:     "shared",
		RefreshToken: "refresh-1",
		AccessToken:  "old-access",
		TokenExpiry:  time.Now().UTC().Add(30 * time.Second),
	}); err != nil {
		t.Fatalf("Upsert expiring token: %v", err)
	}
	tokenMode = "ok"
	got, err = cl.ValidAccessTokenScoped(ctx, st, "sub-1", "shared")
	if err != nil || got != "refreshed-access" {
		t.Fatalf("refreshed token = (%q, %v), want refreshed-access", got, err)
	}
	saved, err := st.GetUserOAuthToken(ctx, "sub-1", "shared")
	if err != nil || saved.RefreshToken != "refresh-1" || saved.AccessToken != "refreshed-access" {
		t.Fatalf("saved refreshed token unexpected: %+v, err=%v", saved, err)
	}

	// invalid_grant clears only the targeted scopeKey
	if err := st.UpsertUserOAuthToken(ctx, cloudstore.UserOAuthToken{
		GoogleSub:    "sub-1",
		ScopeKey:     "custom",
		RefreshToken: "refresh-custom",
		AccessToken:  "access-custom",
		TokenExpiry:  time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("Upsert custom token: %v", err)
	}
	if err := st.UpsertUserOAuthToken(ctx, cloudstore.UserOAuthToken{
		GoogleSub:    "sub-1",
		ScopeKey:     "shared",
		RefreshToken: "refresh-1",
		AccessToken:  "stale",
		TokenExpiry:  time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("Upsert stale token: %v", err)
	}
	tokenMode = "invalid_grant"
	if _, err := cl.ValidAccessTokenScoped(ctx, st, "sub-1", "shared"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("invalid_grant = %v, want ErrReauthRequired", err)
	}
	cleared, _ := st.GetUserOAuthToken(ctx, "sub-1", "shared")
	if cleared.RefreshToken != "" || cleared.AccessToken != "" {
		t.Fatalf("shared token not cleared: %+v", cleared)
	}
	other, err := st.GetUserOAuthToken(ctx, "sub-1", "custom")
	if err != nil || !strings.EqualFold(other.RefreshToken, "refresh-custom") {
		t.Fatalf("custom token disturbed: %+v, err=%v", other, err)
	}
}
