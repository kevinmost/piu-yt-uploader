package cloudserver

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

type adminTestHarness struct {
	t         *testing.T
	store     *cloudstore.SQLiteStore
	server    *httptest.Server
	googleSrv *httptest.Server
}

func newAdminTestHarness(t *testing.T, extraCfg func(*Config)) *adminTestHarness {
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
				"Bearer tok-super":    {"sub": "sub-super", "email": "super@example.com", "name": "Super Admin"},
				"Bearer tok-creator":  {"sub": "sub-creator", "email": "creator@example.com", "name": "Creator"},
				"Bearer tok-admin-a":  {"sub": "sub-admin-a", "email": "admina@example.com", "name": "Admin A"},
				"Bearer tok-admin-b":  {"sub": "sub-admin-b", "email": "adminb@example.com", "name": "Admin B"},
				"Bearer tok-cabadmin": {"sub": "sub-cabadmin", "email": "cabadmin@example.com", "name": "Cab Admin"},
				"Bearer tok-player-a": {"sub": "sub-player-a", "email": "playera@example.com", "name": "Player A"},
				"Bearer tok-player-b": {"sub": "sub-player-b", "email": "playerb@example.com", "name": "Player B"},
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

	cfg := Config{
		SuperAdmins:   []string{"super@example.com"},
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		ReplayMaxAge:  48 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
		ActiveWindow:  5 * time.Minute,
	}
	if extraCfg != nil {
		extraCfg(&cfg)
	}
	cloudSrv := New(st, blobs, googleClient, cfg)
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
	cl, _ := loginClient(h.t, h.server.URL, code, "")
	return cl
}

