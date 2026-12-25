package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/jpeg"
	_ "image/png"
	"image"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/tunnel"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

const (
	defaultReleaseRepo         = "kevinmost/stream-cab"
	defaultUpdateRetryCooldown = 5 * time.Minute
	defaultDVRChunkInterval    = 5 * time.Minute
	defaultCachePruneInterval  = 6 * time.Hour
	defaultClipCacheMaxAge     = 26 * time.Hour
	spriteFailureCooldown      = 10 * time.Minute
	progressReportInterval     = 1500 * time.Millisecond
	gameDetectInterval         = 3 * time.Second
	gameDetectSyncCooldown     = 15 * time.Second
	multipartPartMaxAttempts   = 3
	splitUnsupportedErrMsg     = "OBS Automatic File Splitting is not enabled (run stream-cab-daemon.exe configure-obs on the cab PC, or enable Advanced → Recording → MKV + Automatic File Splitting in OBS)"
)

// OBSController abstracts the local OBS WebSocket client for testing.
type OBSController interface {
	Status() obs.Status
	StartRecord(ctx context.Context) error
	SplitRecordFile(ctx context.Context) (string, error)
}

type obsSourceCapturer interface {
	GetSourceScreenshot(ctx context.Context, sourceName string, width, height int) ([]byte, error)
}

// Config configures the outbound Windows Cab Daemon.
type Config struct {
	ServerURL           string
	CabToken            string
	DataDir             string
	DaemonVersion       string
	ReleaseRepo         string
	UploadWorkers       int
	DVRChunkInterval    time.Duration
	HTTPClient          *http.Client
	UploadHTTPClient    *http.Client
	Logger              *slog.Logger
	OCREngine           gamedetect.OCREngine
	ApplyUpdate         func(ctx context.Context, repo, targetTag string) error
	OnUpdated           func(targetTag string)
	UpdateRetryCooldown time.Duration
}

type uploadedSprite struct {
	blobKey       string
	cols          int
	rows          int
	tileW         int
	tileH         int
	intervalSec   int
	frames        int
	spriteByteLen int64
	frameSizes    []int
}

// Daemon runs on the Windows OBS PC, communicating exclusively outbound via HTTPS to Cloud Run.
// It holds zero Google OAuth secrets or player refresh tokens.
type Daemon struct {
	cfg                   Config
	obs                   OBSController
	dvr                   *media.DVRManager
	uploader              *youtube.Uploader
	http                  *http.Client
	uploadHTTP            *http.Client
	logger                *slog.Logger
	ocr                   gamedetect.OCREngine
	annotations           *gamedetect.AnnotationTracker
	multipartRetryBackoff time.Duration

	syncMu sync.Mutex

	mu                 sync.Mutex
	spriteCache        map[string]uploadedSprite
	spriteFailUntil    map[string]time.Time
	waveformCache      map[string]media.WaveformResult
	waveformFailUntil  map[string]time.Time
	activeClips        map[string]struct{}
	activeJobs         map[string]struct{}
	activeCmds         map[string]struct{}
	splitSupported     bool
	recordingError     string
	gameType           string
	obsCaptureSource   string
	lastAnnotationSync time.Time
	annotationsDirty   bool
	lastSplitAt        time.Time
	wasRecording       bool
	updating           bool
	nextUpdateAttempt  time.Time
	stopTunnel         context.CancelFunc // non-nil while the server tunnel is switched on
	uploadSem          chan struct{}
	syncTrigger        chan struct{}
}

// New constructs an outbound Cab Daemon.
func New(cfg Config, obsCtrl OBSController, dvr *media.DVRManager, uploader *youtube.Uploader) *Daemon {
	if cfg.UploadWorkers < 1 {
		cfg.UploadWorkers = 2
	}
	if strings.TrimSpace(cfg.ReleaseRepo) == "" {
		cfg.ReleaseRepo = defaultReleaseRepo
	}
	if cfg.UpdateRetryCooldown <= 0 {
		cfg.UpdateRetryCooldown = defaultUpdateRetryCooldown
	}
	if cfg.DVRChunkInterval <= 0 {
		cfg.DVRChunkInterval = defaultDVRChunkInterval
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	uploadClient := cfg.UploadHTTPClient
	if uploadClient == nil {
		if cfg.HTTPClient != nil {
			uploadClient = cfg.HTTPClient
		} else {
			var rt http.RoundTripper = http.DefaultTransport
			if tr, ok := http.DefaultTransport.(*http.Transport); ok {
				rt = tr.Clone()
			}
			uploadClient = &http.Client{
				Transport: rt,
				Timeout:   0,
			}
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	ocrEngine := cfg.OCREngine
	if ocrEngine == nil {
		ocrEngine = gamedetect.NewSystemOCR()
	}
	annPath := ""
	if strings.TrimSpace(cfg.DataDir) != "" {
		annPath = filepath.Join(cfg.DataDir, "annotations.json")
	}

	return &Daemon{
		cfg:                   cfg,
		obs:                   obsCtrl,
		dvr:                   dvr,
		uploader:              uploader,
		http:                  client,
		uploadHTTP:            uploadClient,
		logger:                logger,
		ocr:                   ocrEngine,
		annotations:           gamedetect.NewAnnotationTracker(annPath),
		multipartRetryBackoff: time.Second,
		spriteCache:           make(map[string]uploadedSprite),
		spriteFailUntil:       make(map[string]time.Time),
		waveformCache:         make(map[string]media.WaveformResult),
		waveformFailUntil:     make(map[string]time.Time),
		activeClips:           make(map[string]struct{}),
		activeJobs:            make(map[string]struct{}),
		activeCmds:            make(map[string]struct{}),
		splitSupported:        true,
		uploadSem:             make(chan struct{}, cfg.UploadWorkers),
		syncTrigger:           make(chan struct{}, 1),
	}
}

// NotifyDVRChanged wakes up the DVR sync loop immediately (e.g., when a recording chunk closes).
func (d *Daemon) NotifyDVRChanged() {
	select {
	case d.syncTrigger <- struct{}{}:
	default:
	}
}

// Run starts the DVR sync loop, auto-split loop, game detection loop, cache pruning, and adaptive heartbeat loop until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) {
	go d.dvrSyncLoop(ctx)
	go d.autoSplitLoop(ctx)
	go d.gameDetectionLoop(ctx)

	go func() {
		ticker := time.NewTicker(defaultCachePruneInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if d.dvr != nil {
					d.dvr.PruneCaches(defaultClipCacheMaxAge)
				}
			}
		}
	}()

	pollEvery := 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		next, err := d.PollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			d.logger.Warn("Heartbeat failed", "err", err)
			pollEvery = 10 * time.Second
		} else if next > 0 {
			pollEvery = next
		}

		t := time.NewTimer(pollEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// setTunnelEnabled starts or stops the server tunnel to match the cab's switch in the last heartbeat.
// The tunnel runs in its own goroutine, so a tunnel failure cannot affect other work.
func (d *Daemon) setTunnelEnabled(ctx context.Context, enabled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if enabled == (d.stopTunnel != nil) {
		return
	}
	if !enabled {
		d.logger.Info("Cab tunnel turned off by the server")
		d.stopTunnel()
		d.stopTunnel = nil
		return
	}
	d.logger.Info("Cab tunnel turned on by the server")
	tunnelCtx, cancel := context.WithCancel(ctx)
	d.stopTunnel = cancel
	go d.newTunnelClient().Run(tunnelCtx)
}

// newTunnelClient builds the persistent outbound connection over which the server reads local media.
func (d *Daemon) newTunnelClient() *tunnel.Client {
	roots := map[string]tunnel.Root{}
	if d.dvr != nil {
		// The recording directory can be the user's general Videos folder, so only serve video.
		roots[tunnel.RootDVR] = tunnel.Root{Dir: d.dvr.Dir, Allow: media.IsVideoFile}
		roots[tunnel.RootClips] = tunnel.Root{Dir: d.dvr.ClipsDir}
		roots[tunnel.RootSprites] = tunnel.Root{Dir: d.dvr.SpritesDir}
	}
	return tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: d.cfg.ServerURL,
		Token:     d.cfg.CabToken,
		Roots:     roots,
		Logger:    d.logger,
	})
}

