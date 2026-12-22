package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	key, err := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateKey: %v", err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	st, err := Open(filepath.Join(dir, "test.db"), box)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestUsersSessionsAndJobs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	err := st.UpsertUser(ctx, User{
		GoogleSub:    "sub-123",
		Email:        "player@example.com",
		Name:         "PIU Player",
		RefreshToken: "refresh-token-1",
		AccessToken:  "access-token-1",
		TokenExpiry:  time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	// Upserting without a new refresh token must preserve the existing one.
	err = st.UpsertUser(ctx, User{
		GoogleSub:   "sub-123",
		Email:       "player@example.com",
		Name:        "PIU Player Updated",
		AccessToken: "access-token-2",
		TokenExpiry: time.Now().UTC().Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("UpsertUser preserve refresh: %v", err)
	}

	u, err := st.GetUser(ctx, "sub-123")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if u.RefreshToken != "refresh-token-1" || u.AccessToken != "access-token-2" || u.Name != "PIU Player Updated" {
		t.Fatalf("unexpected user after upsert: %+v", u)
	}

	sessToken, err := st.CreateSession(ctx, u.GoogleSub, 24*time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessUser, err := st.GetUserBySession(ctx, sessToken, 24*time.Hour)
	if err != nil {
		t.Fatalf("GetUserBySession: %v", err)
	}
	if sessUser.GoogleSub != u.GoogleSub {
		t.Fatalf("session user = %q, want %q", sessUser.GoogleSub, u.GoogleSub)
	}

	// Create a job pointing to a real temp file so CanRetry reflects disk presence.
	videoFile := filepath.Join(t.TempDir(), "replay.mkv")
	if err := os.WriteFile(videoFile, []byte("video"), 0o644); err != nil {
		t.Fatalf("write temp video: %v", err)
	}

	err = st.CreateJob(ctx, Job{
		ID:         "job-1",
		UserSub:    u.GoogleSub,
		Title:      "PIU Replay — Test",
		SourcePath: videoFile,
		Status:     JobStatusUploading,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	if err := st.FailInterruptedJobs(ctx); err != nil {
		t.Fatalf("FailInterruptedJobs: %v", err)
	}

	got, err := st.GetJob(ctx, "job-1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if got.Status != JobStatusFailed || !got.CanRetry {
		t.Fatalf("expected failed retryable job, got status=%s canRetry=%v", got.Status, got.CanRetry)
	}
}