func (h *adminTestHarness) createArcade(cl *http.Client, body string) int {
	h.t.Helper()
	resp, err := cl.Post(h.server.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatalf("create arcade: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (h *adminTestHarness) createCab(cl *http.Client, slug, body string) (int, string) {
	h.t.Helper()
	resp, err := cl.Post(h.server.URL+"/api/arcades/"+slug+"/admin/cabs", "application/json", bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatalf("create cab: %v", err)
	}
	var out struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	return resp.StatusCode, out.CabToken
}

func (h *adminTestHarness) daemonHeartbeat(token string, body map[string]any) (*http.Response, map[string]any) {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/daemon/v1/heartbeat", bytes.NewReader(raw))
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

func (h *adminTestHarness) daemonUploadReplay(token, replayID string, recordedAt time.Time) {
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

	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/daemon/v1/replays/"+replayID, &buf)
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
	Arcade        adminArcadeView   `json:"arcade"`
	IsArcadeAdmin bool              `json:"is_arcade_admin"`
	Cabs          []adminCabView    `json:"cabs"`
	RecentUsers   []cloudstore.User `json:"recent_users"`
}

func (h *adminTestHarness) getOverview(cl *http.Client, slug string) (int, overviewPayload) {
	h.t.Helper()
	resp, err := cl.Get(h.server.URL + "/api/arcades/" + slug + "/admin/overview")
	if err != nil {
		h.t.Fatalf("GET overview: %v", err)
	}
	defer resp.Body.Close()
	var out overviewPayload
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestApprovedCreatorsAndArcadeLifecycle(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	superCl := h.loginAs("super")
	creatorCl := h.loginAs("creator")
	playerCl := h.loginAs("player-a")

	// Unapproved creator cannot create arcades and does not see super-admin fields.
	meResp, _ := creatorCl.Get(h.server.URL + "/api/platform/me")
	var meBefore map[string]any
	_ = json.NewDecoder(meResp.Body).Decode(&meBefore)
	_ = meResp.Body.Close()
	if meBefore["can_create_arcade"] != false || meBefore["is_super_admin"] != false {
		t.Fatalf("unexpected creator platform/me: %+v", meBefore)
	}
	if _, hasApproved := meBefore["approved_creators"]; hasApproved {
		t.Fatal("non-super must not receive approved_creators")
	}
	if code := h.createArcade(creatorCl, `{"name":"Blocked Arc","slug":"blocked-arc"}`); code != http.StatusForbidden {
		t.Fatalf("unapproved create arcade status = %d, want 403", code)
	}

	// Non-super cannot update approved creators list.
	badApprove, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/platform/approved-creators",
		bytes.NewBufferString(`{"emails":["creator@example.com"]}`))
	badApproveResp, _ := creatorCl.Do(badApprove)
	_ = badApproveResp.Body.Close()
	if badApproveResp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-super PUT approved-creators = %d, want 403", badApproveResp.StatusCode)
	}

	// Super-admin approves creator@example.com.
	appReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/platform/approved-creators",
		bytes.NewBufferString(`{"emails":[" Creator@Example.com "]}`))
	appResp, err := superCl.Do(appReq)
	if err != nil || appResp.StatusCode != http.StatusOK {
		t.Fatalf("approve creator failed: status=%v err=%v", appResp.StatusCode, err)
	}
	_ = appResp.Body.Close()

	// Creator checks slug availability: reserved -> unavailable, fresh -> available.
	chkReserved, _ := creatorCl.Get(h.server.URL + "/api/platform/slug-check?slug=admin")
	var chkResBody map[string]any
	_ = json.NewDecoder(chkReserved.Body).Decode(&chkResBody)
	_ = chkReserved.Body.Close()
	if chkResBody["available"] != false {
		t.Fatalf("reserved slug should be unavailable: %+v", chkResBody)
	}
	chkOK, _ := creatorCl.Get(h.server.URL + "/api/platform/slug-check?slug=fresh-arc")
	var chkOKBody map[string]any
	_ = json.NewDecoder(chkOK.Body).Decode(&chkOKBody)
	_ = chkOK.Body.Close()
	if chkOKBody["available"] != true {
		t.Fatalf("fresh slug should be available: %+v", chkOKBody)
	}

	// Creator creates arcade; duplicate slug returns 409.
	if code := h.createArcade(creatorCl, `{"name":"Fresh Arc","slug":"fresh-arc","timezone":"America/New_York","title_prefix":"Fresh"}`); code != http.StatusCreated {
		t.Fatalf("approved create arcade = %d, want 201", code)
	}
	if code := h.createArcade(creatorCl, `{"name":"Dup Arc","slug":"fresh-arc"}`); code != http.StatusConflict {
		t.Fatalf("duplicate create arcade = %d, want 409", code)
	}

	// Super-admin sees all_arcades and approved_creators.
	sMeResp, _ := superCl.Get(h.server.URL + "/api/platform/me")
	var sMe map[string]any
	_ = json.NewDecoder(sMeResp.Body).Decode(&sMe)
	_ = sMeResp.Body.Close()
	if sMe["is_super_admin"] != true || len(sMe["all_arcades"].([]any)) != 1 {
		t.Fatalf("unexpected super platform/me: %+v", sMe)
	}

	// Create a cab inside fresh-arc.
	cCode, cabTok := h.createCab(creatorCl, "fresh-arc", `{"id":"fresh-cab-1","name":"Fresh Cab"}`)
	if cCode != http.StatusCreated || cabTok == "" {
		t.Fatalf("create cab failed: code=%d", cCode)
	}

	// Unrelated player cannot delete arcade.
	badDel, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/platform/arcades/fresh-arc", nil)
	badDelResp, _ := playerCl.Do(badDel)
	_ = badDelResp.Body.Close()
	if badDelResp.StatusCode != http.StatusForbidden {
		t.Fatalf("player delete arcade = %d, want 403", badDelResp.StatusCode)
	}

	// Owner deletes arcade -> cab token is invalidated immediately.
	delReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/platform/arcades/fresh-arc", nil)
	delResp, _ := creatorCl.Do(delReq)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("owner delete arcade = %d, want 200", delResp.StatusCode)
	}
	if hb, _ := h.daemonHeartbeat(cabTok, map[string]any{}); hb.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted arcade cab token heartbeat = %d, want 401", hb.StatusCode)
	}
}

