package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/auth"
	"github.com/kevinmost/piu-yt-uploader/internal/cloudstore"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
)

type adminTestHarness struct {
	t         *testing.T
	store     *cloudstore.SQLiteStore
	server    *httptest.Server
	googleSrv *httptest.Server
}

func newAdminTestHarness(t *testing.T) *adminTestHarness {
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
				"Bearer tok-global":   {"sub": "sub-global", "email": "global@example.com", "name": "Global Admin"},
				"Bearer tok-cabadmin": {"sub": "sub-cabadmin", "email": "cabadmin@example.com", "name": "Cab Admin"},
				"Bearer tok-player":   {"sub": "sub-player", "email": "player@example.com", "name": "Regular Player"},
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

	cloudSrv := New(st, blobs, googleClient, Config{
		GlobalAdmins:  []string{"global@example.com"},
		SessionTTL:    24 * time.Hour,
		ReplayMaxAge:  48 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
		ActiveWindow:  5 * time.Minute,
	})
	httpSrv := httptest.NewServer(cloudSrv)
	t.Cleanup(httpSrv.Close)

	return &adminTestHarness{
		t:         t,
		store:     st,
		server:    httpSrv,
		googleSrv: googleSrv,
	}
}

func (h *adminTestHarness) loginAs(code string) *http.Client {
	h.t.Helper()
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	lr, err := cl.Get(h.server.URL + "/auth/google/login")
	if err != nil {
		h.t.Fatalf("login %s: %v", code, err)
	}
	_ = lr.Body.Close()
	loc, _ := lr.Location()
	cb, err := cl.Get(h.server.URL + "/auth/google/callback?code=" + code + "&state=" + loc.Query().Get("state"))
	if err != nil {
		h.t.Fatalf("callback %s: %v", code, err)
	}
	_ = cb.Body.Close()
	return cl
}

func (h *adminTestHarness) agentHeartbeat(token string, body map[string]any) (*http.Response, map[string]any) {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/agent/v1/heartbeat", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.server.Client().Do(req)
	if err != nil {
		h.t.Fatalf("heartbeat request: %v", err)
	}
	var parsed map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	_ = resp.Body.Close()
	return resp, parsed
}

