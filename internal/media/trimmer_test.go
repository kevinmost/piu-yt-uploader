package media

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTrimmerStartCutsOnlyWhenOverMaxDuration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake ffprobe/ffmpeg test runs on unix")
	}

	dir := t.TempDir()
	srcShort := filepath.Join(dir, "short.mkv")
	srcLong := filepath.Join(dir, "long.mkv")
	_ = os.WriteFile(srcShort, []byte("short-video"), 0o644)
	_ = os.WriteFile(srcLong, []byte("long-video"), 0o644)

	argsLog := filepath.Join(dir, "ffmpeg-args.txt")

	fakeFFprobe := filepath.Join(dir, "ffprobe")
	ffprobeScript := `#!/bin/sh
for last; do :; done
case "$last" in
  *trim-*)    echo "895.0" ;;
  *short.mkv) echo "880.5" ;;
  *long.mkv)  echo "903.0" ;;
  *)          echo "100.0" ;;
esac
`
	if err := os.WriteFile(fakeFFprobe, []byte(ffprobeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	fakeFFmpeg := filepath.Join(dir, "ffmpeg")
	ffmpegScript := `#!/bin/sh
echo "$@" > "` + argsLog + `"
for last; do :; done
echo "trimmed-bytes" > "$last"
`
	if err := os.WriteFile(fakeFFmpeg, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}

	trimmer := &Trimmer{
		FFmpegPath:     fakeFFmpeg,
		FFprobePath:    fakeFFprobe,
		MaxDurationSec: 895,
		TempDir:        filepath.Join(dir, "tmp"),
	}

	// 1. Video <= 895s must NOT be trimmed.
	resShort, err := trimmer.Prepare(context.Background(), srcShort, "job-short")
	if err != nil {
		t.Fatalf("Prepare short: %v", err)
	}
	if resShort.Trimmed || resShort.UploadPath != srcShort || resShort.CleanupPath != "" {
		t.Fatalf("unexpected short result: %+v", resShort)
	}

	// 2. Video at 903s (15:03) must trim 8.000s from the BEGINNING (not the end!).
	resLong, err := trimmer.Prepare(context.Background(), srcLong, "job-long")
	if err != nil {
		t.Fatalf("Prepare long: %v", err)
	}
	if !resLong.Trimmed || resLong.UploadPath == srcLong || resLong.CleanupPath == "" {
		t.Fatalf("unexpected long result: %+v", resLong)
	}

	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read ffmpeg args: %v", err)
	}
	argsStr := string(rawArgs)
	if !strings.Contains(argsStr, "-ss 8.000 -i "+srcLong) {
		t.Fatalf("expected start-trim '-ss 8.000 -i <src>', got: %s", argsStr)
	}
	if strings.Contains(argsStr, " -t ") || strings.Contains(argsStr, " -to ") {
		t.Fatalf("must NOT cut from the end (-t/-to should be absent), got: %s", argsStr)
	}
	if !strings.Contains(argsStr, "-c copy") {
		t.Fatalf("expected lossless stream copy '-c copy', got: %s", argsStr)
	}
	// Original OBS source file must remain untouched.
	origContent, err := os.ReadFile(srcLong)
	if err != nil || string(origContent) != "long-video" {
		t.Fatalf("original OBS file was altered: %q (err=%v)", string(origContent), err)
	}
}
