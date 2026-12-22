package media

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLibraryFiltersRecentVideosAndResolvesOpaqueIDs(t *testing.T) {
	dir := t.TempDir()

	recent1 := filepath.Join(dir, "Replay 1.mp4")
	recent2 := filepath.Join(dir, "Replay 2.mkv")
	oldFile := filepath.Join(dir, "Old Replay.mp4")
	nonVideo := filepath.Join(dir, "notes.txt")
	emptyVideo := filepath.Join(dir, "empty.mp4")

	_ = os.WriteFile(recent1, []byte("mp4-data"), 0o644)
	_ = os.WriteFile(recent2, []byte("mkv-data"), 0o644)
	_ = os.WriteFile(oldFile, []byte("old-data"), 0o644)
	_ = os.WriteFile(nonVideo, []byte("text"), 0o644)
	_ = os.WriteFile(emptyVideo, nil, 0o644)

	now := time.Now()
	_ = os.Chtimes(recent1, now.Add(-2*time.Minute), now.Add(-2*time.Minute))
	_ = os.Chtimes(recent2, now.Add(-1*time.Minute), now.Add(-1*time.Minute))
	_ = os.Chtimes(oldFile, now.Add(-72*time.Hour), now.Add(-72*time.Hour))

	lib := NewLibrary("", 48*time.Hour, 20, filepath.Join(dir, "thumbs"), filepath.Join(dir, "preview"), "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)
	lib.SetDetectedDir(dir)

	items, err := lib.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("got %d replays, want 2: %+v", len(items), items)
	}
	// Newest first.
	if items[0].Filename != "Replay 2.mkv" || items[1].Filename != "Replay 1.mp4" {
		t.Fatalf("unexpected order: %+v", items)
	}

	got, err := lib.Resolve(context.Background(), items[1].ID)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Path != recent1 {
		t.Fatalf("Resolve path = %q, want %q", got.Path, recent1)
	}

	// Path traversal or unknown IDs must fail cleanly.
	if _, err := lib.Resolve(context.Background(), "../Old Replay.mp4"); err != ErrReplayNotFound {
		t.Fatalf("expected ErrReplayNotFound for invalid id, got %v", err)
	}

	// Native MP4 returns original file straight from disk without remuxing.
	previewPath, ct, err := lib.EnsurePreviewVideo(context.Background(), got)
	if err != nil {
		t.Fatalf("EnsurePreviewVideo: %v", err)
	}
	if previewPath != recent1 || ct != "video/mp4" {
		t.Fatalf("got (%q, %q), want (%q, video/mp4)", previewPath, ct, recent1)
	}
}
