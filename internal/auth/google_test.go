package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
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
	if ScopeYouTubeUpload != "openid https://www.googleapis.com/auth/youtube.upload" {
		t.Fatalf("ScopeYouTubeUpload = %q, want openid + youtube.upload only", ScopeYouTubeUpload)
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
	if ScopeSignIn != "openid" {
		t.Fatalf("ScopeSignIn = %q, want openid", ScopeSignIn)
	}
	if got := u2.Query().Get("prompt"); got != "select_account" {
		t.Fatalf("sign-in prompt = %q, want select_account", got)
	}
}

func TestFetchUserInfoSubOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub":     "109876543210",
			"email":   "ignored@example.com",
			"name":    "Ignored Name",
			"picture": "https://example.test/p.png",
		})
	}))
	defer srv.Close()

	cl := NewGoogleClient("cid", "csec", "https://example.test/cb")
	cl.UserInfoURL = srv.URL
	cl.HTTPClient = srv.Client()

	info, err := cl.FetchUserInfo(context.Background(), "tok-123")
	if err != nil {
		t.Fatalf("FetchUserInfo: %v", err)
	}
	if info.Sub != "109876543210" {
		t.Fatalf("info.Sub = %q, want 109876543210", info.Sub)
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal UserInfo: %v", err)
	}
	if string(raw) != `{"sub":"109876543210"}` {
		t.Fatalf("UserInfo JSON = %s, want sub only", raw)
	}
}

