package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func encodePCM(samples []int16) []byte {
	buf := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(s))
	}
	return buf
}

func TestComputeWaveformPeaksFromReader(t *testing.T) {
	// 4 samples per bucket: silence, half-scale, full-scale negative, partial trailing loud sample.
	samples := []int16{
		0, 0, 0, 0,
		16384, -8000, 1000, 0,
		0, -32768, 0, 0,
		8192, 0,
	}
	peaks, err := ComputeWaveformPeaksFromReader(bytes.NewReader(encodePCM(samples)), 4, 10)
	if err != nil {
		t.Fatalf("ComputeWaveformPeaksFromReader: %v", err)
	}
	if len(peaks) != 4 {
		t.Fatalf("len(peaks) = %d, want 4", len(peaks))
	}
	if peaks[0] != 0 {
		t.Fatalf("silence bucket = %d, want 0", peaks[0])
	}
	if peaks[1] <= 120 || peaks[1] >= 200 {
		t.Fatalf("half-scale bucket = %d, expected perceptual mid-high value", peaks[1])
	}
	if peaks[2] != 255 {
		t.Fatalf("full-scale negative bucket = %d, want 255", peaks[2])
	}
	if peaks[3] == 0 || peaks[3] >= peaks[1] {
		t.Fatalf("partial trailing bucket = %d, expected >0 and <%d", peaks[3], peaks[1])
	}

	// Verify maxBuckets cap.
	capped, err := ComputeWaveformPeaksFromReader(bytes.NewReader(encodePCM(samples)), 2, 2)
	if err != nil {
		t.Fatalf("ComputeWaveformPeaksFromReader capped: %v", err)
	}
	if len(capped) != 2 {
		t.Fatalf("len(capped) = %d, want 2", len(capped))
	}
}

func TestEnsureWaveformWithFFmpegAndCache(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}

	tmp := t.TempDir()
	dvrDir := filepath.Join(tmp, "dvr")
	spritesDir := filepath.Join(tmp, "sprites")
	if err := os.MkdirAll(dvrDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mkvPath := filepath.Join(dvrDir, "tone.mkv")
	// 1s loud 440Hz sine + 1s silence.
	cmd := exec.Command(
		ffmpegBin, "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=160x90:d=2:r=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono:d=1",
		"-filter_complex", "[1:a][2:a]concat=n=2:v=0:a=1[a]",
		"-map", "0:v", "-map", "[a]",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "aac",
		mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test mkv: %v (%s)", err, string(out))
	}

	mgr := NewDVRManager(dvrDir, 6*time.Hour, filepath.Join(tmp, "clips"), spritesDir, filepath.Join(tmp, "tmp"), "", "ffmpeg", "ffprobe", nil)
	chunk := DVRChunk{
		ID:          "tone001",
		Path:        mkvPath,
		Filename:    "tone.mkv",
		DurationSec: 2,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	res1, err := mgr.EnsureWaveform(ctx, chunk)
	if err != nil {
		t.Fatalf("EnsureWaveform: %v", err)
	}
	if res1.IntervalMs != WaveformIntervalMs || res1.PeaksBase64 == "" {
		t.Fatalf("unexpected waveform result: %+v", res1)
	}
	peaks, err := base64.StdEncoding.DecodeString(res1.PeaksBase64)
	if err != nil {
		t.Fatalf("decode peaks: %v", err)
	}
	if len(peaks) < 3 {
		t.Fatalf("expected at least 3 buckets for 2s audio, got %d", len(peaks))
	}
	if peaks[0] <= 20 || peaks[len(peaks)-1] >= peaks[0] {
		t.Fatalf("expected loud first bucket and quiet trailing bucket, got peaks=%v", peaks)
	}

	// Verify disk cache hit even if source chunk is removed.
	if err := os.Remove(mkvPath); err != nil {
		t.Fatal(err)
	}
	res2, err := mgr.EnsureWaveform(ctx, chunk)
	if err != nil {
		t.Fatalf("EnsureWaveform (cached): %v", err)
	}
	if res2.PeaksBase64 != res1.PeaksBase64 {
		t.Fatalf("cached waveform mismatch")
	}
}
