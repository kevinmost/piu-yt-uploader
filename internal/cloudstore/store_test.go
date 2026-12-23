package cloudstore

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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

func TestSQLitePlatformConfig(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	cfg, err := st.GetPlatformConfig(ctx)
	if err != nil {
		t.Fatalf("GetPlatformConfig empty: %v", err)
	}
	if len(cfg.ApprovedCreators) != 0 {
		t.Fatalf("ApprovedCreators = %v, want empty", cfg.ApprovedCreators)
	}

	if err := st.SetApprovedCreators(ctx, []string{"  Alice@Example.com ", "bob@example.com", "alice@example.com", ""}); err != nil {
		t.Fatalf("SetApprovedCreators: %v", err)
	}
	cfg, err = st.GetPlatformConfig(ctx)
	if err != nil {
		t.Fatalf("GetPlatformConfig: %v", err)
	}
	if len(cfg.ApprovedCreators) != 2 || cfg.ApprovedCreators[0] != "alice@example.com" || cfg.ApprovedCreators[1] != "bob@example.com" {
		t.Fatalf("ApprovedCreators = %v, want [alice@example.com bob@example.com]", cfg.ApprovedCreators)
	}
	if cfg.UpdatedAt.IsZero() {
		t.Fatal("UpdatedAt is zero")
	}
}

