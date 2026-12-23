package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

var (
	superAdminInviteCodeRe = regexp.MustCompile(`^SA-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}$`)
	arcadeInviteCodeRe     = regexp.MustCompile(`^AR-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}$`)
	coAdminInviteCodeRe    = regexp.MustCompile(`^CO-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}$`)
)

func loginClient(t *testing.T, serverURL, code, query string) (*http.Client, *url.URL) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return loginWithExistingClient(t, cl, serverURL, code, query)
}

func loginWithExistingClient(t *testing.T, cl *http.Client, serverURL, code, query string) (*http.Client, *url.URL) {
	t.Helper()
	loginURL := serverURL + "/auth/google/login"
	if query != "" {
		loginURL += "?" + query
	}
	lr, err := cl.Get(loginURL)
	if err != nil {
		t.Fatalf("GET %s: %v", loginURL, err)
	}
	_ = lr.Body.Close()
	if lr.StatusCode != http.StatusFound {
		t.Fatalf("GET %s status = %d, want 302", loginURL, lr.StatusCode)
	}
	authLoc, err := lr.Location()
	if err != nil {
		t.Fatalf("login redirect location: %v", err)
	}
	cbURL := serverURL + "/auth/google/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(authLoc.Query().Get("state"))
	cb, err := cl.Get(cbURL)
	if err != nil {
		t.Fatalf("GET callback %s: %v", code, err)
	}
	_ = cb.Body.Close()
	if cb.StatusCode != http.StatusFound {
		t.Fatalf("callback %s status = %d, want 302", code, cb.StatusCode)
	}
	return cl, authLoc
}