func TestMultiTenantAdminIsolationAndNoEmailLeak(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	superCl := h.loginAs("super")
	adminACl := h.loginAs("admin-a")
	adminBCl := h.loginAs("admin-b")
	h.loginAs("player-a")
	h.loginAs("player-b")

	// Super creates arcade-a and arcade-b with distinct admins.
	if code := h.createArcade(superCl, `{"name":"Arcade A","slug":"arcade-a","admin_emails":["admina@example.com"]}`); code != http.StatusCreated {
		t.Fatalf("create arcade-a = %d", code)
	}
	if code := h.createArcade(superCl, `{"name":"Arcade B","slug":"arcade-b","admin_emails":["adminb@example.com"]}`); code != http.StatusCreated {
		t.Fatalf("create arcade-b = %d", code)
	}
	_, _ = h.createCab(adminACl, "arcade-a", `{"id":"cab-a","name":"Cab A","allowed_emails":["playera@example.com"]}`)
	_, _ = h.createCab(adminBCl, "arcade-b", `{"id":"cab-b","name":"Cab B","allowed_emails":["playerb@example.com"]}`)

	// Admin A cannot read Arcade B overview or modify Arcade B settings/cabs.
	if code, _ := h.getOverview(adminACl, "arcade-b"); code != http.StatusForbidden {
		t.Fatalf("adminA overview arcade-b = %d, want 403", code)
	}
	badSet, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-b/admin/settings", bytes.NewBufferString(`{"name":"Hacked"}`))
	badSetResp, _ := adminACl.Do(badSet)
	_ = badSetResp.Body.Close()
	if badSetResp.StatusCode != http.StatusForbidden {
		t.Fatalf("adminA settings arcade-b = %d, want 403", badSetResp.StatusCode)
	}
	// Admin A cannot manipulate cab-b through arcade-a URL prefix.
	crossPut, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-b", bytes.NewBufferString(`{"name":"Hacked"}`))
	crossPutResp, _ := adminACl.Do(crossPut)
	_ = crossPutResp.Body.Close()
	if crossPutResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-arcade PUT cab-b = %d, want 404", crossPutResp.StatusCode)
	}
	crossRot, _ := adminACl.Post(h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-b/rotate-token", "application/json", nil)
	_ = crossRot.Body.Close()
	if crossRot.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-arcade rotate cab-b = %d, want 404", crossRot.StatusCode)
	}
	crossDel, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-b", nil)
	crossDelResp, _ := adminACl.Do(crossDel)
	_ = crossDelResp.Body.Close()
	if crossDelResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-arcade DELETE cab-b = %d, want 404", crossDelResp.StatusCode)
	}

	// Admin A overview recent_users must NOT leak playerb@example.com or adminb@example.com.
	code, ovA := h.getOverview(adminACl, "arcade-a")
	if code != http.StatusOK {
		t.Fatalf("adminA overview arcade-a = %d, want 200", code)
	}
	for _, u := range ovA.RecentUsers {
		if u.Email == "playerb@example.com" || u.Email == "adminb@example.com" {
			t.Fatalf("arcade-a leaked email %q from arcade-b", u.Email)
		}
	}
}