func TestSQLiteArcadesAndSecretEncryption(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	a := Arcade{
		Slug:              "Round1-Burbank",
		Name:              "Round1 Burbank",
		OwnerEmails:       []string{"Owner@Example.com", "owner@example.com"},
		AdminEmails:       []string{"Staff@Example.com"},
		Timezone:          "America/Los_Angeles",
		TitlePrefix:       "R1B",
		OAuthClientID:     "client-123.apps.googleusercontent.com",
		OAuthClientSecret: "super-secret-value",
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

	// Verify OAuth client secret is encrypted at rest in SQLite.
	var storedEnc string
	if err := st.db.QueryRowContext(ctx, `SELECT oauth_client_secret_enc FROM arcades WHERE slug = ?`, "round1-burbank").Scan(&storedEnc); err != nil {
		t.Fatalf("query raw secret: %v", err)
	}
	if storedEnc == "" || strings.Contains(storedEnc, "super-secret-value") {
		t.Fatalf("oauth_client_secret_enc not encrypted properly: %q", storedEnc)
	}

	got, err := st.GetArcade(ctx, "round1-burbank")
	if err != nil {
		t.Fatalf("GetArcade: %v", err)
	}
	if got.OAuthClientSecret != "super-secret-value" {
		t.Fatalf("decrypted secret = %q, want super-secret-value", got.OAuthClientSecret)
	}
	if !got.HasCustomOAuth() || got.OAuthScopeKey() != "round1-burbank" {
		t.Fatalf("custom OAuth helpers unexpected: has=%v scope=%q", got.HasCustomOAuth(), got.OAuthScopeKey())
	}
	if !got.CanAdmin("owner@example.com", nil) || !got.CanAdmin("staff@example.com", nil) || !got.CanAdmin("super@example.com", []string{"super@example.com"}) {
		t.Fatal("CanAdmin failed for authorized user")
	}
	if got.CanAdmin("nobody@example.com", nil) {
		t.Fatal("CanAdmin allowed unauthorized user")
	}
	admins := got.EffectiveAdmins()
	if len(admins) != 2 {
		t.Fatalf("EffectiveAdmins = %v, want 2 entries", admins)
	}

	// Upsert with empty secret must clear oauth_client_secret_enc.
	got.OAuthClientID = ""
	got.OAuthClientSecret = ""
	got.Name = "Round1 Burbank Updated"
	if err := st.UpsertArcade(ctx, got); err != nil {
		t.Fatalf("UpsertArcade clear secret: %v", err)
	}
	after, err := st.GetArcade(ctx, "round1-burbank")
	if err != nil {
		t.Fatalf("GetArcade after upsert: %v", err)
	}
	if after.OAuthClientSecret != "" || after.HasCustomOAuth() || after.OAuthScopeKey() != "shared" {
		t.Fatalf("expected cleared OAuth secret and shared scope, got %+v", after)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT oauth_client_secret_enc FROM arcades WHERE slug = ?`, "round1-burbank").Scan(&storedEnc); err != nil {
		t.Fatalf("query cleared secret: %v", err)
	}
	if storedEnc != "" {
		t.Fatalf("expected empty oauth_client_secret_enc, got %q", storedEnc)
	}

	if err := st.CreateArcade(ctx, Arcade{Slug: "dave-busters", Name: "Dave & Buster's", OwnerEmails: []string{"other@example.com"}}); err != nil {
		t.Fatalf("CreateArcade second: %v", err)
	}
	all, err := st.ListArcades(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListArcades = (%d, %v), want (2, nil)", len(all), err)
	}
	byAdmin, err := st.ListArcadesByAdmin(ctx, "STAFF@example.com")
	if err != nil || len(byAdmin) != 1 || byAdmin[0].Slug != "round1-burbank" {
		t.Fatalf("ListArcadesByAdmin = (%+v, %v), want [round1-burbank]", byAdmin, err)
	}

	if err := st.DeleteArcade(ctx, "dave-busters"); err != nil {
		t.Fatalf("DeleteArcade: %v", err)
	}
	if err := st.DeleteArcade(ctx, "dave-busters"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteArcade missing = %v, want ErrNotFound", err)
	}
}

func TestSQLiteUserOAuthTokensScoped(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	exp1 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if err := st.UpsertUserOAuthToken(ctx, UserOAuthToken{
		GoogleSub:    "sub-1",
		ScopeKey:     "shared",
		RefreshToken: "refresh-shared",
		AccessToken:  "access-shared",
		TokenExpiry:  exp1,
	}); err != nil {
		t.Fatalf("Upsert shared token: %v", err)
	}
	if err := st.UpsertUserOAuthToken(ctx, UserOAuthToken{
		GoogleSub:    "sub-1",
		ScopeKey:     "custom-arcade",
		RefreshToken: "refresh-custom",
		AccessToken:  "access-custom",
		TokenExpiry:  exp1,
	}); err != nil {
		t.Fatalf("Upsert custom token: %v", err)
	}

	// Verify encryption at rest.
	var rawRefresh, rawAccess string
	if err := st.db.QueryRowContext(ctx, `SELECT refresh_token_enc, access_token_enc FROM user_oauth_tokens WHERE google_sub='sub-1' AND scope_key='shared'`).Scan(&rawRefresh, &rawAccess); err != nil {
		t.Fatalf("query raw tokens: %v", err)
	}
	if strings.Contains(rawRefresh, "refresh-shared") || strings.Contains(rawAccess, "access-shared") {
		t.Fatalf("tokens stored in plaintext: %q / %q", rawRefresh, rawAccess)
	}

	// Updating with empty RefreshToken preserves the existing RefreshToken.
	exp2 := exp1.Add(time.Hour)
	if err := st.UpsertUserOAuthToken(ctx, UserOAuthToken{
		GoogleSub:   "sub-1",
		ScopeKey:    "shared",
		AccessToken: "access-shared-v2",
		TokenExpiry: exp2,
	}); err != nil {
		t.Fatalf("Upsert refresh-preserve: %v", err)
	}

	sharedTok, err := st.GetUserOAuthToken(ctx, "sub-1", "shared")
	if err != nil {
		t.Fatalf("GetUserOAuthToken shared: %v", err)
	}
	if sharedTok.RefreshToken != "refresh-shared" || sharedTok.AccessToken != "access-shared-v2" || !sharedTok.TokenExpiry.Equal(exp2) {
		t.Fatalf("unexpected shared token: %+v", sharedTok)
	}

	// Clearing shared token must not affect custom-arcade scope.
	if err := st.ClearUserOAuthToken(ctx, "sub-1", "shared"); err != nil {
		t.Fatalf("ClearUserOAuthToken shared: %v", err)
	}
	sharedCleared, err := st.GetUserOAuthToken(ctx, "sub-1", "shared")
	if err != nil {
		t.Fatalf("GetUserOAuthToken cleared: %v", err)
	}
	if sharedCleared.RefreshToken != "" || sharedCleared.AccessToken != "" || !sharedCleared.TokenExpiry.IsZero() {
		t.Fatalf("expected cleared shared token, got %+v", sharedCleared)
	}

	customTok, err := st.GetUserOAuthToken(ctx, "sub-1", "custom-arcade")
	if err != nil {
		t.Fatalf("GetUserOAuthToken custom: %v", err)
	}
	if customTok.RefreshToken != "refresh-custom" || customTok.AccessToken != "access-custom" {
		t.Fatalf("custom scope token was affected by clearing shared: %+v", customTok)
	}
}

func TestSQLiteCabsAndJobsByArcade(t *testing.T) {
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

	cabsA, err := st.ListCabsByArcade(ctx, "arcade-a")
	if err != nil || len(cabsA) != 1 || cabsA[0].ID != "cab-1" || cabsA[0].ArcadeSlug != "arcade-a" {
		t.Fatalf("ListCabsByArcade(arcade-a) = (%+v, %v)", cabsA, err)
	}

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for _, j := range []Job{
		{ID: "job-1", ArcadeSlug: "arcade-a", CabID: "cab-1", ReplayID: "r1", UserSub: "u1", Title: "A1", Status: JobStatusQueued, CreatedAt: base},
		{ID: "job-2", ArcadeSlug: "arcade-b", CabID: "cab-2", ReplayID: "r2", UserSub: "u1", Title: "B1", Status: JobStatusDone, CreatedAt: base.Add(time.Minute)},
		{ID: "job-3", ArcadeSlug: "arcade-a", CabID: "cab-1", ReplayID: "r3", UserSub: "u1", Title: "A2", Status: JobStatusDone, CreatedAt: base.Add(2 * time.Minute)},
		{ID: "job-4", ArcadeSlug: "arcade-a", CabID: "cab-1", ReplayID: "r4", UserSub: "u2", Title: "OtherUser", Status: JobStatusDone, CreatedAt: base.Add(3 * time.Minute)},
	} {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob %s: %v", j.ID, err)
		}
	}

	jobsA, err := st.ListJobsByUserAndArcade(ctx, "u1", "arcade-a", 10)
	if err != nil {
		t.Fatalf("ListJobsByUserAndArcade: %v", err)
	}
	if len(jobsA) != 2 || jobsA[0].ID != "job-3" || jobsA[1].ID != "job-1" {
		t.Fatalf("ListJobsByUserAndArcade = %+v, want [job-3 job-1]", jobsA)
	}

	limited, err := st.ListJobsByUserAndArcade(ctx, "u1", "arcade-a", 1)
	if err != nil || len(limited) != 1 || limited[0].ID != "job-3" {
		t.Fatalf("ListJobsByUserAndArcade limit=1 = (%+v, %v)", limited, err)
	}

	// Verify ReplayMeta and Command preserve ArcadeSlug round-trip.
	if err := st.UpsertReplay(ctx, ReplayMeta{
		ID: "r1", ArcadeSlug: "arcade-a", CabID: "cab-1", Filename: "r1.mkv", RecordedAt: base,
	}); err != nil {
		t.Fatalf("UpsertReplay: %v", err)
	}
	rep, err := st.GetReplay(ctx, "cab-1", "r1")
	if err != nil || rep.ArcadeSlug != "arcade-a" {
		t.Fatalf("GetReplay = (%+v, %v), want arcade_slug=arcade-a", rep, err)
	}

	if err := st.CreateCommand(ctx, Command{
		ID: "cmd-1", ArcadeSlug: "arcade-a", CabID: "cab-1", Type: "save_replay", Status: CommandPending, StatusDetail: "Queued — waiting for cab daemon…", ExpiresAt: time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatalf("CreateCommand: %v", err)
	}
	cmd, err := st.GetCommand(ctx, "cmd-1")
	if err != nil || cmd.ArcadeSlug != "arcade-a" || cmd.StatusDetail != "Queued — waiting for cab daemon…" {
		t.Fatalf("GetCommand = (%+v, %v), want arcade_slug=arcade-a and status_detail", cmd, err)
	}
	cmd.Status = CommandRunning
	cmd.StatusDetail = "Generating 5-min time-lapse preview…"
	if err := st.UpdateCommand(ctx, cmd); err != nil {
		t.Fatalf("UpdateCommand: %v", err)
	}
	cmd, err = st.GetCommand(ctx, "cmd-1")
	if err != nil || cmd.Status != CommandRunning || cmd.StatusDetail != "Generating 5-min time-lapse preview…" {
		t.Fatalf("GetCommand after update = (%+v, %v), want running with updated status_detail", cmd, err)
	}
}
