package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
				"Bearer tok-super":    {"sub": "sub-super", "email": "super@example.com", "name": "Super"},
				"Bearer tok-operator": {"sub": "sub-operator", "email": "operator@example.com", "name": "Operator"},
				"Bearer tok-coadmin":  {"sub": "sub-coadmin", "email": "coadmin@example.com", "name": "CoAdmin"},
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

	if err := st.AddSuperAdmin(context.Background(), "sub-super"); err != nil {
		t.Fatalf("AddSuperAdmin: %v", err)
	}

	cfg := Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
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

type overviewPayload struct {
	Arcade         adminArcadeView         `json:"arcade"`
	IsArcadeAdmin  bool                    `json:"is_arcade_admin"`
	IsArcadeOwner  bool                    `json:"is_arcade_owner"`
	CoAdminInvites []cloudstore.InviteCode `json:"coadmin_invites"`
	Cabs           []adminCabView          `json:"cabs"`
}

func (h *adminTestHarness) getOverview(cl *http.Client, slug string) (int, overviewPayload, string) {
	h.t.Helper()
	resp, err := cl.Get(h.server.URL + "/api/arcades/" + slug + "/admin/overview")
	if err != nil {
		h.t.Fatalf("GET overview: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out overviewPayload
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, string(raw)
}

func TestInviteCodesCoAdminRedemptionAndArcadeLifecycle(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	superCl := h.loginAs("super")
	opCl := h.loginAs("operator")
	coAdminCl := h.loginAs("coadmin")
	playerCl := h.loginAs("player-a")

	// Non-super does not see invite_codes or all_arcades and cannot mint/revoke platform invites.
	meResp, _ := opCl.Get(h.server.URL + "/api/platform/me")
	var meBefore map[string]any
	_ = json.NewDecoder(meResp.Body).Decode(&meBefore)
	_ = meResp.Body.Close()
	if meBefore["is_super_admin"] != false {
		t.Fatalf("expected is_super_admin=false, got %+v", meBefore)
	}
	if _, has := meBefore["invite_codes"]; has {
		t.Fatal("non-super must not see invite_codes")
	}
	if _, has := meBefore["all_arcades"]; has {
		t.Fatal("non-super must not see all_arcades")
	}
	badMint, _ := opCl.Post(h.server.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"label":"Nope"}`))
	_ = badMint.Body.Close()
	if badMint.StatusCode != http.StatusForbidden {
		t.Fatalf("non-super create invite = %d, want 403", badMint.StatusCode)
	}

	// Super creates and revokes an invite.
	revResp, _ := superCl.Post(h.server.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"label":"Revoke Me"}`))
	var revOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(revResp.Body).Decode(&revOut)
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusCreated {
		t.Fatalf("create revoke invite = %d, want 201", revResp.StatusCode)
	}
	delInvReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/platform/invites/"+revOut.Invite.Code, nil)
	delInvResp, _ := superCl.Do(delInvReq)
	_ = delInvResp.Body.Close()
	if delInvResp.StatusCode != http.StatusOK {
		t.Fatalf("delete invite = %d, want 200", delInvResp.StatusCode)
	}
	if code := h.createArcade(opCl, `{"invite_code":"`+revOut.Invite.Code+`","name":"Fail","slug":"fail-arc"}`); code != http.StatusForbidden {
		t.Fatalf("revoked invite redeem = %d, want 403", code)
	}

	// Super creates active invite; slug check works.
	invResp, _ := superCl.Post(h.server.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"label":"Fresh Op"}`))
	var invOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(invResp.Body).Decode(&invOut)
	_ = invResp.Body.Close()

	chkReserved, _ := opCl.Get(h.server.URL + "/api/platform/slug-check?slug=admin")
	var chkResBody map[string]any
	_ = json.NewDecoder(chkReserved.Body).Decode(&chkResBody)
	_ = chkReserved.Body.Close()
	if chkResBody["available"] != false {
		t.Fatalf("reserved slug should be unavailable: %+v", chkResBody)
	}
	chkOK, _ := opCl.Get(h.server.URL + "/api/platform/slug-check?slug=fresh-arc")
	var chkOKBody map[string]any
	_ = json.NewDecoder(chkOK.Body).Decode(&chkOKBody)
	_ = chkOK.Body.Close()
	if chkOKBody["available"] != true {
		t.Fatalf("fresh slug should be available: %+v", chkOKBody)
	}

	// Invalid slug does NOT burn the invite code.
	if code := h.createArcade(opCl, `{"invite_code":"`+invOut.Invite.Code+`","name":"Bad Slug","slug":"admin"}`); code != http.StatusBadRequest {
		t.Fatalf("reserved slug create = %d, want 400", code)
	}
	// Valid create succeeds.
	if code := h.createArcade(opCl, `{"invite_code":"`+invOut.Invite.Code+`","name":"Fresh Arc","slug":"fresh-arc","timezone":"America/New_York","title_prefix":"Fresh"}`); code != http.StatusCreated {
		t.Fatalf("approved create arcade = %d, want 201", code)
	}
	// Super-admin sees all_arcades and invite_codes.
	sMeResp, _ := superCl.Get(h.server.URL + "/api/platform/me")
	var sMe map[string]any
	_ = json.NewDecoder(sMeResp.Body).Decode(&sMe)
	_ = sMeResp.Body.Close()
	if sMe["is_super_admin"] != true || len(sMe["all_arcades"].([]any)) != 1 || len(sMe["invite_codes"].([]any)) != 1 {
		t.Fatalf("unexpected super platform/me: %+v", sMe)
	}

	// Create cab inside fresh-arc.
	cCode, cabTok := h.createCab(opCl, "fresh-arc", `{"id":"fresh-cab-1","name":"Fresh Cab"}`)
	if cCode != http.StatusCreated || cabTok == "" {
		t.Fatalf("create cab failed: code=%d", cCode)
	}

	// Owner creates co-admin invite; co-admin redeems it via /api/platform/redeem-coadmin.
	coInvResp, _ := opCl.Post(h.server.URL+"/api/arcades/fresh-arc/admin/coadmin-invites", "application/json", bytes.NewBufferString(`{"label":"Night Shift"}`))
	var coInvOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(coInvResp.Body).Decode(&coInvOut)
	_ = coInvResp.Body.Close()
	if coInvResp.StatusCode != http.StatusCreated || coInvOut.Invite.Kind != cloudstore.InviteArcadeCoAdmin {
		t.Fatalf("create coadmin invite = %d %+v", coInvResp.StatusCode, coInvOut)
	}
	redeemResp, _ := coAdminCl.Post(h.server.URL+"/api/platform/redeem-coadmin", "application/json", bytes.NewBufferString(`{"invite_code":"`+coInvOut.Invite.Code+`"}`))
	_ = redeemResp.Body.Close()
	if redeemResp.StatusCode != http.StatusOK {
		t.Fatalf("redeem coadmin invite = %d, want 200", redeemResp.StatusCode)
	}
	// Reusing co-admin invite fails.
	redeemAgain, _ := playerCl.Post(h.server.URL+"/api/platform/redeem-coadmin", "application/json", bytes.NewBufferString(`{"invite_code":"`+coInvOut.Invite.Code+`"}`))
	_ = redeemAgain.Body.Close()
	if redeemAgain.StatusCode != http.StatusForbidden {
		t.Fatalf("reuse coadmin invite = %d, want 403", redeemAgain.StatusCode)
	}

	// Co-admin sees overview with is_arcade_admin=true, is_arcade_owner=false, coadmin_count=1.
	ovCode, ovCo, ovRaw := h.getOverview(coAdminCl, "fresh-arc")
	if ovCode != http.StatusOK || !ovCo.IsArcadeAdmin || ovCo.IsArcadeOwner || ovCo.Arcade.CoAdminCount != 1 {
		t.Fatalf("coadmin overview unexpected: %d %+v", ovCode, ovCo)
	}
	if strings.Contains(ovRaw, "@example.com") {
		t.Fatalf("overview leaked email: %s", ovRaw)
	}

	// Co-admin and unrelated player cannot delete arcade.
	for _, cl := range []*http.Client{coAdminCl, playerCl} {
		badDel, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/platform/arcades/fresh-arc", nil)
		badDelResp, _ := cl.Do(badDel)
		_ = badDelResp.Body.Close()
		if badDelResp.StatusCode != http.StatusForbidden {
			t.Fatalf("non-owner delete arcade = %d, want 403", badDelResp.StatusCode)
		}
	}

	// Owner deletes arcade -> cab token invalidated.
	delReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/platform/arcades/fresh-arc", nil)
	delResp, _ := opCl.Do(delReq)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("owner delete arcade = %d, want 200", delResp.StatusCode)
	}
	if hb, _ := h.daemonHeartbeat(cabTok, map[string]any{}); hb.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted arcade cab token heartbeat = %d, want 401", hb.StatusCode)
	}
}

func TestMultiTenantAdminIsolationAndCabMembers(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	superCl := h.loginAs("super")
	opCl := h.loginAs("operator")
	adminBCl := h.loginAs("admin-b")
	cabAdminCl := h.loginAs("cabadmin")
	playerACl := h.loginAs("player-a")

	// Super creates arcade-a and arcade-b with separate owners via invites.
	createInv := func() string {
		resp, _ := superCl.Post(h.server.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{}`))
		var out struct {
			Invite cloudstore.InviteCode `json:"invite"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		return out.Invite.Code
	}
	if code := h.createArcade(opCl, `{"invite_code":"`+createInv()+`","name":"Arcade A","slug":"arcade-a"}`); code != http.StatusCreated {
		t.Fatalf("create arcade-a = %d", code)
	}
	if code := h.createArcade(adminBCl, `{"invite_code":"`+createInv()+`","name":"Arcade B","slug":"arcade-b"}`); code != http.StatusCreated {
		t.Fatalf("create arcade-b = %d", code)
	}
	_, oldTok := h.createCab(opCl, "arcade-a", `{"id":"cab-a","name":"Cab A","join_pin":"1111"}`)
	_, _ = h.createCab(adminBCl, "arcade-b", `{"id":"cab-b","name":"Cab B"}`)

	// Arcade B mints a co-admin invite; Arcade A cannot delete it (404).
	bInvResp, _ := adminBCl.Post(h.server.URL+"/api/arcades/arcade-b/admin/coadmin-invites", "application/json", bytes.NewBufferString(`{}`))
	var bInvOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(bInvResp.Body).Decode(&bInvOut)
	_ = bInvResp.Body.Close()

	crossDelInv, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/arcade-a/admin/coadmin-invites/"+bInvOut.Invite.Code, nil)
	crossDelInvResp, _ := opCl.Do(crossDelInv)
	_ = crossDelInvResp.Body.Close()
	if crossDelInvResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-arcade delete coadmin invite = %d, want 404", crossDelInvResp.StatusCode)
	}

	// Cross-arcade overview/settings/cab manipulation blocked.
	if code, _, _ := h.getOverview(opCl, "arcade-b"); code != http.StatusForbidden {
		t.Fatalf("op overview arcade-b = %d, want 403", code)
	}
	crossPut, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-b", bytes.NewBufferString(`{"name":"Hacked"}`))
	crossPutResp, _ := opCl.Do(crossPut)
	_ = crossPutResp.Body.Close()
	if crossPutResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-arcade PUT cab-b = %d, want 404", crossPutResp.StatusCode)
	}

	// Join cab-a as cabadmin & player-a; operator approves cabadmin as role=admin, player-a as role=member.
	j1, _ := cabAdminCl.Post(h.server.URL+"/api/arcades/arcade-a/cabs/cab-a/join", "application/json", bytes.NewBufferString(`{"display_name":"Cab Boss","pin":"1111"}`))
	_ = j1.Body.Close()
	j2, _ := playerACl.Post(h.server.URL+"/api/arcades/arcade-a/cabs/cab-a/join", "application/json", bytes.NewBufferString(`{"display_name":"Player One","pin":"1111"}`))
	_ = j2.Body.Close()

	appCabAdm, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a/members/sub-cabadmin",
		bytes.NewBufferString(`{"status":"approved","role":"admin"}`))
	appCabAdmResp, _ := opCl.Do(appCabAdm)
	_ = appCabAdmResp.Body.Close()
	if appCabAdmResp.StatusCode != http.StatusOK {
		t.Fatalf("promote cabadmin = %d, want 200", appCabAdmResp.StatusCode)
	}

	// Regular player cannot view overview.
	if code, _, _ := h.getOverview(playerACl, "arcade-a"); code != http.StatusForbidden {
		t.Fatalf("player overview = %d, want 403", code)
	}

	// Setting role=admin on a cab member no longer grants admin access (arcade-level admins only).
	if code, _, _ := h.getOverview(cabAdminCl, "arcade-a"); code != http.StatusForbidden {
		t.Fatalf("legacy cab member role=admin overview = %d, want 403", code)
	}

	// Promote sub-cabadmin directly to Arcade Admin -> full access to arcade-a, still blocked from arcade-b.
	promResp, err := opCl.Post(h.server.URL+"/api/arcades/arcade-a/admin/admins", "application/json",
		bytes.NewBufferString(`{"user_sub":"sub-cabadmin"}`))
	if err != nil || promResp.StatusCode != http.StatusOK {
		t.Fatalf("promote arcade admin = %v err=%v, want 200", promResp.StatusCode, err)
	}
	_ = promResp.Body.Close()

	ovCode, ovCabAdm, ovRaw := h.getOverview(cabAdminCl, "arcade-a")
	if ovCode != http.StatusOK || !ovCabAdm.IsArcadeAdmin || len(ovCabAdm.Cabs) != 1 || !ovCabAdm.Cabs[0].CanDelete || len(ovCabAdm.Cabs[0].Members) != 2 {
		t.Fatalf("promoted arcade admin overview unexpected: %d %+v", ovCode, ovCabAdm)
	}
	if !strings.Contains(ovRaw, `"coadmin_invites"`) {
		t.Fatalf("arcade admin should see coadmin_invites: %s", ovRaw)
	}
	if strings.Contains(ovRaw, "@example.com") {
		t.Fatalf("overview leaked email: %s", ovRaw)
	}
	if code, _, _ := h.getOverview(cabAdminCl, "arcade-b"); code != http.StatusForbidden {
		t.Fatalf("promoted arcade admin cross-arcade overview arcade-b = %d, want 403", code)
	}

	// Arcade admin can approve/remove members, edit cab + clear PIN, rotate token.
	appPlayer, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a/members/sub-player-a",
		bytes.NewBufferString(`{"status":"approved"}`))
	appPlayerResp, _ := cabAdminCl.Do(appPlayer)
	_ = appPlayerResp.Body.Close()
	if appPlayerResp.StatusCode != http.StatusOK {
		t.Fatalf("arcade admin approve player = %d, want 200", appPlayerResp.StatusCode)
	}
	delPlayer, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a/members/sub-player-a", nil)
	delPlayerResp, _ := cabAdminCl.Do(delPlayer)
	_ = delPlayerResp.Body.Close()
	if delPlayerResp.StatusCode != http.StatusOK {
		t.Fatalf("arcade admin delete member = %d, want 200", delPlayerResp.StatusCode)
	}

	updCab, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a",
		bytes.NewBufferString(`{"name":"Cab A Renamed","clear_join_pin":true}`))
	updCabResp, _ := cabAdminCl.Do(updCab)
	_ = updCabResp.Body.Close()
	if updCabResp.StatusCode != http.StatusOK {
		t.Fatalf("arcade admin PUT cab = %d, want 200", updCabResp.StatusCode)
	}
	_, ovAfter, _ := h.getOverview(opCl, "arcade-a")
	if ovAfter.Cabs[0].Name != "Cab A Renamed" || ovAfter.Cabs[0].HasJoinPIN {
		t.Fatalf("cab update/clear PIN unexpected: %+v", ovAfter.Cabs[0])
	}

	rotResp, _ := cabAdminCl.Post(h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a/rotate-token", "application/json", nil)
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

	// Demote sub-cabadmin -> immediately loses admin access to arcade settings & cab deletion.
	demoteReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/arcade-a/admin/admins/sub-cabadmin", nil)
	demoteResp, _ := opCl.Do(demoteReq)
	_ = demoteResp.Body.Close()
	if demoteResp.StatusCode != http.StatusOK {
		t.Fatalf("demote arcade admin = %d, want 200", demoteResp.StatusCode)
	}
	delCabAdm, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a", nil)
	delCabAdmResp, _ := cabAdminCl.Do(delCabAdm)
	_ = delCabAdmResp.Body.Close()
	if delCabAdmResp.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted admin DELETE cab = %d, want 403", delCabAdmResp.StatusCode)
	}
	setReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/settings", bytes.NewBufferString(`{"name":"Nope"}`))
	setResp, _ := cabAdminCl.Do(setReq)
	_ = setResp.Body.Close()
	if setResp.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted admin settings = %d, want 403", setResp.StatusCode)
	}

	// Invalid timezone rejected; valid settings update succeeds; arcade admin deletes cab.
	badTZ, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/settings", bytes.NewBufferString(`{"timezone":"Mars/Olympus"}`))
	badTZResp, _ := opCl.Do(badTZ)
	_ = badTZResp.Body.Close()
	if badTZResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid timezone = %d, want 400", badTZResp.StatusCode)
	}
	okSet, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/arcade-a/admin/settings", bytes.NewBufferString(`{"name":"Arcade A Live","timezone":"America/Chicago","title_prefix":"CHI"}`))
	okSetResp, _ := opCl.Do(okSet)
	_ = okSetResp.Body.Close()
	if okSetResp.StatusCode != http.StatusOK {
		t.Fatalf("valid settings = %d, want 200", okSetResp.StatusCode)
	}
	delOK, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/api/arcades/arcade-a/admin/cabs/cab-a", nil)
	delOKResp, _ := opCl.Do(delOK)
	_ = delOKResp.Body.Close()
	if delOKResp.StatusCode != http.StatusOK {
		t.Fatalf("arcade admin DELETE cab = %d, want 200", delOKResp.StatusCode)
	}
}

func TestHeartbeatDesiredVersionCached(t *testing.T) {
	var hits atomic.Int32
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v0.6.0"}`))
	}))
	defer fakeGH.Close()

	h := newAdminTestHarness(t, func(cfg *Config) {
		cfg.ServerVersion = "v0.5.0"
		cfg.ReleaseAPIBase = fakeGH.URL
		cfg.ReleaseCheckTTL = 10 * time.Minute
	})
	superCl := h.loginAs("super")
	h.createArcade(superCl, `{"name":"Ver Arc","slug":"ver-arc"}`)
	_, tok := h.createCab(superCl, "ver-arc", `{"id":"ver-cab","name":"Ver Cab"}`)

	_, hb1 := h.daemonHeartbeat(tok, map[string]any{"daemon_version": "v0.5.0"})
	_, hb2 := h.daemonHeartbeat(tok, map[string]any{"daemon_version": "v0.5.0"})
	if hb1["desired_version"] != "v0.6.0" || hb2["desired_version"] != "v0.6.0" {
		t.Fatalf("expected cached desired_version v0.6.0, got %v / %v", hb1["desired_version"], hb2["desired_version"])
	}
	if _, ok := hb1["pending_commands"].([]any); !ok {
		t.Fatalf("expected non-null pending_commands array, got %T", hb1["pending_commands"])
	}
	if _, ok := hb1["pending_clips"].([]any); !ok {
		t.Fatalf("expected non-null pending_clips array, got %T", hb1["pending_clips"])
	}
	if _, ok := hb1["pending_jobs"].([]any); !ok {
		t.Fatalf("expected non-null pending_jobs array, got %T", hb1["pending_jobs"])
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
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		ServerVersion: "v0.6.1",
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

func TestBootstrapAndSuperAdminInvites(t *testing.T) {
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
			suffix := strings.TrimPrefix(authHeader, "Bearer tok-")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub": "sub-" + suffix,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockGoogle.Close)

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
	t.Cleanup(ts.Close)

	// 1. Fresh instance needs bootstrap.
	meUnauthResp, _ := ts.Client().Get(ts.URL + "/api/platform/me")
	var meUnauth map[string]any
	_ = json.NewDecoder(meUnauthResp.Body).Decode(&meUnauth)
	_ = meUnauthResp.Body.Close()
	if meUnauth["needs_bootstrap"] != true {
		t.Fatalf("expected needs_bootstrap=true, got %+v", meUnauth)
	}

	// EnsureBootstrapSuperAdminInvite reuses the existing active code and emits SA- prefix.
	code1, _, err := srv.EnsureBootstrapSuperAdminInvite(ctx)
	if err != nil || !superAdminInviteCodeRe.MatchString(code1) {
		t.Fatalf("EnsureBootstrapSuperAdminInvite #1 = (%q, %v), want SA-XXXX-XXXX", code1, err)
	}
	code2, created2, err := srv.EnsureBootstrapSuperAdminInvite(ctx)
	if err != nil || code2 != code1 || created2 {
		t.Fatalf("EnsureBootstrapSuperAdminInvite #2 = (%q, %v, %v), want (%q, false, nil)", code2, created2, err, code1)
	}

	// /super-admin serves HTML and slug "super-admin" is reserved.
	saPage, err := ts.Client().Get(ts.URL + "/super-admin")
	if err != nil || saPage.StatusCode != http.StatusOK || !strings.Contains(saPage.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /super-admin = (%v, %v)", saPage, err)
	}
	_ = saPage.Body.Close()

	// Simulate a stray concurrent multi-instance system bootstrap invite.
	if err := st.CreateInviteCode(ctx, cloudstore.InviteCode{
		Code:         "SA-STRY-BOOT",
		Kind:         cloudstore.InviteSuperAdmin,
		Label:        "Stray boot code",
		CreatedBySub: "system",
		CreatedAt:    time.Now().UTC(),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	firstCl, _ := loginClient(t, ts.URL, "first", "return_to=/super-admin")
	secondCl, _ := loginClient(t, ts.URL, "second", "return_to=/super-admin")
	thirdCl, _ := loginClient(t, ts.URL, "third", "return_to=/admin")

	// Slug check rejects reserved "super-admin".
	slugResp, _ := firstCl.Get(ts.URL + "/api/platform/slug-check?slug=super-admin")
	var slugOut map[string]any
	_ = json.NewDecoder(slugResp.Body).Decode(&slugOut)
	_ = slugResp.Body.Close()
	if slugResp.StatusCode != http.StatusOK || slugOut["available"] != false {
		t.Fatalf("slug-check super-admin = (%d, %+v), want available=false", slugResp.StatusCode, slugOut)
	}

	// Redeem bootstrap code with expected_kind=super_admin.
	redeemResp, _ := firstCl.Post(ts.URL+"/api/platform/redeem-invite", "application/json", bytes.NewBufferString(`{"invite_code":"`+code1+`","expected_kind":"super_admin"}`))
	var redeemOut map[string]any
	_ = json.NewDecoder(redeemResp.Body).Decode(&redeemOut)
	_ = redeemResp.Body.Close()
	if redeemResp.StatusCode != http.StatusOK || redeemOut["kind"] != "super_admin" || redeemOut["is_super_admin"] != true {
		t.Fatalf("bootstrap redeem = %d %+v", redeemResp.StatusCode, redeemOut)
	}

	// Stray bootstrap code is rejected (403) once a super-admin exists.
	strayResp, _ := secondCl.Post(ts.URL+"/api/platform/redeem-invite", "application/json", bytes.NewBufferString(`{"invite_code":"SA-STRY-BOOT","expected_kind":"super_admin"}`))
	_ = strayResp.Body.Close()
	if strayResp.StatusCode != http.StatusForbidden {
		t.Fatalf("stray bootstrap redeem status = %d, want 403", strayResp.StatusCode)
	}

	// Confirm needs_bootstrap=false and super_admin_subs populated.
	meFirstResp, _ := firstCl.Get(ts.URL + "/api/platform/me")
	var meFirst map[string]any
	_ = json.NewDecoder(meFirstResp.Body).Decode(&meFirst)
	_ = meFirstResp.Body.Close()
	if meFirst["needs_bootstrap"] != false || meFirst["is_super_admin"] != true {
		t.Fatalf("first me = %+v", meFirst)
	}

	// 2. Super-admin mints a super_admin invite (SA-XXXX-XXXX) and second user redeems it.
	mintSuperResp, _ := firstCl.Post(ts.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"kind":"super_admin","label":"Co-owner"}`))
	var mintSuperOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(mintSuperResp.Body).Decode(&mintSuperOut)
	_ = mintSuperResp.Body.Close()
	if mintSuperResp.StatusCode != http.StatusCreated || mintSuperOut.Invite.Kind != cloudstore.InviteSuperAdmin || !superAdminInviteCodeRe.MatchString(mintSuperOut.Invite.Code) {
		t.Fatalf("mint super_admin invite = %d %+v", mintSuperResp.StatusCode, mintSuperOut)
	}

	// redeem-coadmin rejects SA- codes with 400.
	saInCoResp, _ := thirdCl.Post(ts.URL+"/api/platform/redeem-coadmin", "application/json", bytes.NewBufferString(`{"invite_code":"`+mintSuperOut.Invite.Code+`"}`))
	_ = saInCoResp.Body.Close()
	if saInCoResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("SA- via redeem-coadmin = %d, want 400", saInCoResp.StatusCode)
	}

	redeem2Resp, _ := secondCl.Post(ts.URL+"/api/platform/redeem-invite", "application/json", bytes.NewBufferString(`{"invite_code":"`+mintSuperOut.Invite.Code+`","expected_kind":"super_admin"}`))
	_ = redeem2Resp.Body.Close()
	if redeem2Resp.StatusCode != http.StatusOK {
		t.Fatalf("second super_admin redeem = %d, want 200", redeem2Resp.StatusCode)
	}

	// Remove second super-admin succeeds; removing last remaining fails with 400.
	del2Req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/platform/super-admins/sub-second", nil)
	del2Resp, _ := firstCl.Do(del2Req)
	_ = del2Resp.Body.Close()
	if del2Resp.StatusCode != http.StatusOK {
		t.Fatalf("remove second super-admin = %d, want 200", del2Resp.StatusCode)
	}
	delLastReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/platform/super-admins/sub-first", nil)
	delLastResp, _ := firstCl.Do(delLastReq)
	_ = delLastResp.Body.Close()
	if delLastResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("remove last super-admin = %d, want 400", delLastResp.StatusCode)
	}

	// 3. Mint arcade_create (AR-XXXX-XXXX) and verify wrong-endpoint rejections.
	mintArcadeResp, _ := firstCl.Post(ts.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"kind":"arcade_create","label":"Arc"}`))
	var mintArcadeOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(mintArcadeResp.Body).Decode(&mintArcadeOut)
	_ = mintArcadeResp.Body.Close()
	if mintArcadeResp.StatusCode != http.StatusCreated || mintArcadeOut.Invite.Kind != cloudstore.InviteArcadeCreate || !arcadeInviteCodeRe.MatchString(mintArcadeOut.Invite.Code) {
		t.Fatalf("mint arcade_create invite = %d %+v", mintArcadeResp.StatusCode, mintArcadeOut)
	}

	wrongTabResp, _ := thirdCl.Post(ts.URL+"/api/platform/redeem-invite", "application/json", bytes.NewBufferString(`{"invite_code":"`+mintArcadeOut.Invite.Code+`","expected_kind":"super_admin"}`))
	_ = wrongTabResp.Body.Close()
	if wrongTabResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("AR- via redeem-invite (expected super_admin) = %d, want 400", wrongTabResp.StatusCode)
	}
	arInCoResp, _ := thirdCl.Post(ts.URL+"/api/platform/redeem-coadmin", "application/json", bytes.NewBufferString(`{"invite_code":"`+mintArcadeOut.Invite.Code+`"}`))
	_ = arInCoResp.Body.Close()
	if arInCoResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("AR- via redeem-coadmin = %d, want 400", arInCoResp.StatusCode)
	}

	createArcResp, _ := firstCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"Test Arc","slug":"test-arc","timezone":"UTC","title_prefix":"TA"}`))
	_ = createArcResp.Body.Close()
	if createArcResp.StatusCode != http.StatusCreated {
		t.Fatalf("create arcade = %d, want 201", createArcResp.StatusCode)
	}
	coInvResp, _ := firstCl.Post(ts.URL+"/api/arcades/test-arc/admin/coadmin-invites", "application/json", bytes.NewBufferString(`{"label":"Staff"}`))
	var coInvOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(coInvResp.Body).Decode(&coInvOut)
	_ = coInvResp.Body.Close()
	if coInvResp.StatusCode != http.StatusCreated || !coAdminInviteCodeRe.MatchString(coInvOut.Invite.Code) {
		t.Fatalf("create coadmin invite = %d %+v", coInvResp.StatusCode, coInvOut)
	}
	coInSuperResp, _ := thirdCl.Post(ts.URL+"/api/platform/redeem-invite", "application/json", bytes.NewBufferString(`{"invite_code":"`+coInvOut.Invite.Code+`","expected_kind":"super_admin"}`))
	_ = coInSuperResp.Body.Close()
	if coInSuperResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("CO- via redeem-invite (expected super_admin) = %d, want 400", coInSuperResp.StatusCode)
	}
	redeemCoResp, _ := thirdCl.Post(ts.URL+"/api/platform/redeem-invite", "application/json", bytes.NewBufferString(`{"invite_code":"`+coInvOut.Invite.Code+`"}`))
	var redeemCoOut map[string]any
	_ = json.NewDecoder(redeemCoResp.Body).Decode(&redeemCoOut)
	_ = redeemCoResp.Body.Close()
	if redeemCoResp.StatusCode != http.StatusOK || redeemCoOut["kind"] != "arcade_coadmin" {
		t.Fatalf("coadmin via redeem-invite = %d %+v", redeemCoResp.StatusCode, redeemCoOut)
	}
}

func TestPerArcadeDisplayNameAndAutoGeneratedAdminHandle(t *testing.T) {
	h := newAdminTestHarness(t, nil)
	superCl := h.loginAs("super")
	ownerCl := h.loginAs("operator")
	playerCl := h.loginAs("player-a")

	// Owner creates an arcade (via super-admin invite) and two cabs.
	invResp, _ := superCl.Post(h.server.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"kind":"arcade_create","label":"Op"}`))
	var invOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(invResp.Body).Decode(&invOut)
	_ = invResp.Body.Close()

	if code := h.createArcade(ownerCl, `{"invite_code":"`+invOut.Invite.Code+`","name":"Name Arc","slug":"name-arc","timezone":"UTC","title_prefix":"NA"}`); code != http.StatusCreated {
		t.Fatalf("createArcade = %d", code)
	}
	for _, cid := range []string{"cab-1", "cab-2"} {
		resp, _ := ownerCl.Post(h.server.URL+"/api/arcades/name-arc/admin/cabs", "application/json", bytes.NewBufferString(`{"id":"`+cid+`","name":"`+cid+`"}`))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s = %d", cid, resp.StatusCode)
		}
	}

	getMe := func(cl *http.Client) map[string]any {
		t.Helper()
		resp, err := cl.Get(h.server.URL + "/api/arcades/name-arc/me")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. Owner gets an auto-generated random display name.
	ownerMe := getMe(ownerCl)
	ownerUser := ownerMe["user"].(map[string]any)
	ownerName, _ := ownerUser["display_name"].(string)
	if ownerName == "" {
		t.Fatalf("expected auto-generated owner display_name, got %+v", ownerUser)
	}

	// 2. Super-admin also gets a stable auto-generated display name on first visit.
	superMe1 := getMe(superCl)
	superName1, _ := superMe1["user"].(map[string]any)["display_name"].(string)
	if superName1 == "" {
		t.Fatalf("expected auto-generated super-admin display_name, got %+v", superMe1["user"])
	}
	superMe2 := getMe(superCl)
	superName2, _ := superMe2["user"].(map[string]any)["display_name"].(string)
	if superName2 != superName1 {
		t.Fatalf("expected stable super-admin display_name, got %q then %q", superName1, superName2)
	}

	// 3. Player joins cab-1 with a display name, then joins cab-2 without one (reuses arcade name).
	j1, _ := playerCl.Post(h.server.URL+"/api/arcades/name-arc/cabs/cab-1/join", "application/json", bytes.NewBufferString(`{"display_name":"ArrowFan"}`))
	_ = j1.Body.Close()
	if j1.StatusCode != http.StatusOK {
		t.Fatalf("join cab-1 = %d", j1.StatusCode)
	}
	j2, _ := playerCl.Post(h.server.URL+"/api/arcades/name-arc/cabs/cab-2/join", "application/json", bytes.NewBufferString(`{}`))
	var j2Out struct {
		Membership cloudstore.CabMember `json:"membership"`
	}
	_ = json.NewDecoder(j2.Body).Decode(&j2Out)
	_ = j2.Body.Close()
	if j2.StatusCode != http.StatusOK || j2Out.Membership.DisplayName != "ArrowFan" {
		t.Fatalf("join cab-2 = %d %+v, want DisplayName=ArrowFan", j2.StatusCode, j2Out)
	}

	// 4. PUT /profile validates length (400) and propagates rename across all cabs in admin overview.
	badReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/name-arc/profile", bytes.NewBufferString(`{"display_name":"   "}`))
	badResp, _ := playerCl.Do(badReq)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty profile update = %d, want 400", badResp.StatusCode)
	}
	longReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/name-arc/profile", bytes.NewBufferString(`{"display_name":"`+strings.Repeat("a", 41)+`"}`))
	longResp, _ := playerCl.Do(longReq)
	_ = longResp.Body.Close()
	if longResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("41-char profile update = %d, want 400", longResp.StatusCode)
	}

	renReq, _ := http.NewRequest(http.MethodPut, h.server.URL+"/api/arcades/name-arc/profile", bytes.NewBufferString(`{"display_name":"ProStomper"}`))
	renResp, _ := playerCl.Do(renReq)
	_ = renResp.Body.Close()
	if renResp.StatusCode != http.StatusOK {
		t.Fatalf("valid profile update = %d, want 200", renResp.StatusCode)
	}

	ovResp, _ := ownerCl.Get(h.server.URL + "/api/arcades/name-arc/admin/overview")
	var ov struct {
		Cabs []struct {
			ID      string                `json:"id"`
			Members []cloudstore.CabMember `json:"members"`
		} `json:"cabs"`
	}
	_ = json.NewDecoder(ovResp.Body).Decode(&ov)
	_ = ovResp.Body.Close()
	if len(ov.Cabs) != 2 {
		t.Fatalf("expected 2 cabs in overview, got %d", len(ov.Cabs))
	}
	for _, c := range ov.Cabs {
		if len(c.Members) != 1 || c.Members[0].DisplayName != "ProStomper" {
			t.Fatalf("cab %s members = %+v, want [ProStomper]", c.ID, c.Members)
		}
	}
}