func (h *adminTestHarness) agentUploadReplay(token, replayID string, recordedAt time.Time) {
	h.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	metaJSON, _ := json.Marshal(cloudstore.ReplayMeta{
		Filename:    replayID + ".mp4",
		SizeBytes:   123456,
		DurationSec: 120,
		RecordedAt:  recordedAt,
	})
	_ = mw.WriteField("meta", string(metaJSON))
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/agent/v1/replays/"+replayID, &buf)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := h.server.Client().Do(req)
	if err != nil {
		h.t.Fatalf("upload replay %s: %v", replayID, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("upload replay %s status = %d, want 200", replayID, resp.StatusCode)
	}
}

type overviewPayload struct {
	IsGlobalAdmin bool              `json:"is_global_admin"`
	Cabs          []adminCabView    `json:"cabs"`
	RecentUsers   []cloudstore.User `json:"recent_users"`
}

func (h *adminTestHarness) getOverview(cl *http.Client) (int, overviewPayload) {
	h.t.Helper()
	resp, err := cl.Get(h.server.URL + "/api/admin/overview")
	if err != nil {
		h.t.Fatalf("GET /api/admin/overview: %v", err)
	}
	defer resp.Body.Close()
	var out overviewPayload
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestAdminOverviewLiveHealthAndActivityTouch(t *testing.T) {
	h := newAdminTestHarness(t)
	globalClient := h.loginAs("global")
	cabAdminClient := h.loginAs("cabadmin")
	playerClient := h.loginAs("player")

	// Global admin creates a cab with cabadmin@example.com as cab admin.
	createBody := `{"id":"club-cab-live","name":"Club Live Cab","allowed_emails":["player@example.com"],"admin_emails":["cabadmin@example.com"]}`
	resp, err := globalClient.Post(h.server.URL+"/api/admin/cabs", "application/json", bytes.NewBufferString(createBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", resp.StatusCode, err)
	}
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()

	// Regular player is denied admin overview.
	if code, _ := h.getOverview(playerClient); code != http.StatusForbidden {
		t.Fatalf("player overview status = %d, want 403", code)
	}

	// Before any heartbeat, cab is offline; overview also touches cab activity for fast polling.
	code, ovBefore := h.getOverview(globalClient)
	if code != http.StatusOK {
		t.Fatalf("global overview before heartbeat = %d, want 200", code)
	}
	if !ovBefore.IsGlobalAdmin || len(ovBefore.Cabs) != 1 {
		t.Fatalf("unexpected initial overview: %+v", ovBefore)
	}
	if ovBefore.Cabs[0].Online || ovBefore.Cabs[0].OBSConnected || ovBefore.Cabs[0].ReplayBufferActive {
		t.Fatalf("expected cab offline before heartbeat, got %+v", ovBefore.Cabs[0])
	}
	if !ovBefore.Cabs[0].CanDelete {
		t.Fatalf("expected can_delete=true for global admin")
	}

	// Agent sends heartbeat: because admin overview touched cab activity, next_poll_sec should be ActivePollSec (2).
	hbResp, hbData := h.agentHeartbeat(created.CabToken, map[string]any{
		"obs_connected":        true,
		"replay_buffer_active": true,
		"obs_version":          "30.2.3",
		"agent_version":        "v0.4.0-test",
	})
	if hbResp.StatusCode != http.StatusOK {
		t.Fatalf("agent heartbeat status = %d, want 200", hbResp.StatusCode)
	}
	if nextPoll, _ := hbData["next_poll_sec"].(float64); int(nextPoll) != 2 {
		t.Fatalf("next_poll_sec = %v, want 2 (ActivePollSec after admin overview activity touch)", hbData["next_poll_sec"])
	}

	// Sync 2 recent replays and 1 expired replay (72h old, outside 48h ReplayMaxAge).
	now := time.Now().UTC()
	h.agentUploadReplay(created.CabToken, "replay-recent-1", now.Add(-10*time.Minute))
	h.agentUploadReplay(created.CabToken, "replay-recent-2", now.Add(-2*time.Hour))
	h.agentUploadReplay(created.CabToken, "replay-old-1", now.Add(-72*time.Hour))

	// Global admin overview should reflect live health & 2 recent replays.
	code, ovAfter := h.getOverview(globalClient)
	if code != http.StatusOK || len(ovAfter.Cabs) != 1 {
		t.Fatalf("overview after heartbeat: code=%d cabs=%d", code, len(ovAfter.Cabs))
	}
	c := ovAfter.Cabs[0]
	if !c.Online || !c.OBSConnected || !c.ReplayBufferActive {
		t.Fatalf("expected online+obs+replay active, got %+v", c)
	}
	if c.OBSVersion != "30.2.3" || c.AgentVersion != "v0.4.0-test" {
		t.Fatalf("versions mismatch: obs=%q agent=%q", c.OBSVersion, c.AgentVersion)
	}
	if c.LastSeenAt.IsZero() {
		t.Fatal("expected non-zero last_seen_at")
	}
	if c.RecentReplaysCount != 2 {
		t.Fatalf("recent_replays_count = %d, want 2", c.RecentReplaysCount)
	}
	if !c.CanDelete {
		t.Fatal("expected can_delete=true for global admin")
	}
	if len(ovAfter.RecentUsers) < 3 {
		t.Fatalf("expected at least 3 recent users, got %d", len(ovAfter.RecentUsers))
	}

	// Cab admin overview should see the cab with live health, but can_delete=false.
	code, ovCabAdmin := h.getOverview(cabAdminClient)
	if code != http.StatusOK || len(ovCabAdmin.Cabs) != 1 {
		t.Fatalf("cab admin overview: code=%d cabs=%d", code, len(ovCabAdmin.Cabs))
	}
	if ovCabAdmin.IsGlobalAdmin || ovCabAdmin.Cabs[0].CanDelete {
		t.Fatalf("expected non-global cab admin can_delete=false, got %+v", ovCabAdmin)
	}
	if !ovCabAdmin.Cabs[0].Online || ovCabAdmin.Cabs[0].RecentReplaysCount != 2 {
		t.Fatalf("expected live health visible to cab admin, got %+v", ovCabAdmin.Cabs[0])
	}
}

func TestAdminCabEditRotateTokenAndDelete(t *testing.T) {
	h := newAdminTestHarness(t)
	globalClient := h.loginAs("global")
	cabAdminClient := h.loginAs("cabadmin")
	playerClient := h.loginAs("player")

	// Create cab.
	createBody := `{"id":"cab-manage","name":"Original Cab","admin_emails":["cabadmin@example.com"]}`
	resp, err := globalClient.Post(h.server.URL+"/api/admin/cabs", "application/json", bytes.NewBufferString(createBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", resp.StatusCode, err)
	}
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	oldToken := created.CabToken

	// 1. PUT /api/admin/cabs/{cabId} by cab admin updates name and separate allowlists.
	updateBody := `{
		"name": "Updated Arcade Cab #2",
		"allowed_emails": [" Player@Example.com ", "friend@example.com"],
		"trigger_emails": ["officer@example.com"],
		"admin_emails": ["cabadmin@example.com", "global@example.com"]
	}`
	putReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/admin/cabs/cab-manage", bytes.NewBufferString(updateBody))
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := cabAdminClient.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT cab failed: status=%v err=%v", putResp.StatusCode, err)
	}
	_ = putResp.Body.Close()

	_, ov := h.getOverview(globalClient)
	if len(ov.Cabs) != 1 {
		t.Fatalf("expected 1 cab, got %d", len(ov.Cabs))
	}
	c := ov.Cabs[0]
	if c.Name != "Updated Arcade Cab #2" {
		t.Fatalf("name = %q, want Updated Arcade Cab #2", c.Name)
	}
	if !slices.Equal(c.AllowedEmails, []string{"player@example.com", "friend@example.com"}) {
		t.Fatalf("allowed_emails = %v", c.AllowedEmails)
	}
	if !slices.Equal(c.TriggerEmails, []string{"officer@example.com"}) {
		t.Fatalf("trigger_emails = %v", c.TriggerEmails)
	}
	if !slices.Equal(c.AdminEmails, []string{"cabadmin@example.com", "global@example.com"}) {
		t.Fatalf("admin_emails = %v", c.AdminEmails)
	}

	// Regular player cannot edit cab.
	badPutReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/admin/cabs/cab-manage", bytes.NewBufferString(`{"name":"Hacked"}`))
	badPutResp, _ := playerClient.Do(badPutReq)
	_ = badPutResp.Body.Close()
	if badPutResp.StatusCode != http.StatusForbidden {
		t.Fatalf("player PUT cab status = %d, want 403", badPutResp.StatusCode)
	}

	// 2. POST /api/admin/cabs/{cabId}/rotate-token invalidates old token & accepts new token.
	rotResp, err := cabAdminClient.Post(h.server.URL+"/api/admin/cabs/cab-manage/rotate-token", "application/json", nil)
	if err != nil || rotResp.StatusCode != http.StatusOK {
		t.Fatalf("rotate-token status=%v err=%v", rotResp.StatusCode, err)
	}
	var rotated struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(rotResp.Body).Decode(&rotated)
	_ = rotResp.Body.Close()
	if rotated.CabToken == "" || rotated.CabToken == oldToken {
		t.Fatalf("expected distinct new cab token")
	}

	if oldHB, _ := h.agentHeartbeat(oldToken, map[string]any{}); oldHB.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token heartbeat status = %d, want 401", oldHB.StatusCode)
	}
	if newHB, _ := h.agentHeartbeat(rotated.CabToken, map[string]any{"obs_connected": true}); newHB.StatusCode != http.StatusOK {
		t.Fatalf("new token heartbeat status = %d, want 200", newHB.StatusCode)
	}

	// 3. DELETE /api/admin/cabs/{cabId}: 403 for non-global admin (even cab admin) & player.
	delByCabAdmin, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/admin/cabs/cab-manage", nil)
	resCabAdmin, err := cabAdminClient.Do(delByCabAdmin)
	if err != nil {
		t.Fatalf("delete by cab admin: %v", err)
	}
	_ = resCabAdmin.Body.Close()
	if resCabAdmin.StatusCode != http.StatusForbidden {
		t.Fatalf("cab admin DELETE status = %d, want 403", resCabAdmin.StatusCode)
	}

	delByPlayer, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/admin/cabs/cab-manage", nil)
	resPlayer, _ := playerClient.Do(delByPlayer)
	_ = resPlayer.Body.Close()
	if resPlayer.StatusCode != http.StatusForbidden {
		t.Fatalf("player DELETE status = %d, want 403", resPlayer.StatusCode)
	}

	// 404 for unknown cab ID.
	delMissing, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/admin/cabs/nonexistent-cab", nil)
	resMissing, _ := globalClient.Do(delMissing)
	_ = resMissing.Body.Close()
	if resMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("delete nonexistent cab status = %d, want 404", resMissing.StatusCode)
	}

	// 200 {"ok": true} for global admin.
	delReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/admin/cabs/cab-manage", nil)
	delResp, err := globalClient.Do(delReq)
	if err != nil {
		t.Fatalf("global DELETE cab: %v", err)
	}
	var delPayload map[string]any
	_ = json.NewDecoder(delResp.Body).Decode(&delPayload)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("global DELETE status = %d, want 200", delResp.StatusCode)
	}
	if okVal, _ := delPayload["ok"].(bool); !okVal {
		t.Fatalf("DELETE payload = %v, want ok=true", delPayload)
	}

	// Deleted cab is gone from overview, rejects agent token, and returns 404 on second DELETE.
	_, ovAfterDel := h.getOverview(globalClient)
	if len(ovAfterDel.Cabs) != 0 {
		t.Fatalf("expected 0 cabs after delete, got %d", len(ovAfterDel.Cabs))
	}
	if deadHB, _ := h.agentHeartbeat(rotated.CabToken, map[string]any{}); deadHB.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted cab token heartbeat status = %d, want 401", deadHB.StatusCode)
	}
	delAgain, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/admin/cabs/cab-manage", nil)
	resAgain, _ := globalClient.Do(delAgain)
	_ = resAgain.Body.Close()
	if resAgain.StatusCode != http.StatusNotFound {
		t.Fatalf("second DELETE status = %d, want 404", resAgain.StatusCode)
	}
}

