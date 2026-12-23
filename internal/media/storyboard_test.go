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
	vf := buildStoryboardFilter(10, 6)
	want := "fps=1/5,scale=w=480:h=270:force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1,pad=w=480:h=270:x=(ow-iw)/2:y=(oh-ih)/2:color=black,tile=10x6"
	if vf != want {
		t.Fatalf("buildStoryboardFilter(10, 6) = %q, want %q", vf, want)
	}
	if !strings.Contains(vf, "force_divisible_by=2") || !strings.Contains(vf, "setsar=1") {
		t.Fatalf("expected force_divisible_by=2 and setsar=1 in filter %q", vf)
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