func TestAdminOverviewLiveHealthSettingsAndCabLifecycle(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	superCl := h.loginAs("super")
	cabAdminCl := h.loginAs("cabadmin")
	playerCl := h.loginAs("player-a")

	if code := h.createArcade(superCl, `{"name":"Club Live","slug":"club-live","timezone":"UTC","title_prefix":"Live"}`); code != http.StatusCreated {
		t.Fatalf("create arcade = %d", code)
	}

	createBody := `{"id":"club-cab-live","name":"Club Live Cab","allowed_emails":["playera@example.com"],"admin_emails":["cabadmin@example.com"]}`
	code, oldTok := h.createCab(superCl, "club-live", createBody)
	if code != http.StatusCreated {
		t.Fatalf("create cab = %d", code)
	}

	// Regular player is denied admin overview.
	if ovCode, _ := h.getOverview(playerCl, "club-live"); ovCode != http.StatusForbidden {
		t.Fatalf("player overview = %d, want 403", ovCode)
	}

	// Overview before heartbeat shows offline and touches cab activity.
	ovCode, ovBefore := h.getOverview(superCl, "club-live")
	if ovCode != http.StatusOK || !ovBefore.IsArcadeAdmin || len(ovBefore.Cabs) != 1 || ovBefore.Cabs[0].Online {
		t.Fatalf("unexpected initial overview: code=%d %+v", ovCode, ovBefore)
	}

	// Heartbeat gets ActivePollSec=2 after activity touch.
	hbResp, hbData := h.daemonHeartbeat(oldTok, map[string]any{
		"obs_connected":        true,
		"replay_buffer_active": true,
		"obs_version":          "30.2.3",
		"daemon_version":       "v0.4.0-test",
	})
	if hbResp.StatusCode != http.StatusOK || int(hbData["next_poll_sec"].(float64)) != 2 {
		t.Fatalf("heartbeat unexpected: status=%d data=%+v", hbResp.StatusCode, hbData)
	}

	now := time.Now().UTC()
	h.daemonUploadReplay(oldTok, "replay-recent-1", now.Add(-10*time.Minute))
	h.daemonUploadReplay(oldTok, "replay-recent-2", now.Add(-2*time.Hour))
	h.daemonUploadReplay(oldTok, "replay-old-1", now.Add(-72*time.Hour))

	// Cab-only admin sees live health with can_delete=false.
	_, ovCabAdmin := h.getOverview(cabAdminCl, "club-live")
	if ovCabAdmin.IsArcadeAdmin || ovCabAdmin.Cabs[0].CanDelete || ovCabAdmin.Cabs[0].RecentReplaysCount != 2 {
		t.Fatalf("unexpected cab admin overview: %+v", ovCabAdmin)
	}

	// Settings update: invalid timezone rejected, valid settings + custom OAuth JSON accepted, clear works.
	badTZ, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/club-live/admin/settings", bytes.NewBufferString(`{"timezone":"Mars/Olympus"}`))
	badTZResp, _ := superCl.Do(badTZ)
	_ = badTZResp.Body.Close()
	if badTZResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid timezone = %d, want 400", badTZResp.StatusCode)
	}

	setReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/club-live/admin/settings",
		bytes.NewBufferString(`{"name":"Club Live Updated","timezone":"America/Chicago","title_prefix":"CHI","oauth_json":"{\"installed\":{\"client_id\":\"cid-1\",\"client_secret\":\"csec-1\"}}"}`))
	setResp, _ := superCl.Do(setReq)
	var setOut struct {
		Arcade adminArcadeView `json:"arcade"`
	}
	_ = json.NewDecoder(setResp.Body).Decode(&setOut)
	_ = setResp.Body.Close()
	if setResp.StatusCode != http.StatusOK || !setOut.Arcade.HasCustomOAuth || setOut.Arcade.OAuthClientID != "cid-1" || setOut.Arcade.Timezone != "America/Chicago" {
		t.Fatalf("update settings unexpected: %d %+v", setResp.StatusCode, setOut)
	}

	clrReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/club-live/admin/settings", bytes.NewBufferString(`{"clear_custom_oauth":true}`))
	clrResp, _ := superCl.Do(clrReq)
	var clrOut struct {
		Arcade adminArcadeView `json:"arcade"`
	}
	_ = json.NewDecoder(clrResp.Body).Decode(&clrOut)
	_ = clrResp.Body.Close()
	if clrResp.StatusCode != http.StatusOK || clrOut.Arcade.HasCustomOAuth {
		t.Fatalf("clear oauth unexpected: %d %+v", clrResp.StatusCode, clrOut)
	}

	// Cab edit + rotate token + delete.
	putReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/club-live/admin/cabs/club-cab-live",
		bytes.NewBufferString(`{"name":"Updated Cab","allowed_emails":["PlayerA@Example.com"],"trigger_emails":["off@example.com"],"admin_emails":["cabadmin@example.com"]}`))
	putResp, _ := cabAdminCl.Do(putReq)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT cab = %d, want 200", putResp.StatusCode)
	}
	_, ovAfter := h.getOverview(superCl, "club-live")
	if !slices.Equal(ovAfter.Cabs[0].AllowedEmails, []string{"playera@example.com"}) {
		t.Fatalf("allowed_emails = %v", ovAfter.Cabs[0].AllowedEmails)
	}

	rotResp, _ := cabAdminCl.Post(h.server.URL+"/api/arcades/club-live/admin/cabs/club-cab-live/rotate-token", "application/json", nil)
	var rotData struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(rotResp.Body).Decode(&rotData)
	_ = rotResp.Body.Close()
	if oldHB, _ := h.daemonHeartbeat(oldTok, map[string]any{}); oldHB.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token should be 401, got %d", oldHB.StatusCode)
	}
	if newHB, _ := h.daemonHeartbeat(rotData.CabToken, map[string]any{}); newHB.StatusCode != http.StatusOK {
		t.Fatalf("new token should be 200, got %d", newHB.StatusCode)
	}

	// Cab-only admin cannot delete cab; arcade admin can.
	delCabAdm, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/club-live/admin/cabs/club-cab-live", nil)
	delCabAdmResp, _ := cabAdminCl.Do(delCabAdm)
	_ = delCabAdmResp.Body.Close()
	if delCabAdmResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cab-only admin DELETE = %d, want 403", delCabAdmResp.StatusCode)
	}
	delOK, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/club-live/admin/cabs/club-cab-live", nil)
	delOKResp, _ := superCl.Do(delOK)
	_ = delOKResp.Body.Close()
	if delOKResp.StatusCode != http.StatusOK {
		t.Fatalf("arcade admin DELETE = %d, want 200", delOKResp.StatusCode)
	}
}