type fakeCloudRunUpdater struct {
	latestTag  string
	latestErr  error
	updatedTag string
	updateErr  error
	calls      int
}

func (f *fakeCloudRunUpdater) CheckLatest(_ context.Context, _ bool) (string, error) {
	if f.latestErr != nil {
		return "", f.latestErr
	}
	return f.latestTag, nil
}

func (f *fakeCloudRunUpdater) UpdateToTag(_ context.Context, tag string) (string, error) {
	f.calls++
	if f.updateErr != nil {
		return "", f.updateErr
	}
	f.updatedTag = tag
	return "us-central1-docker.pkg.dev/proj/ghcr/kevinmost/piu-yt-uploader:" + tag, nil
}

func newVersionTestServer(t *testing.T, serverVer string, fake *fakeCloudRunUpdater) *adminTestHarness {
	t.Helper()
	h := newAdminTestHarness(t)
	h.server.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   h.googleSrv.Client(),
		AuthURL:      h.googleSrv.URL + "/auth",
		TokenURL:     h.googleSrv.URL + "/token",
		UserInfoURL:  h.googleSrv.URL + "/userinfo",
	}
	blobs, err := cloudstore.OpenDiskBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })

	srv := New(h.store, blobs, googleClient, Config{
		GlobalAdmins:     []string{"global@example.com"},
		SessionTTL:       24 * time.Hour,
		ServerVersion:    serverVer,
		ReleaseRepo:      "kevinmost/piu-yt-uploader",
		AutoUpdateSecret: "cron-secret-xyz",
		CloudRunUpdater:  fake,
	})
	h.server = httptest.NewServer(srv)
	t.Cleanup(h.server.Close)
	return h
}

