package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// SpriteTileWidth is the pixel width of each compact filmstrip sprite tile.
	SpriteTileWidth = 240
	// SpriteTileHeight is the pixel height of each compact filmstrip sprite tile (even for yuv420p).
	SpriteTileHeight = 136
	// PreviewFrameWidth is the pixel width of each individual 720p HD preview frame.
	PreviewFrameWidth = 1280
	// PreviewFrameHeight is the pixel height of each individual 720p HD preview frame.
	PreviewFrameHeight = 720
	// SpriteCols is the fixed number of thumbnail columns per sprite sheet.
	SpriteCols = 10
	// SpriteIntervalSec is the sampling interval in seconds between consecutive tiles/frames.
	SpriteIntervalSec = 5
	// SpriteMaxFrames caps the number of tiles/frames generated for a single chunk.
	SpriteMaxFrames = 180
)

// StoryboardResult describes a cached packed preview file (240x136 filmstrip JPEG + individual
// 1280x720 JPEG frames concatenated into one binary blob) or a legacy standalone JPEG sprite sheet.
type StoryboardResult struct {
	Path          string `json:"path"`
	Cols          int    `json:"cols"`
	Rows          int    `json:"rows"`
	TileW         int    `json:"tile_w"`
	TileH         int    `json:"tile_h"`
	IntervalSec   int    `json:"interval_sec"`
	Frames        int    `json:"frames"`
	SpriteByteLen int64  `json:"sprite_byte_len,omitempty"`
	FrameSizes    []int  `json:"frame_sizes,omitempty"`
}

type packSidecarMeta struct {
	Cols          int   `json:"cols"`
	Rows          int   `json:"rows"`
	TileW         int   `json:"tile_w"`
	TileH         int   `json:"tile_h"`
	IntervalSec   int   `json:"interval_sec"`
	Frames        int   `json:"frames"`
	SpriteByteLen int64 `json:"sprite_byte_len"`
	FrameSizes    []int `json:"frame_sizes"`
}

// ComputeStoryboardGrid returns the frame count, column count (always SpriteCols), and row count
// for a chunk of durationSec seconds sampled every SpriteIntervalSec seconds.
func ComputeStoryboardGrid(durationSec float64) (frames, cols, rows int) {
	frames = int(math.Ceil(durationSec / float64(SpriteIntervalSec)))
	if frames < 1 {
		frames = 1
	}
	if frames > SpriteMaxFrames {
		frames = SpriteMaxFrames
	}
	cols = SpriteCols
	rows = int(math.Ceil(float64(frames) / float64(cols)))
	if rows < 1 {
		rows = 1
	}
	return frames, cols, rows
}

func readCachedPack(packPath, metaPath string) (StoryboardResult, bool) {
	info, err := os.Stat(packPath)
	if err != nil || info.Size() <= 0 {
		return StoryboardResult{}, false
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return StoryboardResult{}, false
	}
	var meta packSidecarMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return StoryboardResult{}, false
	}
	if meta.SpriteByteLen <= 0 || len(meta.FrameSizes) == 0 || meta.Cols <= 0 || meta.Rows <= 0 {
		return StoryboardResult{}, false
	}
	var total int64 = meta.SpriteByteLen
	for _, sz := range meta.FrameSizes {
		if sz <= 0 {
			return StoryboardResult{}, false
		}
		total += int64(sz)
	}
	if total != info.Size() {
		return StoryboardResult{}, false
	}
	return StoryboardResult{
		Path:          packPath,
		Cols:          meta.Cols,
		Rows:          meta.Rows,
		TileW:         meta.TileW,
		TileH:         meta.TileH,
		IntervalSec:   meta.IntervalSec,
		Frames:        meta.Frames,
		SpriteByteLen: meta.SpriteByteLen,
		FrameSizes:    meta.FrameSizes,
	}, true
}