func newMockGoogleServer(t *testing.T) *httptest.Server {
	t.Helper()
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			if code == "" {
				code = "refreshed"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			// Deliberately return PII fields to prove the server ignores/drops them completely.
			users := map[string]map[string]any{
				"Bearer tok-super":    {"sub": "sub-super", "email": "super-secret@example.com", "name": "Super Secret", "picture": "https://lh3.googleusercontent.com/super"},
				"Bearer tok-owner-a":  {"sub": "sub-owner-a", "email": "ownera-secret@example.com", "name": "Owner A", "picture": "https://lh3.googleusercontent.com/ownera"},
				"Bearer tok-alice":    {"sub": "sub-alice", "email": "alice-secret@example.com", "name": "Alice Secret", "picture": "https://lh3.googleusercontent.com/alice"},
				"Bearer tok-alice-yt": {"sub": "sub-alice", "email": "alice-secret@example.com", "name": "Alice Secret", "picture": "https://lh3.googleusercontent.com/alice"},
				"Bearer tok-bob":      {"sub": "sub-bob", "email": "bob-secret@example.com", "name": "Bob Secret", "picture": "https://lh3.googleusercontent.com/bob"},
				"Bearer tok-stranger": {"sub": "sub-stranger", "email": "stranger-secret@example.com", "name": "Stranger Secret", "picture": "https://lh3.googleusercontent.com/stranger"},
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
	t.Cleanup(mockGoogle.Close)
	return mockGoogle
}

func assertNoPII(t *testing.T, label, payload string) {
	t.Helper()
	for _, needle := range []string{"secret@example.com", "Alice Secret", "Bob Secret", "Super Secret", "lh3.googleusercontent.com"} {
		if strings.Contains(payload, needle) {
			t.Fatalf("%s leaked PII %q: %s", label, needle, payload)
		}
	}
}

func TestZeroPIIAuthInvitesAndPrivateClips(t *testing.T) {
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "central-cid",
		ClientSecret: "central-csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	if err := st.AddSuperAdmin(context.Background(), "sub-super"); err != nil {
		t.Fatalf("AddSuperAdmin: %v", err)
	}
	cloudSrv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
		Logger:        logger,
	})
	ts := httptest.NewServer(cloudSrv)
	defer ts.Close()

	superCl, _ := loginClient(t, ts.URL, "super", "return_to=/admin")
	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/admin")
	aliceCl, aliceAuthURL := loginClient(t, ts.URL, "alice", "return_to=/club-arcade")
	bobCl, _ := loginClient(t, ts.URL, "bob", "return_to=/club-arcade")
	strangerCl, _ := loginClient(t, ts.URL, "stranger", "return_to=/club-arcade")

	// Default sign-in uses openid only without force consent.
	if got := aliceAuthURL.Query().Get("scope"); got != auth.ScopeSignIn {
		t.Fatalf("sign-in scope = %q, want %q", got, auth.ScopeSignIn)
	}
	if got := aliceAuthURL.Query().Get("prompt"); got != "select_account" {
		t.Fatalf("sign-in prompt = %q, want select_account", got)
	}

	// 1. Super-admin creates arcade_create invite.
	invResp, err := superCl.Post(ts.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"label":"Club Owner"}`))
	if err != nil || invResp.StatusCode != http.StatusCreated {
		t.Fatalf("create invite failed: status=%v err=%v", invResp.StatusCode, err)
	}
	var invOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(invResp.Body).Decode(&invOut)
	_ = invResp.Body.Close()
	if !arcadeInviteCodeRe.MatchString(invOut.Invite.Code) {
		t.Fatalf("unexpected arcade invite code format: %q", invOut.Invite.Code)
	}

	// 2. Non-super cannot create arcade without or with bogus invite; valid invite redeems once.
	noInv, _ := ownerCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"Club Arcade","slug":"club-arcade"}`))
	_ = noInv.Body.Close()
	if noInv.StatusCode != http.StatusForbidden {
		t.Fatalf("create arcade without invite = %d, want 403", noInv.StatusCode)
	}
	badInv, _ := ownerCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"invite_code":"AR-AAAA-BBBB","name":"Club Arcade","slug":"club-arcade"}`))
	_ = badInv.Body.Close()
	if badInv.StatusCode != http.StatusForbidden {
		t.Fatalf("create arcade with bad invite = %d, want 403", badInv.StatusCode)
	}

	arcBody, _ := json.Marshal(map[string]any{
		"invite_code":  invOut.Invite.Code,
		"name":         "Club Arcade",
		"slug":         "club-arcade",
		"timezone":     "America/Los_Angeles",
		"title_prefix": "Club Night",
	})
	arcResp, err := ownerCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewReader(arcBody))
	if err != nil || arcResp.StatusCode != http.StatusCreated {
		t.Fatalf("create arcade with valid invite = %d (err=%v), want 201", arcResp.StatusCode, err)
	}
	_ = arcResp.Body.Close()

	// Reusing invite code fails.
	reuseBody, _ := json.Marshal(map[string]any{
		"invite_code": invOut.Invite.Code,
		"name":        "Second Arc",
		"slug":        "second-arc",
	})
	reuseResp, _ := bobCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewReader(reuseBody))
	_ = reuseResp.Body.Close()
	if reuseResp.StatusCode != http.StatusForbidden {
		t.Fatalf("reuse invite = %d, want 403", reuseResp.StatusCode)
	}

	// 3. Operator creates cab.
	cabResp, err := ownerCl.Post(ts.URL+"/api/arcades/club-arcade/admin/cabs", "application/json",
		bytes.NewBufferString(`{"id":"club-cab-1","name":"Club Cab #1"}`))
	if err != nil || cabResp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", cabResp.StatusCode, err)
	}
	var createdCab struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(cabResp.Body).Decode(&createdCab)
	_ = cabResp.Body.Close()
	if createdCab.CabToken == "" {
		t.Fatal("expected cab_token")
	}

	// 4. Alice sees membership_status="none" and zero PII in /me.
	meResp, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/me")
	meRaw, _ := io.ReadAll(meResp.Body)
	_ = meResp.Body.Close()
	assertNoPII(t, "arcade/me", string(meRaw))
	var meData struct {
		User struct {
			Sub              string `json:"sub"`
			YouTubeConnected bool   `json:"youtube_connected"`
		} `json:"user"`
		Cabs []cabView `json:"cabs"`
	}
	_ = json.Unmarshal(meRaw, &meData)
	if meData.User.Sub != "sub-alice" || len(meData.Cabs) != 1 || meData.Cabs[0].MembershipStatus != "none" {
		t.Fatalf("unexpected arcade/me: %s", string(meRaw))
	}

	// Unjoined player cannot read timeline.
	tlUnauth, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	_ = tlUnauth.Body.Close()
	if tlUnauth.StatusCode != http.StatusForbidden {
		t.Fatalf("unjoined timeline = %d, want 403", tlUnauth.StatusCode)
	}

	// 5. Join validation: bad display name -> 400, valid display name -> pending.
	badName, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/join", "application/json",
		bytes.NewBufferString(`{"display_name":"   "}`))
	_ = badName.Body.Close()
	if badName.StatusCode != http.StatusBadRequest {
		t.Fatalf("blank display_name join = %d, want 400", badName.StatusCode)
	}
	longName := strings.Repeat("a", 41)
	tooLong, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/join", "application/json",
		bytes.NewBufferString(`{"display_name":"`+longName+`"}`))
	_ = tooLong.Body.Close()
	if tooLong.StatusCode != http.StatusBadRequest {
		t.Fatalf("41-rune display_name join = %d, want 400", tooLong.StatusCode)
	}

	joinOK, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Alice"}`))
	var joinOut struct {
		Membership cloudstore.CabMember `json:"membership"`
	}
	_ = json.NewDecoder(joinOK.Body).Decode(&joinOut)
	_ = joinOK.Body.Close()
	if joinOK.StatusCode != http.StatusOK || joinOut.Membership.Status != cloudstore.MemberPending || joinOut.Membership.Role != cloudstore.RoleMember {
		t.Fatalf("valid join unexpected: %d %+v", joinOK.StatusCode, joinOut)
	}

	// Still blocked while pending.
	tlPending, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	_ = tlPending.Body.Close()
	if tlPending.StatusCode != http.StatusForbidden {
		t.Fatalf("pending timeline = %d, want 403", tlPending.StatusCode)
	}

	// Bob also joins.
	bobJoin, _ := bobCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Bob"}`))
	_ = bobJoin.Body.Close()
	if bobJoin.StatusCode != http.StatusOK {
		t.Fatalf("bob join = %d, want 200", bobJoin.StatusCode)
	}

	// Admin approves Alice & Bob.
	for _, sub := range []string{"sub-alice", "sub-bob"} {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/club-arcade/admin/cabs/club-cab-1/members/"+sub,
			bytes.NewBufferString(`{"status":"approved","role":"member"}`))
		resp, err := ownerCl.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("approve %s failed: status=%v err=%v", sub, resp.StatusCode, err)
		}
		_ = resp.Body.Close()
	}

	// Approved Alice can update display_name without PIN.
	renameResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Alice PIU"}`))
	var renameOut struct {
		Membership cloudstore.CabMember `json:"membership"`
	}
	_ = json.NewDecoder(renameResp.Body).Decode(&renameOut)
	_ = renameResp.Body.Close()
	if renameResp.StatusCode != http.StatusOK || renameOut.Membership.Status != cloudstore.MemberApproved || renameOut.Membership.DisplayName != "Alice PIU" {
		t.Fatalf("approved rename unexpected: %d %+v", renameResp.StatusCode, renameOut)
	}

	// 6. Daemon heartbeat, sprite PUT, and DVR timeline sync.
	daemonDo := func(method, path string, body io.Reader, ct string) *http.Response {
		req, _ := http.NewRequest(method, ts.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+createdCab.CabToken)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("daemon %s %s: %v", method, path, err)
		}
		return resp
	}

	hbResp := daemonDo(http.MethodPost, "/daemon/v1/heartbeat", bytes.NewBufferString(`{
		"obs_connected": true,
		"recording_active": true,
		"split_supported": true,
		"dvr_retention_hours": 6,
		"dvr_chunk_count": 1,
		"dvr_span_sec": 300,
		"obs_version": "30.2.3",
		"daemon_version": "v0.6.0-test"
	}`), "application/json")
	_ = hbResp.Body.Close()
	if hbResp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat = %d, want 200", hbResp.StatusCode)
	}

	// Sprite presign returns direct_upload=false on disk store.
	spPresign := daemonDo(http.MethodPost, "/daemon/v1/dvr/chunks/chunk123/presign", nil, "application/json")
	var spPresignBody struct {
		DirectUpload  bool   `json:"direct_upload"`
		SpriteBlobKey string `json:"sprite_blob_key"`
	}
	_ = json.NewDecoder(spPresign.Body).Decode(&spPresignBody)
	_ = spPresign.Body.Close()
	if spPresign.StatusCode != http.StatusOK || spPresignBody.DirectUpload || spPresignBody.SpriteBlobKey != "club-arcade/club-cab-1/sprites/chunk123.jpg" {
		t.Fatalf("sprite presign unexpected: %d %+v", spPresign.StatusCode, spPresignBody)
	}

	// Oversized sprite (>5 MiB) rejected with 413.
	bigSprite := bytes.Repeat([]byte{0xff}, maxSpriteBytes+1)
	bigResp := daemonDo(http.MethodPut, "/daemon/v1/dvr/chunks/chunk123/sprite", bytes.NewReader(bigSprite), "image/jpeg")
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized sprite = %d, want 413", bigResp.StatusCode)
	}

	// Valid sprite upload succeeds.
	spPut := daemonDo(http.MethodPut, "/daemon/v1/dvr/chunks/chunk123/sprite", bytes.NewBufferString("fake-jpeg-sprite"), "image/jpeg")
	_ = spPut.Body.Close()
	if spPut.StatusCode != http.StatusOK {
		t.Fatalf("sprite PUT = %d, want 200", spPut.StatusCode)
	}

	// Cross-tenant sprite_blob_key rejected on timeline push.
	badTL := daemonDo(http.MethodPost, "/daemon/v1/dvr/timeline", bytes.NewBufferString(`{
		"chunks":[{"id":"chunk123","filename":"c.mkv","sprite_blob_key":"other-arcade/other-cab/sprites/chunk123.jpg"}]
	}`), "application/json")
	_ = badTL.Body.Close()
	if badTL.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-tenant timeline = %d, want 400", badTL.StatusCode)
	}

	now := time.Now().UTC().Truncate(time.Second)
	tlJSON, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{
			{
				"id":                  "chunk123",
				"filename":            "chunk123.mkv",
				"start_time":          now.Add(-5 * time.Minute).Format(time.RFC3339),
				"end_time":            now.Format(time.RFC3339),
				"duration_sec":        300,
				"size_bytes":          100000,
				"sprite_blob_key":     spPresignBody.SpriteBlobKey,
				"sprite_cols":         10,
				"sprite_rows":         6,
				"sprite_tile_w":       160,
				"sprite_tile_h":       90,
				"sprite_interval_sec": 5,
				"sprite_frames":       60,
			},
		},
	})
	tlPush := daemonDo(http.MethodPost, "/daemon/v1/dvr/timeline", bytes.NewReader(tlJSON), "application/json")
	_ = tlPush.Body.Close()
	if tlPush.StatusCode != http.StatusOK {
		t.Fatalf("timeline push = %d, want 200", tlPush.StatusCode)
	}

	// Alice reads timeline and fetches proxied sprite.
	tlResp, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	var tlData struct {
		Cab    cabView        `json:"cab"`
		Chunks []dvrChunkView `json:"chunks"`
	}
	_ = json.NewDecoder(tlResp.Body).Decode(&tlData)
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusOK || len(tlData.Chunks) != 1 || tlData.Chunks[0].SpriteURL != "/api/arcades/club-arcade/cabs/club-cab-1/dvr/chunks/chunk123/sprite" {
		t.Fatalf("timeline GET unexpected: %d %+v", tlResp.StatusCode, tlData)
	}
	spGet, _ := aliceCl.Get(ts.URL + tlData.Chunks[0].SpriteURL)
	spBytes, _ := io.ReadAll(spGet.Body)
	_ = spGet.Body.Close()
	if spGet.StatusCode != http.StatusOK || string(spBytes) != "fake-jpeg-sprite" {
		t.Fatalf("sprite GET unexpected: %d %q", spGet.StatusCode, string(spBytes))
	}

	// 7. split_now command + 15s rate limit (429 with Retry-After).
	split1, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/dvr/split", "application/json", nil)
	var splitOut struct {
		Command cloudstore.Command `json:"command"`
	}
	_ = json.NewDecoder(split1.Body).Decode(&splitOut)
	_ = split1.Body.Close()
	if split1.StatusCode != http.StatusAccepted || splitOut.Command.Type != "split_now" || splitOut.Command.RequestedBySub != "sub-alice" {
		t.Fatalf("split1 unexpected: %d %+v", split1.StatusCode, splitOut)
	}
	split2, _ := bobCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/dvr/split", "application/json", nil)
	var split2Body map[string]any
	_ = json.NewDecoder(split2.Body).Decode(&split2Body)
	_ = split2.Body.Close()
	if split2.StatusCode != http.StatusTooManyRequests || split2.Header.Get("Retry-After") == "" {
		t.Fatalf("split2 expected 429 + Retry-After, got %d hdr=%q body=%+v", split2.StatusCode, split2.Header.Get("Retry-After"), split2Body)
	}

	// Stranger cannot read command (403); Alice can (200).
	stCmd, _ := strangerCl.Get(ts.URL + "/api/arcades/club-arcade/commands/" + splitOut.Command.ID)
	_ = stCmd.Body.Close()
	if stCmd.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger GET command = %d, want 403", stCmd.StatusCode)
	}
	alCmd, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/commands/" + splitOut.Command.ID)
	_ = alCmd.Body.Close()
	if alCmd.StatusCode != http.StatusOK {
		t.Fatalf("alice GET command = %d, want 200", alCmd.StatusCode)
	}
	cmdRun := daemonDo(http.MethodPost, "/daemon/v1/commands/"+splitOut.Command.ID+"/result", bytes.NewBufferString(`{"status":"running"}`), "application/json")
	_ = cmdRun.Body.Close()
	if cmdRun.StatusCode != http.StatusOK {
		t.Fatalf("command running = %d, want 200", cmdRun.StatusCode)
	}
	cmdDone := daemonDo(http.MethodPost, "/daemon/v1/commands/"+splitOut.Command.ID, bytes.NewBufferString(`{"status":"done"}`), "application/json")
	_ = cmdDone.Body.Close()
	if cmdDone.StatusCode != http.StatusOK {
		t.Fatalf("command done alias = %d, want 200", cmdDone.StatusCode)
	}

	// 8. Private clip extraction (25 min — no max cap!), privacy enforcement, download disposition, and YouTube upload.
	tooShort, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/clips", "application/json", bytes.NewBufferString(`{
		"start_time":"`+now.Add(-500*time.Millisecond).Format(time.RFC3339Nano)+`",
		"end_time":"`+now.Format(time.RFC3339Nano)+`"
	}`))
	_ = tooShort.Body.Close()
	if tooShort.StatusCode != http.StatusBadRequest {
		t.Fatalf("sub-1s clip = %d, want 400", tooShort.StatusCode)
	}

	clipReqBody, _ := json.Marshal(map[string]any{
		"start_time": now.Add(-25 * time.Minute).Format(time.RFC3339),
		"end_time":   now.Format(time.RFC3339),
		"title":      "Long Session: Finals!",
	})
	clipResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/clips", "application/json", bytes.NewReader(clipReqBody))
	var clipOut struct {
		Clip cloudstore.Clip `json:"clip"`
	}
	_ = json.NewDecoder(clipResp.Body).Decode(&clipOut)
	_ = clipResp.Body.Close()
	if clipResp.StatusCode != http.StatusAccepted || clipOut.Clip.DurationSec != 1500 || clipOut.Clip.Status != cloudstore.ClipStatusQueued {
		t.Fatalf("create clip unexpected: %d %+v", clipResp.StatusCode, clipOut)
	}

	// Daemon claims clip, streams blob, rejects cross-tenant key, marks ready.
	claimResp := daemonDo(http.MethodPost, "/daemon/v1/clips/"+clipOut.Clip.ID+"/claim", nil, "application/json")
	var claimBody struct {
		ClipID string `json:"clip_id"`
		Title  string `json:"title"`
	}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimBody)
	_ = claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK || claimBody.ClipID != clipOut.Clip.ID {
		t.Fatalf("claim clip unexpected: %d %+v", claimResp.StatusCode, claimBody)
	}
	blobPut := daemonDo(http.MethodPut, "/daemon/v1/clips/"+clipOut.Clip.ID+"/blob", bytes.NewBufferString("private-mp4-data"), "video/mp4")
	var blobPutBody struct {
		VideoBlobKey string `json:"video_blob_key"`
	}
	_ = json.NewDecoder(blobPut.Body).Decode(&blobPutBody)
	_ = blobPut.Body.Close()
	if blobPut.StatusCode != http.StatusOK || blobPutBody.VideoBlobKey != "club-arcade/club-cab-1/clips/"+clipOut.Clip.ID+".mp4" {
		t.Fatalf("clip blob PUT unexpected: %d %+v", blobPut.StatusCode, blobPutBody)
	}
	badProg := daemonDo(http.MethodPost, "/daemon/v1/clips/"+clipOut.Clip.ID+"/progress", bytes.NewBufferString(`{"video_blob_key":"other/cab/clips/x.mp4"}`), "application/json")
	_ = badProg.Body.Close()
	if badProg.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-tenant video_blob_key = %d, want 400", badProg.StatusCode)
	}
	okProgBody, _ := json.Marshal(map[string]any{
		"status":         "ready",
		"status_detail":  "Ready to preview & download",
		"size_bytes":     len("private-mp4-data"),
		"bytes_uploaded": len("private-mp4-data"),
		"duration_sec":   1500,
		"video_blob_key": blobPutBody.VideoBlobKey,
	})
	okProg := daemonDo(http.MethodPost, "/daemon/v1/clips/"+clipOut.Clip.ID+"/progress", bytes.NewReader(okProgBody), "application/json")
	_ = okProg.Body.Close()
	if okProg.StatusCode != http.StatusOK {
		t.Fatalf("clip progress ready = %d, want 200", okProg.StatusCode)
	}

	// Owner sees video_url & download_url; downloads work with Content-Disposition.
	aliceMeResp, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/me")
	var aliceMe struct {
		Clips []clipView `json:"clips"`
	}
	_ = json.NewDecoder(aliceMeResp.Body).Decode(&aliceMe)
	_ = aliceMeResp.Body.Close()
	if len(aliceMe.Clips) != 1 || aliceMe.Clips[0].DownloadURL != aliceMe.Clips[0].VideoURL+"?download=1" {
		t.Fatalf("alice clips unexpected: %+v", aliceMe.Clips)
	}

	vidGet, _ := aliceCl.Get(ts.URL + aliceMe.Clips[0].VideoURL)
	vidData, _ := io.ReadAll(vidGet.Body)
	_ = vidGet.Body.Close()
	if vidGet.StatusCode != http.StatusOK || string(vidData) != "private-mp4-data" {
		t.Fatalf("alice video GET = %d %q", vidGet.StatusCode, string(vidData))
	}
	dlGet, _ := aliceCl.Get(ts.URL + aliceMe.Clips[0].DownloadURL)
	_ = dlGet.Body.Close()
	cd := dlGet.Header.Get("Content-Disposition")
	if dlGet.StatusCode != http.StatusOK || cd != `attachment; filename="Long-Session-Finals.mp4"` {
		t.Fatalf("download disposition = %q (status=%d)", cd, dlGet.StatusCode)
	}

	// Bob (another approved member on the SAME cab!) CANNOT see or access Alice's private clip (404).
	bobMeResp, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/me")
	var bobMe struct {
		Clips []clipView `json:"clips"`
	}
	_ = json.NewDecoder(bobMeResp.Body).Decode(&bobMe)
	_ = bobMeResp.Body.Close()
	if len(bobMe.Clips) != 0 {
		t.Fatalf("bob saw alice's private clip: %+v", bobMe.Clips)
	}
	bobVid, _ := bobCl.Get(ts.URL + aliceMe.Clips[0].VideoURL)
	_ = bobVid.Body.Close()
	if bobVid.StatusCode != http.StatusNotFound {
		t.Fatalf("bob GET alice's clip video = %d, want 404", bobVid.StatusCode)
	}
	bobUp, _ := bobCl.Post(ts.URL+"/api/arcades/club-arcade/clips/"+clipOut.Clip.ID+"/upload", "application/json", nil)
	_ = bobUp.Body.Close()
	if bobUp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob upload alice's clip = %d, want 404", bobUp.StatusCode)
	}

	// Expired clip returns 404 and is omitted from /me.
	expired := cloudstore.Clip{
		ID:           "expired-clip-1",
		ArcadeSlug:   "club-arcade",
		CabID:        "club-cab-1",
		UserSub:      "sub-alice",
		Title:        "Expired",
		Status:       cloudstore.ClipStatusReady,
		VideoBlobKey: blobPutBody.VideoBlobKey,
		ExpiresAt:    now.Add(-time.Minute),
	}
	if err := st.CreateClip(context.Background(), expired); err != nil {
		t.Fatal(err)
	}
	expVid, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/clips/expired-clip-1/video")
	_ = expVid.Body.Close()
	if expVid.StatusCode != http.StatusNotFound {
		t.Fatalf("expired clip video = %d, want 404", expVid.StatusCode)
	}

	// Upload without YouTube scope returns 401 youtube_not_connected.
	noYT, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/clips/"+clipOut.Clip.ID+"/upload", "application/json", nil)
	var noYTBody map[string]any
	_ = json.NewDecoder(noYT.Body).Decode(&noYTBody)
	_ = noYT.Body.Close()
	if noYT.StatusCode != http.StatusUnauthorized || noYTBody["error_code"] != "youtube_not_connected" {
		t.Fatalf("upload without YT = %d %+v", noYT.StatusCode, noYTBody)
	}

	// Connect YouTube scope for club-arcade (decoupled from sign-in identity) and upload clip with custom title.
	_, ytAuthURL := loginWithExistingClient(t, aliceCl, ts.URL, "alice-yt", "arcade=club-arcade&scope=youtube&return_to=/club-arcade")
	if got := ytAuthURL.Query().Get("scope"); got != auth.ScopeYouTubeUploadOnly {
		t.Fatalf("youtube scope = %q, want %q", got, auth.ScopeYouTubeUploadOnly)
	}
	if got := ytAuthURL.Query().Get("prompt"); got != "consent select_account" {
		t.Fatalf("youtube prompt = %q, want 'consent select_account'", got)
	}

	upResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/clips/"+clipOut.Clip.ID+"/upload", "application/json",
		bytes.NewBufferString(`{"title":"Custom YT Title"}`))
	var upOut struct {
		Job cloudstore.Job `json:"job"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&upOut)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusAccepted || upOut.Job.Title != "Custom YT Title" || upOut.Job.ClipID != clipOut.Clip.ID {
		t.Fatalf("upload clip unexpected: %d %+v", upResp.StatusCode, upOut)
	}

	// Daemon claims job, reports progress, fails once, Alice retries, daemon completes.
	jClaim := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/claim", nil, "application/json")
	var jClaimBody struct {
		JobID       string `json:"job_id"`
		ClipID      string `json:"clip_id"`
		Title       string `json:"title"`
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(jClaim.Body).Decode(&jClaimBody)
	_ = jClaim.Body.Close()
	if jClaim.StatusCode != http.StatusOK || jClaimBody.ClipID != clipOut.Clip.ID || jClaimBody.AccessToken != "tok-alice-yt" {
		t.Fatalf("job claim unexpected: %d %+v", jClaim.StatusCode, jClaimBody)
	}
	jFail := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/fail", bytes.NewBufferString(`{"error_code":"network","error_message":"timeout"}`), "application/json")
	_ = jFail.Body.Close()
	if jFail.StatusCode != http.StatusOK {
		t.Fatalf("job fail = %d, want 200", jFail.StatusCode)
	}
	retryResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/jobs/"+upOut.Job.ID+"/retry", "application/json", nil)
	_ = retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusAccepted {
		t.Fatalf("job retry = %d, want 202", retryResp.StatusCode)
	}
	jClaim2 := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/claim", nil, "application/json")
	_ = jClaim2.Body.Close()
	jDone := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/complete", bytes.NewBufferString(`{"youtube_video_id":"yt_clip_999","status_detail":"Uploaded!"}`), "application/json")
	_ = jDone.Body.Close()
	if jDone.StatusCode != http.StatusOK {
		t.Fatalf("job complete = %d, want 200", jDone.StatusCode)
	}

	// Admin blocks Alice -> immediately denied timeline and re-join.
	blkReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/club-arcade/admin/cabs/club-cab-1/members/sub-alice",
		bytes.NewBufferString(`{"status":"blocked","role":"member"}`))
	blkResp, _ := ownerCl.Do(blkReq)
	_ = blkResp.Body.Close()
	if blkResp.StatusCode != http.StatusOK {
		t.Fatalf("block alice = %d, want 200", blkResp.StatusCode)
	}
	blkTL, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	_ = blkTL.Body.Close()
	if blkTL.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked timeline = %d, want 403", blkTL.StatusCode)
	}
	blkJoin, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Alice Back"}`))
	_ = blkJoin.Body.Close()
	if blkJoin.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked rejoin = %d, want 403", blkJoin.StatusCode)
	}

	// Legacy per-cab admin role grants NO admin access; promote/remove works at arcade level only.
	if err := st.UpsertCabMember(context.Background(), cloudstore.CabMember{
		CabID:       "club-cab-1",
		ArcadeSlug:  "club-arcade",
		UserSub:     "sub-bob",
		DisplayName: "Bob",
		Status:      cloudstore.MemberApproved,
		Role:        cloudstore.RoleAdmin,
	}); err != nil {
		t.Fatalf("seed legacy cab admin: %v", err)
	}
	legacyOverview, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/admin/overview")
	_ = legacyOverview.Body.Close()
	if legacyOverview.StatusCode != http.StatusForbidden {
		t.Fatalf("legacy cab admin overview = %d, want 403", legacyOverview.StatusCode)
	}

	// Promote Bob to Arcade Admin directly.
	addAdminResp, err := ownerCl.Post(ts.URL+"/api/arcades/club-arcade/admin/admins", "application/json",
		bytes.NewBufferString(`{"user_sub":"sub-bob"}`))
	if err != nil || addAdminResp.StatusCode != http.StatusOK {
		t.Fatalf("add arcade admin failed: status=%v err=%v", addAdminResp.StatusCode, err)
	}
	_ = addAdminResp.Body.Close()

	bobOverview, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/admin/overview")
	_ = bobOverview.Body.Close()
	if bobOverview.StatusCode != http.StatusOK {
		t.Fatalf("promoted arcade admin overview = %d, want 200", bobOverview.StatusCode)
	}

	// Owner cannot remove themselves.
	rmOwnerReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/club-arcade/admin/admins/sub-owner-a", nil)
	rmOwnerResp, _ := ownerCl.Do(rmOwnerReq)
	_ = rmOwnerResp.Body.Close()
	if rmOwnerResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("remove owner status = %d, want 400", rmOwnerResp.StatusCode)
	}

	// Remove Bob as Arcade Admin -> loses admin overview access immediately.
	rmBobReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/club-arcade/admin/admins/sub-bob", nil)
	rmBobResp, _ := ownerCl.Do(rmBobReq)
	_ = rmBobResp.Body.Close()
	if rmBobResp.StatusCode != http.StatusOK {
		t.Fatalf("remove arcade admin status = %d, want 200", rmBobResp.StatusCode)
	}
	bobOverviewAfter, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/admin/overview")
	_ = bobOverviewAfter.Body.Close()
	if bobOverviewAfter.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted admin overview = %d, want 403", bobOverviewAfter.StatusCode)
	}

	// Confirm zero Google PII leaked into structured logs.
	assertNoPII(t, "server logs", logBuf.String())
}

