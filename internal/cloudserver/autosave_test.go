package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

type autoSaveTestEnv struct {
	ts       *httptest.Server
	srv      *Server
	store    cloudstore.Store
	arcade   cloudstore.Arcade
	cab      cloudstore.Cab
	cabToken string
	ownerCl  *http.Client
	aliceCl  *http.Client
}

func newAutoSaveTestEnv(t *testing.T) *autoSaveTestEnv {
	t.Helper()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	key, err := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateKey: %v", err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("OpenDiskBlobStore: %v", err)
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

	ctx := context.Background()
	arcade := cloudstore.Arcade{
		Slug:        "club-piu",
		Name:        "Club PIU",
		OwnerSub:    "sub-owner-a",
		Timezone:    "America/Los_Angeles",
		TitlePrefix: "ClubPIU",
	}
	if err := st.CreateArcade(ctx, arcade); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	cabToken := "cab-tok-piu-1"
	cab := cloudstore.Cab{
		ID:              "piu-1",
		ArcadeSlug:      arcade.Slug,
		Name:            "PIU Cab 1",
		GameType:        "piu_phoenix_2",
		DaemonTokenHash: crypto.HashToken(cabToken),
		OBSConnected:    true,
		RecordingActive: true,
		LastSeenAt:      time.Now().UTC(),
	}
	if err := st.UpsertCab(ctx, cab); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}

	srv := New(st, blobs, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
		Logger:        logger,
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/admin")
	aliceCl, _ := loginClient(t, ts.URL, "alice", "return_to=/a/club-piu")

	return &autoSaveTestEnv{
		ts:       ts,
		srv:      srv,
		store:    st,
		arcade:   arcade,
		cab:      cab,
		cabToken: cabToken,
		ownerCl:  ownerCl,
		aliceCl:  aliceCl,
	}
}

func (e *autoSaveTestEnv) postTimeline(t *testing.T, chunks []cloudstore.DVRChunkMeta, anns []cloudstore.DVRAnnotation, songs []cloudstore.DVRSongAnnotation) {
	t.Helper()
	cin := make([]daemonChunkInput, 0, len(chunks))
	for _, ch := range chunks {
		key := ch.SpriteBlobKey
		if key == "" {
			key = fmt.Sprintf("%s/%s/sprites/%s.jpg", e.arcade.Slug, e.cab.ID, ch.ID)
		}
		cin = append(cin, daemonChunkInput{
			ID:            ch.ID,
			Filename:      ch.Filename,
			StartTime:     ch.StartTime,
			EndTime:       ch.EndTime,
			DurationSec:   ch.DurationSec,
			SizeBytes:     ch.SizeBytes,
			SpriteBlobKey: key,
		})
	}
	body, _ := json.Marshal(map[string]any{
		"chunks":      cin,
		"annotations": anns,
		"songs":       songs,
	})
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.cabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("postTimeline: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("postTimeline HTTP %d: %s", resp.StatusCode, string(msg))
	}
}

func (e *autoSaveTestEnv) approvePlayer(t *testing.T, userSub, displayName, tag string, autoSave bool, enabledAt time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := e.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
		ArcadeSlug:  e.arcade.Slug,
		UserSub:     userSub,
		DisplayName: displayName,
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile %s: %v", userSub, err)
	}
	if tag != "" {
		if err := e.store.SetArcadeProfileGameTag(ctx, e.arcade.Slug, userSub, "piu_phoenix_2", tag); err != nil {
			t.Fatalf("SetArcadeProfileGameTag %s: %v", userSub, err)
		}
	}
	if err := e.store.SetArcadeProfileAutoSave(ctx, e.arcade.Slug, userSub, autoSave, enabledAt); err != nil {
		t.Fatalf("SetArcadeProfileAutoSave %s: %v", userSub, err)
	}
	if err := e.store.UpsertCabMember(ctx, cloudstore.CabMember{
		CabID:       e.cab.ID,
		ArcadeSlug:  e.arcade.Slug,
		UserSub:     userSub,
		DisplayName: displayName,
		Status:      cloudstore.MemberApproved,
		Role:        cloudstore.RoleMember,
	}); err != nil {
		t.Fatalf("UpsertCabMember %s: %v", userSub, err)
	}
}

