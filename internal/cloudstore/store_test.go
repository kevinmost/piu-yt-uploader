package cloudstore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

func openTestSQLite(t *testing.T) *SQLiteStore {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestNormalizeIDs(t *testing.T) {
	got := NormalizeIDs([]string{" sub-A ", "sub-a", "sub-A", "", "   ", "sub-B"})
	want := []string{"sub-A", "sub-a", "sub-B"}
	if len(got) != len(want) {
		t.Fatalf("NormalizeIDs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("NormalizeIDs[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSQLiteInviteCodes(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	now := time.Now().UTC()
	invCreate := InviteCode{
		Code:         "  ab12-cd34  ",
		Kind:         InviteArcadeCreate,
		Label:        "First Operator",
		CreatedBySub: "super-1",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}
	if err := st.CreateInviteCode(ctx, invCreate); err != nil {
		t.Fatalf("CreateInviteCode: %v", err)
	}
	if err := st.CreateInviteCode(ctx, InviteCode{Code: "AB12-CD34", Kind: InviteArcadeCreate}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateInviteCode = %v, want ErrAlreadyExists", err)
	}

	got, err := st.GetInviteCode(ctx, "ab12-cd34")
	if err != nil {
		t.Fatalf("GetInviteCode: %v", err)
	}
	if got.Code != "AB12-CD34" || got.Kind != InviteArcadeCreate {
		t.Fatalf("unexpected invite code: %+v", got)
	}

	// Wrong kind rejected.
	if _, err := st.RedeemInviteCode(ctx, "ab12-cd34", "sub-1", InviteArcadeCoAdmin, "my-arcade"); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("wrong kind redeem = %v, want ErrInviteInvalid", err)
	}

	// Concurrent redemption: strictly one succeeds.
	var wins, fails atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		sub := "sub-" + string(rune('a'+i))
		go func() {
			defer wg.Done()
			if _, err := st.RedeemInviteCode(ctx, "ab12-cd34", sub, InviteArcadeCreate, ""); err == nil {
				wins.Add(1)
			} else if errors.Is(err, ErrInviteInvalid) {
				fails.Add(1)
			} else {
				t.Errorf("unexpected redeem error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || fails.Load() != 5 {
		t.Fatalf("concurrent redeem wins=%d fails=%d, want 1 and 5", wins.Load(), fails.Load())
	}

	// Double redeem rejected.
	if _, err := st.RedeemInviteCode(ctx, "AB12-CD34", "sub-late", InviteArcadeCreate, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("double redeem = %v, want ErrInviteInvalid", err)
	}

	// Co-admin invite scoped to arcade slug.
	if err := st.CreateInviteCode(ctx, InviteCode{
		Code:       "COAD-1111",
		Kind:       InviteArcadeCoAdmin,
		ArcadeSlug: "Round1",
		CreatedAt:  now.Add(time.Second),
		ExpiresAt:  now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateInviteCode coadmin: %v", err)
	}
	if _, err := st.RedeemInviteCode(ctx, "coad-1111", "sub-co", InviteArcadeCoAdmin, "other-arcade"); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("wrong slug redeem = %v, want ErrInviteInvalid", err)
	}
	redeemed, err := st.RedeemInviteCode(ctx, "coad-1111", "sub-co", InviteArcadeCoAdmin, "round1")
	if err != nil || redeemed.RedeemedBySub != "sub-co" || redeemed.RedeemedAt.IsZero() {
		t.Fatalf("valid coadmin redeem = (%+v, %v)", redeemed, err)
	}

	// Expired invite rejected.
	if err := st.CreateInviteCode(ctx, InviteCode{
		Code:      "EXPD-0000",
		Kind:      InviteArcadeCreate,
		CreatedAt: now.Add(-2 * time.Hour),
		ExpiresAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateInviteCode expired: %v", err)
	}
	if _, err := st.RedeemInviteCode(ctx, "EXPD-0000", "sub-x", InviteArcadeCreate, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("expired redeem = %v, want ErrInviteInvalid", err)
	}

	// Listing filters by kind and arcade slug.
	allCreate, err := st.ListInviteCodes(ctx, InviteArcadeCreate, "")
	if err != nil || len(allCreate) != 2 {
		t.Fatalf("ListInviteCodes(create) = (%d, %v), want 2", len(allCreate), err)
	}
	coList, err := st.ListInviteCodes(ctx, InviteArcadeCoAdmin, "ROUND1")
	if err != nil || len(coList) != 1 || coList[0].Code != "COAD-1111" {
		t.Fatalf("ListInviteCodes(coadmin, ROUND1) = (%+v, %v)", coList, err)
	}

	if err := st.DeleteInviteCode(ctx, "expd-0000"); err != nil {
		t.Fatalf("DeleteInviteCode: %v", err)
	}
	if err := st.DeleteInviteCode(ctx, "expd-0000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteInviteCode missing = %v, want ErrNotFound", err)
	}
}

func TestSQLiteSuperAdmins(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	subs, err := st.ListSuperAdminSubs(ctx)
	if err != nil || subs == nil || len(subs) != 0 {
		t.Fatalf("initial ListSuperAdminSubs = (%#v, %v), want empty non-nil slice", subs, err)
	}

	if err := st.RemoveSuperAdmin(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveSuperAdmin missing = %v, want ErrNotFound", err)
	}
	if err := st.AddSuperAdmin(ctx, "  "); err == nil {
		t.Fatal("AddSuperAdmin empty succeeded, want error")
	}
	if err := st.AddSuperAdmin(ctx, " sub-a "); err != nil {
		t.Fatalf("AddSuperAdmin sub-a: %v", err)
	}
	if err := st.AddSuperAdmin(ctx, "sub-a"); err != nil {
		t.Fatalf("AddSuperAdmin sub-a duplicate: %v", err)
	}
	subs, err = st.ListSuperAdminSubs(ctx)
	if err != nil || len(subs) != 1 || subs[0] != "sub-a" {
		t.Fatalf("ListSuperAdminSubs after dedup = (%v, %v), want [sub-a]", subs, err)
	}

	if err := st.RemoveSuperAdmin(ctx, "sub-a"); !errors.Is(err, ErrLastSuperAdmin) {
		t.Fatalf("RemoveSuperAdmin last = %v, want ErrLastSuperAdmin", err)
	}
	if err := st.RemoveSuperAdmin(ctx, "sub-other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveSuperAdmin unknown = %v, want ErrNotFound", err)
	}

	if err := st.AddSuperAdmin(ctx, "sub-b"); err != nil {
		t.Fatalf("AddSuperAdmin sub-b: %v", err)
	}
	if err := st.RemoveSuperAdmin(ctx, "sub-a"); err != nil {
		t.Fatalf("RemoveSuperAdmin sub-a with 2 admins: %v", err)
	}
	subs, err = st.ListSuperAdminSubs(ctx)
	if err != nil || len(subs) != 1 || subs[0] != "sub-b" {
		t.Fatalf("ListSuperAdminSubs after remove = (%v, %v), want [sub-b]", subs, err)
	}

	// InviteSuperAdmin create/list/redeem.
	now := time.Now().UTC()
	if err := st.CreateInviteCode(ctx, InviteCode{
		Code:         "SUPR-1234",
		Kind:         InviteSuperAdmin,
		Label:        "Co-owner",
		CreatedBySub: "sub-b",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateInviteCode super_admin: %v", err)
	}
	list, err := st.ListInviteCodes(ctx, InviteSuperAdmin, "")
	if err != nil || len(list) != 1 || list[0].Code != "SUPR-1234" {
		t.Fatalf("ListInviteCodes(super_admin) = (%+v, %v)", list, err)
	}
	redeemed, err := st.RedeemInviteCode(ctx, "supr-1234", "sub-c", InviteSuperAdmin, "")
	if err != nil || redeemed.RedeemedBySub != "sub-c" {
		t.Fatalf("RedeemInviteCode(super_admin) = (%+v, %v)", redeemed, err)
	}
}

func TestSQLiteArcadesUsersAndSessions(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	a := Arcade{
		Slug:        "Round1-Burbank",
		Name:        "Round1 Burbank",
		OwnerSub:    "owner-sub",
		AdminSubs:   []string{"staff-sub", "staff-sub", "  "},
		Timezone:    "America/Los_Angeles",
		TitlePrefix: "R1B",
	}
	if err := st.CreateArcade(ctx, a); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := st.CreateArcade(ctx, a); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateArcade = %v, want ErrAlreadyExists", err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "admin", Name: "Reserved"}); err == nil {
		t.Fatal("CreateArcade with reserved slug succeeded, want error")
	}

	got, err := st.GetArcade(ctx, "round1-burbank")
	if err != nil {
		t.Fatalf("GetArcade: %v", err)
	}
	if !got.IsOwner("owner-sub", nil) || !got.IsOwner("super-sub", []string{"super-sub"}) || got.IsOwner("staff-sub", nil) {
		t.Fatalf("IsOwner unexpected for %+v", got)
	}
	if !got.CanAdmin("owner-sub", nil) || !got.CanAdmin("staff-sub", nil) || !got.CanAdmin("super-sub", []string{"super-sub"}) {
		t.Fatal("CanAdmin failed for authorized user")
	}
	if got.CanAdmin("nobody", nil) || got.CanAdmin("OWNER-SUB", nil) {
		t.Fatal("CanAdmin must be case-sensitive and deny unauthorized users")
	}

	got.Name = "Round1 Burbank Updated"
	if err := st.UpsertArcade(ctx, got); err != nil {
		t.Fatalf("UpsertArcade: %v", err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "dave-busters", Name: "Dave & Buster's", OwnerSub: "other-sub"}); err != nil {
		t.Fatalf("CreateArcade second: %v", err)
	}
	byAdmin, err := st.ListArcadesByAdminSub(ctx, "staff-sub")
	if err != nil || len(byAdmin) != 1 || byAdmin[0].Slug != "round1-burbank" {
		t.Fatalf("ListArcadesByAdminSub = (%+v, %v)", byAdmin, err)
	}
	byOwner, err := st.ListArcadesByAdminSub(ctx, "owner-sub")
	if err != nil || len(byOwner) != 1 || byOwner[0].Slug != "round1-burbank" {
		t.Fatalf("ListArcadesByAdminSub owner = (%+v, %v)", byOwner, err)
	}

	if err := st.DeleteArcade(ctx, "dave-busters"); err != nil {
		t.Fatalf("DeleteArcade: %v", err)
	}
	if err := st.DeleteArcade(ctx, "dave-busters"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteArcade missing = %v, want ErrNotFound", err)
	}

	// Users (encrypted tokens, zero PII) & sessions
	exp := time.Now().UTC().Add(time.Hour)
	if err := st.UpsertUser(ctx, User{
		GoogleSub:    "sub-1",
		RefreshToken: "refresh-secret",
		AccessToken:  "access-secret",
		TokenExpiry:  exp,
	}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	var rawRefresh, rawAccess string
	if err := st.db.QueryRowContext(ctx, `SELECT refresh_token_enc, access_token_enc FROM users WHERE google_sub='sub-1'`).Scan(&rawRefresh, &rawAccess); err != nil {
		t.Fatalf("query raw tokens: %v", err)
	}
	if strings.Contains(rawRefresh, "refresh-secret") || strings.Contains(rawAccess, "access-secret") {
		t.Fatalf("tokens stored in plaintext")
	}

	// UpsertUser with empty RefreshToken preserves existing RefreshToken.
	if err := st.UpsertUser(ctx, User{GoogleSub: "sub-1", AccessToken: "access-2", TokenExpiry: exp}); err != nil {
		t.Fatalf("UpsertUser preserve refresh: %v", err)
	}
	u, err := st.GetUser(ctx, "sub-1")
	if err != nil || u.RefreshToken != "refresh-secret" || u.AccessToken != "access-2" {
		t.Fatalf("GetUser unexpected: %+v, err=%v", u, err)
	}

	tok, err := st.CreateSession(ctx, "sub-1", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	su, err := st.GetUserBySession(ctx, tok, time.Hour)
	if err != nil || su.GoogleSub != "sub-1" {
		t.Fatalf("GetUserBySession = (%+v, %v)", su, err)
	}
	if err := st.DeleteSession(ctx, tok); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := st.GetUserBySession(ctx, tok, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUserBySession after delete = %v, want ErrNotFound", err)
	}

	// Confirm legacy tables do not exist in fresh schema.
	for _, legacy := range []string{"platform_config", "user_oauth_tokens", "replays"} {
		var name string
		err := st.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, legacy).Scan(&name)
		if err == nil {
			t.Fatalf("legacy table %q unexpectedly exists", legacy)
		}
	}
}

// seedFullCab stores a cab with every settable and heartbeat field non-zero, so clobbering shows.
func seedFullCab(t *testing.T, st *SQLiteStore) Cab {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.UpsertCab(ctx, Cab{
		ID:               "cab-1",
		ArcadeSlug:       "arcade-a",
		Name:             "Cab A1",
		GameType:         "piu_phoenix_2",
		OBSCaptureSource: "Capture Card",
		AutoSaveDisabled: true,
		TunnelEnabled:    true,
		DaemonTokenHash:  "hash-old",
		ActiveUntil:      now.Add(time.Minute),
		LastSplitAt:      now,
	}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		OBSSources:      []string{"Capture Card"},
		SeenAt:          now,
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	cab, err := st.GetCab(ctx, "cab-1")
	if err != nil {
		t.Fatalf("GetCab: %v", err)
	}
	return cab
}

// assertCabChanged checks that the stored cab equals want apart from a newer updated_at.
func assertCabChanged(t *testing.T, st *SQLiteStore, want Cab) {
	t.Helper()
	got, err := st.GetCab(context.Background(), want.ID)
	if err != nil {
		t.Fatalf("GetCab: %v", err)
	}
	if !got.UpdatedAt.After(want.UpdatedAt) {
		t.Fatalf("UpdatedAt = %v, want after %v", got.UpdatedAt, want.UpdatedAt)
	}
	want.UpdatedAt = got.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cab = %+v, want %+v", got, want)
	}
}

func TestSQLiteUpdateCabSettings(t *testing.T) {
	tests := []struct {
		name     string
		settings CabSettings
		apply    func(*Cab)
	}{
		{"name", CabSettings{Name: new("Renamed")}, func(c *Cab) { c.Name = "Renamed" }},
		{"game type", CabSettings{GameType: new("other_game")}, func(c *Cab) { c.GameType = "other_game" }},
		{"capture source", CabSettings{OBSCaptureSource: new("Pad Cam")}, func(c *Cab) { c.OBSCaptureSource = "Pad Cam" }},
		{"empty name", CabSettings{Name: new("")}, func(c *Cab) { c.Name = "" }},
		{"empty game type", CabSettings{GameType: new("")}, func(c *Cab) { c.GameType = "" }},
		{"empty capture source", CabSettings{OBSCaptureSource: new("")}, func(c *Cab) { c.OBSCaptureSource = "" }},
		{"auto save disabled false", CabSettings{AutoSaveDisabled: new(false)}, func(c *Cab) { c.AutoSaveDisabled = false }},
		{"tunnel enabled false", CabSettings{TunnelEnabled: new(false)}, func(c *Cab) { c.TunnelEnabled = false }},
		{"nothing supplied", CabSettings{}, func(*Cab) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := openTestSQLite(t)
			want := seedFullCab(t, st)
			time.Sleep(5 * time.Millisecond)
			if err := st.UpdateCabSettings(context.Background(), want.ID, tt.settings); err != nil {
				t.Fatalf("UpdateCabSettings: %v", err)
			}
			tt.apply(&want)
			assertCabChanged(t, st, want)
		})
	}
}

func TestSQLiteSetCabTokenHash(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)
	want := seedFullCab(t, st)
	time.Sleep(5 * time.Millisecond)

	if err := st.SetCabTokenHash(ctx, want.ID, "hash-new"); err != nil {
		t.Fatalf("SetCabTokenHash: %v", err)
	}
	if _, err := st.GetCabByTokenHash(ctx, "hash-old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetCabByTokenHash old = %v, want ErrNotFound", err)
	}
	got, err := st.GetCabByTokenHash(ctx, "hash-new")
	if err != nil || got.ID != want.ID {
		t.Fatalf("GetCabByTokenHash new = (%+v, %v), want %s", got, err, want.ID)
	}
	want.DaemonTokenHash = "hash-new"
	assertCabChanged(t, st, want)
}

func TestSQLiteCabFieldWritesMissingCab(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	if err := st.UpdateCabSettings(ctx, "missing", CabSettings{Name: new("Ghost")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateCabSettings = %v, want ErrNotFound", err)
	}
	if err := st.SetCabTokenHash(ctx, "missing", "hash-ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetCabTokenHash = %v, want ErrNotFound", err)
	}
	cabs, err := st.ListCabs(ctx)
	if err != nil || len(cabs) != 0 {
		t.Fatalf("ListCabs = (%+v, %v), want none", cabs, err)
	}
}

func TestSQLiteCabsMembersAndTimeline(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	c1 := Cab{ID: "cab-1", ArcadeSlug: "arcade-a", Name: "Cab A1", DaemonTokenHash: "hash-1"}
	c2 := Cab{ID: "cab-2", ArcadeSlug: "arcade-b", Name: "Cab B1", DaemonTokenHash: "hash-2"}
	if err := st.UpsertCab(ctx, c1); err != nil {
		t.Fatalf("UpsertCab c1: %v", err)
	}
	if err := st.UpsertCab(ctx, c2); err != nil {
		t.Fatalf("UpsertCab c2: %v", err)
	}

	got1, err := st.GetCabByTokenHash(ctx, "hash-1")
	if err != nil || got1.ID != "cab-1" {
		t.Fatalf("GetCabByTokenHash = (%+v, %v), want cab-1", got1, err)
	}
	got2, err := st.GetCab(ctx, "cab-2")
	if err != nil || got2.ID != "cab-2" {
		t.Fatalf("GetCab cab-2 = (%+v, %v), want cab-2", got2, err)
	}

	now := time.Now().UTC()
	hb := CabHeartbeat{
		OBSConnected:      true,
		RecordingActive:   true,
		SplitSupported:    true,
		DVRRetentionHours: 6,
		DVRChunkCount:     12,
		DVRSpanSec:        3600.5,
		OBSVersion:        "31.0.0",
		DaemonVersion:     "0.6.0",
		SeenAt:            now,
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-1", hb); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	splitAt := now.Add(-10 * time.Second)
	if err := st.TouchCabSplit(ctx, "cab-1", splitAt); err != nil {
		t.Fatalf("TouchCabSplit: %v", err)
	}
	if err := st.TouchCabActivity(ctx, "cab-1", now.Add(time.Minute)); err != nil {
		t.Fatalf("TouchCabActivity: %v", err)
	}
	got1, err = st.GetCab(ctx, "cab-1")
	if err != nil {
		t.Fatalf("GetCab after heartbeat: %v", err)
	}
	if !got1.Online(now) || !got1.OBSConnected || !got1.RecordingActive || !got1.SplitSupported ||
		got1.DVRRetentionHours != 6 || got1.DVRChunkCount != 12 || got1.DVRSpanSec != 3600.5 ||
		got1.OBSVersion != "31.0.0" || got1.DaemonVersion != "0.6.0" || !got1.LastSplitAt.Equal(splitAt) {
		t.Fatalf("unexpected cab after heartbeat/split: %+v", got1)
	}

	// UpsertCab updates metadata without wiping live heartbeat fields.
	got1.Name = "Cab A1 Renamed"
	if err := st.UpsertCab(ctx, got1); err != nil {
		t.Fatalf("UpsertCab rename: %v", err)
	}
	got1, err = st.GetCab(ctx, "cab-1")
	if err != nil || got1.Name != "Cab A1 Renamed" || !got1.RecordingActive {
		t.Fatalf("UpsertCab disturbed heartbeat: %+v, err=%v", got1, err)
	}

	// Cab members CRUD & arcade membership listing.
	if err := st.UpsertCabMember(ctx, CabMember{
		CabID: "cab-1", ArcadeSlug: "arcade-a", UserSub: "u1", DisplayName: "Kevin", Status: MemberPending, Role: RoleMember,
	}); err != nil {
		t.Fatalf("UpsertCabMember u1: %v", err)
	}
	if err := st.UpsertCabMember(ctx, CabMember{
		CabID: "cab-1", ArcadeSlug: "arcade-a", UserSub: "u2", DisplayName: "Alex", Status: MemberApproved, Role: RoleAdmin,
	}); err != nil {
		t.Fatalf("UpsertCabMember u2: %v", err)
	}
	if err := st.UpsertCabMember(ctx, CabMember{
		CabID: "cab-2", ArcadeSlug: "arcade-b", UserSub: "u1", DisplayName: "KevinB", Status: MemberApproved, Role: RoleMember,
	}); err != nil {
		t.Fatalf("UpsertCabMember u1 cab-2: %v", err)
	}
	m, err := st.GetCabMember(ctx, "cab-1", "u1")
	if err != nil || m.Status != MemberPending || m.Role != RoleMember || m.DisplayName != "Kevin" {
		t.Fatalf("GetCabMember u1 = (%+v, %v)", m, err)
	}
	m.Status = MemberApproved
	m.Role = RoleAdmin
	if err := st.UpsertCabMember(ctx, m); err != nil {
		t.Fatalf("UpsertCabMember promote: %v", err)
	}
	members, err := st.ListCabMembers(ctx, "cab-1")
	if err != nil || len(members) != 2 {
		t.Fatalf("ListCabMembers = (%+v, %v)", members, err)
	}
	mineA, err := st.ListCabMembershipsByUserAndArcade(ctx, "u1", "arcade-a")
	if err != nil || len(mineA) != 1 || mineA[0].CabID != "cab-1" || mineA[0].Role != RoleAdmin {
		t.Fatalf("ListCabMembershipsByUserAndArcade = (%+v, %v)", mineA, err)
	}

	// Timeline upsert/get preserves SpriteBlobKey internally while hiding it from JSON.
	tl := CabTimeline{
		CabID:      "cab-1",
		ArcadeSlug: "arcade-a",
		Chunks: []DVRChunkMeta{{
			ID:                "chunk-1",
			Filename:          "2026-12-23.mkv",
			StartTime:         now.Add(-5 * time.Minute),
			EndTime:           now,
			DurationSec:       300,
			SizeBytes:         50_000_000,
			SpriteBlobKey:     "arcade-a/cab-1/sprites/chunk-1.jpg",
			SpriteCols:        10,
			SpriteRows:        6,
			SpriteTileW:       240,
			SpriteTileH:       135,
			SpriteIntervalSec:  5,
			SpriteFrames:       60,
			WaveformPeaks:      "AP8AgA==",
			WaveformIntervalMs: 500,
		}},
	}
	if err := st.UpsertCabTimeline(ctx, tl); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	gotTL, err := st.GetCabTimeline(ctx, "cab-1")
	if err != nil || len(gotTL.Chunks) != 1 || gotTL.Chunks[0].SpriteBlobKey != "arcade-a/cab-1/sprites/chunk-1.jpg" {
		t.Fatalf("GetCabTimeline = (%+v, %v)", gotTL, err)
	}
	if gotTL.Chunks[0].WaveformPeaks != "AP8AgA==" || gotTL.Chunks[0].WaveformIntervalMs != 500 {
		t.Fatalf("waveform round-trip mismatch: %+v", gotTL.Chunks[0])
	}
	rawJSON, _ := json.Marshal(gotTL)
	if strings.Contains(string(rawJSON), "sprite_blob_key") || strings.Contains(string(rawJSON), "sprites/chunk-1.jpg") {
		t.Fatalf("SpriteBlobKey leaked into JSON: %s", rawJSON)
	}

	// DeleteCabMember & DeleteCab cascade.
	if err := st.DeleteCabMember(ctx, "cab-1", "u2"); err != nil {
		t.Fatalf("DeleteCabMember: %v", err)
	}
	if err := st.DeleteCab(ctx, "cab-1"); err != nil {
		t.Fatalf("DeleteCab: %v", err)
	}
	if _, err := st.GetCabTimeline(ctx, "cab-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected cascaded timeline delete, got %v", err)
	}
	if _, err := st.GetCabMember(ctx, "cab-1", "u1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected cascaded member delete, got %v", err)
	}
}

func TestSQLiteClipsJobsAndCommands(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	base := time.Now().UTC().Add(-time.Hour)
	for _, c := range []Clip{
		{ID: "clip-1", ArcadeSlug: "arcade-a", CabID: "cab-1", CabName: "Cab 1", UserSub: "u1", Title: "Clip 1", StartTime: base, EndTime: base.Add(2 * time.Minute), DurationSec: 120, Status: ClipStatusQueued, VideoBlobKey: "arcade-a/cab-1/clips/clip-1.mp4", CreatedAt: base, ExpiresAt: base.Add(24 * time.Hour)},
		{ID: "clip-2", ArcadeSlug: "arcade-b", CabID: "cab-2", UserSub: "u1", Title: "Clip B", Status: ClipStatusReady, CreatedAt: base.Add(time.Minute)},
		{ID: "clip-3", ArcadeSlug: "arcade-a", CabID: "cab-1", UserSub: "u1", Title: "Clip 3", Status: ClipStatusReady, CreatedAt: base.Add(2 * time.Minute)},
	} {
		if err := st.CreateClip(ctx, c); err != nil {
			t.Fatalf("CreateClip %s: %v", c.ID, err)
		}
	}

	pendingClips, err := st.ListPendingClipsByCab(ctx, "cab-1", 10)
	if err != nil || len(pendingClips) != 1 || pendingClips[0].ID != "clip-1" {
		t.Fatalf("ListPendingClipsByCab = (%+v, %v)", pendingClips, err)
	}
	clipsA, err := st.ListClipsByUserAndArcade(ctx, "u1", "arcade-a", 10)
	if err != nil || len(clipsA) != 2 || clipsA[0].ID != "clip-3" || clipsA[1].ID != "clip-1" {
		t.Fatalf("ListClipsByUserAndArcade = (%+v, %v)", clipsA, err)
	}
	c1 := pendingClips[0]
	c1.Status = ClipStatusReady
	c1.SizeBytes = 123456
	c1.BytesUploaded = 123456
	c1.StatusDetail = "Ready"
	if err := st.UpdateClip(ctx, c1); err != nil {
		t.Fatalf("UpdateClip: %v", err)
	}
	c1Got, err := st.GetClip(ctx, "clip-1")
	if err != nil || c1Got.Status != ClipStatusReady || c1Got.VideoBlobKey != "arcade-a/cab-1/clips/clip-1.mp4" {
		t.Fatalf("GetClip = (%+v, %v)", c1Got, err)
	}
	clipJSON, _ := json.Marshal(c1Got)
	if strings.Contains(string(clipJSON), "video_blob_key") || strings.Contains(string(clipJSON), "clips/clip-1.mp4") {
		t.Fatalf("VideoBlobKey leaked into JSON: %s", clipJSON)
	}
	if err := st.DeleteClip(ctx, "clip-3"); err != nil {
		t.Fatalf("DeleteClip clip-3: %v", err)
	}
	if err := st.DeleteClip(ctx, "clip-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteClip missing = %v, want ErrNotFound", err)
	}
	if _, err := st.GetClip(ctx, "clip-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetClip deleted clip-3 = %v, want ErrNotFound", err)
	}

	// Jobs CRUD + pending + CanRetry.
	for _, j := range []Job{
		{ID: "job-1", ArcadeSlug: "arcade-a", CabID: "cab-1", ClipID: "clip-1", UserSub: "u1", Title: "A1", Status: JobStatusQueued, CreatedAt: base},
		{ID: "job-2", ArcadeSlug: "arcade-b", CabID: "cab-2", ClipID: "clip-2", UserSub: "u1", Title: "B1", Status: JobStatusDone, CreatedAt: base.Add(time.Minute)},
		{ID: "job-3", ArcadeSlug: "arcade-a", CabID: "cab-1", ClipID: "clip-3", UserSub: "u1", Title: "A2", Status: JobStatusFailed, ErrorMessage: "boom", CreatedAt: base.Add(2 * time.Minute)},
	} {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob %s: %v", j.ID, err)
		}
	}
	pendingJobs, err := st.ListPendingJobsByCab(ctx, "cab-1", 5)
	if err != nil || len(pendingJobs) != 1 || pendingJobs[0].ID != "job-1" {
		t.Fatalf("ListPendingJobsByCab = (%+v, %v)", pendingJobs, err)
	}
	jobsA, err := st.ListJobsByUserAndArcade(ctx, "u1", "arcade-a", 10)
	if err != nil || len(jobsA) != 2 || jobsA[0].ID != "job-3" || !jobsA[0].CanRetry || jobsA[1].CanRetry {
		t.Fatalf("ListJobsByUserAndArcade = (%+v, %v)", jobsA, err)
	}

	// Commands CRUD + expiry timeout (no SQLite deadlock).
	now := time.Now().UTC()
	if err := st.CreateCommand(ctx, Command{
		ID: "cmd-expired", ArcadeSlug: "arcade-a", CabID: "cab-1", Type: "split_file", RequestedBySub: "u1",
		Status: CommandPending, StatusDetail: "Queued", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("CreateCommand expired: %v", err)
	}
	if err := st.CreateCommand(ctx, Command{
		ID: "cmd-live", ArcadeSlug: "arcade-a", CabID: "cab-1", Type: "split_file", RequestedBySub: "u1",
		Status: CommandPending, StatusDetail: "Queued", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("CreateCommand live: %v", err)
	}
	pendingCmds, err := st.ListPendingCommandsByCab(ctx, "cab-1", now)
	if err != nil {
		t.Fatalf("ListPendingCommandsByCab: %v", err)
	}
	if len(pendingCmds) != 1 || pendingCmds[0].ID != "cmd-live" {
		t.Fatalf("ListPendingCommandsByCab = %+v, want [cmd-live]", pendingCmds)
	}
	expired, err := st.GetCommand(ctx, "cmd-expired")
	if err != nil {
		t.Fatalf("GetCommand expired: %v", err)
	}
	if expired.Status != CommandFailed || expired.ErrorMessage != "Timed out waiting for cab daemon" || expired.StatusDetail != "Timed out waiting for cab daemon" {
		t.Fatalf("expired command not properly timed out: %+v", expired)
	}
}

func TestSQLiteArcadeProfiles(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	if _, err := st.GetArcadeProfile(ctx, "goog", "sub-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing GetArcadeProfile = %v, want ErrNotFound", err)
	}
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "GOOG", UserSub: "sub-1", DisplayName: "FirstName"}); err != nil {
		t.Fatalf("UpsertArcadeProfile create: %v", err)
	}
	got, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || got.ArcadeSlug != "goog" || got.DisplayName != "FirstName" || got.CreatedAt.IsZero() {
		t.Fatalf("GetArcadeProfile = (%+v, %v)", got, err)
	}
	createdAt := got.CreatedAt

	time.Sleep(5 * time.Millisecond)
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "goog", UserSub: "sub-1", DisplayName: "Renamed"}); err != nil {
		t.Fatalf("UpsertArcadeProfile update: %v", err)
	}
	updated, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || updated.DisplayName != "Renamed" || !updated.CreatedAt.Equal(createdAt) {
		t.Fatalf("GetArcadeProfile after update = (%+v, %v), want CreatedAt=%v", updated, err, createdAt)
	}

	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "goog", UserSub: "sub-2", DisplayName: "Alpha"}); err != nil {
		t.Fatalf("UpsertArcadeProfile sub-2: %v", err)
	}
	list, err := st.ListArcadeProfiles(ctx, "GOOG")
	if err != nil || len(list) != 2 || list[0].DisplayName != "Alpha" || list[1].DisplayName != "Renamed" {
		t.Fatalf("ListArcadeProfiles = (%+v, %v)", list, err)
	}

	// Per-arcade YouTube token storage preserves DisplayName & CreatedAt and isolates arcades.
	exp1 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "GOOG", "sub-1", "yt-acc-1", "yt-ref-1", exp1); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens goog: %v", err)
	}
	gotYT, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || gotYT.DisplayName != "Renamed" || !gotYT.CreatedAt.Equal(createdAt) || gotYT.YouTubeAccessToken != "yt-acc-1" || gotYT.YouTubeRefreshToken != "yt-ref-1" {
		t.Fatalf("GetArcadeProfile after YT update = (%+v, %v)", gotYT, err)
	}

	// Empty refresh token preserves existing refresh token.
	exp2 := exp1.Add(30 * time.Minute)
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "goog", "sub-1", "yt-acc-2", "", exp2); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens preserve refresh: %v", err)
	}
	gotYT2, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || gotYT2.YouTubeAccessToken != "yt-acc-2" || gotYT2.YouTubeRefreshToken != "yt-ref-1" {
		t.Fatalf("GetArcadeProfile after refresh = (%+v, %v)", gotYT2, err)
	}

	// Updating display name must NOT wipe stored YouTube tokens.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "goog", UserSub: "sub-1", DisplayName: "RenamedAgain"}); err != nil {
		t.Fatalf("UpsertArcadeProfile rename with YT: %v", err)
	}
	gotRenamed, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || gotRenamed.DisplayName != "RenamedAgain" || gotRenamed.YouTubeAccessToken != "yt-acc-2" || gotRenamed.YouTubeRefreshToken != "yt-ref-1" {
		t.Fatalf("rename wiped YouTube tokens: (%+v, %v)", gotRenamed, err)
	}

	// Token on another arcade creates a profile independently and does not affect goog.
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "nyc", "sub-1", "nyc-acc", "nyc-ref", exp1); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens nyc: %v", err)
	}
	nycProf, err := st.GetArcadeProfile(ctx, "nyc", "sub-1")
	if err != nil || nycProf.YouTubeAccessToken != "nyc-acc" || nycProf.YouTubeRefreshToken != "nyc-ref" {
		t.Fatalf("nyc profile unexpected: (%+v, %v)", nycProf, err)
	}

	// Clear removes only goog's tokens, leaving DisplayName and nyc intact.
	if err := st.ClearArcadeProfileYouTubeTokens(ctx, "GOOG", "sub-1"); err != nil {
		t.Fatalf("ClearArcadeProfileYouTubeTokens goog: %v", err)
	}
	cleared, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || cleared.DisplayName != "RenamedAgain" || cleared.YouTubeAccessToken != "" || cleared.YouTubeRefreshToken != "" || !cleared.YouTubeTokenExpiry.IsZero() {
		t.Fatalf("cleared goog profile unexpected: (%+v, %v)", cleared, err)
	}
	nycStill, err := st.GetArcadeProfile(ctx, "nyc", "sub-1")
	if err != nil || nycStill.YouTubeRefreshToken != "nyc-ref" {
		t.Fatalf("clearing goog affected nyc: (%+v, %v)", nycStill, err)
	}
	if err := st.ClearArcadeProfileYouTubeTokens(ctx, "missing-arcade", "sub-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clear missing = %v, want ErrNotFound", err)
	}
}