func (d *Daemon) dvrSyncLoop(ctx context.Context) {
	d.SyncDVR(ctx)
	d.pruneDVRChunks()

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.syncTrigger:
			// Brief settle wait so OBS finishes flushing the closed MKV chunk.
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			d.SyncDVR(ctx)
			d.pruneDVRChunks()
		case <-ticker.C:
			d.SyncDVR(ctx)
			d.pruneDVRChunks()
		}
	}
}

func (d *Daemon) pruneDVRChunks() {
	if d.dvr == nil {
		return
	}
	activePath := ""
	if d.obs != nil {
		activePath = d.obs.Status().CurrentRecordPath
	}
	if deleted := d.dvr.PruneOldChunks(activePath); deleted > 0 {
		d.logger.Info("Pruned expired local DVR chunks", "deleted", deleted)
	}
	if d.annotations != nil {
		retention := 6 * time.Hour
		if d.dvr.Retention() > 0 {
			retention = d.dvr.Retention()
		}
		d.annotations.Prune(time.Now().UTC().Add(-retention))
	}
}

func (d *Daemon) gameDetectionLoop(ctx context.Context) {
	ticker := time.NewTicker(gameDetectInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.sampleGameDetection(ctx)
		}
	}
}

func (d *Daemon) flushAnnotationsIfDue(now time.Time) {
	d.mu.Lock()
	shouldSync := d.annotationsDirty && (d.lastAnnotationSync.IsZero() || now.Sub(d.lastAnnotationSync) >= gameDetectSyncCooldown)
	if shouldSync {
		d.annotationsDirty = false
		d.lastAnnotationSync = now
	}
	d.mu.Unlock()
	if shouldSync {
		d.NotifyDVRChanged()
	}
}

func (d *Daemon) sampleGameDetection(ctx context.Context) {
	if d.obs == nil || d.ocr == nil || d.annotations == nil {
		return
	}
	now := time.Now().UTC()
	defer func() { d.flushAnnotationsIfDue(now) }()

	obsSt := d.obs.Status()
	if !obsSt.Connected || !obsSt.RecordingActive {
		return
	}
	d.mu.Lock()
	gameType := d.gameType
	sourceName := d.obsCaptureSource
	d.mu.Unlock()
	if gameType == "" || sourceName == "" {
		return
	}
	res, err := d.captureAndDetect(ctx, gameType, sourceName, false)
	if err != nil {
		if !errors.Is(err, gamedetect.ErrOCRUnavailable) {
			d.logger.Debug("Game detection sample failed", "game_type", gameType, "source", sourceName, "err", err)
		}
		return
	}
	if !res.IsStageResult && len(res.Tags) == 0 {
		return
	}
	now = time.Now().UTC()
	if d.annotations.RecordFrame(now, res) {
		d.mu.Lock()
		d.annotationsDirty = true
		d.mu.Unlock()
	}
}

func (d *Daemon) captureAndDetect(ctx context.Context, gameType, sourceName string, includeDebug bool) (gamedetect.DetectionResult, error) {
	det, ok := gamedetect.ForGame(gameType)
	if !ok {
		return gamedetect.DetectionResult{}, fmt.Errorf("unsupported game type %q", gameType)
	}
	capturer, ok := d.obs.(obsSourceCapturer)
	if !ok {
		return gamedetect.DetectionResult{}, errors.New("OBS client does not support source screenshots")
	}
	shotCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	imgBytes, err := capturer.GetSourceScreenshot(shotCtx, sourceName, 1920, 1080)
	if err != nil {
		return gamedetect.DetectionResult{}, err
	}
	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return gamedetect.DetectionResult{}, fmt.Errorf("decode OBS screenshot: %w", err)
	}
	ocrCtx, ocrCancel := context.WithTimeout(ctx, 15*time.Second)
	defer ocrCancel()
	return det.Detect(ocrCtx, img, d.ocr, includeDebug)
}

func (d *Daemon) autoSplitLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.checkAutoSplit(ctx)
		}
	}
}

func (d *Daemon) checkAutoSplit(ctx context.Context) {
	if d.obs == nil {
		return
	}
	st := d.obs.Status()
	if !st.Connected || !st.RecordingActive {
		d.mu.Lock()
		d.wasRecording = false
		d.mu.Unlock()
		return
	}

	now := time.Now()
	d.mu.Lock()
	if !d.wasRecording {
		// Wait one full chunk interval after recording first becomes active.
		d.wasRecording = true
		d.lastSplitAt = now
		d.mu.Unlock()
		return
	}
	shouldSplit := now.Sub(d.lastSplitAt) >= d.cfg.DVRChunkInterval
	d.mu.Unlock()
	if !shouldSplit {
		return
	}

	closedPath, err := d.splitActiveChunk(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.mu.Lock()
			d.lastSplitAt = time.Now()
			d.mu.Unlock()
			d.logger.Warn("Automatic OBS recording split failed", "err", err)
		}
		return
	}
	d.logger.Info("Automatically split OBS recording chunk", "closed_path", closedPath)
}

