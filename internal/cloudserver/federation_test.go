package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

type fedTestHarness struct {
	t         *testing.T
	srv       *Server
	httpSrv   *httptest.Server
	store     *cloudstore.SQLiteStore
	blobs     cloudstore.BlobStore
	googleSrv *httptest.Server
}

func newFedTestHarness(t *testing.T, allowedOrigins []string) *fedTestHarness {
	t.Helper()
	dir := t.TempDir()

	googleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			users := map[string]map[string]any{
				"Bearer tok-alice": {"sub": "sub-alice", "email": "alice@example.com", "name": "Alice"},
				"Bearer tok-admin": {"sub": "sub-admin", "email": "admin@example.com", "name": "Admin"},
			}
			u, ok := users[r.Header.Get("Authorization")]
			if !ok {
				http.Error(w, "unknown token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(googleSrv.Close)

	key, err := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   googleSrv.Client(),
		AuthURL:      googleSrv.URL + "/auth",
		TokenURL:     googleSrv.URL + "/token",
		UserInfoURL:  googleSrv.URL + "/userinfo",
	}

	srv := New(st, blobs, googleClient, Config{
		GlobalAdmins:           []string{"admin@example.com"},
		AllowedFrontendOrigins: allowedOrigins,
		SessionTTL:             24 * time.Hour,
		ReplayMaxAge:           48 * time.Hour,
	})
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)

	return &fedTestHarness{
		t:         t,
		srv:       srv,
		httpSrv:   httpSrv,
		store:     st,
		blobs:     blobs,
		googleSrv: googleSrv,
	}
}

func TestDefaultsAndCookieNames(t *testing.T) {
	h := newFedTestHarness(t, nil)
	if sessionCookieName != "stream_cab_session" {
		t.Fatalf("sessionCookieName = %q, want stream_cab_session", sessionCookieName)
	}
	if oauthStateCookieName != "stream_cab_oauth" {
		t.Fatalf("oauthStateCookieName = %q, want stream_cab_oauth", oauthStateCookieName)
	}
	if h.srv.cfg.TitlePrefix != "Cab Replay" {
		t.Fatalf("TitlePrefix = %q, want Cab Replay", h.srv.cfg.TitlePrefix)
	}
	if h.srv.cfg.ReleaseRepo != "kevinmost/stream-cab" {
		t.Fatalf("ReleaseRepo = %q, want kevinmost/stream-cab", h.srv.cfg.ReleaseRepo)
	}
	if len(h.srv.cfg.SigningSecret) != 32 {
		t.Fatalf("expected auto-generated 32-byte SigningSecret, got %d bytes", len(h.srv.cfg.SigningSecret))
	}
}

func TestCORSPreflightAndHeaders(t *testing.T) {
	h := newFedTestHarness(t, []string{"https://play.example.org/", "http://localhost:8080"})

	// Allowed origin preflight (with uppercase scheme/host normalization).
	req, _ := http.NewRequest(http.MethodOptions, h.httpSrv.URL+"/api/me", nil)
	req.Header.Set("Origin", "https://PLAY.EXAMPLE.ORG")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("OPTIONS allowed origin: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://play.example.org" {
		t.Fatalf("ACAO = %q, want https://play.example.org", got)
	}
	if got := resp.Header.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Fatalf("Vary = %q, want Origin", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Methods"); got != "GET, POST, PUT, DELETE, OPTIONS" {
		t.Fatalf("ACAM = %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Headers"); got != "Authorization, Content-Type" {
		t.Fatalf("ACAH = %q", got)
	}
	if got := resp.Header.Get("Access-Control-Max-Age"); got != "86400" {
		t.Fatalf("ACMA = %q", got)
	}

	// Allowed origin GET.
	getReq, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL+"/healthz", nil)
	getReq.Header.Set("Origin", "http://localhost:8080")
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET allowed origin: %v", err)
	}
	_ = getResp.Body.Close()
	if got := getResp.Header.Get("Access-Control-Allow-Origin"); got != "http://localhost:8080" {
		t.Fatalf("GET ACAO = %q, want http://localhost:8080", got)
	}

	// Disallowed origin never emits ACAO or *.
	badReq, _ := http.NewRequest(http.MethodOptions, h.httpSrv.URL+"/api/me", nil)
	badReq.Header.Set("Origin", "https://evil.example.net")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("OPTIONS disallowed origin: %v", err)
	}
	_ = badResp.Body.Close()
	if got := badResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin ACAO = %q, want empty", got)
	}
}