func (e *autoSaveTestEnv) putJSON(t *testing.T, cl *http.Client, path string, payload any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPut, e.ts.URL+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestAutoSaveEndToEndAndDeduplication(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-20*time.Minute))

	songStart := now.Add(-5 * time.Minute)
	songEnd := now.Add(-3 * time.Minute)
	chunks := []cloudstore.DVRChunkMeta{
		{ID: "chunk-1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now.Add(-1 * time.Minute), DurationSec: 540},
	}
	songs := []cloudstore.DVRSongAnnotation{
		{
			StartTime: songStart,
			EndTime:   songEnd,
			Title:     "Gargoyle - FULL SONG -",
			Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S21", Score: 853600}},
		},
	}

	env.postTimeline(t, chunks, nil, songs)

	clips, err := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
	if err != nil || len(clips) != 1 {
		t.Fatalf("expected 1 auto-saved clip, got (%+v, %v)", clips, err)
	}
	cl := clips[0]
	if !cl.AutoSaved || cl.Status != cloudstore.ClipStatusQueued {
		t.Fatalf("unexpected clip status/flag: %+v", cl)
	}
	wantTitle := "Gargoyle - FULL SONG - S21 853k"
	if cl.Title != wantTitle {
		t.Fatalf("clip title = %q, want %q", cl.Title, wantTitle)
	}
	if !cl.StartTime.Equal(songStart) || !cl.EndTime.Equal(songEnd.Add(autoSaveTailBuffer)) {
		t.Fatalf("clip range = [%v, %v], want [%v, %v]", cl.StartTime, cl.EndTime, songStart, songEnd.Add(autoSaveTailBuffer))
	}
	if cl.ExpiresAt.Sub(cl.CreatedAt) < 23*time.Hour+59*time.Minute {
		t.Fatalf("clip expiry too short: created=%v expires=%v", cl.CreatedAt, cl.ExpiresAt)
	}

	// Re-posting the same timeline does not duplicate the clip.
	env.postTimeline(t, chunks, nil, songs)
	clips, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
	if len(clips) != 1 {
		t.Fatalf("re-post created duplicate clips: %d", len(clips))
	}

	// Deleting the clip and re-posting the timeline must NOT re-create it.
	delReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/clips/"+cl.ID, nil)
	delResp, err := env.aliceCl.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE clip failed: status=%v err=%v", delResp.StatusCode, err)
	}
	_ = delResp.Body.Close()

	env.postTimeline(t, chunks, nil, songs)
	clips, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
	if len(clips) != 0 {
		t.Fatalf("deleted auto-saved clip was unexpectedly re-created: %+v", clips)
	}
}