func (d *Daemon) splitActiveChunk(ctx context.Context) (string, error) {
	if d.obs == nil {
		return "", errors.New("OBS controller is not configured")
	}
	closedPath, err := d.obs.SplitRecordFile(ctx)
	if err != nil {
		if ctx.Err() == nil {
			obsSt := d.obs.Status()
			if obsSt.Connected && obsSt.RecordingActive {
				d.mu.Lock()
				d.splitSupported = false
				d.recordingError = splitUnsupportedErrMsg
				d.mu.Unlock()
			}
		}
		return "", err
	}

	now := time.Now()
	d.mu.Lock()
	d.splitSupported = true
	d.recordingError = ""
	d.lastSplitAt = now
	d.wasRecording = true
	d.mu.Unlock()

	if closedPath != "" && d.dvr != nil {
		d.dvr.TrackChunk(closedPath)
	}
	d.NotifyDVRChanged()
	return closedPath, nil
}

type spritePresignResponse struct {
	DirectUpload  bool   `json:"direct_upload"`
	SpritePutURL  string `json:"sprite_put_url"`
	SpriteBlobKey string `json:"sprite_blob_key"`
}

type timelineChunkPayload struct {
	ID                 string    `json:"id"`
	Filename           string    `json:"filename"`
	StartTime          time.Time `json:"start_time"`
	EndTime            time.Time `json:"end_time"`
	DurationSec        float64   `json:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes"`
	SpriteBlobKey      string    `json:"sprite_blob_key"`
	SpriteCols         int       `json:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames"`
	SpriteByteLen      int64     `json:"sprite_byte_len,omitempty"`
	FrameSizes         []int     `json:"frame_sizes,omitempty"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty"`
}

// SyncDVR scans finalized local DVR chunks, generates/uploads missing 5-second preview packs
// (compact filmstrip sprite + 720p HD frames) and audio waveform peaks, and pushes the rolling
// chunk manifest to Cloud Run.
func (d *Daemon) SyncDVR(ctx context.Context) {
	if d.dvr == nil {
		return
	}
	d.syncMu.Lock()
	defer d.syncMu.Unlock()

	dir := d.dvr.Dir()
	if dir == "" {
		d.logger.Debug("Skipping DVR sync: OBS recording directory not yet configured or detected")
		return
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		d.logger.Debug("Skipping DVR sync: DVR directory does not exist yet", "dir", dir)
		return
	}

	activePath := ""
	if d.obs != nil {
		activePath = d.obs.Status().CurrentRecordPath
	}
	chunks, err := d.dvr.ListChunks(ctx, activePath)
	if err != nil {
		d.logger.Warn("Failed to scan DVR directory", "dir", dir, "err", err)
		return
	}

	present := make(map[string]struct{}, len(chunks))
	manifest := make([]timelineChunkPayload, 0, len(chunks))
	for _, chunk := range chunks {
		if ctx.Err() != nil {
			return
		}
		present[chunk.ID] = struct{}{}

		d.mu.Lock()
		sp, cached := d.spriteCache[chunk.ID]
		failUntil := d.spriteFailUntil[chunk.ID]
		wf, wfCached := d.waveformCache[chunk.ID]
		wfFailUntil := d.waveformFailUntil[chunk.ID]
		d.mu.Unlock()

		if !cached && (failUntil.IsZero() || !time.Now().Before(failUntil)) {
			sb, sbErr := d.dvr.EnsureStoryboard(ctx, chunk)
			if sbErr != nil {
				d.mu.Lock()
				d.spriteFailUntil[chunk.ID] = time.Now().Add(spriteFailureCooldown)
				d.mu.Unlock()
				d.logger.Warn("Failed to generate chunk storyboard", "chunk_id", chunk.ID, "file", chunk.Filename, "retry_in", spriteFailureCooldown.String(), "err", sbErr)
			} else {
				d.mu.Lock()
				delete(d.spriteFailUntil, chunk.ID)
				d.mu.Unlock()
				isPack := sb.SpriteByteLen > 0 && len(sb.FrameSizes) > 0
				blobKey, upErr := d.uploadChunkSprite(ctx, chunk.ID, sb.Path, isPack)
				if upErr != nil {
					d.logger.Warn("Failed to upload chunk storyboard", "chunk_id", chunk.ID, "file", chunk.Filename, "err", upErr)
				} else {
					sp = uploadedSprite{
						blobKey:       blobKey,
						cols:          sb.Cols,
						rows:          sb.Rows,
						tileW:         sb.TileW,
						tileH:         sb.TileH,
						intervalSec:   sb.IntervalSec,
						frames:        sb.Frames,
						spriteByteLen: sb.SpriteByteLen,
						frameSizes:    sb.FrameSizes,
					}
					d.mu.Lock()
					d.spriteCache[chunk.ID] = sp
					d.mu.Unlock()
				}
			}
		}

		if !wfCached && (wfFailUntil.IsZero() || !time.Now().Before(wfFailUntil)) {
			extracted, wfErr := d.dvr.EnsureWaveform(ctx, chunk)
			if wfErr != nil {
				d.mu.Lock()
				d.waveformFailUntil[chunk.ID] = time.Now().Add(spriteFailureCooldown)
				d.mu.Unlock()
				d.logger.Debug("Failed to generate chunk audio waveform", "chunk_id", chunk.ID, "file", chunk.Filename, "retry_in", spriteFailureCooldown.String(), "err", wfErr)
			} else {
				wf = extracted
				d.mu.Lock()
				delete(d.waveformFailUntil, chunk.ID)
				d.waveformCache[chunk.ID] = wf
				d.mu.Unlock()
			}
		}

		manifest = append(manifest, timelineChunkPayload{
			ID:                 chunk.ID,
			Filename:           chunk.Filename,
			StartTime:          chunk.StartTime.UTC(),
			EndTime:            chunk.EndTime.UTC(),
			DurationSec:        chunk.DurationSec,
			SizeBytes:          chunk.SizeBytes,
			SpriteBlobKey:      sp.blobKey,
			SpriteCols:         sp.cols,
			SpriteRows:         sp.rows,
			SpriteTileW:        sp.tileW,
			SpriteTileH:        sp.tileH,
			SpriteIntervalSec:  sp.intervalSec,
			SpriteFrames:       sp.frames,
			SpriteByteLen:      sp.spriteByteLen,
			FrameSizes:         sp.frameSizes,
			WaveformPeaks:      wf.PeaksBase64,
			WaveformIntervalMs: wf.IntervalMs,
		})
	}

	if err := d.postDVRTimeline(ctx, manifest); err != nil {
		d.logger.Warn("Failed to push DVR timeline manifest", "chunk_count", len(manifest), "err", err)
		return
	}

	d.mu.Lock()
	for id := range d.spriteCache {
		if _, ok := present[id]; !ok {
			delete(d.spriteCache, id)
		}
	}
	for id := range d.spriteFailUntil {
		if _, ok := present[id]; !ok {
			delete(d.spriteFailUntil, id)
		}
	}
	for id := range d.waveformCache {
		if _, ok := present[id]; !ok {
			delete(d.waveformCache, id)
		}
	}
	for id := range d.waveformFailUntil {
		if _, ok := present[id]; !ok {
			delete(d.waveformFailUntil, id)
		}
	}
	d.mu.Unlock()
}