func TestDiskBlobStoreOpenRangeAndPackedTimeline(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)
	blobs, err := OpenDiskBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenDiskBlobStore: %v", err)
	}
	defer blobs.Close()

	payload := "SHEET_DATA|FRAME_0_DATA|FRAME_1_LONGER"
	if err := blobs.Put(ctx, "arc/cabs/cab1/sprites/c1.pack", "application/octet-stream", strings.NewReader(payload)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	rc, _, n, err := blobs.OpenRange(ctx, "arc/cabs/cab1/sprites/c1.pack", 0, 9)
	if err != nil {
		t.Fatalf("OpenRange sheet: %v", err)
	}
	gotSheet, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotSheet) != "SHEET_DATA" || n != 10 {
		t.Fatalf("OpenRange sheet = (%q, %d), want (%q, 10)", string(gotSheet), n, "SHEET_DATA")
	}

	rc2, _, n2, err := blobs.OpenRange(ctx, "arc/cabs/cab1/sprites/c1.pack", 11, 22)
	if err != nil {
		t.Fatalf("OpenRange frame0: %v", err)
	}
	gotFrame0, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(gotFrame0) != "FRAME_0_DATA" || n2 != 12 {
		t.Fatalf("OpenRange frame0 = (%q, %d), want (%q, 12)", string(gotFrame0), n2, "FRAME_0_DATA")
	}

	if _, _, _, err := blobs.OpenRange(ctx, "arc/cabs/cab1/sprites/c1.pack", 999, 1010); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenRange past EOF = %v, want ErrNotFound", err)
	}

	if err := st.UpsertCab(ctx, Cab{ID: "cab1", ArcadeSlug: "arc", Name: "Cab 1", DaemonTokenHash: "h1"}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertCabTimeline(ctx, CabTimeline{
		CabID:      "cab1",
		ArcadeSlug: "arc",
		Chunks: []DVRChunkMeta{
			{
				ID:            "c1",
				Filename:      "c1.mkv",
				StartTime:     now.Add(-time.Minute),
				EndTime:       now,
				DurationSec:   60,
				SpriteBlobKey: "arc/cabs/cab1/sprites/c1.pack",
				SpriteByteLen: 10,
				FrameSizes:    []int{12, 14},
			},
		},
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	tl, err := st.GetCabTimeline(ctx, "cab1")
	if err != nil || len(tl.Chunks) != 1 {
		t.Fatalf("GetCabTimeline = (%+v, %v)", tl, err)
	}
	if tl.Chunks[0].SpriteByteLen != 10 || len(tl.Chunks[0].FrameSizes) != 2 || tl.Chunks[0].FrameSizes[0] != 12 || tl.Chunks[0].FrameSizes[1] != 14 {
		t.Fatalf("packed metadata mismatch after SQLite round-trip: %+v", tl.Chunks[0])
	}
}

func TestSQLiteGameTagsAndTimelineAnnotations(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-1",
		DisplayName: "Kevin",
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "piu-arc", "sub-1", "acc-1", "ref-1", now.Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens: %v", err)
	}
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", "OCTANE#5357"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag: %v", err)
	}
	// Display name and YouTube tokens must be preserved.
	prof, err := st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil {
		t.Fatalf("GetArcadeProfile: %v", err)
	}
	if prof.DisplayName != "Kevin" || prof.YouTubeRefreshToken != "ref-1" || prof.GameTags["piu_phoenix_2"] != "OCTANE#5357" {
		t.Fatalf("unexpected profile after SetArcadeProfileGameTag: %+v", prof)
	}

	// Clearing removes the tag without disturbing DisplayName.
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", ""); err != nil {
		t.Fatalf("SetArcadeProfileGameTag clear: %v", err)
	}
	prof2, err := st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || prof2.DisplayName != "Kevin" || prof2.GameTags["piu_phoenix_2"] != "" {
		t.Fatalf("unexpected profile after clear: %+v, err=%v", prof2, err)
	}

	// UpsertCab persists GameType & OBSCaptureSource; Heartbeat persists OBSSources without wiping them.
	if err := st.UpsertCab(ctx, Cab{
		ID:               "cab-piu",
		ArcadeSlug:       "piu-arc",
		Name:             "PIU Cab",
		GameType:         "piu_phoenix_2",
		OBSCaptureSource: "Capture Card",
		DaemonTokenHash:  "hash-piu",
	}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-piu", CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		OBSSources:      []string{"Capture Card", "Pad Cam"},
		SeenAt:          now,
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	cab, err := st.GetCab(ctx, "cab-piu")
	if err != nil || cab.GameType != "piu_phoenix_2" || cab.OBSCaptureSource != "Capture Card" || len(cab.OBSSources) != 2 {
		t.Fatalf("unexpected cab: %+v, err=%v", cab, err)
	}

	// Timeline annotations and songs round-trip.
	if err := st.UpsertCabTimeline(ctx, CabTimeline{
		CabID:      "cab-piu",
		ArcadeSlug: "piu-arc",
		Annotations: []DVRAnnotation{
			{StartTime: now.Add(-5 * time.Minute), EndTime: now, RawTags: []string{"OCTANE#5357"}},
		},
		Songs: []DVRSongAnnotation{
			{
				StartTime: now.Add(-4 * time.Minute),
				EndTime:   now,
				Title:     "Gargoyle - FULL SONG -",
				Players: []DVRSongPlayer{
					{RawTag: "OCTANE#5357", Side: 1, Chart: "S21", Score: 853216},
				},
			},
		},
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	tl, err := st.GetCabTimeline(ctx, "cab-piu")
	if err != nil || len(tl.Annotations) != 1 || tl.Annotations[0].RawTags[0] != "OCTANE#5357" {
		t.Fatalf("unexpected timeline annotations: %+v, err=%v", tl, err)
	}
	if len(tl.Songs) != 1 || tl.Songs[0].Title != "Gargoyle - FULL SONG -" || len(tl.Songs[0].Players) != 1 || tl.Songs[0].Players[0].Score != 853216 || tl.Songs[0].Players[0].Chart != "S21" {
		t.Fatalf("unexpected timeline songs: %+v", tl.Songs)
	}
}

func TestSQLiteAutoSaveStorage(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	// SetArcadeProfileAutoSave preserves display_name, game_tags, and YouTube tokens.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-1",
		DisplayName: "Kevin",
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", "OCTANE#5357"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag: %v", err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "piu-arc", "sub-1", "acc-1", "ref-1", now.Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens: %v", err)
	}
	if err := st.SetArcadeProfileAutoSave(ctx, "PIU-ARC", "sub-1", true, now); err != nil {
		t.Fatalf("SetArcadeProfileAutoSave enable: %v", err)
	}

	prof, err := st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil {
		t.Fatalf("GetArcadeProfile: %v", err)
	}
	if !prof.AutoSaveSessions || !prof.AutoSaveEnabledAt.Equal(now) {
		t.Fatalf("unexpected auto-save state: enabled=%v enabledAt=%v", prof.AutoSaveSessions, prof.AutoSaveEnabledAt)
	}
	if prof.DisplayName != "Kevin" || prof.GameTags["piu_phoenix_2"] != "OCTANE#5357" || prof.YouTubeRefreshToken != "ref-1" {
		t.Fatalf("SetArcadeProfileAutoSave clobbered existing profile fields: %+v", prof)
	}

	list, err := st.ListArcadeProfiles(ctx, "piu-arc")
	if err != nil || len(list) != 1 || !list[0].AutoSaveSessions || !list[0].AutoSaveEnabledAt.Equal(now) {
		t.Fatalf("ListArcadeProfiles missing auto-save fields: (%+v, %v)", list, err)
	}

	// Updating display name / game tag does not clear auto-save.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "piu-arc", UserSub: "sub-1", DisplayName: "Kevin2"}); err != nil {
		t.Fatalf("UpsertArcadeProfile rename: %v", err)
	}
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", "NEW#9999"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag update: %v", err)
	}
	prof, err = st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || !prof.AutoSaveSessions || !prof.AutoSaveEnabledAt.Equal(now) {
		t.Fatalf("profile update wiped auto-save: (%+v, %v)", prof, err)
	}

	// Cab.AutoSaveDisabled and TunnelEnabled round-trip and preservation across heartbeats.
	if err := st.UpsertCab(ctx, Cab{
		ID:               "cab-optout",
		ArcadeSlug:       "piu-arc",
		Name:             "PIU 1",
		GameType:         "piu_phoenix_2",
		AutoSaveDisabled: true,
		TunnelEnabled:    true,
		DaemonTokenHash:  "hash-optout",
	}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-optout", CabHeartbeat{OBSConnected: true, RecordingActive: true, SeenAt: now}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	cab, err := st.GetCab(ctx, "cab-optout")
	if err != nil || !cab.AutoSaveDisabled || !cab.TunnelEnabled || !cab.OBSConnected {
		t.Fatalf("unexpected cab after heartbeat: (%+v, %v)", cab, err)
	}

	// ListPendingClipsByCab prioritizes manual clips ahead of older auto-saved clips.
	for _, c := range []Clip{
		{ID: "auto-1", ArcadeSlug: "piu-arc", CabID: "cab-optout", UserSub: "sub-1", Title: "Auto 1", Status: ClipStatusQueued, AutoSaved: true, CreatedAt: now.Add(-2 * time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
		{ID: "manual-1", ArcadeSlug: "piu-arc", CabID: "cab-optout", UserSub: "sub-1", Title: "Manual 1", Status: ClipStatusQueued, AutoSaved: false, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
		{ID: "auto-2", ArcadeSlug: "piu-arc", CabID: "cab-optout", UserSub: "sub-1", Title: "Auto 2", Status: ClipStatusQueued, AutoSaved: true, CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
	} {
		if err := st.CreateClip(ctx, c); err != nil {
			t.Fatalf("CreateClip %s: %v", c.ID, err)
		}
	}
	pending, err := st.ListPendingClipsByCab(ctx, "cab-optout", 2)
	if err != nil || len(pending) != 2 {
		t.Fatalf("ListPendingClipsByCab = (%+v, %v)", pending, err)
	}
	if pending[0].ID != "manual-1" || pending[1].ID != "auto-2" || !pending[1].AutoSaved {
		t.Fatalf("unexpected pending clip priority order: %+v", pending)
	}

	// RecordAutoSaveClaim is create-once and DeleteAutoSaveClaim rolls it back.
	expiresAt := now.Add(24 * time.Hour)
	created, err := st.RecordAutoSaveClaim(ctx, "claim-1", expiresAt)
	if err != nil || !created {
		t.Fatalf("first RecordAutoSaveClaim = (%v, %v), want (true, nil)", created, err)
	}
	created2, err := st.RecordAutoSaveClaim(ctx, "claim-1", expiresAt)
	if err != nil || created2 {
		t.Fatalf("duplicate RecordAutoSaveClaim = (%v, %v), want (false, nil)", created2, err)
	}
	if err := st.DeleteAutoSaveClaim(ctx, "claim-1"); err != nil {
		t.Fatalf("DeleteAutoSaveClaim: %v", err)
	}
	created3, err := st.RecordAutoSaveClaim(ctx, "claim-1", expiresAt)
	if err != nil || !created3 {
		t.Fatalf("RecordAutoSaveClaim after delete = (%v, %v), want (true, nil)", created3, err)
	}
	// Expired claims are lazily pruned on next RecordAutoSaveClaim.
	if _, err := st.RecordAutoSaveClaim(ctx, "claim-expired", now.Add(-time.Hour)); err != nil {
		t.Fatalf("RecordAutoSaveClaim expired: %v", err)
	}
	reclaimed, err := st.RecordAutoSaveClaim(ctx, "claim-expired", now.Add(-time.Hour))
	if err != nil || !reclaimed {
		t.Fatalf("RecordAutoSaveClaim should prune expired claim and re-insert: (%v, %v)", reclaimed, err)
	}
	// auto_saved is serialized in JSON output.
	gotClip, err := st.GetClip(ctx, "auto-1")
	if err != nil {
		t.Fatalf("GetClip auto-1: %v", err)
	}
	rawJSON, _ := json.Marshal(gotClip)
	if !strings.Contains(string(rawJSON), `"auto_saved":true`) {
		t.Fatalf("unexpected clip JSON: %s", rawJSON)
	}
}