func TestAutoSaveWaitForChunkRolloverSettleAndStopClamp(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-30*time.Minute))

	// 1. Song settled less than 45s ago -> skip.
	recentSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-2 * time.Minute),
		EndTime:   now.Add(-20 * time.Second),
		Title:     "Too Recent",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 950000}},
	}
	env.postTimeline(t,
		[]cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now}},
		nil,
		[]cloudstore.DVRSongAnnotation{recentSong},
	)
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("expected unsettled song to wait, got %+v", clips)
	}

	// 2. Song settled >= 45s ago, recording active, chunk ends before songEnd+5s -> wait.
	songStart := now.Add(-4 * time.Minute)
	songEnd := now.Add(-2 * time.Minute)
	chunkWait := []cloudstore.DVRChunkMeta{{ID: "c2", Filename: "c2.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: songEnd.Add(2 * time.Second)}}
	song := cloudstore.DVRSongAnnotation{
		StartTime: songStart,
		EndTime:   songEnd,
		Title:     "Waiting For Split",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S19", Score: 910000}},
	}
	env.postTimeline(t, chunkWait, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("expected song to wait for natural chunk rollover (+5s tail), got %+v", clips)
	}

	// 3. When recording stops right after Stage Result, clipEnd clamps cleanly to latestChunkEnd.
	if err := env.store.UpdateCabHeartbeat(ctx, env.cab.ID, cloudstore.CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: false,
		SeenAt:          now,
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	env.postTimeline(t, chunkWait, nil, []cloudstore.DVRSongAnnotation{song})
	clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	if len(clips) != 1 {
		t.Fatalf("expected 1 clamped clip after recording stopped, got %d", len(clips))
	}
	if !clips[0].EndTime.Equal(songEnd.Add(2 * time.Second)) {
		t.Fatalf("clamped EndTime = %v, want %v", clips[0].EndTime, songEnd.Add(2*time.Second))
	}
}

func TestAutoSaveNonRetroactiveAndToggleReset(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", false, time.Time{})

	// Enable via API (records AutoSaveEnabledAt ~= now).
	code, res := env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{
		"auto_save_sessions": true,
	})
	if code != http.StatusOK || res["auto_save_sessions"] != true {
		t.Fatalf("enable auto-save = (%d, %+v)", code, res)
	}
	prof1, err := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if err != nil || prof1.AutoSaveEnabledAt.IsZero() {
		t.Fatalf("expected AutoSaveEnabledAt set, got (%+v, %v)", prof1, err)
	}

	// Song ending before AutoSaveEnabledAt must be ignored.
	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-15 * time.Minute), EndTime: now.Add(time.Minute)}}
	oldSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-5 * time.Minute),
		EndTime:   now.Add(-2 * time.Minute),
		Title:     "Old Song",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S15", Score: 990000}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{oldSong})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("old song should not be backfilled: %+v", clips)
	}

	// Toggling true again preserves existing AutoSaveEnabledAt.
	code, _ = env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{
		"auto_save_sessions": true,
	})
	if code != http.StatusOK {
		t.Fatalf("re-POST true status=%d", code)
	}
	prof2, _ := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if !prof2.AutoSaveEnabledAt.Equal(prof1.AutoSaveEnabledAt) {
		t.Fatalf("expected AutoSaveEnabledAt preserved (%v), got %v", prof1.AutoSaveEnabledAt, prof2.AutoSaveEnabledAt)
	}

	// Toggling OFF clears AutoSaveEnabledAt; toggling ON sets a fresh timestamp.
	env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{"auto_save_sessions": false})
	profOff, _ := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if profOff.AutoSaveSessions || !profOff.AutoSaveEnabledAt.IsZero() {
		t.Fatalf("expected disabled profile with zero AutoSaveEnabledAt, got %+v", profOff)
	}
	time.Sleep(15 * time.Millisecond)
	env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{"auto_save_sessions": true})
	profOn2, _ := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if !profOn2.AutoSaveEnabledAt.After(prof1.AutoSaveEnabledAt) {
		t.Fatalf("expected fresh timestamp after OFF->ON: first=%v second=%v", prof1.AutoSaveEnabledAt, profOn2.AutoSaveEnabledAt)
	}
}

func TestAutoSaveTwoPlayerCapAndFallbacks(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1111", true, now.Add(-1*time.Hour))
	env.approvePlayer(t, "sub-bob", "Bob", "BOB#2222", true, now.Add(-1*time.Hour))

	// 1. 2P song gives independent clips with each player's own chart and score.
	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-20 * time.Minute), EndTime: now}}
	song2P := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-10 * time.Minute),
		EndTime:   now.Add(-8 * time.Minute),
		Title:     "Dignity",
		Players: []cloudstore.DVRSongPlayer{
			{RawTag: "ALICE#1111", Side: 1, Chart: "S22", Score: 901200},
			{RawTag: "BOB#2222", Side: 2, Chart: "D20", Score: 988800},
		},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song2P})
	aliceClips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	bobClips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 10)
	if len(aliceClips) != 1 || aliceClips[0].Title != "Dignity S22 901k" {
		t.Fatalf("unexpected alice 2P clip: %+v", aliceClips)
	}
	if len(bobClips) != 1 || bobClips[0].Title != "Dignity D20 988k" {
		t.Fatalf("unexpected bob 2P clip: %+v", bobClips)
	}
	if aliceClips[0].ID == bobClips[0].ID {
		t.Fatal("2P clips must have distinct IDs")
	}

	// 2. Active 50-clip cap: fill Bob up to 50 active auto-clips plus 1 expired auto-clip.
	if err := env.store.CreateClip(ctx, cloudstore.Clip{
		ID: "bob-expired", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-bob",
		Title: "Expired", Status: cloudstore.ClipStatusReady, AutoSaved: true,
		CreatedAt: now.Add(-25 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed expired clip: %v", err)
	}
	for i := 0; i < 49; i++ {
		if err := env.store.CreateClip(ctx, cloudstore.Clip{
			ID: fmt.Sprintf("bob-cap-%d", i), ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-bob",
			Title: "Cap", Status: cloudstore.ClipStatusReady, AutoSaved: true,
			CreatedAt: now.Add(-time.Duration(i+1) * time.Minute), ExpiresAt: now.Add(20 * time.Hour),
		}); err != nil {
			t.Fatalf("seed cap clip %d: %v", i, err)
		}
	}
	cappedSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-6 * time.Minute),
		EndTime:   now.Add(-4 * time.Minute),
		Title:     "Over Cap",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "BOB#2222", Side: 2, Chart: "S18", Score: 920000}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{cappedSong})
	bobAll, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 100)
	bobActive := 0
	for _, c := range bobAll {
		if c.AutoSaved && c.ExpiresAt.After(now) {
			bobActive++
		}
	}
	if bobActive != 50 {
		t.Fatalf("bob active auto-clips = %d, want capped at 50", bobActive)
	}
	// Deleting one active clip frees a slot for the next song.
	_ = env.store.DeleteClip(ctx, "bob-cap-0")
	afterDeleteSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-3 * time.Minute),
		EndTime:   now.Add(-90 * time.Second),
		Title:     "",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "BOB#2222", Side: 2}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{afterDeleteSong})
	bobAll, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 100)
	foundFallbackTitle := false
	for _, c := range bobAll {
		if c.StartTime.Equal(afterDeleteSong.StartTime) {
			foundFallbackTitle = true
			if c.Title == "" || len([]rune(c.Title)) < 10 || c.Title[:7] != "ClubPIU" {
				t.Fatalf("expected fallback title starting with ClubPIU, got %q", c.Title)
			}
		}
	}
	if !foundFallbackTitle {
		t.Fatal("expected slot freed by delete to allow new auto-saved clip")
	}
}