func TestHeartbeatDesiredVersion(t *testing.T) {
	// Tagged server version -> heartbeat returns desired_version.
	hTagged := newVersionTestServer(t, "v0.3.0", &fakeCloudRunUpdater{latestTag: "v0.3.0"})
	globalClient := hTagged.loginAs("global")
	resp, err := globalClient.Post(hTagged.server.URL+"/api/admin/cabs", "application/json", bytes.NewBufferString(`{"id":"cab-ver","name":"Cab Ver"}`))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", resp.StatusCode, err)
	}
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()

	hbResp, hbData := hTagged.agentHeartbeat(created.CabToken, map[string]any{"agent_version": "v0.2.0"})
	if hbResp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat status = %d, want 200", hbResp.StatusCode)
	}
	if hbData["desired_version"] != "v0.3.0" || hbData["server_version"] != "v0.3.0" {
		t.Fatalf("unexpected version fields in tagged heartbeat: %+v", hbData)
	}

	// Dev server version -> heartbeat leaves desired_version empty.
	hDev := newVersionTestServer(t, "dev", &fakeCloudRunUpdater{latestTag: "v0.3.0"})
	globalDev := hDev.loginAs("global")
	resp2, err := globalDev.Post(hDev.server.URL+"/api/admin/cabs", "application/json", bytes.NewBufferString(`{"id":"cab-dev","name":"Cab Dev"}`))
	if err != nil || resp2.StatusCode != http.StatusCreated {
		t.Fatalf("create dev cab failed: status=%v err=%v", resp2.StatusCode, err)
	}
	var created2 struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&created2)
	_ = resp2.Body.Close()

	_, hbDev := hDev.agentHeartbeat(created2.CabToken, map[string]any{"agent_version": "v0.2.0"})
	if hbDev["desired_version"] != "" {
		t.Fatalf("expected empty desired_version on dev server, got %v", hbDev["desired_version"])
	}
}