func TestPresignedR2SpriteClipSingleMultipartAndDisposition(t *testing.T) {
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	var (
		objMu     sync.Mutex
		objects   = map[string][]byte{}
		completed int
		aborted   int
	)
	fakeR2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-123</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPost && q.Get("uploadId") == "up-123":
			objMu.Lock()
			completed++
			objMu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult></CompleteMultipartUploadResult>`))
		case r.Method == http.MethodDelete && q.Get("uploadId") == "up-123":
			objMu.Lock()
			aborted++
			objMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			objMu.Lock()
			objects[r.URL.Path] = data
			objMu.Unlock()
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet:
			objMu.Lock()
			data, ok := objects[r.URL.Path]
			objMu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer fakeR2.Close()

	r2, err := cloudstore.OpenR2(cloudstore.R2Config{
		Bucket:          "test-bucket",
		AccessKeyID:     "AKIA",
		SecretAccessKey: "SECRET",
		Endpoint:        fakeR2.URL,
		HTTPClient:      fakeR2.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, _ := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	defer st.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "central-cid",
		ClientSecret: "central-csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	if err := st.AddSuperAdmin(context.Background(), "sub-super"); err != nil {
		t.Fatalf("AddSuperAdmin: %v", err)
	}
	srv := New(st, r2, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Verify /healthz and CSP (R2 origin included, lh3.googleusercontent.com removed).
	hzResp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	csp := hzResp.Header.Get("Content-Security-Policy")
	var hz map[string]any
	_ = json.NewDecoder(hzResp.Body).Decode(&hz)
	_ = hzResp.Body.Close()
	if hz["r2_configured"] != true {
		t.Fatalf("/healthz r2_configured = %v, want true", hz["r2_configured"])
	}
	if strings.Contains(csp, "lh3.googleusercontent.com") {
		t.Fatalf("CSP should not include lh3.googleusercontent.com: %q", csp)
	}
	if !strings.Contains(csp, "img-src 'self' data: "+fakeR2.URL) ||
		!strings.Contains(csp, "media-src 'self' blob: "+fakeR2.URL) {
		t.Fatalf("CSP missing R2 host: %q", csp)
	}

	superCl, _ := loginClient(t, ts.URL, "super", "")
	r1, _ := superCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"R2 Arc","slug":"r2-arc"}`))
	_ = r1.Body.Close()
	cabResp, _ := superCl.Post(ts.URL+"/api/arcades/r2-arc/admin/cabs", "application/json",
		bytes.NewBufferString(`{"id":"r2-cab","name":"R2 Cab"}`))
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(cabResp.Body).Decode(&created)
	_ = cabResp.Body.Close()

	// Heartbeat cab online.
	daemonDo := func(method, path string, body io.Reader) *http.Response {
		req, _ := http.NewRequest(method, ts.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+created.CabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("daemon %s %s: %v", method, path, err)
		}
		return resp
	}
	hb := daemonDo(http.MethodPost, "/daemon/v1/heartbeat", bytes.NewBufferString(`{"obs_connected":true,"recording_active":true}`))
	_ = hb.Body.Close()

	// Sprite presign + direct PUT + timeline + 302 redirect.
	spPre := daemonDo(http.MethodPost, "/daemon/v1/dvr/chunks/c1/presign", nil)
	var spOut struct {
		DirectUpload  bool   `json:"direct_upload"`
		SpritePutURL  string `json:"sprite_put_url"`
		SpriteBlobKey string `json:"sprite_blob_key"`
	}
	_ = json.NewDecoder(spPre.Body).Decode(&spOut)
	_ = spPre.Body.Close()
	if !spOut.DirectUpload || spOut.SpriteBlobKey != "r2-arc/r2-cab/sprites/c1.jpg" {
		t.Fatalf("sprite presign unexpected: %+v", spOut)
	}
	putSp, _ := http.NewRequest(http.MethodPut, spOut.SpritePutURL, bytes.NewBufferString("jpeg"))
	resSp, err := fakeR2.Client().Do(putSp)
	if err != nil || resSp.StatusCode != http.StatusOK {
		t.Fatalf("sprite R2 PUT failed: %v %v", resSp, err)
	}
	_ = resSp.Body.Close()

	tlPush := daemonDo(http.MethodPost, "/daemon/v1/dvr/timeline", bytes.NewBufferString(`{
		"chunks":[{"id":"c1","filename":"c1.mkv","sprite_blob_key":"r2-arc/r2-cab/sprites/c1.jpg"}]
	}`))
	_ = tlPush.Body.Close()

	spRedirect, _ := superCl.Get(ts.URL + "/api/arcades/r2-arc/cabs/r2-cab/dvr/chunks/c1/sprite")
	_ = spRedirect.Body.Close()
	if spRedirect.StatusCode != http.StatusFound {
		t.Fatalf("sprite GET status = %d, want 302", spRedirect.StatusCode)
	}
	spLoc, _ := spRedirect.Location()
	if spLoc == nil || !strings.HasPrefix(spLoc.String(), fakeR2.URL+"/test-bucket/r2-arc/r2-cab/sprites/c1.jpg?") {
		t.Fatalf("unexpected sprite redirect: %v", spLoc)
	}

	// Create clip as super-admin.
	now := time.Now().UTC()
	clipReq, _ := json.Marshal(map[string]any{
		"start_time": now.Add(-10 * time.Minute).Format(time.RFC3339),
		"end_time":   now.Format(time.RFC3339),
		"title":      "R2 Finals",
	})
	cResp, _ := superCl.Post(ts.URL+"/api/arcades/r2-arc/cabs/r2-cab/clips", "application/json", bytes.NewReader(clipReq))
	var cOut struct {
		Clip cloudstore.Clip `json:"clip"`
	}
	_ = json.NewDecoder(cResp.Body).Decode(&cOut)
	_ = cResp.Body.Close()

	// Single PUT presign (<= 64 MiB).
	singlePre := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/presign", bytes.NewBufferString(`{"size_bytes":10485760}`))
	var singleOut struct {
		DirectUpload bool   `json:"direct_upload"`
		Multipart    bool   `json:"multipart"`
		PutURL       string `json:"put_url"`
		BlobKey      string `json:"blob_key"`
	}
	_ = json.NewDecoder(singlePre.Body).Decode(&singleOut)
	_ = singlePre.Body.Close()
	if !singleOut.DirectUpload || singleOut.Multipart || singleOut.PutURL == "" || singleOut.BlobKey != "r2-arc/r2-cab/clips/"+cOut.Clip.ID+".mp4" {
		t.Fatalf("single clip presign unexpected: %+v", singleOut)
	}

	// Multipart presign (100 MiB -> 4 parts of 32 MiB).
	multiPre := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/presign", bytes.NewBufferString(`{"size_bytes":104857600}`))
	var multiOut struct {
		DirectUpload bool     `json:"direct_upload"`
		Multipart    bool     `json:"multipart"`
		UploadID     string   `json:"upload_id"`
		BlobKey      string   `json:"blob_key"`
		PartSize     int64    `json:"part_size"`
		PartURLs     []string `json:"part_urls"`
	}
	_ = json.NewDecoder(multiPre.Body).Decode(&multiOut)
	_ = multiPre.Body.Close()
	if !multiOut.DirectUpload || !multiOut.Multipart || multiOut.UploadID != "up-123" || multiOut.PartSize != multipartPartSize || len(multiOut.PartURLs) != 4 {
		t.Fatalf("multipart clip presign unexpected: %+v", multiOut)
	}

	// Cross-tenant blob_key rejected on complete-multipart & abort-multipart.
	badComp := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/complete-multipart",
		bytes.NewBufferString(`{"upload_id":"up-123","blob_key":"other/cab/clips/x.mp4","parts":[{"part_number":1,"etag":"e1"}]}`))
	_ = badComp.Body.Close()
	if badComp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-tenant complete-multipart = %d, want 400", badComp.StatusCode)
	}
	badAbort := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/abort-multipart",
		bytes.NewBufferString(`{"upload_id":"up-123","blob_key":"other/cab/clips/x.mp4"}`))
	_ = badAbort.Body.Close()
	if badAbort.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-tenant abort-multipart = %d, want 400", badAbort.StatusCode)
	}

	// Valid complete-multipart and abort-multipart succeed.
	okCompBody, _ := json.Marshal(map[string]any{
		"upload_id": multiOut.UploadID,
		"blob_key":  multiOut.BlobKey,
		"parts":     []cloudstore.CompletedPart{{PartNumber: 1, ETag: `"e1"`}},
	})
	okComp := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/complete-multipart", bytes.NewReader(okCompBody))
	_ = okComp.Body.Close()
	if okComp.StatusCode != http.StatusOK {
		t.Fatalf("complete-multipart = %d, want 200", okComp.StatusCode)
	}
	okAbortBody, _ := json.Marshal(map[string]any{"upload_id": multiOut.UploadID, "blob_key": multiOut.BlobKey})
	okAbort := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/abort-multipart", bytes.NewReader(okAbortBody))
	_ = okAbort.Body.Close()
	if okAbort.StatusCode != http.StatusOK {
		t.Fatalf("abort-multipart = %d, want 200", okAbort.StatusCode)
	}
	objMu.Lock()
	if completed != 1 || aborted != 1 {
		t.Fatalf("expected completed=1 aborted=1, got %d/%d", completed, aborted)
	}
	objMu.Unlock()

	// Mark clip ready and check download disposition redirect.
	progBody, _ := json.Marshal(map[string]any{
		"status":         "ready",
		"video_blob_key": multiOut.BlobKey,
	})
	progResp := daemonDo(http.MethodPost, "/daemon/v1/clips/"+cOut.Clip.ID+"/progress", bytes.NewReader(progBody))
	_ = progResp.Body.Close()

	dlRedirect, _ := superCl.Get(ts.URL + "/api/arcades/r2-arc/clips/" + cOut.Clip.ID + "/video?download=1")
	_ = dlRedirect.Body.Close()
	if dlRedirect.StatusCode != http.StatusFound {
		t.Fatalf("video?download=1 status = %d, want 302", dlRedirect.StatusCode)
	}
	dlLoc, _ := dlRedirect.Location()
	if dlLoc == nil || !strings.Contains(dlLoc.Query().Get("response-content-disposition"), `attachment; filename="R2-Finals.mp4"`) {
		t.Fatalf("unexpected download redirect URL: %v", dlLoc)
	}
}