func TestResolveAutoSaveSongPlayersFallbacksAndWalkAwayGuard(t *testing.T) {
	base := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	song := cloudstore.DVRSongAnnotation{
		StartTime: base,
		EndTime:   base.Add(2 * time.Minute),
		Title:     "Solo",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "", Side: 1, Chart: "S20", Score: 950000}},
	}
	anns := []cloudstore.DVRAnnotation{
		// P1 tag was seen overlapping the song (missed on Stage Result) -> should fill P1.
		{StartTime: base.Add(-10 * time.Second), EndTime: base.Add(time.Minute), Side: 1, RawTags: []string{"ALICE#1111"}},
		// P2 played earlier and left 20s before song started -> MUST NOT be attributed to solo P1 song.
		{StartTime: base.Add(-5 * time.Minute), EndTime: base.Add(-20 * time.Second), Side: 2, RawTags: []string{"BOB#2222"}},
	}
	got := resolveAutoSaveSongPlayers(song, anns)
	if len(got) != 1 || got[0].Side != 1 || got[0].RawTag != "ALICE#1111" || got[0].Chart != "S20" {
		t.Fatalf("unexpected fallback resolution: %+v", got)
	}

	// Side 2 spanning the full song IS attributed even when missing from Stage Result.
	annsSpan := []cloudstore.DVRAnnotation{
		anns[0],
		{StartTime: base.Add(5 * time.Second), EndTime: base.Add(2*time.Minute + 5*time.Second), Side: 2, RawTags: []string{"BOB#2222"}},
	}
	got2 := resolveAutoSaveSongPlayers(song, annsSpan)
	if len(got2) != 2 || got2[1].Side != 2 || got2[1].RawTag != "BOB#2222" {
		t.Fatalf("expected spanning P2 fallback, got %+v", got2)
	}

	// Empty players array still enforces the spanning guard so walked-away players are not attributed to a guest's song.
	emptySong := cloudstore.DVRSongAnnotation{StartTime: base, EndTime: base.Add(2 * time.Minute), Title: "BlankPlayers"}
	if got3 := resolveAutoSaveSongPlayers(emptySong, anns); len(got3) != 0 {
		t.Fatalf("expected walked-away/partial players not to be attributed to empty-players song, got %+v", got3)
	}
	if got4 := resolveAutoSaveSongPlayers(emptySong, annsSpan); len(got4) != 1 || got4[0].Side != 2 || got4[0].RawTag != "BOB#2222" {
		t.Fatalf("expected spanning player to be attributed when players slice is empty, got %+v", got4)
	}
}

