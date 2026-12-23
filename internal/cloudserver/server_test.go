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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/daemon"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

type mockDaemonOBS struct {
	mu        sync.Mutex
	replayDir string
	savedFile string
}

func (m *mockDaemonOBS) Status() obs.Status {
	return obs.Status{Connected: true, ReplayBufferActive: true, OBSVersion: "5.5.0"}
}

func (m *mockDaemonOBS) SaveReplayBuffer(_ context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := filepath.Join(m.replayDir, "Replay-triggered.mp4")
	if err := os.WriteFile(p, []byte("triggered-replay-video-bytes"), 0o644); err != nil {
		return "", err
	}
	m.savedFile = p
	return p, nil
}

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

func newMockGoogleServer(t *testing.T) (*httptest.Server, *sync.Mutex, map[string]string) {
	t.Helper()
	var mu sync.Mutex
	lastClientByCode := map[string]string{}
	var mockGoogle *httptest.Server
	mockGoogle = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			if code == "" {
				code = "refreshed"
			}
			mu.Lock()
			lastClientByCode[code] = r.FormValue("client_id")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			tok := r.Header.Get("Authorization")
			users := map[string]map[string]any{
				"Bearer tok-admin":     {"sub": "sub-admin", "email": "admin@example.com", "name": "Admin"},
				"Bearer tok-owner-a":   {"sub": "sub-owner-a", "email": "ownera@example.com", "name": "Owner A"},
				"Bearer tok-owner-b":   {"sub": "sub-owner-b", "email": "ownerb@example.com", "name": "Owner B"},
				"Bearer tok-alice":     {"sub": "sub-alice", "email": "alice@example.com", "name": "Alice"},
				"Bearer tok-alice-yt":  {"sub": "sub-alice", "email": "alice@example.com", "name": "Alice"},
				"Bearer tok-alice-byo": {"sub": "sub-alice", "email": "alice@example.com", "name": "Alice"},
				"Bearer tok-officer":   {"sub": "sub-officer", "email": "officer@example.com", "name": "Officer"},
				"Bearer tok-stranger":  {"sub": "sub-stranger", "email": "stranger@example.com", "name": "Stranger"},
			}
			u, ok := users[tok]
			if !ok {
				http.Error(w, "unknown token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		case "/yt-upload":
			w.Header().Set("Location", mockGoogle.URL+"/yt-session/1")
			w.WriteHeader(http.StatusOK)
		case "/yt-session/1":
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"yt_direct_777"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockGoogle.Close)
	return mockGoogle, &mu, lastClientByCode
}

func TestMultiCabAllowlistsTriggerAndDirectDaemonUpload(t *testing.T) {
	dir := t.TempDir()
	replayDir := filepath.Join(dir, "obs-replays")
	_ = os.MkdirAll(replayDir, 0o755)

	mockGoogle, _, _ := newMockGoogleServer(t)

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
		ClientID:     "shared-cid",
		ClientSecret: "shared-csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	cloudSrv := New(st, blobs, googleClient, Config{
		SuperAdmins:   []string{"admin@example.com"},
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
	})
	httpSrv := httptest.NewServer(cloudSrv)
	defer httpSrv.Close()

	adminClient, _ := loginClient(t, httpSrv.URL, "admin", "return_to=/admin")
	aliceClient, aliceAuthURL := loginClient(t, httpSrv.URL, "alice", "return_to=/club-arcade")
	officerClient, _ := loginClient(t, httpSrv.URL, "officer", "return_to=/club-arcade")
	strangerClient, _ := loginClient(t, httpSrv.URL, "stranger", "return_to=/club-arcade")

	// Default sign-in uses minimal non-sensitive scopes without force consent.
	if got := aliceAuthURL.Query().Get("scope"); got != auth.ScopeSignIn {
		t.Fatalf("sign-in scope = %q, want %q", got, auth.ScopeSignIn)
	}
	if got := aliceAuthURL.Query().Get("prompt"); got != "select_account" {
		t.Fatalf("sign-in prompt = %q, want select_account", got)
	}

	// 1. Super-admin creates arcade.
	arcResp, err := adminClient.Post(httpSrv.URL+"/api/platform/arcades", "application/json",
		bytes.NewBufferString(`{"name":"Club Arcade","slug":"club-arcade","timezone":"America/Los_Angeles","title_prefix":"Club Night"}`))
	if err != nil || arcResp.StatusCode != http.StatusCreated {
		t.Fatalf("create arcade failed: status=%v err=%v", arcResp.StatusCode, err)
	}
	_ = arcResp.Body.Close()

	// 2. Super-admin creates a cab with separate allowed_emails (alice) and trigger_emails (officer).
	createBody := `{"id":"club-cab-1","name":"Club Cab #1","allowed_emails":["alice@example.com"],"trigger_emails":["officer@example.com"]}`
	resp, err := adminClient.Post(httpSrv.URL+"/api/arcades/club-arcade/admin/cabs", "application/json", bytes.NewBufferString(createBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", resp.StatusCode, err)
	}
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if created.CabToken == "" {
		t.Fatal("expected cab_token on cab creation")
	}

	// 3. Stranger is blocked from listing replays and triggering saves.
	sResp, _ := strangerClient.Get(httpSrv.URL + "/api/arcades/club-arcade/cabs/club-cab-1/replays")
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger replays = %d, want 403", sResp.StatusCode)
	}

	// 4. Alice (allowed_emails only) is blocked from triggering remote OBS save.
	aTrig, _ := aliceClient.Post(httpSrv.URL+"/api/arcades/club-arcade/cabs/club-cab-1/trigger-save", "application/json", nil)
	_ = aTrig.Body.Close()
	if aTrig.StatusCode != http.StatusForbidden {
		t.Fatalf("alice trigger-save = %d, want 403", aTrig.StatusCode)
	}

	// 5. Bring up outbound Cab Daemon and send initial heartbeat so cab is Online.
	obsMock := &mockDaemonOBS{replayDir: replayDir}
	lib := media.NewLibrary(replayDir, 48*time.Hour, 20, filepath.Join(dir, "thumbs"), filepath.Join(dir, "preview"), "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)
	ytUploader := &youtube.Uploader{
		HTTPClient:    mockGoogle.Client(),
		UploadInitURL: mockGoogle.URL + "/yt-upload",
		ChunkSize:     1024 * 1024,
	}
	cabDaemon := daemon.New(daemon.Config{
		ServerURL:     httpSrv.URL,
		CabToken:      created.CabToken,
		DaemonVersion: "v0.2.0-test",
		HTTPClient:    httpSrv.Client(),
	}, obsMock, lib, nil, ytUploader)

	if _, err := cabDaemon.PollOnce(context.Background()); err != nil {
		t.Fatalf("initial daemon heartbeat: %v", err)
	}

	// 6. Officer (on trigger_emails) triggers a remote OBS replay save.
	oTrig, err := officerClient.Post(httpSrv.URL+"/api/arcades/club-arcade/cabs/club-cab-1/trigger-save", "application/json", nil)
	if err != nil || oTrig.StatusCode != http.StatusAccepted {
		t.Fatalf("officer trigger-save = %d (err=%v), want 202", oTrig.StatusCode, err)
	}
	var trigRes struct {
		Command cloudstore.Command `json:"command"`
	}
	_ = json.NewDecoder(oTrig.Body).Decode(&trigRes)
	_ = oTrig.Body.Close()
	if trigRes.Command.StatusDetail == "" {
		t.Fatal("expected initial status_detail on trigger-save command")
	}

	// Stranger receives a descriptive 403 containing their email when polling command status.
	forbidResp, err := strangerClient.Get(httpSrv.URL + "/api/arcades/club-arcade/commands/" + trigRes.Command.ID)
	if err != nil {
		t.Fatal(err)
	}
	var forbidBody map[string]any
	_ = json.NewDecoder(forbidResp.Body).Decode(&forbidBody)
	_ = forbidResp.Body.Close()
	if forbidResp.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger get command = %d, want 403", forbidResp.StatusCode)
	}
	errStr, _ := forbidBody["error"].(string)
	if !strings.Contains(errStr, "stranger@example.com") {
		t.Fatalf("stranger get command error = %q, want email included", errStr)
	}

	// Daemon polls, receives save_replay command, triggers OBS, and syncs replay metadata.
	if _, err := cabDaemon.PollOnce(context.Background()); err != nil {
		t.Fatalf("daemon poll for command: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var (
		replayID   string
		doneDetail string
	)
	for time.Now().Before(deadline) {
		cr, _ := officerClient.Get(httpSrv.URL + "/api/arcades/club-arcade/commands/" + trigRes.Command.ID)
		var cp struct {
			Command cloudstore.Command `json:"command"`
		}
		_ = json.NewDecoder(cr.Body).Decode(&cp)
		_ = cr.Body.Close()
		if cp.Command.Status == cloudstore.CommandDone {
			replayID = cp.Command.ResultReplayID
			doneDetail = cp.Command.StatusDetail
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if replayID == "" {
		t.Fatal("timed out waiting for save_replay command to complete")
	}
	if !strings.Contains(doneDetail, "Replay saved & synced") {
		t.Fatalf("done status_detail = %q, want 'Replay saved & synced'", doneDetail)
	}

	// Even if a requester is later removed from trigger_emails, they can still poll their own command.
	if err := st.CreateCommand(context.Background(), cloudstore.Command{
		ID:           "cmd-requested-by-alice",
		ArcadeSlug:   "club-arcade",
		CabID:        "club-cab-1",
		Type:         "save_replay",
		RequestedBy:  "alice@example.com",
		Status:       cloudstore.CommandRunning,
		StatusDetail: "Triggering OBS SaveReplayBuffer…",
		ExpiresAt:    time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatalf("CreateCommand for alice: %v", err)
	}
	aliceCmdResp, err := aliceClient.Get(httpSrv.URL + "/api/arcades/club-arcade/commands/cmd-requested-by-alice")
	if err != nil {
		t.Fatal(err)
	}
	_ = aliceCmdResp.Body.Close()
	if aliceCmdResp.StatusCode != http.StatusOK {
		t.Fatalf("alice get own command = %d, want 200", aliceCmdResp.StatusCode)
	}

	// Older daemons omitting status_detail still get sensible server defaults.
	reqDef, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/daemon/v1/commands/cmd-requested-by-alice/result", bytes.NewBufferString(`{"status":"running"}`))
	reqDef.Header.Set("Authorization", "Bearer "+created.CabToken)
	reqDef.Header.Set("Content-Type", "application/json")
	defResp, err := httpSrv.Client().Do(reqDef)
	if err != nil || defResp.StatusCode != http.StatusOK {
		t.Fatalf("daemon default status update = %v (err=%v), want 200", defResp, err)
	}
	_ = defResp.Body.Close()
	aliceCmd, err := st.GetCommand(context.Background(), "cmd-requested-by-alice")
	if err != nil || aliceCmd.StatusDetail != "Cab daemon is saving replay…" {
		t.Fatalf("default running status_detail = %q (err=%v), want default", aliceCmd.StatusDetail, err)
	}

	// 7. Alice cannot upload before connecting YouTube scope.
	noYTResp, err := aliceClient.Post(httpSrv.URL+"/api/arcades/club-arcade/cabs/club-cab-1/replays/"+replayID+"/upload", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var noYTBody map[string]any
	_ = json.NewDecoder(noYTResp.Body).Decode(&noYTBody)
	_ = noYTResp.Body.Close()
	if noYTResp.StatusCode != http.StatusUnauthorized || noYTBody["error_code"] != "youtube_not_connected" {
		t.Fatalf("upload without YouTube = %d %+v, want 401 youtube_not_connected", noYTResp.StatusCode, noYTBody)
	}

	// 8. Alice connects YouTube scope and queues an upload.
	_, ytAuthURL := loginWithExistingClient(t, aliceClient, httpSrv.URL, "alice-yt", "scope=youtube&arcade=club-arcade&return_to=/club-arcade")
	if got := ytAuthURL.Query().Get("scope"); got != auth.ScopeYouTubeUpload {
		t.Fatalf("youtube scope = %q, want %q", got, auth.ScopeYouTubeUpload)
	}
	if got := ytAuthURL.Query().Get("prompt"); got != "consent select_account" {
		t.Fatalf("youtube prompt = %q, want 'consent select_account'", got)
	}

	upResp, err := aliceClient.Post(httpSrv.URL+"/api/arcades/club-arcade/cabs/club-cab-1/replays/"+replayID+"/upload", "application/json", nil)
	if err != nil || upResp.StatusCode != http.StatusAccepted {
		t.Fatalf("alice upload = %d (err=%v), want 202", upResp.StatusCode, err)
	}
	var upPayload struct {
		Job cloudstore.Job `json:"job"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&upPayload)
	_ = upResp.Body.Close()
	if !strings.HasPrefix(upPayload.Job.Title, "Club Night — ") {
		t.Fatalf("expected arcade title prefix in job title, got %q", upPayload.Job.Title)
	}

	// 9. Daemon polls, claims job (getting short-lived access token), uploads directly to mock YouTube.
	if _, err := cabDaemon.PollOnce(context.Background()); err != nil {
		t.Fatalf("daemon poll for job: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	var completedJob *cloudstore.Job
	for time.Now().Before(deadline) {
		mr, _ := aliceClient.Get(httpSrv.URL + "/api/arcades/club-arcade/me")
		var mp struct {
			Jobs []cloudstore.Job `json:"jobs"`
		}
		_ = json.NewDecoder(mr.Body).Decode(&mp)
		_ = mr.Body.Close()
		if len(mp.Jobs) == 1 && mp.Jobs[0].Status == cloudstore.JobStatusDone {
			j := mp.Jobs[0]
			completedJob = &j
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if completedJob == nil {
		t.Fatal("timed out waiting for direct daemon upload to complete")
	}
	if completedJob.YouTubeVideoID != "yt_direct_777" {
		t.Fatalf("youtube_video_id = %q, want yt_direct_777", completedJob.YouTubeVideoID)
	}
}

func TestBYOAndSharedOAuthTokenScoping(t *testing.T) {
	dir := t.TempDir()
	mockGoogle, mu, lastClientByCode := newMockGoogleServer(t)

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, _ := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "shared-cid",
		ClientSecret: "shared-csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, blobs, googleClient, Config{
		SuperAdmins:   []string{"admin@example.com"},
		PublicBaseURL: "http://cloud.local",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	adminCl, _ := loginClient(t, ts.URL, "admin", "")
	// Create shared arcade and BYO arcade.
	r1, _ := adminCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"Shared Arc","slug":"shared-arc"}`))
	_ = r1.Body.Close()
	r2, _ := adminCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"BYO Arc","slug":"byo-arc"}`))
	_ = r2.Body.Close()

	// Configure BYO OAuth client via client_secret JSON.
	oauthJSON := `{"web":{"client_id":"byo-cid","client_secret":"byo-csec"}}`
	settingsBody, _ := json.Marshal(map[string]any{"oauth_json": oauthJSON})
	sReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/byo-arc/admin/settings", bytes.NewReader(settingsBody))
	sReq.Header.Set("Content-Type", "application/json")
	sResp, err := adminCl.Do(sReq)
	if err != nil || sResp.StatusCode != http.StatusOK {
		t.Fatalf("update BYO settings status=%v err=%v", sResp.StatusCode, err)
	}
	_ = sResp.Body.Close()

	// Alice connects YouTube on shared-arc -> stored under "shared", uses shared-cid.
	aliceCl, sharedAuthURL := loginClient(t, ts.URL, "alice-yt", "scope=youtube&arcade=shared-arc&return_to=/shared-arc")
	if sharedAuthURL.Query().Get("client_id") != "shared-cid" {
		t.Fatalf("shared-arc client_id = %q, want shared-cid", sharedAuthURL.Query().Get("client_id"))
	}

	checkYT := func(slug string) bool {
		resp, err := aliceCl.Get(ts.URL + "/api/arcades/" + slug + "/me")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			User struct {
				YouTubeConnected bool `json:"youtube_connected"`
			} `json:"user"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return body.User.YouTubeConnected
	}

	if !checkYT("shared-arc") {
		t.Fatal("expected alice youtube_connected=true on shared-arc")
	}
	if checkYT("byo-arc") {
		t.Fatal("expected alice youtube_connected=false on byo-arc (custom OAuth scope isolation)")
	}

	// Alice connects YouTube on byo-arc -> stored under "byo-arc", uses byo-cid.
	_, byoAuthURL := loginWithExistingClient(t, aliceCl, ts.URL, "alice-byo", "scope=youtube&arcade=byo-arc&return_to=/byo-arc")
	if byoAuthURL.Query().Get("client_id") != "byo-cid" {
		t.Fatalf("byo-arc client_id = %q, want byo-cid", byoAuthURL.Query().Get("client_id"))
	}
	if !checkYT("byo-arc") {
		t.Fatal("expected alice youtube_connected=true on byo-arc after connecting")
	}

	mu.Lock()
	gotSharedCID := lastClientByCode["alice-yt"]
	gotBYOCID := lastClientByCode["alice-byo"]
	mu.Unlock()
	if gotSharedCID != "shared-cid" || gotBYOCID != "byo-cid" {
		t.Fatalf("token exchange client_ids mismatch: shared=%q byo=%q", gotSharedCID, gotBYOCID)
	}
}

func TestParseOAuthClientJSON(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantID  string
		wantSec string
		wantErr bool
	}{
		{"web", `{"web":{"client_id":"w-id","client_secret":"w-sec"}}`, "w-id", "w-sec", false},
		{"installed", `{"installed":{"client_id":"i-id","client_secret":"i-sec"}}`, "i-id", "i-sec", false},
		{"flat", `{"client_id":"f-id","client_secret":"f-sec"}`, "f-id", "f-sec", false},
		{"missing secret", `{"web":{"client_id":"only-id"}}`, "", "", true},
		{"invalid json", `{nope`, "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, sec, err := ParseOAuthClientJSON([]byte(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got id=%q", id)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if id != tc.wantID || sec != tc.wantSec {
				t.Fatalf("got (%q,%q), want (%q,%q)", id, sec, tc.wantID, tc.wantSec)
			}
		})
	}
}