func TestInternalAutoUpdateAndAdminVersionEndpoints(t *testing.T) {
	fake := &fakeCloudRunUpdater{latestTag: "v0.2.0"}
	h := newVersionTestServer(t, "v0.2.0", fake)
	globalClient := h.loginAs("global")
	cabAdminClient := h.loginAs("cabadmin")
	playerClient := h.loginAs("player")

	// Create cab so cabadmin@example.com is a cab-only admin.
	resp, _ := globalClient.Post(h.server.URL+"/api/admin/cabs", "application/json", bytes.NewBufferString(`{"id":"cab-upd","name":"Cab Upd","admin_emails":["cabadmin@example.com"]}`))
	_ = resp.Body.Close()

	// 1. /internal/auto-update rejects missing/wrong bearer token.
	unauthResp, _ := http.Post(h.server.URL+"/internal/auto-update", "application/json", nil)
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", unauthResp.StatusCode)
	}
	badReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/internal/auto-update", nil)
	badReq.Header.Set("Authorization", "Bearer wrong")
	badResp, _ := http.DefaultClient.Do(badReq)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d, want 401", badResp.StatusCode)
	}

	// 2. When already at latest tag -> updated=false, no PATCH call.
	okReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/internal/auto-update", nil)
	okReq.Header.Set("Authorization", "Bearer cron-secret-xyz")
	okResp, _ := http.DefaultClient.Do(okReq)
	var cronPayload map[string]any
	_ = json.NewDecoder(okResp.Body).Decode(&cronPayload)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || cronPayload["updated"] != false || fake.calls != 0 {
		t.Fatalf("expected no-op cron response, status=%d body=%+v calls=%d", okResp.StatusCode, cronPayload, fake.calls)
	}

	// 3. When a newer tag exists -> updated=true, UpdateToTag("v0.3.0") invoked.
	fake.latestTag = "v0.3.0"
	upReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/internal/auto-update", nil)
	upReq.Header.Set("Authorization", "Bearer cron-secret-xyz")
	upResp, _ := http.DefaultClient.Do(upReq)
	var upPayload map[string]any
	_ = json.NewDecoder(upResp.Body).Decode(&upPayload)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK || upPayload["updated"] != true || fake.updatedTag != "v0.3.0" || fake.calls != 1 {
		t.Fatalf("expected cron update to v0.3.0, status=%d body=%+v tag=%q calls=%d", upResp.StatusCode, upPayload, fake.updatedTag, fake.calls)
	}

	// 4. GET /api/admin/version: 403 for player, 200 for cab admin (can_self_update=false), 200 for global admin (can_self_update=true).
	pVer, _ := playerClient.Get(h.server.URL + "/api/admin/version")
	_ = pVer.Body.Close()
	if pVer.StatusCode != http.StatusForbidden {
		t.Fatalf("player /api/admin/version = %d, want 403", pVer.StatusCode)
	}
	cVer, _ := cabAdminClient.Get(h.server.URL + "/api/admin/version")
	var cVerData map[string]any
	_ = json.NewDecoder(cVer.Body).Decode(&cVerData)
	_ = cVer.Body.Close()
	if cVer.StatusCode != http.StatusOK || cVerData["can_self_update"] != false {
		t.Fatalf("cab admin /api/admin/version = %d %+v", cVer.StatusCode, cVerData)
	}
	gVer, _ := globalClient.Get(h.server.URL + "/api/admin/version?force=1")
	var gVerData map[string]any
	_ = json.NewDecoder(gVer.Body).Decode(&gVerData)
	_ = gVer.Body.Close()
	if gVer.StatusCode != http.StatusOK || gVerData["can_self_update"] != true || gVerData["update_available"] != true || gVerData["latest_version"] != "v0.3.0" {
		t.Fatalf("global admin /api/admin/version = %d %+v", gVer.StatusCode, gVerData)
	}

	// 5. POST /api/admin/server-update: 403 for cab-only admin, 200 for global admin.
	cUp, _ := cabAdminClient.Post(h.server.URL+"/api/admin/server-update", "application/json", bytes.NewBufferString(`{"tag":"v0.3.1"}`))
	_ = cUp.Body.Close()
	if cUp.StatusCode != http.StatusForbidden {
		t.Fatalf("cab admin server-update = %d, want 403", cUp.StatusCode)
	}
	gUp, _ := globalClient.Post(h.server.URL+"/api/admin/server-update", "application/json", bytes.NewBufferString(`{"tag":"v0.3.1"}`))
	var gUpData map[string]any
	_ = json.NewDecoder(gUp.Body).Decode(&gUpData)
	_ = gUp.Body.Close()
	if gUp.StatusCode != http.StatusOK || gUpData["updated"] != true || fake.updatedTag != "v0.3.1" || fake.calls != 2 {
		t.Fatalf("global admin server-update = %d %+v tag=%q calls=%d", gUp.StatusCode, gUpData, fake.updatedTag, fake.calls)
	}
}

