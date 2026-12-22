package media

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEnsureTimelapseUsesLast5MinutesForLongReplay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake ffmpeg test runs on unix")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "Replay.mkv")
	_ = os.WriteFile(src, []byte("fake-video"), 0o644)
	argsLog := filepath.Join(dir, "ffmpeg-tl-args.txt")

	fakeFFmpeg := filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
echo "$@" > "` + argsLog + `"
for last; do :; done
echo "fake-timelapse-mp4" > "$last"
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	lib := NewLibrary(dir, 48*time.Hour, 20, filepath.Join(dir, "thumbs"), filepath.Join(dir, "preview"), fakeFFmpeg, "nonexistent-ffprobe", nil)
	out, err := lib.EnsureTimelapse(context.Background(), Replay{
		ID:          "abc123",
		Filename:    "Replay.mkv",
		Path:        src,
		DurationSec: 900, // 15 min
	})
	if err != nil {
		t.Fatalf("EnsureTimelapse: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("expected timelapse file at %q: %v", out, err)
	}

	rawArgs, _ := os.ReadFile(argsLog)
	argsStr := string(rawArgs)
	if !strings.Contains(argsStr, "-sseof -300") {
		t.Fatalf("expected -sseof -300 for 15-min clip, got: %s", argsStr)
	}
	if !strings.Contains(argsStr, "fps=0.5000") || !strings.Contains(argsStr, "scale=480:-2") {
		t.Fatalf("expected 0.5fps 480p time-lapse filter, got: %s", argsStr)
	}
	if !strings.Contains(argsStr, "-an") || !strings.Contains(argsStr, "+faststart") {
		t.Fatalf("expected silent faststart MP4 flags, got: %s", argsStr)
	}
}
