package media

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Trimmer probes video duration and trims excess seconds from the BEGINNING of a video
// using fast lossless stream copy so the end of the player's set is preserved.
type Trimmer struct {
	FFmpegPath     string
	FFprobePath    string
	MaxDurationSec int
	TempDir        string
	Logger         *slog.Logger
}

// PrepareResult describes the file that should be uploaded to YouTube.
type PrepareResult struct {
	UploadPath  string
	CleanupPath string // Non-empty only when a temp trimmed file was created.
	Trimmed     bool
	DurationSec float64
}

// Prepare inspects srcPath and, if its duration exceeds MaxDurationSec, creates a
// lossless start-trimmed copy in TempDir so the end of the replay is preserved and
// unverified YouTube channels do not hit the 15:00 videoTooLong limit.
// The original srcPath is never modified or deleted.
func (t *Trimmer) Prepare(ctx context.Context, srcPath, jobID string) (PrepareResult, error) {
	logger := t.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if t.MaxDurationSec <= 0 {
		return PrepareResult{UploadPath: srcPath}, nil
	}

	ffprobeBin, err := exec.LookPath(t.FFprobePath)
	if err != nil {
		logger.Warn("ffprobe not found; skipping duration check and start-trim", "ffprobe", t.FFprobePath)
		return PrepareResult{UploadPath: srcPath}, nil
	}
	ffmpegBin, err := exec.LookPath(t.FFmpegPath)
	if err != nil {
		logger.Warn("ffmpeg not found; skipping start-trim", "ffmpeg", t.FFmpegPath)
		return PrepareResult{UploadPath: srcPath}, nil
	}

	dur, err := probeDuration(ctx, ffprobeBin, srcPath)
	if err != nil {
		logger.Warn("ffprobe failed; uploading original file untouched", "path", srcPath, "err", err)
		return PrepareResult{UploadPath: srcPath}, nil
	}

	maxDur := float64(t.MaxDurationSec)
	if dur <= maxDur {
		return PrepareResult{
			UploadPath:  srcPath,
			Trimmed:     false,
			DurationSec: dur,
		}, nil
	}

	if err := os.MkdirAll(t.TempDir, 0o755); err != nil {
		return PrepareResult{}, fmt.Errorf("create temp trim dir: %w", err)
	}

	ext := filepath.Ext(srcPath)
	if ext == "" {
		ext = ".mp4"
	}
	outPath := filepath.Join(t.TempDir, fmt.Sprintf("trim-%s%s", jobID, ext))

	// Trim from the BEGINNING so the end of the replay (the player's just-finished run) stays intact.
	offset := dur - maxDur
	// Hard ceiling stays safely below YouTube's 15:00 (900s) limit for unverified channels.
	hardCeiling := maxDur + 4.0
	if hardCeiling > 899.0 {
		hardCeiling = 899.0
	}

	var outDur float64
	for attempt := 0; attempt < 2; attempt++ {
		if offset < 0 {
			offset = 0
		}
		logger.Info("Start-trimming replay with ffmpeg stream copy",
			"job_id", jobID,
			"orig_duration_sec", dur,
			"trim_start_sec", offset,
			"attempt", attempt+1,
		)
		if err := runStreamCopyTrim(ctx, ffmpegBin, srcPath, outPath, offset); err != nil {
			_ = os.Remove(outPath)
			return PrepareResult{}, err
		}

		probed, probeErr := probeDuration(ctx, ffprobeBin, outPath)
		if probeErr != nil {
			// File was created cleanly; proceed even if re-probe failed.
			outDur = maxDur
			break
		}
		outDur = probed
		if outDur <= hardCeiling {
			break
		}
		// Keyframe alignment before -ss left the file slightly longer than hardCeiling;
		// advance the start offset past the previous keyframe and retry once.
		offset += (outDur - maxDur) + 2.0
	}

	return PrepareResult{
		UploadPath:  outPath,
		CleanupPath: outPath,
		Trimmed:     true,
		DurationSec: outDur,
	}, nil
}

// CleanupStaleTempFiles removes leftover trim-* files from previous interrupted runs.
func (t *Trimmer) CleanupStaleTempFiles() {
	entries, err := os.ReadDir(t.TempDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "trim-") {
			_ = os.Remove(filepath.Join(t.TempDir, e.Name()))
		}
	}
}

func probeDuration(ctx context.Context, ffprobeBin, path string) (float64, error) {
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("ffprobe error: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	raw := strings.TrimSpace(stdout.String())
	dur, err := strconv.ParseFloat(raw, 64)
	if err != nil || dur <= 0 {
		return 0, fmt.Errorf("parse ffprobe duration %q: %w", raw, err)
	}
	return dur, nil
}

func runStreamCopyTrim(ctx context.Context, ffmpegBin, srcPath, dstPath string, startOffsetSec float64) error {
	args := []string{
		"-y",
		"-hide_banner",
		"-loglevel", "error",
		"-ss", fmt.Sprintf("%.3f", startOffsetSec),
		"-i", srcPath,
		"-map", "0",
		"-c", "copy",
		"-avoid_negative_ts", "make_zero",
		dstPath,
	}
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg trim failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