func TestHeartbeatDesiredVersionCached(t *testing.T) {
	var hits atomic.Int32
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v0.5.0"}`))
	}))
	defer fakeGH.Close()

	h := newAdminTestHarness(t, func(cfg *Config) {
		cfg.ServerVersion = "v0.4.0"
		cfg.ReleaseAPIBase = fakeGH.URL
		cfg.ReleaseCheckTTL = 10 * time.Minute
	})
	superCl := h.loginAs("super")
	h.createArcade(superCl, `{"name":"Ver Arc","slug":"ver-arc"}`)
	_, tok := h.createCab(superCl, "ver-arc", `{"id":"ver-cab","name":"Ver Cab"}`)

	_, hb1 := h.daemonHeartbeat(tok, map[string]any{"daemon_version": "v0.4.0"})
	_, hb2 := h.daemonHeartbeat(tok, map[string]any{"daemon_version": "v0.4.0"})
	if hb1["desired_version"] != "v0.5.0" || hb2["desired_version"] != "v0.5.0" {
		t.Fatalf("expected cached desired_version v0.5.0, got %v / %v", hb1["desired_version"], hb2["desired_version"])
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 cached GitHub release fetch, got %d", hits.Load())
	}
}

func TestOAuthSetupPendingMode(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	h.server.Close()

	blobs, err := cloudstore.OpenDiskBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })

	srv := New(h.store, blobs, auth.NewGoogleClient("", "", "http://cloud.local/auth/google/callback"), Config{
		SuperAdmins:   []string{"super@example.com"},
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		ServerVersion: "v0.3.1",
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	hzResp, _ := ts.Client().Get(ts.URL + "/healthz")
	var hz map[string]any
	_ = json.NewDecoder(hzResp.Body).Decode(&hz)
	_ = hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK || hz["oauth_configured"] != false || hz["r2_configured"] != false {
		t.Fatalf("/healthz = %d %+v", hzResp.StatusCode, hz)
	}

	meResp, _ := ts.Client().Get(ts.URL + "/api/platform/me")
	var me map[string]any
	_ = json.NewDecoder(meResp.Body).Decode(&me)
	_ = meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK || me["authenticated"] != false || me["oauth_configured"] != false {
		t.Fatalf("/api/platform/me = %d %+v", meResp.StatusCode, me)
	}

	loginResp, _ := ts.Client().Get(ts.URL + "/auth/google/login")
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/auth/google/login = %d, want 503", loginResp.StatusCode)
	}
}
