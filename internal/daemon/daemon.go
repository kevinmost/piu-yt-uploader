package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

const (
	defaultReleaseRepo         = "kevinmost/stream-cab"
	defaultUpdateRetryCooldown = 5 * time.Minute
)

// OBSController abstracts the local OBS WebSocket client for testing.
type OBSController interface {
	Status() obs.Status
	SaveReplayBuffer(ctx context.Context) (string, error)
}

// Config configures the outbound Windows Cab Daemon.
type Config struct {
	ServerURL           string
	CabToken            string
	DaemonVersion       string
	ReleaseRepo         string
	UploadWorkers       int
	HTTPClient          *http.Client
	Logger              *slog.Logger
	ApplyUpdate         func(ctx context.Context, repo, targetTag string) error
	OnUpdated           func(targetTag string)
	UpdateRetryCooldown time.Duration
}

// Daemon runs on the Windows OBS PC, communicating exclusively outbound via HTTPS to Cloud Run.
// It holds zero Google OAuth secrets or player refresh tokens.
type Daemon struct {
	cfg      Config
	obs      OBSController
	library  *media.Library
	trimmer  *media.Trimmer
	uploader *youtube.Uploader
	http     *http.Client
	logger   *slog.Logger

	mu                sync.Mutex
	syncedIDs         map[string]struct{}
	activeJobs        map[string]struct{}
	activeCmds        map[string]struct{}
	updating          bool
	nextUpdateAttempt time.Time
	uploadSem         chan struct{}
	syncTrigger       chan struct{}
}

// New constructs an outbound Cab Daemon.
func New(cfg Config, obsCtrl OBSController, lib *media.Library, trimmer *media.Trimmer, uploader *youtube.Uploader) *Daemon {
	if cfg.UploadWorkers < 1 {
		cfg.UploadWorkers = 2
	}
	if strings.TrimSpace(cfg.ReleaseRepo) == "" {
		cfg.ReleaseRepo = defaultReleaseRepo
	}
	if cfg.UpdateRetryCooldown <= 0 {
		cfg.UpdateRetryCooldown = defaultUpdateRetryCooldown
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")

	return &Daemon{
		cfg:         cfg,
		obs:         obsCtrl,
		library:     lib,
		trimmer:     trimmer,
		uploader:    uploader,
		http:        client,
		logger:      logger,
		syncedIDs:   make(map[string]struct{}),
		activeJobs:  make(map[string]struct{}),
		activeCmds:  make(map[string]struct{}),
		uploadSem:   make(chan struct{}, cfg.UploadWorkers),
		syncTrigger: make(chan struct{}, 1),
	}
}

// NotifyLocalReplayChanged wakes up the replay sync loop immediately (e.g., when OBS fires ReplayBufferSaved).
func (d *Daemon) NotifyLocalReplayChanged() {
	select {
	case d.syncTrigger <- struct{}{}:
	default:
	}
}

// Run starts the replay sync loop and adaptive heartbeat/command/upload loop until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) {
	if d.trimmer != nil {
		d.trimmer.CleanupStaleTempFiles()
	}

	// Background replay folder syncer (runs on startup, on OBS save events, and every 60s).
	go d.syncLoop(ctx)

	// Periodic cache pruning for local thumbnails/timelapses.
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.library.PruneCaches()
			}
		}
	}()

	// Adaptive heartbeat loop.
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

func (d *Daemon) syncLoop(ctx context.Context) {
	// Initial sync right after startup.
	d.SyncReplays(ctx)

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.syncTrigger:
			// Brief settle wait so Windows finishes flushing OBS's replay buffer file.
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			d.SyncReplays(ctx)
		case <-ticker.C:
			d.SyncReplays(ctx)
		}
	}
}

