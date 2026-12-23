package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSelectChunksForRange(t *testing.T) {
	base := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	chunks := []DVRChunk{
		{
			ID:          "c1",
			Filename:    "chunk1.mkv",
			DurationSec: 300,
			StartTime:   base,
			EndTime:     base.Add(5 * time.Minute),
		},
		{
			ID:          "c2",
			Filename:    "chunk2.mkv",
			DurationSec: 300,
			StartTime:   base.Add(5 * time.Minute),
			EndTime:     base.Add(10 * time.Minute),
		},
		{
			ID:          "c3",
			Filename:    "chunk3.mkv",
			DurationSec: 300,
			StartTime:   base.Add(10 * time.Minute),
			EndTime:     base.Add(15 * time.Minute),
		},
	}

	mgr := NewDVRManager("", 6*time.Hour, "", "", "", "", "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)

	t.Run("single chunk", func(t *testing.T) {
		sel, trimStart, dur, err := mgr.SelectChunksForRange(chunks, base.Add(1*time.Minute), base.Add(3*time.Minute))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(sel) != 1 || sel[0].ID != "c1" {
			t.Fatalf("selected = %+v, want [c1]", sel)
		}
		if trimStart != 60 || dur != 120 {
			t.Fatalf("trimStart=%.1f dur=%.1f, want 60 120", trimStart, dur)
		}
	})

	t.Run("multi-chunk crossing boundary", func(t *testing.T) {
		sel, trimStart, dur, err := mgr.SelectChunksForRange(chunks, base.Add(4*time.Minute), base.Add(7*time.Minute))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(sel) != 2 || sel[0].ID != "c1" || sel[1].ID != "c2" {
			t.Fatalf("selected = %+v, want [c1 c2]", sel)
		}
		if trimStart != 240 || dur != 180 {
			t.Fatalf("trimStart=%.1f dur=%.1f, want 240 180", trimStart, dur)
		}
	})

	t.Run("clamping to covered span", func(t *testing.T) {
		sel, trimStart, dur, err := mgr.SelectChunksForRange(chunks, base.Add(-2*time.Minute), base.Add(20*time.Minute))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(sel) != 3 {
			t.Fatalf("selected %d chunks, want 3", len(sel))
		}
		if trimStart != 0 || dur != 900 {
			t.Fatalf("trimStart=%.1f dur=%.1f, want 0 900", trimStart, dur)
		}
	})

	t.Run("zero duration chunk fallback", func(t *testing.T) {
		zeroChunks := []DVRChunk{
			{ID: "z1", Filename: "z1.mkv", EndTime: base.Add(5 * time.Minute)},
			{ID: "z2", Filename: "z2.mkv", EndTime: base.Add(11 * time.Minute)},
		}
		sel, trimStart, dur, err := mgr.SelectChunksForRange(zeroChunks, base.Add(6*time.Minute), base.Add(8*time.Minute))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(sel) != 1 || sel[0].ID != "z2" {
			t.Fatalf("selected = %+v, want [z2]", sel)
		}
		if trimStart != 60 || dur != 120 {
			t.Fatalf("trimStart=%.1f dur=%.1f, want 60 120", trimStart, dur)
		}
	})

	t.Run("no overlap error", func(t *testing.T) {
		if _, _, _, err := mgr.SelectChunksForRange(chunks, base.Add(20*time.Minute), base.Add(25*time.Minute)); err == nil {
			t.Fatal("expected error for non-overlapping range")
		}
	})

	t.Run("invalid bounds and empty chunks", func(t *testing.T) {
		if _, _, _, err := mgr.SelectChunksForRange(chunks, base.Add(5*time.Minute), base.Add(5*time.Minute)); err == nil {
			t.Fatal("expected error when endTime == startTime")
		}
		if _, _, _, err := mgr.SelectChunksForRange(nil, base, base.Add(time.Minute)); err == nil {
			t.Fatal("expected error for empty chunks")
		}
	})
}

func TestWriteConcatListQuoteEscaping(t *testing.T) {
	dir := t.TempDir()
	listPath := filepath.Join(dir, "concat-test.txt")
	chunks := []DVRChunk{
		{Path: filepath.Join(dir, "kevin's cab", "2026-12-22 18'00.mkv")},
		{Path: filepath.Join(dir, "plain.mkv")},
	}

	if err := writeConcatList(listPath, chunks); err != nil {
		t.Fatalf("writeConcatList: %v", err)
	}
	raw, err := os.ReadFile(listPath)
	if err != nil {
		t.Fatalf("read concat list: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, `kevin'\''s cab/2026-12-22 18'\''00.mkv`) {
		t.Fatalf("expected escaped single quotes and forward slashes, got:\n%s", content)
	}
	if !strings.Contains(content, "file '") || !strings.Contains(content, "plain.mkv'\n") {
		t.Fatalf("unexpected concat list format:\n%s", content)
	}
}

func TestListChunksSkipsActiveAndSortsOldestFirst(t *testing.T) {
	dir := t.TempDir()
	chunk1 := filepath.Join(dir, "chunk1.mkv")
	chunk2 := filepath.Join(dir, "chunk2.mp4")
	stale := filepath.Join(dir, "stale.mp4")
	active := filepath.Join(dir, "active.mkv")
	hidden := filepath.Join(dir, ".hidden.mkv")
	note := filepath.Join(dir, "notes.txt")
	empty := filepath.Join(dir, "empty.mkv")

	for _, f := range []string{chunk1, chunk2, stale, active, hidden, note} {
		_ = os.WriteFile(f, []byte("data"), 0o644)
	}
	_ = os.WriteFile(empty, nil, 0o644)

	now := time.Now()
	_ = os.Chtimes(stale, now.Add(-8*time.Hour), now.Add(-8*time.Hour))
	_ = os.Chtimes(chunk1, now.Add(-10*time.Minute), now.Add(-10*time.Minute))
	_ = os.Chtimes(chunk2, now.Add(-5*time.Minute), now.Add(-5*time.Minute))
	_ = os.Chtimes(active, now.Add(-1*time.Minute), now.Add(-1*time.Minute))

	mgr := NewDVRManager("", 6*time.Hour, "", "", "", "", "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)
	mgr.SetDetectedDir(dir)

	items, err := mgr.ListChunks(context.Background(), active)
	if err != nil {
		t.Fatalf("ListChunks: %v", err)
	}
	if len(items) != 2 || items[0].Filename != "chunk1.mkv" || items[1].Filename != "chunk2.mp4" {
		t.Fatalf("unexpected chunks: %+v", items)
	}
	if len(items[0].ID) != 16 {
		t.Fatalf("expected 16-char hex ID, got %q", items[0].ID)
	}
	stats := mgr.Stats(context.Background(), active)
	if stats.ChunkCount != 2 || stats.TotalBytes != 8 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestPruneOldChunks(t *testing.T) {
	t.Run("auto-detected directory prunes only tracked old inactive chunks", func(t *testing.T) {
		dir := t.TempDir()
		trackFile := filepath.Join(t.TempDir(), "tracked.json")

		trackedOld := filepath.Join(dir, "tracked-old.mkv")
		untrackedOld := filepath.Join(dir, "untracked-old.mkv")
		orphanOBSMKV := filepath.Join(dir, "2026-12-22_22-20-33.mkv")
		replayOld := filepath.Join(dir, "Replay 2026-12-01 13-41-55.mp4")
		activeOld := filepath.Join(dir, "active-old.mkv")
		trackedRecent := filepath.Join(dir, "tracked-recent.mkv")

		for _, f := range []string{trackedOld, untrackedOld, orphanOBSMKV, replayOld, activeOld, trackedRecent} {
			_ = os.WriteFile(f, []byte("video"), 0o644)
		}

		oldTime := time.Now().Add(-8 * time.Hour)
		recentTime := time.Now().Add(-30 * time.Second)
		_ = os.Chtimes(trackedOld, oldTime, oldTime)
		_ = os.Chtimes(untrackedOld, oldTime, oldTime)
		_ = os.Chtimes(orphanOBSMKV, oldTime, oldTime)
		_ = os.Chtimes(replayOld, oldTime, oldTime)
		_ = os.Chtimes(activeOld, oldTime, oldTime)
		_ = os.Chtimes(trackedRecent, recentTime, recentTime)

		mgr := NewDVRManager("", 6*time.Hour, "", "", "", trackFile, "", "", nil)
		mgr.SetDetectedDir(dir)
		mgr.TrackChunk(trackedOld)
		mgr.TrackChunk(activeOld)
		mgr.TrackChunk(trackedRecent)

		// Reload from trackFile to confirm persistence.
		reloaded := NewDVRManager("", 6*time.Hour, "", "", "", trackFile, "", "", nil)
		reloaded.SetDetectedDir(dir)

		deleted := reloaded.PruneOldChunks(activeOld)
		if deleted != 2 {
			t.Fatalf("PruneOldChunks deleted %d files, want 2", deleted)
		}
		for _, gone := range []string{trackedOld, orphanOBSMKV} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be deleted, stat err=%v", gone, err)
			}
		}
		for _, keep := range []string{untrackedOld, replayOld, activeOld, trackedRecent} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("expected %s to remain, err=%v", keep, err)
			}
		}
	})

	t.Run("dedicated directory prunes untracked old chunks too", func(t *testing.T) {
		dir := t.TempDir()
		oldChunk := filepath.Join(dir, "old.mkv")
		activeOld := filepath.Join(dir, "active.mkv")
		recent := filepath.Join(dir, "recent.mkv")

		for _, f := range []string{oldChunk, activeOld, recent} {
			_ = os.WriteFile(f, []byte("video"), 0o644)
		}
		oldTime := time.Now().Add(-8 * time.Hour)
		_ = os.Chtimes(oldChunk, oldTime, oldTime)
		_ = os.Chtimes(activeOld, oldTime, oldTime)

		// Even with tiny retention, files newer than 2 minutes must never be pruned.
		mgr := NewDVRManager(dir, 1*time.Second, "", "", "", "", "", "", nil)
		deleted := mgr.PruneOldChunks(activeOld)
		if deleted != 1 {
			t.Fatalf("PruneOldChunks deleted %d files, want 1", deleted)
		}
		if _, err := os.Stat(oldChunk); !os.IsNotExist(err) {
			t.Fatalf("expected oldChunk deleted, stat err=%v", err)
		}
		if _, err := os.Stat(activeOld); err != nil {
			t.Fatalf("expected activeOld preserved, err=%v", err)
		}
		if _, err := os.Stat(recent); err != nil {
			t.Fatalf("expected recent (<2m) preserved, err=%v", err)
		}
	})
}