func TestOAuthSetupPendingMode(t *testing.T) {
	h := newAdminTestHarness(t)
	h.server.Close()

	blobs, err := cloudstore.OpenDiskBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })

	srv := New(h.store, blobs, auth.NewGoogleClient("", "", "http://cloud.local/auth/google/callback"), Config{
		GlobalAdmins:  []string{"global@example.com"},
		SessionTTL:    24 * time.Hour,
		ServerVersion: "v0.3.1",
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	hzResp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	var hz map[string]any
	_ = json.NewDecoder(hzResp.Body).Decode(&hz)
	_ = hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK || hz["oauth_configured"] != false {
		t.Fatalf("/healthz = %d %+v, want 200 oauth_configured=false", hzResp.StatusCode, hz)
	}

	meResp, err := ts.Client().Get(ts.URL + "/api/me")
	if err != nil {
		t.Fatalf("GET /api/me: %v", err)
	}
	var me map[string]any
	_ = json.NewDecoder(meResp.Body).Decode(&me)
	_ = meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK || me["authenticated"] != false || me["oauth_configured"] != false {
		t.Fatalf("/api/me = %d %+v, want 200 authenticated=false oauth_configured=false", meResp.StatusCode, me)
	}

	loginResp, err := ts.Client().Get(ts.URL + "/auth/google/login")
	if err != nil {
		t.Fatalf("GET /auth/google/login: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/auth/google/login status = %d, want 503", loginResp.StatusCode)
	}
}