// SyncReplays scans the OBS replay directory and uploads metadata + end-of-clip thumbnail +
// 5-minute time-lapse MP4 for any replays not yet synced to Cloud Run.
func (d *Daemon) SyncReplays(ctx context.Context) {
	dir := d.library.Dir()
	if dir == "" {
		d.logger.Debug("Skipping replay sync: replay directory not yet configured or detected from OBS")
		return
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		d.logger.Debug("Skipping replay sync: replay directory does not exist yet", "dir", dir)
		return
	}
	replays, err := d.library.List(ctx)
	if err != nil {
		d.logger.Warn("Failed to scan replay directory", "dir", dir, "err", err)
		return
	}
	for _, r := range replays {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		_, already := d.syncedIDs[r.ID]
		d.mu.Unlock()
		if already {
			continue
		}
		if err := d.syncSingleReplay(ctx, r); err != nil {
			d.logger.Warn("Failed to sync replay preview to server", "replay_id", r.ID, "file", r.Filename, "err", err)
			continue
		}
		d.mu.Lock()
		d.syncedIDs[r.ID] = struct{}{}
		d.mu.Unlock()
		d.logger.Info("Synced replay metadata & 5-min time-lapse",
			"replay_id", r.ID,
			"file", r.Filename,
			"size_bytes", r.SizeBytes,
			"duration_sec", r.DurationSec,
		)
	}
}

type presignRequest struct {
	HasThumb     bool `json:"has_thumb"`
	HasTimelapse bool `json:"has_timelapse"`
}

type presignResponse struct {
	DirectUpload     bool   `json:"direct_upload"`
	ThumbPutURL      string `json:"thumb_put_url"`
	ThumbBlobKey     string `json:"thumb_blob_key"`
	TimelapsePutURL  string `json:"timelapse_put_url"`
	TimelapseBlobKey string `json:"timelapse_blob_key"`
}

type completeReplayRequest struct {
	Meta           cloudstore.ReplayMeta `json:"meta"`
	ThumbBlobKey   string                `json:"thumb_blob_key,omitempty"`
	PreviewBlobKey string                `json:"preview_blob_key,omitempty"`
}

func (d *Daemon) syncSingleReplay(ctx context.Context, r media.Replay) error {
	return d.syncSingleReplayWithProgress(ctx, r, nil)
}

func (d *Daemon) syncSingleReplayWithProgress(ctx context.Context, r media.Replay, onProgress func(string)) error {
	emit := func(msg string) {
		if onProgress != nil {
			onProgress(msg)
		}
	}

	var thumbPath, timelapsePath string
	emit("Generating thumbnail…")
	if p, err := d.library.EnsureThumbnail(ctx, r); err == nil {
		thumbPath = p
	} else {
		d.logger.Warn("Thumbnail generation failed; syncing replay without thumbnail", "replay_id", r.ID, "file", r.Filename, "err", err)
	}
	emit("Generating 5-min time-lapse preview…")
	if p, err := d.library.EnsureTimelapse(ctx, r); err == nil {
		timelapsePath = p
	} else {
		d.logger.Warn("5-min time-lapse generation failed; syncing replay without time-lapse", "replay_id", r.ID, "file", r.Filename, "err", err)
	}

	meta := cloudstore.ReplayMeta{
		ID:          r.ID,
		Filename:    r.Filename,
		SizeBytes:   r.SizeBytes,
		DurationSec: r.DurationSec,
		RecordedAt:  r.RecordedAt,
	}

	emit("Uploading preview to cloud…")
	presign, fallback, err := d.requestReplayPresign(ctx, r.ID, thumbPath != "", timelapsePath != "")
	if err != nil {
		return err
	}
	if fallback {
		return d.syncSingleReplayMultipart(ctx, r.ID, meta, thumbPath, timelapsePath)
	}
	return d.syncSingleReplayDirect(ctx, r.ID, meta, thumbPath, timelapsePath, presign)
}