func TestPresignedR2DirectUploadAndRedirect(t *testing.T) {
	dir := t.TempDir()
	mockGoogle, _, _ := newMockGoogleServer(t)

	var (
		objMu   sync.Mutex
		objects = map[string][]byte{}
	)
	fakeR2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			objMu.Lock()
			objects[r.URL.Path] = data
			objMu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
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
		ClientID:     "shared-cid",
		ClientSecret: "shared-csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, r2, googleClient, Config{
		SuperAdmins:   []string{"admin@example.com"},
		PublicBaseURL: "http://cloud.local",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Verify /healthz reports r2_configured=true and CSP includes fakeR2 origin.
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
	if !strings.Contains(csp, "img-src 'self' data: https://lh3.googleusercontent.com "+fakeR2.URL) ||
		!strings.Contains(csp, "media-src 'self' blob: "+fakeR2.URL) {
		t.Fatalf("CSP missing R2 public host: %q", csp)
	}

	// Create arcade + cab.
	adminCl, _ := loginClient(t, ts.URL, "admin", "")
	r1, _ := adminCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"R2 Arc","slug":"r2-arc"}`))
	_ = r1.Body.Close()
	cabResp, _ := adminCl.Post(ts.URL+"/api/arcades/r2-arc/admin/cabs", "application/json",
		bytes.NewBufferString(`{"id":"r2-cab","name":"R2 Cab","allowed_emails":["alice@example.com"]}`))
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(cabResp.Body).Decode(&created)
	_ = cabResp.Body.Close()

	// 1. Daemon requests presigned PUT URLs.
	pReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/replays/rep1/presign",
		bytes.NewBufferString(`{"has_thumb":true,"has_timelapse":true}`))
	pReq.Header.Set("Authorization", "Bearer "+created.CabToken)
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := ts.Client().Do(pReq)
	if err != nil || pResp.StatusCode != http.StatusOK {
		t.Fatalf("presign status=%v err=%v", pResp.StatusCode, err)
	}
	var presigned struct {
		DirectUpload     bool   `json:"direct_upload"`
		ThumbPutURL      string `json:"thumb_put_url"`
		ThumbBlobKey     string `json:"thumb_blob_key"`
		TimelapsePutURL  string `json:"timelapse_put_url"`
		TimelapseBlobKey string `json:"timelapse_blob_key"`
	}
	_ = json.NewDecoder(pResp.Body).Decode(&presigned)
	_ = pResp.Body.Close()
	if !presigned.DirectUpload {
		t.Fatal("expected direct_upload=true for R2 store")
	}
	if presigned.ThumbBlobKey != "r2-arc/r2-cab/rep1/thumb.jpg" || presigned.TimelapseBlobKey != "r2-arc/r2-cab/rep1/timelapse.mp4" {
		t.Fatalf("unexpected blob keys: %+v", presigned)
	}

	// Upload directly to fake R2 via presigned PUT.
	putThumb, _ := http.NewRequest(http.MethodPut, presigned.ThumbPutURL, bytes.NewBufferString("jpeg-bytes"))
	resThumb, err := fakeR2.Client().Do(putThumb)
	if err != nil || resThumb.StatusCode != http.StatusOK {
		t.Fatalf("direct PUT thumb failed: %v %v", resThumb.StatusCode, err)
	}
	_ = resThumb.Body.Close()

	// 2. Reject cross-tenant blob key injection on JSON commit.
	badCommit, _ := json.Marshal(map[string]any{
		"meta":           map[string]any{"filename": "rep1.mp4"},
		"thumb_blob_key": "other-arc/other-cab/rep1/thumb.jpg",
	})
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/replays/rep1", bytes.NewReader(badCommit))
	badReq.Header.Set("Authorization", "Bearer "+created.CabToken)
	badReq.Header.Set("Content-Type", "application/json")
	badResp, _ := ts.Client().Do(badReq)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-tenant blob key commit = %d, want 400", badResp.StatusCode)
	}

	// 3. Valid JSON commit succeeds.
	okCommit, _ := json.Marshal(map[string]any{
		"meta":             map[string]any{"filename": "rep1.mp4", "recorded_at": time.Now().UTC().Format(time.RFC3339)},
		"thumb_blob_key":   presigned.ThumbBlobKey,
		"preview_blob_key": presigned.TimelapseBlobKey,
	})
	okReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/replays/rep1", bytes.NewReader(okCommit))
	okReq.Header.Set("Authorization", "Bearer "+created.CabToken)
	okReq.Header.Set("Content-Type", "application/json")
	okResp, _ := ts.Client().Do(okReq)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("valid JSON commit = %d, want 200", okResp.StatusCode)
	}

	// 4. Player GET thumb/timelapse returns 302 redirect to presigned R2 GET URL.
	aliceCl, _ := loginClient(t, ts.URL, "alice", "")
	thumbResp, err := aliceCl.Get(ts.URL + "/api/arcades/r2-arc/cabs/r2-cab/replays/rep1/thumb")
	if err != nil {
		t.Fatal(err)
	}
	_ = thumbResp.Body.Close()
	if thumbResp.StatusCode != http.StatusFound {
		t.Fatalf("GET thumb status = %d, want 302", thumbResp.StatusCode)
	}
	loc, _ := thumbResp.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), fakeR2.URL+"/test-bucket/r2-arc/r2-cab/rep1/thumb.jpg?") {
		t.Fatalf("unexpected thumb redirect location: %v", loc)
	}
	if !strings.Contains(loc.RawQuery, "X-Amz-Signature=") {
		t.Fatalf("expected SigV4 signature in redirect URL: %s", loc.String())
	}

	tlResp, err := aliceCl.Get(ts.URL + "/api/arcades/r2-arc/cabs/r2-cab/replays/rep1/timelapse")
	if err != nil {
		t.Fatal(err)
	}
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusFound {
		t.Fatalf("GET timelapse status = %d, want 302", tlResp.StatusCode)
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
		OwnerEmails: []string{"owner@example.com"},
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

	// Pages with injected config.
	for _, tc := range []struct {
		path     string
		wantText string
	}{
		{"/", `<script id="stream-cab-config" type="application/json">`},
		{"/admin", `<script id="stream-cab-config" type="application/json">`},
		{"/admin/", `<script id="stream-cab-config" type="application/json">`},
		{"/neon-arcade", `"mode":"player"`},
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

	// Unknown slug -> 404 HTML.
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

	// Legal & static routes.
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

	// Public directory lookup returns slug & name only.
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