func TestPublicPagesLegalRoutesAndSecurityHeaders(t *testing.T) {
	dir := t.TempDir()
	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, _ := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	defer st.Close()
	blobs, _ := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	defer blobs.Close()

	_ = st.CreateArcade(context.Background(), cloudstore.Arcade{
		Slug:        "neon-arcade",
		Name:        "Neon Arcade",
		OwnerSub:    "sub-owner",
		Timezone:    "UTC",
		TitlePrefix: "Neon",
	})

	srv := New(st, blobs, auth.NewGoogleClient("cid", "csec", "http://cloud.local/auth/google/callback"), Config{
		PublicBaseURL: "http://cloud.local",
		ServerVersion: "v1.2.3",
		ReleaseRepo:   "kevinmost/stream-cab",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	noRedirect := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	for _, tc := range []struct {
		path     string
		wantText string
	}{
		{"/", `<script id="stream-cab-config" type="application/json">`},
		{"/admin", `<script id="stream-cab-config" type="application/json">`},
		{"/admin/", `<script id="stream-cab-config" type="application/json">`},
		{"/a/neon-arcade", `"mode":"player"`},
		{"/arcade/neon-arcade", `"mode":"player"`},
		{"/admin/neon-arcade", `"mode":"admin"`},
	} {
		resp, err := noRedirect.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
		}
		if !strings.Contains(string(body), tc.wantText) {
			t.Fatalf("GET %s body missing %q", tc.path, tc.wantText)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			resp.Header.Get("X-Frame-Options") != "DENY" ||
			resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("GET %s missing security headers: %+v", tc.path, resp.Header)
		}
	}

	for _, p := range []string{"/does-not-exist", "/admin/does-not-exist"} {
		resp, err := noRedirect.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", p, resp.StatusCode)
		}
	}

	for _, p := range []string{"/privacy", "/terms"} {
		resp, err := noRedirect.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, resp.StatusCode)
		}
	}

	fav, _ := noRedirect.Get(ts.URL + "/favicon.svg")
	_ = fav.Body.Close()
	if fav.StatusCode != http.StatusOK || !strings.Contains(fav.Header.Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("/favicon.svg status=%d ct=%q", fav.StatusCode, fav.Header.Get("Content-Type"))
	}
	ico, _ := noRedirect.Get(ts.URL + "/favicon.ico")
	_ = ico.Body.Close()
	if ico.StatusCode != http.StatusFound || ico.Header.Get("Location") != "/static/favicon.svg" {
		t.Fatalf("/favicon.ico status=%d loc=%q", ico.StatusCode, ico.Header.Get("Location"))
	}

	rob, _ := noRedirect.Get(ts.URL + "/robots.txt")
	robBody, _ := io.ReadAll(rob.Body)
	_ = rob.Body.Close()
	if rob.StatusCode != http.StatusOK || !strings.Contains(string(robBody), "Allow: /privacy") || !strings.Contains(string(robBody), "Disallow: /") {
		t.Fatalf("/robots.txt unexpected: %d %q", rob.StatusCode, string(robBody))
	}

	dirResp, _ := noRedirect.Get(ts.URL + "/api/directory/neon-arcade")
	var dirData map[string]any
	_ = json.NewDecoder(dirResp.Body).Decode(&dirData)
	_ = dirResp.Body.Close()
	if dirResp.StatusCode != http.StatusOK || dirData["slug"] != "neon-arcade" || dirData["name"] != "Neon Arcade" {
		t.Fatalf("/api/directory/neon-arcade = %d %+v", dirResp.StatusCode, dirData)
	}
	missDir, _ := noRedirect.Get(ts.URL + "/api/directory/unknown-arcade")
	_ = missDir.Body.Close()
	if missDir.StatusCode != http.StatusNotFound {
		t.Fatalf("/api/directory/unknown-arcade = %d, want 404", missDir.StatusCode)
	}
}

