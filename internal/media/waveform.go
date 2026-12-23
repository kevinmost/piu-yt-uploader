package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// WaveformSampleRate is the mono s16le PCM sample rate decoded for peak extraction.
	WaveformSampleRate = 2000
	// WaveformIntervalMs is the duration represented by each quantized waveform peak bucket (2 peaks/sec).
	WaveformIntervalMs = 500
	// WaveformMaxBuckets caps the number of peak buckets stored per DVR chunk.
	WaveformMaxBuckets = 2400

	waveformSamplesPerBucket = (WaveformSampleRate * WaveformIntervalMs) / 1000
)

// WaveformResult holds base64-encoded quantized uint8 audio peaks (0..255) for a DVR chunk.
type WaveformResult struct {
	PeaksBase64 string `json:"peaks_base64"`
	IntervalMs  int    `json:"interval_ms"`
}

// ComputeWaveformPeaksFromReader streams little-endian signed 16-bit mono PCM samples from r
// and returns one quantized uint8 peak (0..255) per bucket of samplesPerBucket samples,
// capped at maxBuckets (draining any remainder so upstream pipes exit cleanly).
func ComputeWaveformPeaksFromReader(r io.Reader, samplesPerBucket, maxBuckets int) ([]byte, error) {
	if samplesPerBucket <= 0 {
		samplesPerBucket = waveformSamplesPerBucket
	}
	if maxBuckets <= 0 {
		maxBuckets = WaveformMaxBuckets
	}

	buf := make([]byte, samplesPerBucket*2)
	var peaks []byte
	carry := 0

	for {
		n, err := r.Read(buf[carry:])
		if n > 0 {
			total := carry + n
			usable := (total / 2) * 2
			carry = total - usable

			// Accumulate complete buckets if buffer somehow grew; typically we read <= 1 bucket at a time.
			offset := 0
			for offset < usable {
				if len(peaks) >= maxBuckets {
					// Drain remaining stream cleanly without allocating more buckets.
					if err == io.EOF {
						return peaks, nil
					}
					_, _ = io.Copy(io.Discard, r)
					return peaks, nil
				}
				rem := usable - offset
				if rem < samplesPerBucket*2 && err == nil {
					// Wait for more bytes to fill this bucket.
					copy(buf, buf[offset:total])
					carry = rem + carry
					break
				}
				end := offset + samplesPerBucket*2
				if end > usable {
					end = usable
				}
				peaks = append(peaks, quantizeBucketPeak(buf[offset:end]))
				offset = end
			}
			if offset == usable && carry > 0 {
				copy(buf, buf[usable:total])
			}
		}

		if err == io.EOF {
			if carry >= 2 && len(peaks) < maxBuckets {
				peaks = append(peaks, quantizeBucketPeak(buf[:(carry/2)*2]))
			}
			return peaks, nil
		}
		if err != nil {
			return peaks, err
		}
	}
}

func quantizeBucketPeak(pcmBytes []byte) uint8 {
	var maxAbs int
	for i := 0; i+1 < len(pcmBytes); i += 2 {
		s := int(int16(binary.LittleEndian.Uint16(pcmBytes[i : i+2])))
		if s < 0 {
			s = -s
		}
		if s > maxAbs {
			maxAbs = s
		}
	}
	if maxAbs <= 0 {
		return 0
	}
	if maxAbs > 32768 {
		maxAbs = 32768
	}
	norm := math.Pow(float64(maxAbs)/32768.0, 0.75)
	q := int(math.Round(norm * 255.0))
	if q > 255 {
		return 255
	}
	return uint8(q)
}

func isNoAudioStreamError(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "does not contain any stream") ||
		strings.Contains(lower, "matches no streams") ||
		strings.Contains(lower, "output file does not contain any stream")
}

// EnsureWaveform extracts and caches quantized audio waveform peaks for chunk under SpritesDir.
// Video-only chunks without an audio track are cached as an empty .wave file and return an empty WaveformResult.
func (m *DVRManager) EnsureWaveform(ctx context.Context, chunk DVRChunk) (WaveformResult, error) {
	safeID := safeClipID(chunk.ID)
	if safeID == "" {
		return WaveformResult{}, errors.New("invalid chunk ID")
	}

	cachePath := filepath.Join(m.spritesDir, safeID+".wave")
	if cached, err := readWaveformCache(cachePath); err == nil {
		return cached, nil
	}

	unlock := m.lockKey("wave:" + safeID)
	defer unlock()

	if cached, err := readWaveformCache(cachePath); err == nil {
		return cached, nil
	}

	ffmpegBin, err := exec.LookPath(m.ffmpegPath)
	if err != nil {
		return WaveformResult{}, fmt.Errorf("ffmpeg not available for waveform: %w", err)
	}
	if err := os.MkdirAll(m.spritesDir, 0o755); err != nil {
		return WaveformResult{}, fmt.Errorf("create sprites dir: %w", err)
	}

	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-i", chunk.Path,
		"-vn",
		"-ac", "1",
		"-ar", fmt.Sprintf("%d", WaveformSampleRate),
		"-f", "s16le",
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return WaveformResult{}, fmt.Errorf("waveform stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return WaveformResult{}, fmt.Errorf("start ffmpeg waveform: %w", err)
	}

	peaks, readErr := ComputeWaveformPeaksFromReader(stdout, waveformSamplesPerBucket, WaveformMaxBuckets)
	waitErr := cmd.Wait()
	if waitErr != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if isNoAudioStreamError(errMsg) {
			_ = writeAtomicFile(cachePath, nil)
			return WaveformResult{}, nil
		}
		return WaveformResult{}, fmt.Errorf("ffmpeg waveform: %w (%s)", waitErr, errMsg)
	}
	if readErr != nil {
		return WaveformResult{}, fmt.Errorf("read waveform PCM: %w", readErr)
	}

	if err := writeAtomicFile(cachePath, peaks); err != nil {
		return WaveformResult{}, fmt.Errorf("cache waveform file: %w", err)
	}
	if len(peaks) == 0 {
		return WaveformResult{}, nil
	}
	return WaveformResult{
		PeaksBase64: base64.StdEncoding.EncodeToString(peaks),
		IntervalMs:  WaveformIntervalMs,
	}, nil
}

func readWaveformCache(path string) (WaveformResult, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WaveformResult{}, err
	}
	if len(raw) == 0 {
		return WaveformResult{}, nil
	}
	return WaveformResult{
		PeaksBase64: base64.StdEncoding.EncodeToString(raw),
		IntervalMs:  WaveformIntervalMs,
	}, nil
}

func writeAtomicFile(path string, data []byte) error {
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