func (d *Daemon) requestReplayPresign(ctx context.Context, replayID string, hasThumb, hasTimelapse bool) (presignResponse, bool, error) {
	payload, err := json.Marshal(presignRequest{
		HasThumb:     hasThumb,
		HasTimelapse: hasTimelapse,
	})
	if err != nil {
		return presignResponse{}, false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/replays/"+replayID+"/presign", bytes.NewReader(payload))
	if err != nil {
		return presignResponse{}, false, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return presignResponse{}, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return presignResponse{}, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return presignResponse{}, false, fmt.Errorf("presign HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var out presignResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return presignResponse{}, false, fmt.Errorf("decode presign response: %w", err)
	}
	if !out.DirectUpload {
		return out, true, nil
	}
	return out, false, nil
}

func (d *Daemon) syncSingleReplayDirect(ctx context.Context, replayID string, meta cloudstore.ReplayMeta, thumbPath, timelapsePath string, presign presignResponse) error {
	var uploadedThumbKey, uploadedTimelapseKey string
	if thumbPath != "" && presign.ThumbPutURL != "" {
		if err := d.putFileDirect(ctx, presign.ThumbPutURL, "image/jpeg", thumbPath); err != nil {
			return fmt.Errorf("upload thumbnail: %w", err)
		}
		uploadedThumbKey = presign.ThumbBlobKey
	}
	if timelapsePath != "" && presign.TimelapsePutURL != "" {
		if err := d.putFileDirect(ctx, presign.TimelapsePutURL, "video/mp4", timelapsePath); err != nil {
			return fmt.Errorf("upload timelapse: %w", err)
		}
		uploadedTimelapseKey = presign.TimelapseBlobKey
	}

	payload, err := json.Marshal(completeReplayRequest{
		Meta:           meta,
		ThumbBlobKey:   uploadedThumbKey,
		PreviewBlobKey: uploadedTimelapseKey,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/replays/"+replayID, bytes.NewReader(payload))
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
		return fmt.Errorf("server HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) putFileDirect(ctx context.Context, putURL, contentType, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, f)
	if err != nil {
		return err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", contentType)

	resp, err := d.http.Do(req)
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

func (d *Daemon) syncSingleReplayMultipart(ctx context.Context, replayID string, meta cloudstore.ReplayMeta, thumbPath, timelapsePath string) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := mw.WriteField("meta", string(metaBytes)); err != nil {
		return err
	}
	if thumbPath != "" {
		if err := addMultipartFile(mw, "thumb", filepath.Base(thumbPath), thumbPath); err != nil {
			return err
		}
	}
	if timelapsePath != "" {
		if err := addMultipartFile(mw, "timelapse", filepath.Base(timelapsePath), timelapsePath); err != nil {
			return err
		}
	}
	if err := mw.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/replays/"+replayID, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("server HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

type heartbeatResponse struct {
	CabID           string               `json:"cab_id"`
	CabName         string               `json:"cab_name"`
	NextPollSec     int                  `json:"next_poll_sec"`
	ServerVersion   string               `json:"server_version"`
	DesiredVersion  string               `json:"desired_version"`
	ReleaseRepo     string               `json:"release_repo"`
	PendingJobs     []cloudstore.Job     `json:"pending_jobs"`
	PendingCommands []cloudstore.Command `json:"pending_commands"`
}

// PollOnce sends one heartbeat to Cloud Run and dispatches any pending commands or upload jobs.
func (d *Daemon) PollOnce(ctx context.Context) (time.Duration, error) {
	obsSt := d.obs.Status()
	payload, err := json.Marshal(map[string]any{
		"obs_connected":        obsSt.Connected,
		"replay_buffer_active": obsSt.ReplayBufferActive,
		"obs_version":          obsSt.OBSVersion,
		"daemon_version":       d.cfg.DaemonVersion,
	})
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
	if len(d.activeJobs) > 0 || len(d.activeCmds) > 0 {
		activeJobs := len(d.activeJobs)
		activeCmds := len(d.activeCmds)
		d.mu.Unlock()
		d.logger.Info("Deferring daemon version sync until active jobs/commands finish",
			"current_version", d.cfg.DaemonVersion,
			"target_version", targetTag,
			"active_jobs", activeJobs,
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
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "Triggering OBS SaveReplayBuffer…", "", "")
	if cmd.Type != "save_replay" {
		d.logger.Warn("Unsupported command type received", "cmd_id", cmd.ID, "type", cmd.Type, "requested_by", cmd.RequestedBy)
		errMsg := "Unsupported command type: " + cmd.Type
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, errMsg, "", errMsg)
		return
	}

	d.logger.Info("Executing authorized save_replay command", "cmd_id", cmd.ID, "requested_by", cmd.RequestedBy)
	savedPath, err := d.obs.SaveReplayBuffer(ctx)
	if err != nil {
		d.logger.Warn("save_replay command failed", "cmd_id", cmd.ID, "err", err)
		_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, err.Error(), "", err.Error())
		return
	}

	savedBase := filepath.Base(savedPath)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, fmt.Sprintf("OBS saved %s — scanning replay folder…", savedBase), "", "")

	// Ensure directory is known, settle file flush, and sync the newly saved replay immediately.
	if dir := filepath.Dir(savedPath); dir != "" && dir != "." {
		d.library.SetDetectedDir(dir)
	}
	time.Sleep(400 * time.Millisecond)

	var (
		matchedID string
		syncErr   error
	)
	replays, listErr := d.library.List(ctx)
	if listErr != nil {
		d.logger.Warn("Failed to scan replay directory after save_replay", "cmd_id", cmd.ID, "saved_path", savedPath, "err", listErr)
	} else {
		for _, r := range replays {
			if strings.EqualFold(filepath.Clean(r.Path), filepath.Clean(savedPath)) {
				matchedID = r.ID
				syncErr = d.syncSingleReplayWithProgress(ctx, r, func(detail string) {
					_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, detail, "", "")
				})
				if syncErr != nil {
					d.logger.Warn("Failed to sync newly saved replay immediately", "cmd_id", cmd.ID, "replay_id", r.ID, "file", r.Filename, "err", syncErr)
				} else {
					d.mu.Lock()
					d.syncedIDs[r.ID] = struct{}{}
					d.mu.Unlock()
				}
				break
			}
		}
		if matchedID == "" {
			d.logger.Warn("Saved replay file not found during post-save scan", "cmd_id", cmd.ID, "saved_path", savedPath)
		}
	}

	var doneDetail string
	switch {
	case matchedID != "" && syncErr == nil:
		doneDetail = fmt.Sprintf("Replay saved & synced (%s).", savedBase)
	case matchedID != "" && syncErr != nil:
		doneDetail = fmt.Sprintf("OBS saved %s, but preview upload failed (will retry): %v", savedBase, syncErr)
	default:
		doneDetail = fmt.Sprintf("OBS saved %s — waiting for background scan.", savedBase)
	}
	d.logger.Info("save_replay command completed", "cmd_id", cmd.ID, "replay_id", matchedID, "saved_path", savedPath)
	_ = d.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, doneDetail, matchedID, "")
}

func (d *Daemon) reportCommand(ctx context.Context, cmdID string, status cloudstore.CommandStatus, statusDetail, replayID, errMsg string) error {
	payload, err := json.Marshal(map[string]any{
		"status":           status,
		"status_detail":    statusDetail,
		"result_replay_id": replayID,
		"error_message":    errMsg,
	})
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
		d.executeJob(ctx, job.ID)
	}()
}

type claimResponse struct {
	JobID       string `json:"job_id"`
	ReplayID    string `json:"replay_id"`
	Title       string `json:"title"`
	AccessToken string `json:"access_token"`
}

func (d *Daemon) executeJob(ctx context.Context, jobID string) {
	claim, err := d.claimJob(ctx, jobID)
	if err != nil {
		d.logger.Warn("Could not claim job", "job_id", jobID, "err", err)
		return
	}
	d.logger.Info("Claimed upload job", "job_id", jobID, "replay_id", claim.ReplayID, "title", claim.Title)

	fail := func(code, msg string) {
		d.logger.Warn("Upload job failed on daemon", "job_id", jobID, "replay_id", claim.ReplayID, "code", code, "err", msg)
		_ = d.reportProgress(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload failed",
			"error_code":    code,
			"error_message": msg,
		})
	}

	replay, err := d.library.Resolve(ctx, claim.ReplayID)
	if err != nil {
		d.logger.Warn("Failed to resolve replay for upload job", "job_id", jobID, "replay_id", claim.ReplayID, "err", err)
		fail("missing_file", "The OBS replay file is no longer on the cab PC.")
		return
	}

	// Step 1: Optional lossless start-trim to 14:55 (never modifies original OBS file).
	uploadPath := replay.Path
	trimmed := false
	durSec := replay.DurationSec
	if d.trimmer != nil {
		_ = d.reportProgress(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusTrimming,
			"status_detail": "Checking duration & trimming start if needed…",
		})
		prep, prepErr := d.trimmer.Prepare(ctx, replay.Path, jobID)
		if prepErr != nil {
			fail("trim_failed", fmt.Sprintf("Failed to trim replay: %v", prepErr))
			return
		}
		uploadPath = prep.UploadPath
		trimmed = prep.Trimmed
		if prep.DurationSec > 0 {
			durSec = prep.DurationSec
		}
		if prep.CleanupPath != "" {
			defer func() {
				if rmErr := os.Remove(prep.CleanupPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					d.logger.Warn("Failed to remove temporary trimmed file", "job_id", jobID, "path", prep.CleanupPath, "err", rmErr)
				}
			}()
		}
	}

	info, err := os.Stat(uploadPath)
	if err != nil {
		d.logger.Warn("Failed to stat video file before upload", "job_id", jobID, "replay_id", claim.ReplayID, "path", uploadPath, "err", err)
		fail("missing_file", "Could not read video file on cab PC.")
		return
	}

	detail := "Uploading directly from cab PC to YouTube…"
	if trimmed {
		detail = "Trimmed start to fit under 15:00 · uploading directly to YouTube…"
	}
	d.logger.Info("Starting direct YouTube upload",
		"job_id", jobID,
		"replay_id", claim.ReplayID,
		"file", replay.Filename,
		"size_bytes", info.Size(),
		"trimmed", trimmed,
		"duration_sec", durSec,
	)
	_ = d.reportProgress(ctx, jobID, map[string]any{
		"status":         cloudstore.JobStatusUploading,
		"status_detail":  detail,
		"bytes_uploaded": 0,
		"bytes_total":    info.Size(),
		"trimmed":        trimmed,
		"duration_sec":   durSec,
	})

	uploadStart := time.Now()
	lastReport := time.Time{}
	videoID, err := d.uploader.Upload(ctx, youtube.UploadRequest{
		AccessToken: claim.AccessToken,
		FilePath:    uploadPath,
		Title:       claim.Title,
		Description: "Exported from Stream Cab OBS replay buffer.",
		CategoryID:  "20",
		Privacy:     "unlisted",
		OnProgress: func(uploaded, total int64) {
			if uploaded == total || time.Since(lastReport) >= 1500*time.Millisecond {
				lastReport = time.Now()
				_ = d.reportProgress(ctx, jobID, map[string]any{
					"status":         cloudstore.JobStatusUploading,
					"status_detail":  detail,
					"bytes_uploaded": uploaded,
					"bytes_total":    total,
					"trimmed":        trimmed,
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
		"trimmed":          trimmed,
		"duration_sec":     durSec,
		"youtube_video_id": videoID,
	})
	d.logger.Info("Direct YouTube upload completed",
		"job_id", jobID,
		"replay_id", claim.ReplayID,
		"video_id", videoID,
		"size_bytes", info.Size(),
		"trimmed", trimmed,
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

func addMultipartFile(mw *multipart.Writer, fieldName, fileName, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	part, err := mw.CreateFormFile(fieldName, fileName)
	if err != nil {
		return err
	}
	_, err = io.Copy(part, f)
	return err
}
