package media

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComputeStoryboardGrid(t *testing.T) {
	tests := []struct {
		name       string
		duration   float64
		wantFrames int
		wantCols   int
		wantRows   int
	}{
		{"zero duration", 0, 1, SpriteCols, 1},
		{"negative duration", -30, 1, SpriteCols, 1},
		{"very short", 2.4, 1, SpriteCols, 1},
		{"partial second row", 51, 11, SpriteCols, 2},
		{"exact 5 minutes", 300, 60, SpriteCols, 6},
		{"exact 15 minutes", 900, 180, SpriteCols, 18},
		{"over 15 minutes capped", 1500, 180, SpriteCols, 18},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			frames, cols, rows := ComputeStoryboardGrid(tc.duration)
			if frames != tc.wantFrames || cols != tc.wantCols || rows != tc.wantRows {
				t.Fatalf("ComputeStoryboardGrid(%.1f) = (%d, %d, %d), want (%d, %d, %d)",
					tc.duration, frames, cols, rows, tc.wantFrames, tc.wantCols, tc.wantRows)
			}
		})
	}
}

func TestBuildStoryboardFilterAndEvenDims(t *testing.T) {
	if SpriteTileWidth%2 != 0 || SpriteTileHeight%2 != 0 {
		t.Fatalf("sprite tile dimensions must be even for yuv420p, got %dx%d", SpriteTileWidth, SpriteTileHeight)
	}
	if PreviewFrameWidth%2 != 0 || PreviewFrameHeight%2 != 0 {
		t.Fatalf("preview frame dimensions must be even for yuv420p, got %dx%d", PreviewFrameWidth, PreviewFrameHeight)
	}
	fc := buildPackedStoryboardFilter(10, 6)
	for _, want := range []string{
		"fps=1/5",
		"scale=w=1280:h=720:force_original_aspect_ratio=decrease:force_divisible_by=2",
		"pad=w=1280:h=720",
		"split=2[hd][sd_in]",
		"scale=w=240:h=136:force_original_aspect_ratio=decrease:force_divisible_by=2",
		"pad=w=240:h=136",
		"tile=10x6[sheet]",
		"setsar=1",
	} {
		if !strings.Contains(fc, want) {
			t.Fatalf("buildPackedStoryboardFilter(10, 6) missing %q in %q", want, fc)
		}
	}
}

func TestAssemblePreviewPackAndReadCache(t *testing.T) {
	dir := t.TempDir()
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sheetBytes := []byte("FAKE-FILMSTRIP-SHEET")
	frame1Bytes := []byte("FAKE-720P-FRAME-1")
	frame2Bytes := []byte("FAKE-720P-FRAME-2222")

	sheetPath := filepath.Join(workDir, "sheet.jpg")
	if err := os.WriteFile(sheetPath, sheetBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "frame_0001.jpg"), frame1Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "frame_0002.jpg"), frame2Bytes, 0o644); err != nil {
		t.Fatal(err)
	}

	packPath := filepath.Join(dir, "chunk1.pack")
	metaPath := packPath + ".json"
	res, err := assemblePreviewPack(workDir, sheetPath, packPath, metaPath, 10, 1)
	if err != nil {
		t.Fatalf("assemblePreviewPack: %v", err)
	}
	if res.SpriteByteLen != int64(len(sheetBytes)) {
		t.Fatalf("SpriteByteLen = %d, want %d", res.SpriteByteLen, len(sheetBytes))
	}
	if len(res.FrameSizes) != 2 || res.FrameSizes[0] != len(frame1Bytes) || res.FrameSizes[1] != len(frame2Bytes) {
		t.Fatalf("FrameSizes = %v, want [%d %d]", res.FrameSizes, len(frame1Bytes), len(frame2Bytes))
	}
	if res.Frames != 2 {
		t.Fatalf("Frames = %d, want 2", res.Frames)
	}

	raw, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatalf("read pack file: %v", err)
	}
	wantRaw := string(sheetBytes) + string(frame1Bytes) + string(frame2Bytes)
	if string(raw) != wantRaw {
		t.Fatalf("pack bytes = %q, want %q", string(raw), wantRaw)
	}

	cached, ok := readCachedPack(packPath, metaPath)
	if !ok {
		t.Fatal("readCachedPack returned ok=false, want true")
	}
	if cached.SpriteByteLen != res.SpriteByteLen || len(cached.FrameSizes) != 2 || cached.FrameSizes[1] != len(frame2Bytes) {
		t.Fatalf("readCachedPack mismatch: %+v", cached)
	}
}

func TestEnsureStoryboardYUV420P(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}

	dir := t.TempDir()
	samplePath := filepath.Join(dir, "sample.mp4")
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=1920x1080:rate=30:duration=2",
		"-pix_fmt", "yuv420p",
		samplePath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate sample clip: %v (%s)", err, string(out))
	}

	spritesDir := filepath.Join(dir, "sprites")
	mgr := NewDVRManager(dir, 6*time.Hour, filepath.Join(dir, "clips"), spritesDir, filepath.Join(dir, "tmp"), "", ffmpegBin, "ffprobe", nil)
	res, err := mgr.EnsureStoryboard(context.Background(), DVRChunk{
		ID:          "sample1234",
		Path:        samplePath,
		Filename:    "sample.mp4",
		DurationSec: 2,
	})
	if err != nil {
		t.Fatalf("EnsureStoryboard failed: %v", err)
	}
	info, err := os.Stat(res.Path)
	if err != nil || info.Size() == 0 {
		t.Fatalf("storyboard output missing or empty: (%v, %v)", info, err)
	}
	if res.TileW != SpriteTileWidth || res.TileH != SpriteTileHeight {
		t.Fatalf("tile size = %dx%d, want %dx%d", res.TileW, res.TileH, SpriteTileWidth, SpriteTileHeight)
	}
}