func (d *Daemon) uploadChunkSprite(ctx context.Context, chunkID, spritePath string, isPack bool) (string, error) {
	contentType := "image/jpeg"
	if isPack {
		contentType = "application/octet-stream"
	}
	presign, err := d.presignChunkSprite(ctx, chunkID, isPack)
	if err != nil {
		return "", err
	}
	if presign.DirectUpload && presign.SpritePutURL != "" {
		if err := d.putFileDirect(ctx, presign.SpritePutURL, contentType, spritePath, nil); err != nil {
			return "", fmt.Errorf("direct sprite PUT: %w", err)
		}
		if presign.SpriteBlobKey == "" {
			return "", errors.New("sprite presign response missing sprite_blob_key")
		}
		return presign.SpriteBlobKey, nil
	}
	blobKey, err := d.putChunkSpriteToServer(ctx, chunkID, spritePath, isPack)
	if err != nil {
		return "", err
	}
	if blobKey == "" {
		blobKey = presign.SpriteBlobKey
	}
	return blobKey, nil
}

func (d *Daemon) presignChunkSprite(ctx context.Context, chunkID string, isPack bool) (spritePresignResponse, error) {
	endpoint := d.cfg.ServerURL + "/daemon/v1/dvr/chunks/" + chunkID + "/presign"
	if isPack {
		endpoint += "?format=pack"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte("{}")))
	if err != nil {
		return spritePresignResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return spritePresignResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return spritePresignResponse{}, fmt.Errorf("sprite presign HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out spritePresignResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return spritePresignResponse{}, fmt.Errorf("decode sprite presign response: %w", err)
	}
	return out, nil
}