func TestPruneCachesAndClipPathSafety(t *testing.T) {
	base := t.TempDir()
	clipsDir := filepath.Join(base, "clips")
	spritesDir := filepath.Join(base, "sprites")
	tempDir := filepath.Join(base, "temp")
	for _, d := range []string{clipsDir, spritesDir, tempDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	oldClip := filepath.Join(clipsDir, "old.mp4")
	freshClip := filepath.Join(clipsDir, "fresh.mp4")
	otherClipFile := filepath.Join(clipsDir, "keep.txt")
	oldSprite := filepath.Join(spritesDir, "old.jpg")
	freshSprite := filepath.Join(spritesDir, "fresh.jpg")
	staleConcat := filepath.Join(tempDir, "concat-stale.txt")
	freshConcat := filepath.Join(tempDir, "concat-fresh.txt")
	otherTemp := filepath.Join(tempDir, "other.txt")

	for _, f := range []string{oldClip, freshClip, otherClipFile, oldSprite, freshSprite, staleConcat, freshConcat, otherTemp} {
		_ = os.WriteFile(f, []byte("x"), 0o644)
	}

	now := time.Now()
	_ = os.Chtimes(oldClip, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(otherClipFile, now.Add(-27*time.Hour), now.Add(-27*time.Hour))
	_ = os.Chtimes(oldSprite, now.Add(-9*time.Hour), now.Add(-9*time.Hour))
	_ = os.Chtimes(staleConcat, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(otherTemp, now.Add(-2*time.Hour), now.Add(-2*time.Hour))

	mgr := NewDVRManager("", 6*time.Hour, clipsDir, spritesDir, tempDir, "", "", "", nil)
	mgr.PruneCaches(0) // default 26h

	for _, removed := range []string{oldClip, oldSprite, staleConcat} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned, err=%v", removed, err)
		}
	}
	for _, kept := range []string{freshClip, otherClipFile, freshSprite, freshConcat, otherTemp} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be kept, err=%v", kept, err)
		}
	}

	if got := mgr.ClipPath("abc-123_def"); got != filepath.Join(clipsDir, "abc-123_def.mp4") {
		t.Fatalf("ClipPath valid = %q", got)
	}
	for _, bad := range []string{"", "../secret", `a\b`, "a/b", ".."} {
		if got := mgr.ClipPath(bad); got != "" {
			t.Fatalf("ClipPath(%q) = %q, want empty", bad, got)
		}
	}
}