func TestReturnToValidation(t *testing.T) {
	h := newFedTestHarness(t, []string{"https://play.example.org"})

	cases := []struct {
		in   string
		want string
	}{
		{"https://play.example.org/my-arcade", "https://play.example.org/my-arcade"},
		{"https://play.example.org/my-arcade?foo=1#ignored", "https://play.example.org/my-arcade?foo=1"},
		{"https://PLAY.EXAMPLE.ORG/room", "https://play.example.org/room"},
		{"https://evil.example.org/steal", ""},
		{"javascript:alert(1)", ""},
		{"https://user:pass@play.example.org/x", ""},
		{"/relative", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := h.srv.validateReturnTo(tc.in); got != tc.want {
			t.Errorf("validateReturnTo(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFederatedOAuthExchangeAndBearerAuth(t *testing.T) {
	const frontendOrigin = "https://play.example.org"
	const returnTo = frontendOrigin + "/neon-arcade"
	h := newFedTestHarness(t, []string{frontendOrigin})

	jar, _ := cookiejar.New(nil)
	cl := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Start OAuth with allowed return_to.
	loginResp, err := cl.Get(h.httpSrv.URL + "/auth/google/login?return_to=" + url.QueryEscape(returnTo))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", loginResp.StatusCode)
	}
	var oauthCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == "stream_cab_oauth" {
			oauthCookie = c
		}
	}
	if oauthCookie == nil {
		t.Fatal("expected stream_cab_oauth cookie")
	}
	decodedCookie, err := decodeOAuthCookie(oauthCookie.Value)
	if err != nil {
		t.Fatalf("oauth cookie should be base64url JSON: %v", err)
	}
	if decodedCookie.ReturnTo != returnTo {
		t.Fatalf("oauth cookie return_to = %q, want %q", decodedCookie.ReturnTo, returnTo)
	}

	// 2. Callback succeeds, sets stream_cab_session cookie, and redirects with #auth_code=<token>.
	googleLoc, _ := loginResp.Location()
	cbResp, err := cl.Get(h.httpSrv.URL + "/auth/google/callback?code=alice&state=" + url.QueryEscape(googleLoc.Query().Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", cbResp.StatusCode)
	}
	var hasSessionCookie bool
	for _, c := range cbResp.Cookies() {
		if c.Name == "stream_cab_session" && c.Value != "" {
			hasSessionCookie = true
		}
	}
	if !hasSessionCookie {
		t.Fatal("expected stream_cab_session cookie on callback success")
	}
	redirLoc, err := cbResp.Location()
	if err != nil {
		t.Fatal(err)
	}
	if redirLoc.Scheme+"://"+redirLoc.Host+redirLoc.Path != returnTo {
		t.Fatalf("callback redirect base = %q, want %q", redirLoc.String(), returnTo)
	}
	fragParams, _ := url.ParseQuery(redirLoc.Fragment)
	authCode := fragParams.Get("auth_code")
	if authCode == "" {
		t.Fatalf("expected #auth_code fragment, got %q", redirLoc.Fragment)
	}

	exchange := func(code, origin string) *http.Response {
		body, _ := json.Marshal(map[string]string{"code": code})
		req, _ := http.NewRequest(http.MethodPost, h.httpSrv.URL+"/api/auth/exchange", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 3. Exchange rejects wrong Origin, missing Origin, tampered code, and expired code.
	if r := exchange(authCode, "https://other.example.org"); r.StatusCode != http.StatusForbidden {
		_ = r.Body.Close()
		t.Fatalf("wrong origin exchange status = %d, want 403", r.StatusCode)
	} else {
		_ = r.Body.Close()
	}
	if r := exchange(authCode, ""); r.StatusCode != http.StatusForbidden {
		_ = r.Body.Close()
		t.Fatalf("missing origin exchange status = %d, want 403", r.StatusCode)
	} else {
		_ = r.Body.Close()
	}
	if r := exchange(authCode+"tamper", frontendOrigin); r.StatusCode != http.StatusUnauthorized {
		_ = r.Body.Close()
		t.Fatalf("tampered code exchange status = %d, want 401", r.StatusCode)
	} else {
		_ = r.Body.Close()
	}
	expiredCode, err := h.srv.encryptAuthCode("fake-session", frontendOrigin, time.Now().Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if r := exchange(expiredCode, frontendOrigin); r.StatusCode != http.StatusUnauthorized {
		_ = r.Body.Close()
		t.Fatalf("expired code exchange status = %d, want 401", r.StatusCode)
	} else {
		_ = r.Body.Close()
	}

	// 4. Valid exchange returns session_token.
	exResp := exchange(authCode, frontendOrigin)
	var exBody struct {
		SessionToken string `json:"session_token"`
	}
	_ = json.NewDecoder(exResp.Body).Decode(&exBody)
	_ = exResp.Body.Close()
	if exResp.StatusCode != http.StatusOK || exBody.SessionToken == "" {
		t.Fatalf("valid exchange status=%d body=%+v", exResp.StatusCode, exBody)
	}

	// 5. Bearer auth works without cookies.
	meReq, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL+"/api/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+exBody.SessionToken)
	meResp, err := http.DefaultClient.Do(meReq)
	if err != nil {
		t.Fatal(err)
	}
	var meData struct {
		Authenticated bool `json:"authenticated"`
		User          struct {
			Email string `json:"email"`
		} `json:"user"`
	}
	_ = json.NewDecoder(meResp.Body).Decode(&meData)
	_ = meResp.Body.Close()
	if !meData.Authenticated || meData.User.Email != "alice@example.com" {
		t.Fatalf("bearer /api/me = %+v", meData)
	}

	// 6. Logout with Bearer token deletes session.
	outReq, _ := http.NewRequest(http.MethodPost, h.httpSrv.URL+"/auth/logout", nil)
	outReq.Header.Set("Authorization", "Bearer "+exBody.SessionToken)
	outResp, err := http.DefaultClient.Do(outReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = outResp.Body.Close()
	if outResp.StatusCode != http.StatusOK {
		t.Fatalf("bearer logout status = %d, want 200", outResp.StatusCode)
	}

	meAfterReq, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL+"/api/me", nil)
	meAfterReq.Header.Set("Authorization", "Bearer "+exBody.SessionToken)
	meAfterResp, err := http.DefaultClient.Do(meAfterReq)
	if err != nil {
		t.Fatal(err)
	}
	var meAfter struct {
		Authenticated bool `json:"authenticated"`
	}
	_ = json.NewDecoder(meAfterResp.Body).Decode(&meAfter)
	_ = meAfterResp.Body.Close()
	if meAfter.Authenticated {
		t.Fatal("expected bearer session to be invalidated after logout")
	}

	// 7. Exchange rejects token whose underlying session was logged out.
	if r := exchange(authCode, frontendOrigin); r.StatusCode != http.StatusUnauthorized {
		_ = r.Body.Close()
		t.Fatalf("exchange after logout status = %d, want 401", r.StatusCode)
	} else {
		_ = r.Body.Close()
	}

	// 8. OAuth callback error redirects back to return_to preserving existing query params.
	jar2, _ := cookiejar.New(nil)
	cl2 := &http.Client{
		Jar: jar2,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	returnWithQuery := returnTo + "?tab=recent"
	lr2, _ := cl2.Get(h.httpSrv.URL + "/auth/google/login?return_to=" + url.QueryEscape(returnWithQuery))
	_ = lr2.Body.Close()
	cbErr, _ := cl2.Get(h.httpSrv.URL + "/auth/google/callback?error=access_denied")
	_ = cbErr.Body.Close()
	errLoc, _ := cbErr.Location()
	if errLoc.Query().Get("tab") != "recent" || errLoc.Query().Get("auth_error") != "access_denied" {
		t.Fatalf("error redirect = %q, want tab=recent&auth_error=access_denied", errLoc.String())
	}

	// 9. Disallowed return_to is ignored on login and falls back to "/".
	jar3, _ := cookiejar.New(nil)
	cl3 := &http.Client{
		Jar: jar3,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	lr3, _ := cl3.Get(h.httpSrv.URL + "/auth/google/login?return_to=" + url.QueryEscape("https://evil.example.net/phish"))
	_ = lr3.Body.Close()
	loc3, _ := lr3.Location()
	cb3, _ := cl3.Get(h.httpSrv.URL + "/auth/google/callback?code=alice&state=" + url.QueryEscape(loc3.Query().Get("state")))
	_ = cb3.Body.Close()
	if got := cb3.Header.Get("Location"); got != "/" {
		t.Fatalf("disallowed return_to redirect = %q, want /", got)
	}
}

func TestSignedMediaURLs(t *testing.T) {
	h := newFedTestHarness(t, []string{"https://play.example.org"})
	ctx := context.Background()

	if err := h.store.UpsertUser(ctx, cloudstore.User{
		GoogleSub: "sub-alice",
		Email:     "alice@example.com",
		Name:      "Alice",
	}); err != nil {
		t.Fatal(err)
	}
	sessTok, err := h.store.CreateSession(ctx, "sub-alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertCab(ctx, cloudstore.Cab{
		ID:             "cab-1",
		Name:           "Cab One",
		DaemonTokenHash: crypto.HashToken("daemon-tok"),
		AllowedEmails:  []string{"alice@example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.blobs.Put(ctx, "cabs/cab-1/thumbs/r1.jpg", "image/jpeg", bytes.NewReader([]byte("jpeg-bytes"))); err != nil {
		t.Fatal(err)
	}
	if err := h.blobs.Put(ctx, "cabs/cab-1/timelapses/r1.mp4", "video/mp4", bytes.NewReader([]byte("mp4-bytes"))); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := h.store.UpsertReplay(ctx, cloudstore.ReplayMeta{
		ID:             "r1",
		CabID:          "cab-1",
		Filename:       "r1.mp4",
		SizeBytes:      1024,
		RecordedAt:     now,
		HasThumb:       true,
		HasTimelapse:   true,
		ThumbBlobKey:   "cabs/cab-1/thumbs/r1.jpg",
		PreviewBlobKey: "cabs/cab-1/timelapses/r1.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertReplay(ctx, cloudstore.ReplayMeta{
		ID:           "r2",
		CabID:        "cab-1",
		Filename:     "r2.mp4",
		SizeBytes:    512,
		RecordedAt:   now.Add(-time.Minute),
		HasThumb:     false,
		HasTimelapse: false,
	}); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL+"/api/cabs/cab-1/replays", nil)
	req.Header.Set("Authorization", "Bearer "+sessTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Replays []replayView `json:"replays"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(payload.Replays) != 2 {
		t.Fatalf("replays status=%d count=%d", resp.StatusCode, len(payload.Replays))
	}

	var r1, r2 replayView
	for _, r := range payload.Replays {
		if r.ID == "r1" {
			r1 = r
		} else if r.ID == "r2" {
			r2 = r
		}
	}
	if r1.ThumbURL == "" || r1.TimelapseURL == "" {
		t.Fatalf("expected signed URLs on r1, got %+v", r1)
	}
	if r2.ThumbURL != "" || r2.TimelapseURL != "" {
		t.Fatalf("expected empty signed URLs on r2, got %+v", r2)
	}

	// Unauthenticated GET works with valid signed thumb_url and timelapse_url.
	tResp, err := http.Get(h.httpSrv.URL + r1.ThumbURL)
	if err != nil {
		t.Fatal(err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK || string(tBody) != "jpeg-bytes" {
		t.Fatalf("signed thumb status=%d body=%q", tResp.StatusCode, string(tBody))
	}

	vResp, err := http.Get(h.httpSrv.URL + r1.TimelapseURL)
	if err != nil {
		t.Fatal(err)
	}
	vBody, _ := io.ReadAll(vResp.Body)
	_ = vResp.Body.Close()
	if vResp.StatusCode != http.StatusOK || string(vBody) != "mp4-bytes" {
		t.Fatalf("signed timelapse status=%d body=%q", vResp.StatusCode, string(vBody))
	}

	// Tampered signature rejected.
	if r, _ := http.Get(h.httpSrv.URL + r1.ThumbURL + "00"); r.StatusCode != http.StatusUnauthorized {
		_ = r.Body.Close()
		t.Fatalf("tampered thumb sig status = %d, want 401", r.StatusCode)
	} else {
		_ = r.Body.Close()
	}

	// Wrong kind (thumb query reused for timelapse) rejected.
	tu, _ := url.Parse(r1.ThumbURL)
	crossResp, _ := http.Get(h.httpSrv.URL + "/api/cabs/cab-1/replays/r1/timelapse?" + tu.RawQuery)
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-kind signed URL status = %d, want 401", crossResp.StatusCode)
	}

	// Expired signature rejected.
	expiredPath := h.srv.signMediaURL("thumb", "cab-1", "r1", time.Now().Add(-mediaURLTTL-time.Second))
	expResp, _ := http.Get(h.httpSrv.URL + expiredPath)
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired signed URL status = %d, want 401", expResp.StatusCode)
	}

	// Check exp is ~2 hours in the future.
	expVal, err := strconv.ParseInt(tu.Query().Get("exp"), 10, 64)
	if err != nil {
		t.Fatalf("invalid exp query param: %v", err)
	}
	delta := time.Until(time.Unix(expVal, 0))
	if delta < 110*time.Minute || delta > 125*time.Minute {
		t.Fatalf("signed URL TTL delta = %v, want ~2h", delta)
	}

	// Unsigned URL still works with valid Bearer auth.
	authReq, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL+"/api/cabs/cab-1/replays/r1/thumb", nil)
	authReq.Header.Set("Authorization", "Bearer "+sessTok)
	authResp, err := http.DefaultClient.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("authorized unsigned thumb status = %d, want 200", authResp.StatusCode)
	}
}