func (d *Daemon) putChunkSpriteToServer(ctx context.Context, chunkID, spritePath string, isPack bool) (string, error) {
	f, err := os.Open(spritePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}

	endpoint := d.cfg.ServerURL + "/daemon/v1/dvr/chunks/" + chunkID + "/sprite"
	contentType := "image/jpeg"
	if isPack {
		endpoint += "?format=pack"
		contentType = "application/octet-stream"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, f)
	if err != nil {
		return "", err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", contentType)

	resp, err := d.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("sprite upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		SpriteBlobKey string `json:"sprite_blob_key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("decode sprite upload response: %w", err)
	}
	return out.SpriteBlobKey, nil
}

func (d *Daemon) postDVRTimeline(ctx context.Context, chunks []timelineChunkPayload) error {
	var anns []cloudstore.DVRAnnotation
	var songs []cloudstore.DVRSongAnnotation
	if d.annotations != nil {
		anns = d.annotations.Snapshot()
		songs = d.annotations.SnapshotSongs()
	}
	payload, err := json.Marshal(struct {
		Chunks      []timelineChunkPayload         `json:"chunks"`
		Annotations []cloudstore.DVRAnnotation     `json:"annotations,omitempty"`
		Songs       []cloudstore.DVRSongAnnotation `json:"songs,omitempty"`
	}{
		Chunks:      chunks,
		Annotations: anns,
		Songs:       songs,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/dvr/timeline", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("timeline HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) putFileDirect(ctx context.Context, putURL, contentType, path string, onProgress func(uploaded, total int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}

	var body io.Reader = f
	if onProgress != nil {
		body = &progressReader{
			r:          f,
			total:      info.Size(),
			lastReport: time.Now(),
			onProgress: onProgress,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, body)
	if err != nil {
		return err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", contentType)

	resp, err := d.uploadHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("direct upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

type progressReader struct {
	r          io.Reader
	total      int64
	read       int64
	lastReport time.Time
	onProgress func(uploaded, total int64)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 {
		p.read += int64(n)
		if p.onProgress != nil && (p.read >= p.total || time.Since(p.lastReport) >= progressReportInterval) {
			p.lastReport = time.Now()
			p.onProgress(p.read, p.total)
		}
	}
	return n, err
}

type heartbeatResponse struct {
	CabID            string               `json:"cab_id"`
	CabName          string               `json:"cab_name"`
	GameType         string               `json:"game_type"`
	OBSCaptureSource string               `json:"obs_capture_source"`
	TunnelEnabled    bool                 `json:"tunnel_enabled"`
	NextPollSec      int                  `json:"next_poll_sec"`
	ServerVersion    string               `json:"server_version"`
	DesiredVersion   string               `json:"desired_version"`
	ReleaseRepo      string               `json:"release_repo"`
	PendingCommands  []cloudstore.Command `json:"pending_commands"`
	PendingClips     []cloudstore.Clip    `json:"pending_clips"`
	PendingJobs      []cloudstore.Job     `json:"pending_jobs"`
}

// PollOnce sends one heartbeat to Cloud Run and dispatches any pending commands, clip extractions, or YouTube upload jobs.
func (d *Daemon) PollOnce(ctx context.Context) (time.Duration, error) {
	var obsSt obs.Status
	if d.obs != nil {
		obsSt = d.obs.Status()
	}
	var dvrStats media.DVRStats
	var retentionHours int
	if d.dvr != nil {
		dvrStats = d.dvr.Stats(ctx, obsSt.CurrentRecordPath)
		retentionHours = int(d.dvr.Retention() / time.Hour)
		if retentionHours < 1 && d.dvr.Retention() > 0 {
			retentionHours = 1
		}
	}

	d.mu.Lock()
	if obsSt.Connected && obsSt.ProfileChecked && obsSt.RecordingActive && obsSt.SplitConfigOK && obsSt.ConfigWarning == "" && !d.wasRecording {
		d.recordingError = ""
		d.splitSupported = true
	}
	splitSupported := d.splitSupported
	recordingError := d.recordingError
	d.mu.Unlock()

	if obsSt.Connected && obsSt.ProfileChecked {
		if !obsSt.SplitConfigOK {
			splitSupported = false
		}
		if obsSt.ConfigWarning != "" {
			recordingError = obsSt.ConfigWarning
		}
	}
	if obsSt.Connected && !obsSt.RecordingActive && obsSt.Error != "" {
		if recordingError == "" {
			recordingError = obsSt.Error
		} else if !strings.Contains(recordingError, obsSt.Error) {
			recordingError = obsSt.Error + "; " + recordingError
		}
	}

	hbPayload := cloudstore.CabHeartbeat{
		OBSConnected:      obsSt.Connected,
		RecordingActive:   obsSt.RecordingActive,
		SplitSupported:    splitSupported,
		RecordingError:    recordingError,
		DVRRetentionHours: retentionHours,
		DVRChunkCount:     dvrStats.ChunkCount,
		DVRSpanSec:        dvrStats.TotalSpanSec,
		OBSVersion:        obsSt.OBSVersion,
		DaemonVersion:     d.cfg.DaemonVersion,
		OBSSources:        obsSt.InputSources,
		SeenAt:            time.Now().UTC(),
	}
	payload, err := json.Marshal(hbPayload)
	if err != nil {
		return 0, fmt.Errorf("marshal heartbeat: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/heartbeat", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("heartbeat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var hb heartbeatResponse
	if err := json.NewDecoder(resp.Body).Decode(&hb); err != nil {
		return 0, err
	}

	d.mu.Lock()
	d.gameType = strings.TrimSpace(strings.ToLower(hb.GameType))
	d.obsCaptureSource = strings.TrimSpace(hb.OBSCaptureSource)
	d.mu.Unlock()
	d.setTunnelEnabled(ctx, hb.TunnelEnabled)

	versionMismatch := d.cfg.ApplyUpdate != nil && updater.IsValidTag(hb.DesiredVersion) && hb.DesiredVersion != d.cfg.DaemonVersion
	if versionMismatch {
		d.maybeStartUpdate(ctx, hb.DesiredVersion, hb.ReleaseRepo)
	}

	d.mu.Lock()
	updating := d.updating
	d.mu.Unlock()

	if !updating && !versionMismatch {
		for _, cmd := range hb.PendingCommands {
			d.dispatchCommand(ctx, cmd)
		}
		for _, clip := range hb.PendingClips {
			d.dispatchClip(ctx, clip)
		}
		for _, job := range hb.PendingJobs {
			d.dispatchJob(ctx, job)
		}
	}

	sec := hb.NextPollSec
	if sec < 1 {
		sec = 10
	}
	return time.Duration(sec) * time.Second, nil
}

func (d *Daemon) maybeStartUpdate(ctx context.Context, targetTag, releaseRepo string) {
	d.mu.Lock()
	if d.updating {
		d.mu.Unlock()
		return
	}
	now := time.Now()
	if !d.nextUpdateAttempt.IsZero() && now.Before(d.nextUpdateAttempt) {
		d.mu.Unlock()
		return
	}
	if len(d.activeJobs) > 0 || len(d.activeClips) > 0 || len(d.activeCmds) > 0 {
		activeJobs := len(d.activeJobs)
		activeClips := len(d.activeClips)
		activeCmds := len(d.activeCmds)
		d.mu.Unlock()
		d.logger.Info("Deferring daemon version sync until active work finishes",
			"current_version", d.cfg.DaemonVersion,
			"target_version", targetTag,
			"active_jobs", activeJobs,
			"active_clips", activeClips,
			"active_cmds", activeCmds,
		)
		return
	}
	d.updating = true
	d.mu.Unlock()

	repo := strings.TrimSpace(releaseRepo)
	if repo == "" {
		repo = d.cfg.ReleaseRepo
	}
	d.logger.Info("Starting server-directed daemon update",
		"current_version", d.cfg.DaemonVersion,
		"target_version", targetTag,
		"repo", repo,
	)

	go func() {
		updateCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		err := d.cfg.ApplyUpdate(updateCtx, repo, targetTag)
		if err != nil {
			d.logger.Warn("Server-directed daemon update failed; will retry after cooldown",
				"current_version", d.cfg.DaemonVersion,
				"target_version", targetTag,
				"cooldown", d.cfg.UpdateRetryCooldown.String(),
				"err", err,
			)
			d.mu.Lock()
			d.nextUpdateAttempt = time.Now().Add(d.cfg.UpdateRetryCooldown)
			d.updating = false
			d.mu.Unlock()
			return
		}
		d.logger.Info("Updated daemon to match Cloud Run server version",
			"from_version", d.cfg.DaemonVersion,
			"to_version", targetTag,
		)
		if d.cfg.OnUpdated != nil {
			d.cfg.OnUpdated(targetTag)
		}
	}()
}

func (d *Daemon) dispatchCommand(ctx context.Context, cmd cloudstore.Command) {
	d.mu.Lock()
	if _, running := d.activeCmds[cmd.ID]; running {
		d.mu.Unlock()
		return
	}
	d.activeCmds[cmd.ID] = struct{}{}
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeCmds, cmd.ID)
			d.mu.Unlock()
		}()
		d.executeCommand(ctx, cmd)
	}()
}

func (d *Daemon) executeCommand(ctx context.Context, cmd cloudstore.Command) {
	if cmd.Type == "test_detection" {
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Capturing live OBS source frame…", "")
		d.mu.Lock()
		gameType := d.gameType
		sourceName := d.obsCaptureSource
		d.mu.Unlock()
		if gameType == "" || sourceName == "" {
			errMsg := "Game profile or OBS capture source is not configured."
			_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, errMsg)
			return
		}
		res, err := d.captureAndDetect(ctx, gameType, sourceName, true)
		if err != nil {
			d.logger.Warn("test_detection failed", "cmd_id", cmd.ID, "err", err)
			_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, err.Error(), err.Error())
			return
		}
		resBytes, _ := json.Marshal(res)
		detail := "No AMPass tags detected on the current frame (make sure Song Select, Stage Result, or Play Result is visible)."
		if len(res.Tags) > 0 {
			detail = "Detected: " + strings.Join(res.Tags, ", ")
		}
		if res.Song != nil && (res.Song.Title != "" || len(res.Song.Players) > 0) {
			parts := make([]string, 0, len(res.Song.Players))
			for _, p := range res.Song.Players {
				var segs []string
				if p.Chart != "" {
					segs = append(segs, p.Chart)
				}
				if p.Score > 0 {
					segs = append(segs, gamedetect.FormatScoreShort(p.Score))
				}
				if len(segs) > 0 {
					parts = append(parts, strings.Join(segs, " "))
				}
			}
			songSummary := res.Song.Title
			if len(parts) > 0 {
				if songSummary != "" {
					songSummary += " (" + strings.Join(parts, " / ") + ")"
				} else {
					songSummary = strings.Join(parts, " / ")
				}
			}
			if len(res.Tags) > 0 {
				detail += " · Song: " + songSummary
			} else {
				detail = "Detected song: " + songSummary
			}
		}
		_ = d.reportCommandWithResult(ctx, cmd.ID, cloudstore.CommandDone, detail, "", string(resBytes))
		return
	}

	if cmd.Type != "split_now" {
		d.logger.Warn("Unsupported command type received", "cmd_id", cmd.ID, "type", cmd.Type, "requested_by_sub", cmd.RequestedBySub)
		errMsg := "Unsupported command type: " + cmd.Type
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, errMsg)
		return
	}

	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Splitting active OBS recording chunk…", "")
	d.logger.Info("Executing split_now command", "cmd_id", cmd.ID, "requested_by_sub", cmd.RequestedBySub)

	closedPath, err := d.splitActiveChunk(ctx)
	if err != nil {
		d.logger.Warn("split_now command failed", "cmd_id", cmd.ID, "err", err)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, err.Error(), err.Error())
		return
	}

	select {
	case <-ctx.Done():
		return
	case <-time.After(400 * time.Millisecond):
	}

	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Generating 5-second timeline thumbnails…", "")
	d.SyncDVR(ctx)
	d.logger.Info("split_now command completed", "cmd_id", cmd.ID, "closed_path", closedPath)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, "Live chunk flushed to timeline.", "")
}

func (d *Daemon) reportCommand(ctx context.Context, cmdID string, status cloudstore.CommandStatus, statusDetail, errMsg string) error {
	return d.reportCommandWithResult(ctx, cmdID, status, statusDetail, errMsg, "")
}

func (d *Daemon) reportCommandWithResult(ctx context.Context, cmdID string, status cloudstore.CommandStatus, statusDetail, errMsg, resultJSON string) error {
	body := map[string]any{
		"status":        status,
		"status_detail": statusDetail,
		"error_message": errMsg,
	}
	if resultJSON != "" {
		body["result_json"] = resultJSON
	}
	payload, err := json.Marshal(body)
	if err != nil {
		d.logger.Warn("Failed to marshal command status report", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/commands/"+cmdID+"/result", bytes.NewReader(payload))
	if err != nil {
		d.logger.Warn("Failed to build command status request", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report command status", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected command status report",
			"cmd_id", cmdID,
			"status", status,
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return fmt.Errorf("report command HTTP %d: %s", resp.StatusCode, bodyStr)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) dispatchClip(ctx context.Context, clip cloudstore.Clip) {
	d.mu.Lock()
	if _, running := d.activeClips[clip.ID]; running {
		d.mu.Unlock()
		return
	}
	d.activeClips[clip.ID] = struct{}{}
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeClips, clip.ID)
			d.mu.Unlock()
		}()

		select {
		case d.uploadSem <- struct{}{}:
			defer func() { <-d.uploadSem }()
		case <-ctx.Done():
			return
		}
		d.executeClip(ctx, clip)
	}()
}

type clipClaimResponse struct {
	ClipID    string    `json:"clip_id"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Title     string    `json:"title"`
}

type clipPresignResponse struct {
	DirectUpload bool     `json:"direct_upload"`
	Multipart    bool     `json:"multipart"`
	PutURL       string   `json:"put_url"`
	UploadID     string   `json:"upload_id"`
	BlobKey      string   `json:"blob_key"`
	PartSize     int64    `json:"part_size"`
	PartURLs     []string `json:"part_urls"`
}

func (d *Daemon) executeClip(ctx context.Context, clip cloudstore.Clip) {
	clipID := clip.ID
	claim, err := d.claimClip(ctx, clipID)
	if err != nil {
		d.logger.Warn("Could not claim clip", "clip_id", clipID, "err", err)
		return
	}
	d.logger.Info("Claimed clip extraction", "clip_id", clipID, "start", claim.StartTime, "end", claim.EndTime, "title", claim.Title)

	fail := func(msg string) {
		d.logger.Warn("Clip extraction/upload failed", "clip_id", clipID, "err", msg)
		_ = d.reportClipProgress(ctx, clipID, map[string]any{
			"status":        cloudstore.ClipStatusFailed,
			"status_detail": "Clip failed",
			"error_message": msg,
		})
	}

	if d.dvr == nil {
		fail("DVR manager is not configured on this daemon.")
		return
	}

	_ = d.reportClipProgress(ctx, clipID, map[string]any{
		"status":        cloudstore.ClipStatusExtracting,
		"status_detail": "Stitching & trimming DVR chunks…",
	})

	activePath := ""
	if d.obs != nil {
		activePath = d.obs.Status().CurrentRecordPath
	}
	res, err := d.dvr.ExtractRange(ctx, activePath, claim.StartTime, claim.EndTime, claim.ClipID)
	if err != nil {
		fail(fmt.Sprintf("Failed to extract clip: %v", err))
		return
	}

	_ = d.reportClipProgress(ctx, clipID, map[string]any{
		"status":         cloudstore.ClipStatusUploading,
		"status_detail":  "Preparing cloud upload…",
		"bytes_uploaded": 0,
		"size_bytes":     res.SizeBytes,
		"duration_sec":   res.DurationSec,
	})

	presign, err := d.presignClip(ctx, clipID, res.SizeBytes)
	if err != nil {
		fail(fmt.Sprintf("Failed to prepare clip upload: %v", err))
		return
	}

	reportUpload := func(uploaded, total int64) {
		_ = d.reportClipProgress(ctx, clipID, map[string]any{
			"status":         cloudstore.ClipStatusUploading,
			"status_detail":  "Uploading clip to cloud…",
			"bytes_uploaded": uploaded,
			"size_bytes":     total,
			"duration_sec":   res.DurationSec,
		})
	}

	var videoBlobKey string
	switch {
	case !presign.DirectUpload:
		videoBlobKey, err = d.putClipToServer(ctx, clipID, res.Path, res.SizeBytes, reportUpload)
	case !presign.Multipart:
		if presign.PutURL == "" {
			err = errors.New("clip presign response missing put_url")
			break
		}
		err = d.putFileDirect(ctx, presign.PutURL, "video/mp4", res.Path, reportUpload)
		videoBlobKey = presign.BlobKey
	default:
		err = d.uploadClipMultipart(ctx, clipID, res.Path, res.SizeBytes, presign, reportUpload)
		videoBlobKey = presign.BlobKey
	}
	if err != nil {
		fail(fmt.Sprintf("Failed to upload clip: %v", err))
		return
	}

	_ = d.reportClipProgress(ctx, clipID, map[string]any{
		"status":         cloudstore.ClipStatusReady,
		"status_detail":  "Ready to preview & download",
		"video_blob_key": videoBlobKey,
		"size_bytes":     res.SizeBytes,
		"bytes_uploaded": res.SizeBytes,
		"duration_sec":   res.DurationSec,
	})
	d.logger.Info("Clip ready", "clip_id", clipID, "size_bytes", res.SizeBytes, "duration_sec", res.DurationSec, "chunks", res.ChunkCount)
}

func (d *Daemon) uploadClipMultipart(
	ctx context.Context,
	clipID, filePath string,
	totalSize int64,
	presign clipPresignResponse,
	onProgress func(uploaded, total int64),
) error {
	abort := func() {
		if presign.UploadID == "" || presign.BlobKey == "" {
			return
		}
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := d.abortClipMultipart(abortCtx, clipID, presign.UploadID, presign.BlobKey); err != nil {
			d.logger.Warn("Failed to abort clip multipart upload", "clip_id", clipID, "upload_id", presign.UploadID, "err", err)
		}
	}

	if presign.UploadID == "" || presign.BlobKey == "" || presign.PartSize <= 0 || len(presign.PartURLs) == 0 {
		abort()
		return errors.New("invalid multipart presign response")
	}

	f, err := os.Open(filePath)
	if err != nil {
		abort()
		return err
	}
	defer f.Close()

	parts := make([]cloudstore.CompletedPart, 0, len(presign.PartURLs))
	var completedBytes int64
	for i, partURL := range presign.PartURLs {
		offset := int64(i) * presign.PartSize
		if offset >= totalSize {
			break
		}
		partLen := presign.PartSize
		if offset+partLen > totalSize {
			partLen = totalSize - offset
		}
		partNumber := i + 1

		etag, partErr := d.uploadPartWithRetry(ctx, f, partURL, offset, partLen, completedBytes, totalSize, onProgress)
		if partErr != nil {
			abort()
			return fmt.Errorf("upload part %d: %w", partNumber, partErr)
		}
		completedBytes += partLen
		parts = append(parts, cloudstore.CompletedPart{
			PartNumber: partNumber,
			ETag:       etag,
		})
	}
	if completedBytes != totalSize {
		abort()
		return fmt.Errorf("multipart presign covered %d of %d bytes", completedBytes, totalSize)
	}
	if err := d.completeClipMultipart(ctx, clipID, presign.UploadID, presign.BlobKey, parts); err != nil {
		return fmt.Errorf("complete multipart upload: %w", err)
	}
	return nil
}

func (d *Daemon) uploadPartWithRetry(
	ctx context.Context,
	f *os.File,
	partURL string,
	offset, partLen, baseUploaded, totalSize int64,
	onProgress func(uploaded, total int64),
) (string, error) {
	var lastErr error
	for attempt := 0; attempt < multipartPartMaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		sr := io.NewSectionReader(f, offset, partLen)
		var body io.Reader = sr
		if onProgress != nil {
			body = &progressReader{
				r:          sr,
				total:      partLen,
				lastReport: time.Now(),
				onProgress: func(partSent, _ int64) {
					onProgress(baseUploaded+partSent, totalSize)
				},
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, body)
		if err != nil {
			return "", err
		}
		req.ContentLength = partLen
		req.Header.Set("Content-Type", "video/mp4")

		resp, err := d.uploadHTTP.Do(req)
		if err != nil {
			lastErr = err
		} else {
			etag := strings.TrimSpace(resp.Header.Get("ETag"))
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if etag != "" {
					return etag, nil
				}
				lastErr = errors.New("part upload response missing ETag header")
			} else if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
				lastErr = fmt.Errorf("part upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
			} else {
				return "", fmt.Errorf("part upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
			}
		}

		if attempt < multipartPartMaxAttempts-1 {
			backoff := d.multipartRetryBackoff * time.Duration(attempt+1)
			if backoff > 0 {
				t := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					t.Stop()
					return "", ctx.Err()
				case <-t.C:
				}
			}
		}
	}
	return "", lastErr
}

func (d *Daemon) claimClip(ctx context.Context, clipID string) (clipClaimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/claim", nil)
	if err != nil {
		return clipClaimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	resp, err := d.http.Do(req)
	if err != nil {
		return clipClaimResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return clipClaimResponse{}, fmt.Errorf("claim clip HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out clipClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return clipClaimResponse{}, err
	}
	return out, nil
}

func (d *Daemon) presignClip(ctx context.Context, clipID string, sizeBytes int64) (clipPresignResponse, error) {
	payload, err := json.Marshal(map[string]any{"size_bytes": sizeBytes})
	if err != nil {
		return clipPresignResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/presign", bytes.NewReader(payload))
	if err != nil {
		return clipPresignResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return clipPresignResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return clipPresignResponse{}, fmt.Errorf("clip presign HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out clipPresignResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return clipPresignResponse{}, err
	}
	return out, nil
}

func (d *Daemon) putClipToServer(ctx context.Context, clipID, filePath string, totalSize int64, onProgress func(uploaded, total int64)) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var body io.Reader = f
	if onProgress != nil {
		body = &progressReader{
			r:          f,
			total:      totalSize,
			lastReport: time.Now(),
			onProgress: onProgress,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/blob", body)
	if err != nil {
		return "", err
	}
	req.ContentLength = totalSize
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "video/mp4")

	resp, err := d.uploadHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("clip blob HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		VideoBlobKey string `json:"video_blob_key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode clip blob response: %w", err)
	}
	return out.VideoBlobKey, nil
}

func (d *Daemon) completeClipMultipart(ctx context.Context, clipID, uploadID, blobKey string, parts []cloudstore.CompletedPart) error {
	payload, err := json.Marshal(map[string]any{
		"upload_id": uploadID,
		"blob_key":  blobKey,
		"parts":     parts,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/complete-multipart", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("complete multipart HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) abortClipMultipart(ctx context.Context, clipID, uploadID, blobKey string) error {
	payload, err := json.Marshal(map[string]any{
		"upload_id": uploadID,
		"blob_key":  blobKey,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/abort-multipart", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("abort multipart HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) reportClipProgress(ctx context.Context, clipID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Failed to marshal clip progress payload", "clip_id", clipID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/progress", bytes.NewReader(raw))
	if err != nil {
		d.logger.Warn("Failed to build clip progress request", "clip_id", clipID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report clip progress", "clip_id", clipID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected clip progress report",
			"clip_id", clipID,
			"status", payload["status"],
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return fmt.Errorf("report clip progress HTTP %d: %s", resp.StatusCode, bodyStr)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) dispatchJob(ctx context.Context, job cloudstore.Job) {
	d.mu.Lock()
	if _, running := d.activeJobs[job.ID]; running {
		d.mu.Unlock()
		return
	}
	d.activeJobs[job.ID] = struct{}{}
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeJobs, job.ID)
			d.mu.Unlock()
		}()

		select {
		case d.uploadSem <- struct{}{}:
			defer func() { <-d.uploadSem }()
		case <-ctx.Done():
			return
		}
		d.executeJob(ctx, job)
	}()
}

type claimResponse struct {
	JobID       string `json:"job_id"`
	ClipID      string `json:"clip_id"`
	Title       string `json:"title"`
	AccessToken string `json:"access_token"`
}

func (d *Daemon) executeJob(ctx context.Context, job cloudstore.Job) {
	jobID := job.ID
	claim, err := d.claimJob(ctx, jobID)
	if err != nil {
		d.logger.Warn("Could not claim job", "job_id", jobID, "err", err)
		return
	}
	d.logger.Info("Claimed upload job", "job_id", jobID, "clip_id", claim.ClipID, "title", claim.Title)

	fail := func(code, msg string) {
		d.logger.Warn("Upload job failed on daemon", "job_id", jobID, "clip_id", claim.ClipID, "code", code, "err", msg)
		_ = d.reportProgress(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload failed",
			"error_code":    code,
			"error_message": msg,
		})
	}

	clipPath := ""
	if d.dvr != nil {
		clipPath = d.dvr.ClipPath(claim.ClipID)
	}
	info, err := os.Stat(clipPath)
	if clipPath == "" || err != nil || info.IsDir() || info.Size() <= 0 {
		d.logger.Warn("Extracted clip file missing for upload job", "job_id", jobID, "clip_id", claim.ClipID, "path", clipPath, "err", err)
		fail("missing_file", "The extracted clip file is no longer on the cab PC.")
		return
	}

	durSec := job.DurationSec
	detail := "Uploading directly from cab PC to YouTube…"
	d.logger.Info("Starting direct YouTube upload",
		"job_id", jobID,
		"clip_id", claim.ClipID,
		"path", clipPath,
		"size_bytes", info.Size(),
		"duration_sec", durSec,
	)
	_ = d.reportProgress(ctx, jobID, map[string]any{
		"status":         cloudstore.JobStatusUploading,
		"status_detail":  detail,
		"bytes_uploaded": 0,
		"bytes_total":    info.Size(),
		"duration_sec":   durSec,
	})

	uploadStart := time.Now()
	lastReport := time.Now()
	videoID, err := d.uploader.Upload(ctx, youtube.UploadRequest{
		AccessToken: claim.AccessToken,
		FilePath:    clipPath,
		Title:       claim.Title,
		Description: "Exported from Stream Cab DVR.",
		CategoryID:  "20",
		Privacy:     "unlisted",
		OnProgress: func(uploaded, total int64) {
			if uploaded == total || time.Since(lastReport) >= progressReportInterval {
				lastReport = time.Now()
				_ = d.reportProgress(ctx, jobID, map[string]any{
					"status":         cloudstore.JobStatusUploading,
					"status_detail":  detail,
					"bytes_uploaded": uploaded,
					"bytes_total":    total,
					"duration_sec":   durSec,
				})
			}
		},
	})
	if err != nil {
		var apiErr *youtube.APIError
		if errors.As(err, &apiErr) {
			code := apiErr.Reason
			if code == "" {
				code = fmt.Sprintf("http_%d", apiErr.HTTPStatus)
			}
			fail(code, apiErr.Error())
			return
		}
		fail("upload_failed", err.Error())
		return
	}

	_ = d.reportProgress(ctx, jobID, map[string]any{
		"status":           cloudstore.JobStatusDone,
		"status_detail":    "Uploaded as unlisted",
		"bytes_uploaded":   info.Size(),
		"bytes_total":      info.Size(),
		"duration_sec":     durSec,
		"youtube_video_id": videoID,
	})
	d.logger.Info("Direct YouTube upload completed",
		"job_id", jobID,
		"clip_id", claim.ClipID,
		"video_id", videoID,
		"size_bytes", info.Size(),
		"duration_ms", time.Since(uploadStart).Milliseconds(),
	)
}

func (d *Daemon) claimJob(ctx context.Context, jobID string) (claimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/jobs/"+jobID+"/claim", nil)
	if err != nil {
		return claimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	resp, err := d.http.Do(req)
	if err != nil {
		return claimResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return claimResponse{}, fmt.Errorf("claim HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out claimResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return claimResponse{}, err
	}
	return out, nil
}

func (d *Daemon) reportProgress(ctx context.Context, jobID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Failed to marshal job progress payload", "job_id", jobID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/jobs/"+jobID+"/progress", bytes.NewReader(raw))
	if err != nil {
		d.logger.Warn("Failed to build job progress request", "job_id", jobID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report job progress", "job_id", jobID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected job progress report",
			"job_id", jobID,
			"status", payload["status"],
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return fmt.Errorf("report progress HTTP %d: %s", resp.StatusCode, bodyStr)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}
