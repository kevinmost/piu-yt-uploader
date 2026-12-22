package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// TimelapseWindowSec is the trailing window summarized in each time-lapse preview (5 minutes).
	TimelapseWindowSec = 300.0
	// TimelapseOutputFPS is the playback frame rate of the generated time-lapse MP4.
	TimelapseOutputFPS = 15.0
	// TimelapseTargetSec is the target duration of the generated time-lapse (~10 seconds at 30x for 5 min).
	TimelapseTargetSec = 10.0
)

// EnsureTimelapse generates and caches a small, silent 480p H.264 MP4 time-lapse of the
// last 5 minutes of r (roughly 10 seconds at 30x speed, ~0.5–1.5 MB), suitable for instant
// playback on mobile networks over Cloud Run / GCS.
func (l *Library) EnsureTimelapse(ctx context.Context, r Replay) (string, error) {
	outPath := filepath.Join(l.previewDir, "tl-"+r.ID+".mp4")
	if info, err := os.Stat(outPath); err == nil && info.Size() > 0 {
		return outPath, nil
	}

	unlock := l.lockKey("timelapse:" + r.ID)
	defer unlock()

	if info, err := os.Stat(outPath); err == nil && info.Size() > 0 {
		return outPath, nil
	}

	ffmpegBin, err := exec.LookPath(l.ffmpegPath)
	if err != nil {
		return "", fmt.Errorf("ffmpeg not available for time-lapse: %w", err)
	}
	if err := os.MkdirAll(l.previewDir, 0o755); err != nil {
		return "", err
	}

	dur := r.DurationSec
	if dur <= 0 {
		if ffprobeBin, probeLookErr := exec.LookPath(l.ffprobePath); probeLookErr == nil {
			if probed, probeErr := probeDuration(ctx, ffprobeBin, r.Path); probeErr == nil {
				dur = probed
			}
		}
	}

	window := TimelapseWindowSec
	useSeekFromEnd := false
	if dur > 0 {
		if dur > TimelapseWindowSec+2 {
			useSeekFromEnd = true
		} else {
			window = dur
		}
	} else {
		// Unknown duration: try -sseof -300 first and fall back to start if it fails.
		useSeekFromEnd = true
	}

	// Target ~150 frames played at 15 fps (~10 seconds). For shorter clips, cap sample rate at 4 fps.
	targetFrames := TimelapseTargetSec * TimelapseOutputFPS
	sampleFPS := targetFrames / window
	if sampleFPS < 0.25 {
		sampleFPS = 0.25
	}
	if sampleFPS > 4.0 {
		sampleFPS = 4.0
	}

	vf := fmt.Sprintf("fps=%.4f,scale=480:-2,setpts=N/(%.0f*TB)", sampleFPS, TimelapseOutputFPS)
	tmpPath := outPath + ".tmp.mp4"
	_ = os.Remove(tmpPath)

	buildArgs := func(seekEOF bool) []string {
		args := []string{"-y", "-hide_banner", "-loglevel", "error"}
		if seekEOF {
			args = append(args, "-sseof", fmt.Sprintf("-%.0f", TimelapseWindowSec))
		}
		args = append(args,
			"-i", r.Path,
			"-vf", vf,
			"-r", fmt.Sprintf("%.0f", TimelapseOutputFPS),
			"-c:v", "libx264",
			"-preset", "ultrafast",
			"-crf", "28",
			"-pix_fmt", "yuv420p",
			"-an",
			"-movflags", "+faststart",
			tmpPath,
		)
		return args
	}

	var attempts [][]string
	if useSeekFromEnd {
		attempts = append(attempts, buildArgs(true))
	}
	attempts = append(attempts, buildArgs(false))

	var lastErr error
	for _, args := range attempts {
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg timelapse: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		if info, statErr := os.Stat(tmpPath); statErr == nil && info.Size() > 0 {
			if err := os.Rename(tmpPath, outPath); err != nil {
				_ = os.Remove(tmpPath)
				return "", err
			}
			return outPath, nil
		}
	}
	_ = os.Remove(tmpPath)
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("ffmpeg produced an empty time-lapse")
}