// EnsureStoryboard generates and caches a packed preview blob under SpritesDir containing:
//   - Bytes [0, SpriteByteLen): compact 240x136 filmstrip JPEG sprite sheet
//   - Remaining bytes: individual 1280x720 HD preview JPEGs concatenated sequentially
//
// It tries fast keyframe-only decoding (-skip_frame nokey) first and falls back once to full
// decoding if the first attempt fails or produces no frames.
func (m *DVRManager) EnsureStoryboard(ctx context.Context, chunk DVRChunk) (StoryboardResult, error) {
	safeID := safeClipID(chunk.ID)
	if safeID == "" {
		return StoryboardResult{}, errors.New("invalid chunk ID")
	}

	dur := chunk.DurationSec
	if dur <= 0 {
		dur = 300
	}
	frames, cols, rows := ComputeStoryboardGrid(dur)
	packPath := filepath.Join(m.spritesDir, safeID+".pack")
	metaPath := filepath.Join(m.spritesDir, safeID+".pack.json")
	legacyPath := filepath.Join(m.spritesDir, safeID+".jpg")

	if cached, ok := readCachedPack(packPath, metaPath); ok {
		return cached, nil
	}

	unlock := m.lockKey("sprite:" + safeID)
	defer unlock()

	if cached, ok := readCachedPack(packPath, metaPath); ok {
		return cached, nil
	}

	ffmpegBin, err := exec.LookPath(m.ffmpegPath)
	if err != nil {
		// Fallback for tests or offline environments with a pre-cached legacy .jpg sprite.
		if info, statErr := os.Stat(legacyPath); statErr == nil && info.Size() > 0 {
			return StoryboardResult{
				Path:        legacyPath,
				Cols:        cols,
				Rows:        rows,
				TileW:       SpriteTileWidth,
				TileH:       SpriteTileHeight,
				IntervalSec: SpriteIntervalSec,
				Frames:      frames,
			}, nil
		}
		return StoryboardResult{}, fmt.Errorf("ffmpeg not available for storyboards: %w", err)
	}
	if err := os.MkdirAll(m.spritesDir, 0o755); err != nil {
		return StoryboardResult{}, fmt.Errorf("create sprites dir: %w", err)
	}

	workDir, err := os.MkdirTemp(m.spritesDir, safeID+".packwork-*")
	if err != nil {
		return StoryboardResult{}, fmt.Errorf("create storyboard work dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	sheetPath := filepath.Join(workDir, "sheet.jpg")
	framePattern := filepath.Join(workDir, "frame_%04d.jpg")
	filterComplex := buildPackedStoryboardFilter(cols, rows)

	attempts := [][]string{
		{
			"-y", "-hide_banner", "-loglevel", "error",
			"-skip_frame", "nokey", "-i", chunk.Path,
			"-filter_complex", filterComplex,
			"-map", "[hd]", "-frames:v", fmt.Sprintf("%d", frames), "-q:v", "5", framePattern,
			"-map", "[sheet]", "-frames:v", "1", "-q:v", "7", sheetPath,
		},
		{
			"-y", "-hide_banner", "-loglevel", "error",
			"-i", chunk.Path,
			"-filter_complex", filterComplex,
			"-map", "[hd]", "-frames:v", fmt.Sprintf("%d", frames), "-q:v", "5", framePattern,
			"-map", "[sheet]", "-frames:v", "1", "-q:v", "7", sheetPath,
		},
	}

	var lastErr error
	for _, args := range attempts {
		cleanWorkDir(workDir)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg storyboard: %w (%s)", err, strings.TrimSpace(stderr.String()))
			continue
		}
		res, packErr := assemblePreviewPack(workDir, sheetPath, packPath, metaPath, cols, rows)
		if packErr == nil {
			return res, nil
		}
		lastErr = packErr
	}

	return StoryboardResult{}, lastErr
}

func cleanWorkDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

func assemblePreviewPack(workDir, sheetPath, packPath, metaPath string, cols, rows int) (StoryboardResult, error) {
	sheetInfo, err := os.Stat(sheetPath)
	if err != nil || sheetInfo.Size() <= 0 {
		return StoryboardResult{}, errors.New("ffmpeg produced an empty filmstrip sheet")
	}

	entries, err := os.ReadDir(workDir)
	if err != nil {
		return StoryboardResult{}, fmt.Errorf("read storyboard work dir: %w", err)
	}
	var frameNames []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "frame_") && strings.HasSuffix(e.Name(), ".jpg") {
			frameNames = append(frameNames, e.Name())
		}
	}
	sort.Strings(frameNames)
	if len(frameNames) == 0 {
		return StoryboardResult{}, errors.New("ffmpeg produced no 720p preview frames")
	}
	if len(frameNames) > SpriteMaxFrames {
		frameNames = frameNames[:SpriteMaxFrames]
	}

	tmpPack := packPath + ".tmp"
	_ = os.Remove(tmpPack)
	out, err := os.OpenFile(tmpPack, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return StoryboardResult{}, fmt.Errorf("create pack file: %w", err)
	}
	cleanupTmp := func() {
		_ = out.Close()
		_ = os.Remove(tmpPack)
	}

	spriteBytes, err := copyFileToWriter(out, sheetPath)
	if err != nil || spriteBytes <= 0 {
		cleanupTmp()
		return StoryboardResult{}, fmt.Errorf("write filmstrip sheet into pack: %w", err)
	}

	frameSizes := make([]int, 0, len(frameNames))
	for _, name := range frameNames {
		n, err := copyFileToWriter(out, filepath.Join(workDir, name))
		if err != nil || n <= 0 {
			cleanupTmp()
			return StoryboardResult{}, fmt.Errorf("write preview frame %s into pack: %w", name, err)
		}
		frameSizes = append(frameSizes, int(n))
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPack)
		return StoryboardResult{}, fmt.Errorf("close pack file: %w", err)
	}
	if err := os.Rename(tmpPack, packPath); err != nil {
		_ = os.Remove(tmpPack)
		return StoryboardResult{}, fmt.Errorf("finalize pack file: %w", err)
	}

	actualFrames := len(frameSizes)
	meta := packSidecarMeta{
		Cols:          cols,
		Rows:          rows,
		TileW:         SpriteTileWidth,
		TileH:         SpriteTileHeight,
		IntervalSec:   SpriteIntervalSec,
		Frames:        actualFrames,
		SpriteByteLen: spriteBytes,
		FrameSizes:    frameSizes,
	}
	if rawMeta, err := json.Marshal(meta); err == nil {
		tmpMeta := metaPath + ".tmp"
		if os.WriteFile(tmpMeta, rawMeta, 0o644) == nil {
			if os.Rename(tmpMeta, metaPath) != nil {
				_ = os.Remove(tmpMeta)
			}
		}
	}

	return StoryboardResult{
		Path:          packPath,
		Cols:          cols,
		Rows:          rows,
		TileW:         SpriteTileWidth,
		TileH:         SpriteTileHeight,
		IntervalSec:   SpriteIntervalSec,
		Frames:        actualFrames,
		SpriteByteLen: spriteBytes,
		FrameSizes:    frameSizes,
	}, nil
}

func copyFileToWriter(dst io.Writer, srcPath string) (int64, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(dst, f)
}

func buildPackedStoryboardFilter(cols, rows int) string {
	return fmt.Sprintf(
		"fps=1/%d,scale=w=%d:h=%d:force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1,pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black,split=2[hd][sd_in];[sd_in]scale=w=%d:h=%d:force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1,pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black,tile=%dx%d[sheet]",
		SpriteIntervalSec,
		PreviewFrameWidth, PreviewFrameHeight,
		PreviewFrameWidth, PreviewFrameHeight,
		SpriteTileWidth, SpriteTileHeight,
		SpriteTileWidth, SpriteTileHeight,
		cols, rows,
	)
}