func TestDVRTimelineAutoFlushRateLimiting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			authHeader := r.Header.Get("Authorization")
			if !strings.HasPrefix(authHeader, "Bearer tok-") {
				http.Error(w, "unknown token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub": "sub-" + strings.TrimPrefix(authHeader, "Bearer tok-"),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	now := time.Now().UTC()
	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "test-arc",
		Name:     "Test Arcade",
		OwnerSub: "sub-owner",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCab(ctx, cloudstore.Cab{
		ID:              "cab-1",
		ArcadeSlug:      "test-arc",
		Name:            "Cab 1",
		DaemonTokenHash: crypto.HashToken("tok-1"),
		OBSConnected:    true,
		RecordingActive: true,
		SplitSupported:  true,
		LastSeenAt:      now,
	}); err != nil {
		t.Fatal(err)
	}

	ownerCl, _ := loginClient(t, ts.URL, "owner", "return_to=/test-arc")
	setLatestChunkEnd := func(end time.Time) {
		t.Helper()
		if err := st.UpsertCabTimeline(ctx, cloudstore.CabTimeline{
			CabID:      "cab-1",
			ArcadeSlug: "test-arc",
			Chunks: []cloudstore.DVRChunkMeta{
				{
					ID:          "chunk-1",
					Filename:    "chunk-1.mkv",
					StartTime:   end.Add(-5 * time.Minute),
					EndTime:     end,
					DurationSec: 300,
					SizeBytes:   1024,
				},
			},
			UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	getTimeline := func(query string) map[string]any {
		t.Helper()
		resp, err := ownerCl.Get(ts.URL + "/api/arcades/test-arc/cabs/cab-1/dvr/timeline" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET timeline%s = %d: %s", query, resp.StatusCode, string(body))
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	pendingCount := func() int {
		t.Helper()
		cmds, err := st.ListPendingCommandsByCab(ctx, "cab-1", time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		return len(cmds)
	}

	// 1. Stale chunk without auto_flush=1 -> no command.
	setLatestChunkEnd(now.Add(-90 * time.Second))
	if out := getTimeline(""); out["auto_flush_command"] != nil || pendingCount() != 0 {
		t.Fatalf("expected no auto-flush without param, got %+v (pending=%d)", out["auto_flush_command"], pendingCount())
	}

	// 2. Fresh chunk (5s ago < 20s) with auto_flush=1 -> no command.
	setLatestChunkEnd(time.Now().UTC().Add(-5 * time.Second))
	if out := getTimeline("?auto_flush=1"); out["auto_flush_command"] != nil || pendingCount() != 0 {
		t.Fatalf("expected no auto-flush for fresh chunk, got %+v (pending=%d)", out["auto_flush_command"], pendingCount())
	}

	// 3. Stale chunk but SplitSupported == false -> no command.
	setLatestChunkEnd(time.Now().UTC().Add(-90 * time.Second))
	if err := st.UpdateCabHeartbeat(ctx, "cab-1", cloudstore.CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		SplitSupported:  false,
		SeenAt:          time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if out := getTimeline("?auto_flush=1"); out["auto_flush_command"] != nil || pendingCount() != 0 {
		t.Fatalf("expected no auto-flush when SplitSupported=false, got %+v (pending=%d)", out["auto_flush_command"], pendingCount())
	}

	// 4. Online, recording, SplitSupported=true, latest chunk 90s ago -> queues 1 command.
	if err := st.UpdateCabHeartbeat(ctx, "cab-1", cloudstore.CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		SplitSupported:  true,
		SeenAt:          time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	out := getTimeline("?auto_flush=1")
	cmdObj, ok := out["auto_flush_command"].(map[string]any)
	if !ok || cmdObj["type"] != "split_now" || cmdObj["id"] == "" {
		t.Fatalf("expected auto_flush_command split_now, got %+v", out["auto_flush_command"])
	}
	if got := pendingCount(); got != 1 {
		t.Fatalf("pending commands = %d, want 1", got)
	}

	// 5. Immediate repeat with auto_flush=1 -> rate-limited (45s cooldown), still 1 command.
	if out2 := getTimeline("?auto_flush=1"); out2["auto_flush_command"] != nil || pendingCount() != 1 {
		t.Fatalf("expected cooldown to suppress second auto-flush, got %+v (pending=%d)", out2["auto_flush_command"], pendingCount())
	}
}

func TestPerArcadeDecoupledYouTubeOAuth(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	var (
		mu           sync.Mutex
		userinfoHits int
	)
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			mu.Lock()
			userinfoHits++
			mu.Unlock()
			users := map[string]map[string]any{
				"Bearer tok-alice": {"sub": "sub-alice"},
			}
			u, ok := users[r.Header.Get("Authorization")]
			if !ok {
				http.Error(w, "unexpected userinfo call for "+r.Header.Get("Authorization"), http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	for _, slug := range []string{"arcade-a", "arcade-b"} {
		if err := st.CreateArcade(ctx, cloudstore.Arcade{Slug: slug, Name: slug, OwnerSub: "sub-alice", Timezone: "UTC"}); err != nil {
			t.Fatal(err)
		}
		tokHash := crypto.HashToken("tok-" + slug)
		if err := st.UpsertCab(ctx, cloudstore.Cab{ID: "cab-" + slug, ArcadeSlug: slug, Name: "Cab " + slug, DaemonTokenHash: tokHash}); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if err := st.CreateClip(ctx, cloudstore.Clip{
			ID:         "clip-" + slug,
			ArcadeSlug: slug,
			CabID:      "cab-" + slug,
			CabName:    "Cab " + slug,
			UserSub:    "sub-alice",
			Title:      "Clip " + slug,
			Status:     cloudstore.ClipStatusReady,
			SizeBytes:  1024,
			CreatedAt:  now,
			UpdatedAt:  now,
			ExpiresAt:  now.Add(24 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Unauthenticated scope=youtube redirects with auth_error=signin_required.
	unauthJar, _ := cookiejar.New(nil)
	unauthCl := &http.Client{
		Jar: unauthJar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	unauthResp, err := unauthCl.Get(ts.URL + "/auth/google/login?arcade=arcade-a&scope=youtube&return_to=/arcade-a")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusFound || !strings.Contains(unauthResp.Header.Get("Location"), "auth_error=signin_required") {
		t.Fatalf("unauth youtube login = (%d, %q), want 302 signin_required", unauthResp.StatusCode, unauthResp.Header.Get("Location"))
	}

	// Sign in as Alice (1 userinfo hit).
	aliceCl, _ := loginClient(t, ts.URL, "alice", "return_to=/arcade-a")
	mu.Lock()
	hitsAfterSignIn := userinfoHits
	mu.Unlock()
	if hitsAfterSignIn != 1 {
		t.Fatalf("userinfoHits after sign-in = %d, want 1", hitsAfterSignIn)
	}

	getMe := func(slug string) (sub string, ytConnected bool, displayName string) {
		t.Helper()
		resp, err := aliceCl.Get(ts.URL + "/api/arcades/" + slug + "/me")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			User struct {
				Sub              string `json:"sub"`
				DisplayName      string `json:"display_name"`
				YouTubeConnected bool   `json:"youtube_connected"`
			} `json:"user"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return body.User.Sub, body.User.YouTubeConnected, body.User.DisplayName
	}

	// Connect Brand Account A to arcade-a without calling userinfo or changing session sub.
	_, authURLA := loginWithExistingClient(t, aliceCl, ts.URL, "brand-a", "arcade=arcade-a&scope=youtube&return_to=/arcade-a")
	if got := authURLA.Query().Get("scope"); got != auth.ScopeYouTubeUploadOnly {
		t.Fatalf("arcade-a scope = %q, want %q", got, auth.ScopeYouTubeUploadOnly)
	}
	mu.Lock()
	hitsAfterBrandA := userinfoHits
	mu.Unlock()
	if hitsAfterBrandA != 1 {
		t.Fatalf("userinfoHits after brand-a link = %d, want 1 (must not call userinfo)", hitsAfterBrandA)
	}

	subA, connA, _ := getMe("arcade-a")
	if subA != "sub-alice" || !connA {
		t.Fatalf("arcade-a me = (sub=%q, yt=%v), want (sub-alice, true)", subA, connA)
	}
	subB, connB, _ := getMe("arcade-b")
	if subB != "sub-alice" || connB {
		t.Fatalf("arcade-b me = (sub=%q, yt=%v), want (sub-alice, false)", subB, connB)
	}

	// Uploading on arcade-b fails with 401 youtube_not_connected.
	upBUnconn, _ := aliceCl.Post(ts.URL+"/api/arcades/arcade-b/clips/clip-arcade-b/upload", "application/json", bytes.NewBufferString(`{}`))
	var errB map[string]any
	_ = json.NewDecoder(upBUnconn.Body).Decode(&errB)
	_ = upBUnconn.Body.Close()
	if upBUnconn.StatusCode != http.StatusUnauthorized || errB["error_code"] != "youtube_not_connected" {
		t.Fatalf("arcade-b upload before connect = (%d, %+v)", upBUnconn.StatusCode, errB)
	}

	// Connect Brand Account B to arcade-b.
	_, _ = loginWithExistingClient(t, aliceCl, ts.URL, "brand-b", "arcade=arcade-b&scope=youtube&return_to=/arcade-b")
	mu.Lock()
	hitsAfterBrandB := userinfoHits
	mu.Unlock()
	if hitsAfterBrandB != 1 {
		t.Fatalf("userinfoHits after brand-b link = %d, want 1", hitsAfterBrandB)
	}

	// Updating display name on arcade-a must preserve arcade-a YouTube connection.
	profReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/arcade-a/profile", bytes.NewBufferString(`{"display_name":"AliceBrand"}`))
	profResp, err := aliceCl.Do(profReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = profResp.Body.Close()
	if profResp.StatusCode != http.StatusOK {
		t.Fatalf("update profile = %d, want 200", profResp.StatusCode)
	}
	_, connAAfterRename, nameA := getMe("arcade-a")
	if !connAAfterRename || nameA != "AliceBrand" {
		t.Fatalf("arcade-a after rename = (yt=%v, name=%q), want (true, AliceBrand)", connAAfterRename, nameA)
	}

	// Queue uploads on both arcades and verify each daemon claims its arcade's own token.
	queueAndClaim := func(slug string) string {
		t.Helper()
		resp, err := aliceCl.Post(ts.URL+"/api/arcades/"+slug+"/clips/clip-"+slug+"/upload", "application/json", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		var up struct {
			Job cloudstore.Job `json:"job"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&up)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("upload %s = %d", slug, resp.StatusCode)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/jobs/"+up.Job.ID+"/claim", nil)
		req.Header.Set("Authorization", "Bearer tok-"+slug)
		claimResp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer claimResp.Body.Close()
		var claim struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(claimResp.Body).Decode(&claim)
		if claimResp.StatusCode != http.StatusOK {
			t.Fatalf("claim %s = %d", slug, claimResp.StatusCode)
		}
		return claim.AccessToken
	}

	if got := queueAndClaim("arcade-a"); got != "tok-brand-a" {
		t.Fatalf("arcade-a claimed token = %q, want tok-brand-a", got)
	}
	if got := queueAndClaim("arcade-b"); got != "tok-brand-b" {
		t.Fatalf("arcade-b claimed token = %q, want tok-brand-b", got)
	}

	// Disconnect arcade-a only; arcade-b stays connected.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/arcade-a/youtube", nil)
	delResp, err := aliceCl.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("disconnect arcade-a = %d, want 200", delResp.StatusCode)
	}
	if _, connA2, nameA2 := getMe("arcade-a"); connA2 || nameA2 != "AliceBrand" {
		t.Fatalf("arcade-a after disconnect = (yt=%v, name=%q), want (false, AliceBrand)", connA2, nameA2)
	}
	if _, connB2, _ := getMe("arcade-b"); !connB2 {
		t.Fatalf("arcade-b should remain connected after disconnecting arcade-a")
	}
}

func TestLegalPagesInjectContactEmail(t *testing.T) {
	extractConfig := func(t *testing.T, tsURL, path string) map[string]any {
		t.Helper()
		resp, err := http.Get(tsURL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		const marker = `<script id="stream-cab-config" type="application/json">`
		s := string(body)
		idx := strings.Index(s, marker)
		if idx < 0 {
			t.Fatalf("GET %s missing stream-cab-config script tag", path)
		}
		rest := s[idx+len(marker):]
		end := strings.Index(rest, `</script>`)
		if end < 0 {
			t.Fatalf("GET %s unterminated stream-cab-config script tag", path)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(rest[:end]), &cfg); err != nil {
			t.Fatalf("GET %s invalid JSON config: %v", path, err)
		}
		return cfg
	}

	for _, tc := range []struct {
		name string
		val  string
		want string
	}{
		{name: "configured", val: "  support@example.test  ", want: "support@example.test"},
		{name: "unset", val: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			box, err := crypto.NewBox(make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(tmp, "blobs"))
			if err != nil {
				t.Fatal(err)
			}
			defer blobs.Close()

			srv := New(st, blobs, nil, Config{
				PublicBaseURL: "https://example.test",
				ContactEmail:  tc.val,
			})
			ts := httptest.NewServer(srv)
			defer ts.Close()

			for _, path := range []string{"/privacy", "/terms"} {
				cfg := extractConfig(t, ts.URL, path)
				got, ok := cfg["contact_email"].(string)
				if !ok || got != tc.want {
					t.Fatalf("GET %s contact_email = %#v, want %q", path, cfg["contact_email"], tc.want)
				}
			}
		})
	}
}

func TestDeleteClipAndBlobCleanup(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	srv := New(st, blobs, nil, Config{PublicBaseURL: "https://example.test"})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{Slug: "arc", Name: "Arc", OwnerSub: "alice"}); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"alice", "bob"} {
		if err := st.UpsertUser(ctx, cloudstore.User{GoogleSub: sub}); err != nil {
			t.Fatal(err)
		}
	}
	aliceTok, err := st.CreateSession(ctx, "alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bobTok, err := st.CreateSession(ctx, "bob", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	blobKey := "arc/cab-1/clips/clip-del-1.mp4"
	if err := blobs.Put(ctx, blobKey, "video/mp4", strings.NewReader("fake-mp4")); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.CreateClip(ctx, cloudstore.Clip{
		ID:           "clip-del-1",
		ArcadeSlug:   "arc",
		CabID:        "cab-1",
		UserSub:      "alice",
		Title:        "Alice Clip",
		Status:       cloudstore.ClipStatusReady,
		VideoBlobKey: blobKey,
		CreatedAt:    now,
		ExpiresAt:    now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	doDelete := func(tok string) int {
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/arc/clips/clip-del-1", nil)
		if tok != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := doDelete(""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated DELETE status = %d, want 401", code)
	}
	if code := doDelete(bobTok); code != http.StatusNotFound {
		t.Fatalf("other user DELETE status = %d, want 404", code)
	}
	if code := doDelete(aliceTok); code != http.StatusOK {
		t.Fatalf("owner DELETE status = %d, want 200", code)
	}
	if _, _, _, err := blobs.Open(ctx, blobKey); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Fatalf("blob still exists after DELETE: err = %v", err)
	}
	if _, err := st.GetClip(ctx, "clip-del-1"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Fatalf("clip still exists after DELETE: err = %v", err)
	}
	if code := doDelete(aliceTok); code != http.StatusNotFound {
		t.Fatalf("second DELETE status = %d, want 404", code)
	}
}

func TestSecurityHeadersAndSecurityTxt(t *testing.T) {
	tmp := t.TempDir()
	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	// SecureCookies=true enables HSTS; ContactEmail populates security.txt.
	srv := New(st, blobs, nil, Config{
		PublicBaseURL: "https://example.test",
		SecureCookies: true,
		ContactEmail:  "sec@example.test",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/.well-known/security.txt")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("security.txt status = %d, want 200", resp.StatusCode)
	}
	if hsts := resp.Header.Get("Strict-Transport-Security"); !strings.Contains(hsts, "max-age=31536000") {
		t.Fatalf("Strict-Transport-Security = %q, want max-age=31536000", hsts)
	}
	txt := string(body)
	for _, want := range []string{
		"Contact: mailto:sec@example.test",
		"Canonical: https://example.test/.well-known/security.txt",
		"Expires: ",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("security.txt missing %q:\n%s", want, txt)
		}
	}

	// SecureCookies=false omits HSTS for local HTTP dev.
	httpSrv := New(st, blobs, nil, Config{PublicBaseURL: "http://localhost:8080", SecureCookies: false})
	hts := httptest.NewServer(httpSrv)
	defer hts.Close()
	hresp, err := http.Get(hts.URL + "/robots.txt")
	if err != nil {
		t.Fatal(err)
	}
	rbody, _ := io.ReadAll(hresp.Body)
	_ = hresp.Body.Close()
	if hsts := hresp.Header.Get("Strict-Transport-Security"); hsts != "" {
		t.Fatalf("expected no HSTS on HTTP, got %q", hsts)
	}
	if !strings.Contains(string(rbody), "Allow: /.well-known/security.txt") {
		t.Fatalf("robots.txt missing security.txt Allow line: %q", string(rbody))
	}
}

func TestPackedPreviewEndpoints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)
	defer mockGoogle.Close()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}
	srv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "pack-arc",
		Name:     "Pack Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}
	const daemonTok = "pack-daemon-token"
	if err := st.UpsertCab(ctx, cloudstore.Cab{
		ID:              "cab-1",
		ArcadeSlug:      "pack-arc",
		Name:            "Cab 1",
		DaemonTokenHash: crypto.HashToken(daemonTok),
	}); err != nil {
		t.Fatal(err)
	}

	sheetBytes := []byte("FILMSTRIP_JPEG_BYTES")
	frame0Bytes := []byte("HD_720P_FRAME_ZERO")
	frame1Bytes := []byte("HD_720P_FRAME_ONE_EXTRA")
	packBytes := append(append(append([]byte{}, sheetBytes...), frame0Bytes...), frame1Bytes...)

	// 1. Daemon uploads packed preview via ?format=pack
	putReq, err := http.NewRequest(http.MethodPut, ts.URL+"/daemon/v1/dvr/chunks/chunk-hd/sprite?format=pack", bytes.NewReader(packBytes))
	if err != nil {
		t.Fatal(err)
	}
	putReq.Header.Set("Authorization", "Bearer "+daemonTok)
	putReq.Header.Set("Content-Type", "application/octet-stream")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	var putOut struct {
		SpriteBlobKey string `json:"sprite_blob_key"`
	}
	if err := json.NewDecoder(putResp.Body).Decode(&putOut); err != nil {
		t.Fatal(err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK || !strings.HasSuffix(putOut.SpriteBlobKey, "/sprites/chunk-hd.pack") {
		t.Fatalf("pack upload = (%d, %q)", putResp.StatusCode, putOut.SpriteBlobKey)
	}

	// 2. Daemon publishes timeline with sprite_byte_len and frame_sizes
	now := time.Now().UTC().Truncate(time.Second)
	tlBody, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{
			{
				"id":                  "chunk-hd",
				"filename":            "chunk-hd.mkv",
				"start_time":          now.Add(-10 * time.Second),
				"end_time":            now,
				"duration_sec":        10,
				"size_bytes":          1024,
				"sprite_blob_key":     putOut.SpriteBlobKey,
				"sprite_cols":         10,
				"sprite_rows":         1,
				"sprite_tile_w":       240,
				"sprite_tile_h":       136,
				"sprite_interval_sec": 5,
				"sprite_frames":       2,
				"sprite_byte_len":     len(sheetBytes),
				"frame_sizes":         []int{len(frame0Bytes), len(frame1Bytes)},
			},
		},
	})
	tlReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(tlBody))
	tlReq.Header.Set("Authorization", "Bearer "+daemonTok)
	tlReq.Header.Set("Content-Type", "application/json")
	tlResp, err := http.DefaultClient.Do(tlReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT timeline status = %d, want 200", tlResp.StatusCode)
	}

	// 3. Unauthenticated frame fetch is rejected
	unauthResp, err := http.Get(ts.URL + "/api/arcades/pack-arc/cabs/cab-1/dvr/chunks/chunk-hd/frames/0")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated frame status = %d, want 401", unauthResp.StatusCode)
	}

	// 4. Authenticated owner fetches timeline and verifies frame_url_template + hd_frames
	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/pack-arc")
	getTLResp, err := ownerCl.Get(ts.URL + "/api/arcades/pack-arc/cabs/cab-1/dvr/timeline")
	if err != nil {
		t.Fatal(err)
	}
	var tlOut struct {
		Chunks []struct {
			SpriteURL        string `json:"sprite_url"`
			FrameURLTemplate string `json:"frame_url_template"`
			HDFrames         int    `json:"hd_frames"`
		} `json:"chunks"`
	}
	if err := json.NewDecoder(getTLResp.Body).Decode(&tlOut); err != nil {
		t.Fatal(err)
	}
	_ = getTLResp.Body.Close()
	if len(tlOut.Chunks) != 1 || tlOut.Chunks[0].HDFrames != 2 ||
		tlOut.Chunks[0].FrameURLTemplate != "/api/arcades/pack-arc/cabs/cab-1/dvr/chunks/chunk-hd/frames/{index}" {
		t.Fatalf("unexpected timeline chunk: %+v", tlOut.Chunks)
	}

	// 5. GET .../sprite returns exact filmstrip slice
	fetchBytes := func(path string) (int, []byte, http.Header) {
		t.Helper()
		resp, err := ownerCl.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, b, resp.Header
	}
	code, gotSheet, hdr := fetchBytes(tlOut.Chunks[0].SpriteURL)
	if code != http.StatusOK || string(gotSheet) != string(sheetBytes) {
		t.Fatalf("GET sprite = (%d, %q), want (200, %q)", code, string(gotSheet), string(sheetBytes))
	}
	if hdr.Get("Content-Type") != "image/jpeg" || !strings.Contains(hdr.Get("Cache-Control"), "immutable") {
		t.Fatalf("unexpected sprite headers: CT=%q CC=%q", hdr.Get("Content-Type"), hdr.Get("Cache-Control"))
	}

	// 6. GET .../frames/0 and .../frames/1 return exact 720p slices
	code0, got0, _ := fetchBytes(strings.ReplaceAll(tlOut.Chunks[0].FrameURLTemplate, "{index}", "0"))
	if code0 != http.StatusOK || string(got0) != string(frame0Bytes) {
		t.Fatalf("GET frame 0 = (%d, %q), want (200, %q)", code0, string(got0), string(frame0Bytes))
	}
	code1, got1, _ := fetchBytes(strings.ReplaceAll(tlOut.Chunks[0].FrameURLTemplate, "{index}", "1"))
	if code1 != http.StatusOK || string(got1) != string(frame1Bytes) {
		t.Fatalf("GET frame 1 = (%d, %q), want (200, %q)", code1, string(got1), string(frame1Bytes))
	}

	// 7. Out-of-bounds frame index returns 404
	codeOOB, _, _ := fetchBytes(strings.ReplaceAll(tlOut.Chunks[0].FrameURLTemplate, "{index}", "2"))
	if codeOOB != http.StatusNotFound {
		t.Fatalf("GET frame 2 (OOB) = %d, want 404", codeOOB)
	}
}

func TestArchiveUploadJobs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}
	srv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "arch-arc",
		Name:     "Archive Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	seedJobs := []cloudstore.Job{
		{ID: "job-done-1", ArcadeSlug: "arch-arc", CabID: "cab-1", ClipID: "clip-1", UserSub: "sub-owner-a", Title: "Song 1", Status: cloudstore.JobStatusDone, YouTubeVideoID: "vid1", CreatedAt: now},
		{ID: "job-done-2", ArcadeSlug: "arch-arc", CabID: "cab-1", ClipID: "clip-2", UserSub: "sub-owner-a", Title: "Song 2", Status: cloudstore.JobStatusDone, YouTubeVideoID: "vid2", CreatedAt: now.Add(time.Second)},
		{ID: "job-uploading", ArcadeSlug: "arch-arc", CabID: "cab-1", ClipID: "clip-3", UserSub: "sub-owner-a", Title: "Song 3", Status: cloudstore.JobStatusUploading, CreatedAt: now.Add(2 * time.Second)},
	}
	for _, j := range seedJobs {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/arch-arc")

	// 1. Archiving an in-progress job is rejected with 400.
	resp, err := ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/job-uploading/archive", "application/json", strings.NewReader(`{"archived":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("archive uploading job status = %d, want 400", resp.StatusCode)
	}

	// 2. Archiving and unarchiving a completed job works.
	resp, err = ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/job-done-1/archive", "application/json", strings.NewReader(`{"archived":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var oneOut struct {
		Job cloudstore.Job `json:"job"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&oneOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !oneOut.Job.Archived {
		t.Fatalf("archive job-done-1 = (%d, archived=%v), want (200, true)", resp.StatusCode, oneOut.Job.Archived)
	}

	resp, err = ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/job-done-1/archive", "application/json", strings.NewReader(`{"archived":false}`))
	if err != nil {
		t.Fatal(err)
	}
	var unarchOut struct {
		Job cloudstore.Job `json:"job"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&unarchOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || unarchOut.Job.Archived {
		t.Fatalf("unarchive job-done-1 = (%d, archived=%v), want (200, false)", resp.StatusCode, unarchOut.Job.Archived)
	}

	// 3. Archive-all archives both done jobs and leaves the uploading job active.
	resp, err = ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/archive-all", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var allOut struct {
		ArchivedCount int `json:"archived_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&allOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || allOut.ArchivedCount != 2 {
		t.Fatalf("archive-all = (%d, count=%d), want (200, 2)", resp.StatusCode, allOut.ArchivedCount)
	}

	j1, _ := st.GetJob(ctx, "job-done-1")
	j2, _ := st.GetJob(ctx, "job-done-2")
	j3, _ := st.GetJob(ctx, "job-uploading")
	if !j1.Archived || !j2.Archived || j3.Archived {
		t.Fatalf("unexpected archived flags: done1=%v done2=%v uploading=%v", j1.Archived, j2.Archived, j3.Archived)
	}
}

func TestArcadeRouteAliases(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "alias-arc",
		Name:     "Alias Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, blobs, nil, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if !cloudstore.IsReservedSlug("arcade") || !cloudstore.IsReservedSlug("a") {
		t.Fatal("expected both 'a' and 'arcade' to be reserved slugs")
	}

	var firstBody string
	for _, path := range []string{"/a/alias-arc", "/a/alias-arc/", "/arcade/alias-arc", "/arcade/alias-arc/"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		if !strings.Contains(string(b), `"slug":"alias-arc"`) {
			t.Fatalf("GET %s missing arcade config slug", path)
		}
		if firstBody == "" {
			firstBody = string(b)
		} else if string(b) != firstBody {
			t.Fatalf("GET %s body differed from /a/alias-arc", path)
		}
	}

	// Root /{slug} is no longer matched as an arcade, freeing top-level paths.
	for _, path := range []string{"/alias-arc", "/a/missing-arc", "/arcade/missing-arc"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestGameDetectionAdminAndTimelineAnnotations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}
	srv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "piu-arc",
		Name:     "PIU Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}
	const daemonTok = "piu-daemon-tok"
	if err := st.UpsertCab(ctx, cloudstore.Cab{
		ID:              "cab-piu",
		ArcadeSlug:      "piu-arc",
		Name:            "Phoenix Cab",
		DaemonTokenHash: crypto.HashToken(daemonTok),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-alice",
		DisplayName: "Alice",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCabMember(ctx, cloudstore.CabMember{
		CabID:       "cab-piu",
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-alice",
		DisplayName: "Alice",
		Status:      cloudstore.MemberApproved,
		Role:        cloudstore.RoleMember,
	}); err != nil {
		t.Fatal(err)
	}

	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/a/piu-arc")
	aliceCl, _ := loginClient(t, ts.URL, "alice", "return_to=/a/piu-arc")

	// 1. Admin configures game_type & obs_capture_source on cab.
	updReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/piu-arc/admin/cabs/cab-piu",
		strings.NewReader(`{"name":"Phoenix Cab","game_type":"piu_phoenix_2","obs_capture_source":"Capture Card"}`))
	updReq.Header.Set("Content-Type", "application/json")
	updResp, err := ownerCl.Do(updReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = updResp.Body.Close()
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT cab game config status = %d, want 200", updResp.StatusCode)
	}

	// 2. Non-admin cannot set game tags (prevents spoofing another player's AMPass).
	spoofReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/piu-arc/admin/game-tags",
		strings.NewReader(`{"user_sub":"sub-alice","game_type":"piu_phoenix_2","tag":"OCTANE#5357"}`))
	spoofReq.Header.Set("Content-Type", "application/json")
	spoofResp, err := aliceCl.Do(spoofReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = spoofResp.Body.Close()
	if spoofResp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin PUT game-tags status = %d, want 403", spoofResp.StatusCode)
	}

	// 3. Daemon heartbeat returns configured game_type & obs_capture_source.
	hbReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/heartbeat",
		strings.NewReader(`{"obs_connected":true,"recording_active":true,"obs_sources":["Capture Card","Pad Cam"]}`))
	hbReq.Header.Set("Authorization", "Bearer "+daemonTok)
	hbReq.Header.Set("Content-Type", "application/json")
	hbResp, err := http.DefaultClient.Do(hbReq)
	if err != nil {
		t.Fatal(err)
	}
	var hbOut struct {
		GameType         string `json:"game_type"`
		OBSCaptureSource string `json:"obs_capture_source"`
	}
	if err := json.NewDecoder(hbResp.Body).Decode(&hbOut); err != nil {
		t.Fatal(err)
	}
	_ = hbResp.Body.Close()
	if hbResp.StatusCode != http.StatusOK || hbOut.GameType != "piu_phoenix_2" || hbOut.OBSCaptureSource != "Capture Card" {
		t.Fatalf("heartbeat unexpected: (%d, %+v)", hbResp.StatusCode, hbOut)
	}

	// 4. Daemon uploads timeline with an unmapped raw AMPass annotation.
	now := time.Now().UTC().Truncate(time.Second)
	tlBody, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{},
		"annotations": []map[string]any{
			{
				"start_time": now.Add(-6 * time.Minute),
				"end_time":   now,
				"side":       1,
				"raw_tags":   []string{"octane #5357"},
			},
		},
		"songs": []map[string]any{
			{
				"start_time": now.Add(-3 * time.Minute),
				"end_time":   now,
				"title":      "Gargoyle - FULL SONG -",
				"players": []map[string]any{
					{"raw_tag": "octane #5357", "side": 1, "chart": "S21", "score": 853216},
				},
			},
		},
	})
	tlReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(tlBody))
	tlReq.Header.Set("Authorization", "Bearer "+daemonTok)
	tlReq.Header.Set("Content-Type", "application/json")
	tlResp, err := http.DefaultClient.Do(tlReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusOK {
		t.Fatalf("POST timeline status = %d, want 200", tlResp.StatusCode)
	}

	// 5. Admin overview surfaces OCTANE#5357 as a recent unmapped tag.
	ovResp, err := ownerCl.Get(ts.URL + "/api/arcades/piu-arc/admin/overview")
	if err != nil {
		t.Fatal(err)
	}
	var ovOut struct {
		RecentUnmappedTags []struct {
			Tag string `json:"tag"`
		} `json:"recent_unmapped_tags"`
	}
	if err := json.NewDecoder(ovResp.Body).Decode(&ovOut); err != nil {
		t.Fatal(err)
	}
	_ = ovResp.Body.Close()
	if len(ovOut.RecentUnmappedTags) != 1 || ovOut.RecentUnmappedTags[0].Tag != "OCTANE#5357" {
		t.Fatalf("expected unmapped tag OCTANE#5357, got %+v", ovOut.RecentUnmappedTags)
	}

	// 6. Admin maps OCTANE#5357 -> Alice.
	mapReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/piu-arc/admin/game-tags",
		strings.NewReader(`{"user_sub":"sub-alice","game_type":"piu_phoenix_2","tag":"octane #5357"}`))
	mapReq.Header.Set("Content-Type", "application/json")
	mapResp, err := ownerCl.Do(mapReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = mapResp.Body.Close()
	if mapResp.StatusCode != http.StatusOK {
		t.Fatalf("admin PUT game-tags status = %d, want 200", mapResp.StatusCode)
	}

	// 7. Alice fetches timeline and retroactively sees her display name with is_me=true on players and songs.
	getTLResp, err := aliceCl.Get(ts.URL + "/api/arcades/piu-arc/cabs/cab-piu/dvr/timeline")
	if err != nil {
		t.Fatal(err)
	}
	var getTLOut struct {
		Annotations []struct {
			Side    int `json:"side"`
			Players []struct {
				Label  string `json:"label"`
				Mapped bool   `json:"mapped"`
				IsMe   bool   `json:"is_me"`
			} `json:"players"`
		} `json:"annotations"`
		Songs []struct {
			Title   string `json:"title"`
			Players []struct {
				Label  string `json:"label"`
				Chart  string `json:"chart"`
				Score  int    `json:"score"`
				Mapped bool   `json:"mapped"`
				IsMe   bool   `json:"is_me"`
			} `json:"players"`
		} `json:"songs"`
	}
	if err := json.NewDecoder(getTLResp.Body).Decode(&getTLOut); err != nil {
		t.Fatal(err)
	}
	_ = getTLResp.Body.Close()
	if len(getTLOut.Annotations) != 1 || getTLOut.Annotations[0].Side != 1 || len(getTLOut.Annotations[0].Players) != 1 {
		t.Fatalf("unexpected annotations: %+v", getTLOut.Annotations)
	}
	p := getTLOut.Annotations[0].Players[0]
	if p.Label != "Alice" || !p.Mapped || !p.IsMe {
		t.Fatalf("expected resolved player {Alice, mapped=true, is_me=true}, got %+v", p)
	}
	if len(getTLOut.Songs) != 1 || getTLOut.Songs[0].Title != "Gargoyle - FULL SONG -" || len(getTLOut.Songs[0].Players) != 1 {
		t.Fatalf("unexpected songs: %+v", getTLOut.Songs)
	}
	sp := getTLOut.Songs[0].Players[0]
	if sp.Label != "Alice" || !sp.Mapped || !sp.IsMe || sp.Chart != "S21" || sp.Score != 853216 {
		t.Fatalf("unexpected resolved song player: %+v", sp)
	}
}