func TestAutoSaveAccessControlOptOutPriorityAndAPIs(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Alice is approved; Bob is pending (must be skipped).
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1111", true, now.Add(-30*time.Minute))
	if err := env.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: env.arcade.Slug, UserSub: "sub-bob", DisplayName: "Bob"}); err != nil {
		t.Fatal(err)
	}
	_ = env.store.SetArcadeProfileGameTag(ctx, env.arcade.Slug, "sub-bob", "piu_phoenix_2", "BOB#2222")
	_ = env.store.SetArcadeProfileAutoSave(ctx, env.arcade.Slug, "sub-bob", true, now.Add(-30*time.Minute))
	_ = env.store.UpsertCabMember(ctx, cloudstore.CabMember{
		CabID: env.cab.ID, ArcadeSlug: env.arcade.Slug, UserSub: "sub-bob", DisplayName: "Bob", Status: cloudstore.MemberPending, Role: cloudstore.RoleMember,
	})

	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-15 * time.Minute), EndTime: now}}
	song := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-5 * time.Minute),
		EndTime:   now.Add(-3 * time.Minute),
		Title:     "AuthCheck",
		Players: []cloudstore.DVRSongPlayer{
			{RawTag: "ALICE#1111", Side: 1, Chart: "S17", Score: 900000},
			{RawTag: "BOB#2222", Side: 2, Chart: "S17", Score: 900000},
		},
	}

	// Admin opts cab out -> nobody gets a clip.
	code, _ := env.putJSON(t, env.ownerCl, "/api/arcades/"+env.arcade.Slug+"/admin/cabs/"+env.cab.ID, map[string]any{
		"auto_save_disabled": true,
	})
	if code != http.StatusOK {
		t.Fatalf("admin update cab opt-out status = %d", code)
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("opted-out cab must not auto-save: %+v", clips)
	}

	// Re-enable cab -> Alice gets clip, pending Bob does not.
	env.putJSON(t, env.ownerCl, "/api/arcades/"+env.arcade.Slug+"/admin/cabs/"+env.cab.ID, map[string]any{
		"auto_save_disabled": false,
	})
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected Alice clip after re-enabling cab, got %d", len(clips))
	}
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("pending Bob must not receive auto-saved clip, got %+v", clips)
	}

	// Heartbeat returns manual clip ahead of older auto-saved clip.
	if err := env.store.CreateClip(ctx, cloudstore.Clip{
		ID: "manual-urgent", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-alice",
		Title: "Manual Urgent", Status: cloudstore.ClipStatusQueued, AutoSaved: false,
		CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	hbReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/heartbeat", bytes.NewBufferString(`{"obs_connected":true,"recording_active":true}`))
	hbReq.Header.Set("Authorization", "Bearer "+env.cabToken)
	hbReq.Header.Set("Content-Type", "application/json")
	hbResp, err := http.DefaultClient.Do(hbReq)
	if err != nil || hbResp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat failed: status=%v err=%v", hbResp.StatusCode, err)
	}
	var hb struct {
		PendingClips []cloudstore.Clip `json:"pending_clips"`
	}
	_ = json.NewDecoder(hbResp.Body).Decode(&hb)
	_ = hbResp.Body.Close()
	if len(hb.PendingClips) != 2 || hb.PendingClips[0].ID != "manual-urgent" || !hb.PendingClips[1].AutoSaved {
		t.Fatalf("expected manual clip before auto-saved in heartbeat: %+v", hb.PendingClips)
	}

	// Empty profile PUT returns 400; display_name+auto_save_sessions works; /me returns fields.
	badCode, _ := env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{})
	if badCode != http.StatusBadRequest {
		t.Fatalf("empty profile PUT status = %d, want 400", badCode)
	}
	okCode, profRes := env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{
		"display_name":       "AliceUpdated",
		"auto_save_sessions": true,
	})
	if okCode != http.StatusOK || profRes["display_name"] != "AliceUpdated" || profRes["auto_save_sessions"] != true {
		t.Fatalf("combined profile PUT = (%d, %+v)", okCode, profRes)
	}

	meResp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	if err != nil || meResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /me failed: %v", err)
	}
	defer meResp.Body.Close()
	var me struct {
		SupportedGames []struct {
			ID string `json:"id"`
		} `json:"supported_games"`
		User struct {
			AutoSaveSessions bool              `json:"auto_save_sessions"`
			GameTags         map[string]string `json:"game_tags"`
		} `json:"user"`
	}
	if err := json.NewDecoder(meResp.Body).Decode(&me); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	if !me.User.AutoSaveSessions || me.User.GameTags["piu_phoenix_2"] != "ALICE#1111" || len(me.SupportedGames) == 0 {
		t.Fatalf("unexpected /me payload: %+v", me)
	}
}