func TestValidAccessToken(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(t.TempDir(), "auth.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	var (
		tokenMode string
		tokenHits int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits++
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

	// Missing user -> ErrNotFound
	if _, err := cl.ValidAccessToken(ctx, st, "missing-sub"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Fatalf("missing user = %v, want ErrNotFound", err)
	}

	// User without refresh token -> ErrReauthRequired
	if err := st.UpsertUser(ctx, cloudstore.User{GoogleSub: "sub-1"}); err != nil {
		t.Fatalf("UpsertUser empty: %v", err)
	}
	if _, err := cl.ValidAccessToken(ctx, st, "sub-1"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("empty refresh token = %v, want ErrReauthRequired", err)
	}

	// Valid cached token returned without hitting TokenURL
	if err := st.UpsertUser(ctx, cloudstore.User{
		GoogleSub:    "sub-1",
		RefreshToken: "refresh-1",
		AccessToken:  "cached-access",
		TokenExpiry:  time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUser cached: %v", err)
	}
	got, err := cl.ValidAccessToken(ctx, st, "sub-1")
	if err != nil || got != "cached-access" {
		t.Fatalf("cached token = (%q, %v), want cached-access", got, err)
	}
	if tokenHits != 0 {
		t.Fatalf("tokenHits = %d, want 0 for valid cached token", tokenHits)
	}

	// Expiring token triggers refresh and preserves refresh token when Google omits it
	if err := st.UpsertUser(ctx, cloudstore.User{
		GoogleSub:    "sub-1",
		RefreshToken: "refresh-1",
		AccessToken:  "old-access",
		TokenExpiry:  time.Now().UTC().Add(30 * time.Second),
	}); err != nil {
		t.Fatalf("UpsertUser expiring: %v", err)
	}
	tokenMode = "ok"
	got, err = cl.ValidAccessToken(ctx, st, "sub-1")
	if err != nil || got != "refreshed-access" {
		t.Fatalf("refreshed token = (%q, %v), want refreshed-access", got, err)
	}
	if tokenHits != 1 {
		t.Fatalf("tokenHits = %d, want 1", tokenHits)
	}
	saved, err := st.GetUser(ctx, "sub-1")
	if err != nil || saved.RefreshToken != "refresh-1" || saved.AccessToken != "refreshed-access" {
		t.Fatalf("saved refreshed user unexpected: %+v, err=%v", saved, err)
	}

	// invalid_grant clears stored tokens and returns ErrReauthRequired
	if err := st.UpsertUser(ctx, cloudstore.User{
		GoogleSub:    "sub-1",
		RefreshToken: "refresh-1",
		AccessToken:  "stale",
		TokenExpiry:  time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("UpsertUser stale: %v", err)
	}
	tokenMode = "invalid_grant"
	if _, err := cl.ValidAccessToken(ctx, st, "sub-1"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("invalid_grant = %v, want ErrReauthRequired", err)
	}
	cleared, err := st.GetUser(ctx, "sub-1")
	if err != nil {
		t.Fatalf("GetUser after clear: %v", err)
	}
	if cleared.RefreshToken != "" || cleared.AccessToken != "" || !cleared.TokenExpiry.IsZero() {
		t.Fatalf("user tokens not cleared: %+v", cleared)
	}
}

func TestValidArcadeYouTubeAccessToken(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(t.TempDir(), "auth-arcade.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	var (
		tokenMode string
		tokenHits int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits++
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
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
			"access_token": "arcade-refreshed-access",
			"expires_in":   3600,
		})
	}))
	defer srv.Close()

	cl := NewGoogleClient("cid", "csec", "https://example.test/cb")
	cl.TokenURL = srv.URL
	cl.HTTPClient = srv.Client()

	// Missing profile -> ErrReauthRequired
	if _, err := cl.ValidArcadeYouTubeAccessToken(ctx, st, "arcade-a", "sub-1"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("missing profile = %v, want ErrReauthRequired", err)
	}

	// Valid cached token on arcade-a returned without hitting TokenURL; arcade-b remains unconnected.
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arcade-a", "sub-1", "arcade-a-acc", "arcade-a-ref", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens arcade-a: %v", err)
	}
	if got, err := cl.ValidArcadeYouTubeAccessToken(ctx, st, "arcade-a", "sub-1"); err != nil || got != "arcade-a-acc" {
		t.Fatalf("cached token = (%q, %v), want arcade-a-acc", got, err)
	}
	if tokenHits != 0 {
		t.Fatalf("tokenHits = %d, want 0", tokenHits)
	}
	if _, err := cl.ValidArcadeYouTubeAccessToken(ctx, st, "arcade-b", "sub-1"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("arcade-b = %v, want ErrReauthRequired", err)
	}

	// Expiring token refreshes and preserves refresh token.
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arcade-a", "sub-1", "old-acc", "arcade-a-ref", time.Now().UTC().Add(30*time.Second)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens expiring: %v", err)
	}
	tokenMode = "ok"
	if got, err := cl.ValidArcadeYouTubeAccessToken(ctx, st, "arcade-a", "sub-1"); err != nil || got != "arcade-refreshed-access" {
		t.Fatalf("refreshed = (%q, %v), want arcade-refreshed-access", got, err)
	}
	if tokenHits != 1 {
		t.Fatalf("tokenHits = %d, want 1", tokenHits)
	}
	saved, err := st.GetArcadeProfile(ctx, "arcade-a", "sub-1")
	if err != nil || saved.YouTubeRefreshToken != "arcade-a-ref" || saved.YouTubeAccessToken != "arcade-refreshed-access" {
		t.Fatalf("saved arcade-a unexpected: (%+v, %v)", saved, err)
	}

	// invalid_grant clears only arcade-a and leaves arcade-b untouched.
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arcade-b", "sub-1", "arcade-b-acc", "arcade-b-ref", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens arcade-b: %v", err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arcade-a", "sub-1", "stale", "arcade-a-ref", time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens stale: %v", err)
	}
	tokenMode = "invalid_grant"
	if _, err := cl.ValidArcadeYouTubeAccessToken(ctx, st, "arcade-a", "sub-1"); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("invalid_grant = %v, want ErrReauthRequired", err)
	}
	clearedA, err := st.GetArcadeProfile(ctx, "arcade-a", "sub-1")
	if err != nil || clearedA.YouTubeRefreshToken != "" || clearedA.YouTubeAccessToken != "" {
		t.Fatalf("arcade-a tokens not cleared: (%+v, %v)", clearedA, err)
	}
	intactB, err := st.GetArcadeProfile(ctx, "arcade-b", "sub-1")
	if err != nil || intactB.YouTubeRefreshToken != "arcade-b-ref" || intactB.YouTubeAccessToken != "arcade-b-acc" {
		t.Fatalf("arcade-b should remain intact: (%+v, %v)", intactB, err)
	}
}
