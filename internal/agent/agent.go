package agent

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

	"github.com/kevinmost/piu-yt-uploader/internal/cloudstore"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/obs"
	"github.com/kevinmost/piu-yt-uploader/internal/updater"
	"github.com/kevinmost/piu-yt-uploader/internal/youtube"
)

const (
	defaultReleaseRepo         = "kevinmost/piu-yt-uploader"
	defaultUpdateRetryCooldown = 5 * time.Minute
)

// OBSController abstracts the local OBS WebSocket client for testing.
type OBSController interface {
	Status() obs.Status
	SaveReplayBuffer(ctx context.Context) (string, error)
}

// Config configures the outbound Windows Cab Agent.
type Config struct {
	ServerURL           string
	CabToken            string
	AgentVersion        string
	ReleaseRepo         string
	UploadWorkers       int
	HTTPClient          *http.Client
	Logger              *slog.Logger
	ApplyUpdate         func(ctx context.Context, repo, targetTag string) error
	OnUpdated           func(targetTag string)
	UpdateRetryCooldown time.Duration
}

// Agent runs on the Windows OBS PC, communicating exclusively outbound via HTTPS to Cloud Run.
// It holds zero Google OAuth secrets or player refresh tokens.
type Agent struct {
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

// New constructs an outbound Cab Agent.
func New(cfg Config, obsCtrl OBSController, lib *media.Library, trimmer *media.Trimmer, uploader *youtube.Uploader) *Agent {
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

	return &Agent{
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
func (a *Agent) NotifyLocalReplayChanged() {
	select {
	case a.syncTrigger <- struct{}{}:
	default:
	}
}

// Run starts the replay sync loop and adaptive heartbeat/command/upload loop until ctx is canceled.
func (a *Agent) Run(ctx context.Context) {
	if a.trimmer != nil {
		a.trimmer.CleanupStaleTempFiles()
	}

	// Background replay folder syncer (runs on startup, on OBS save events, and every 60s).
	go a.syncLoop(ctx)

	// Periodic cache pruning for local thumbnails/timelapses.
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.library.PruneCaches()
			}
		}
	}()

	// Adaptive heartbeat loop.
	pollEvery := 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		next, err := a.PollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			a.logger.Warn("Heartbeat failed", "err", err)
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

func (a *Agent) syncLoop(ctx context.Context) {
	// Initial sync right after startup.
	a.SyncReplays(ctx)

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.syncTrigger:
			// Brief settle wait so Windows finishes flushing OBS's replay buffer file.
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			a.SyncReplays(ctx)
		case <-ticker.C:
			a.SyncReplays(ctx)
		}
	}
}

// SyncReplays scans the OBS replay directory and uploads metadata + end-of-clip thumbnail +
// 5-minute time-lapse MP4 for any replays not yet synced to Cloud Run.
func (a *Agent) SyncReplays(ctx context.Context) {
	dir := a.library.Dir()
	if dir == "" {
		a.logger.Debug("Skipping replay sync: replay directory not yet configured or detected from OBS")
		return
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		a.logger.Debug("Skipping replay sync: replay directory does not exist yet", "dir", dir)
		return
	}
	replays, err := a.library.List(ctx)
	if err != nil {
		a.logger.Warn("Failed to scan replay directory", "dir", dir, "err", err)
		return
	}
	for _, r := range replays {
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		_, already := a.syncedIDs[r.ID]
		a.mu.Unlock()
		if already {
			continue
		}
		if err := a.syncSingleReplay(ctx, r); err != nil {
			a.logger.Warn("Failed to sync replay preview to server", "replay_id", r.ID, "file", r.Filename, "err", err)
			continue
		}
		a.mu.Lock()
		a.syncedIDs[r.ID] = struct{}{}
		a.mu.Unlock()
		a.logger.Info("Synced replay metadata & 5-min time-lapse",
			"replay_id", r.ID,
			"file", r.Filename,
			"size_bytes", r.SizeBytes,
			"duration_sec", r.DurationSec,
		)
	}
}

func (a *Agent) syncSingleReplay(ctx context.Context, r media.Replay) error {
	var thumbPath, timelapsePath string
	if p, err := a.library.EnsureThumbnail(ctx, r); err == nil {
		thumbPath = p
	} else {
		a.logger.Warn("Thumbnail generation failed; syncing replay without thumbnail", "replay_id", r.ID, "file", r.Filename, "err", err)
	}
	if p, err := a.library.EnsureTimelapse(ctx, r); err == nil {
		timelapsePath = p
	} else {
		a.logger.Warn("5-min time-lapse generation failed; syncing replay without time-lapse", "replay_id", r.ID, "file", r.Filename, "err", err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaBytes, err := json.Marshal(cloudstore.ReplayMeta{
		ID:          r.ID,
		Filename:    r.Filename,
		SizeBytes:   r.SizeBytes,
		DurationSec: r.DurationSec,
		RecordedAt:  r.RecordedAt,
	})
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

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/agent/v1/replays/"+r.ID, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.CabToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := a.http.Do(req)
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
func (a *Agent) PollOnce(ctx context.Context) (time.Duration, error) {
	obsSt := a.obs.Status()
	payload, err := json.Marshal(map[string]any{
		"obs_connected":        obsSt.Connected,
		"replay_buffer_active": obsSt.ReplayBufferActive,
		"obs_version":          obsSt.OBSVersion,
		"agent_version":        a.cfg.AgentVersion,
	})
	if err != nil {
		return 0, fmt.Errorf("marshal heartbeat: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/agent/v1/heartbeat", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.http.Do(req)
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

	versionMismatch := a.cfg.ApplyUpdate != nil && updater.IsValidTag(hb.DesiredVersion) && hb.DesiredVersion != a.cfg.AgentVersion
	if versionMismatch {
		a.maybeStartUpdate(ctx, hb.DesiredVersion, hb.ReleaseRepo)
	}

	a.mu.Lock()
	updating := a.updating
	a.mu.Unlock()

	if !updating && !versionMismatch {
		for _, cmd := range hb.PendingCommands {
			a.dispatchCommand(ctx, cmd)
		}
		for _, job := range hb.PendingJobs {
			a.dispatchJob(ctx, job)
		}
	}

	sec := hb.NextPollSec
	if sec < 1 {
		sec = 10
	}
	return time.Duration(sec) * time.Second, nil
}

func (a *Agent) maybeStartUpdate(ctx context.Context, targetTag, releaseRepo string) {
	a.mu.Lock()
	if a.updating {
		a.mu.Unlock()
		return
	}
	now := time.Now()
	if !a.nextUpdateAttempt.IsZero() && now.Before(a.nextUpdateAttempt) {
		a.mu.Unlock()
		return
	}
	if len(a.activeJobs) > 0 || len(a.activeCmds) > 0 {
		activeJobs := len(a.activeJobs)
		activeCmds := len(a.activeCmds)
		a.mu.Unlock()
		a.logger.Info("Deferring agent version sync until active jobs/commands finish",
			"current_version", a.cfg.AgentVersion,
			"target_version", targetTag,
			"active_jobs", activeJobs,
			"active_cmds", activeCmds,
		)
		return
	}
	a.updating = true
	a.mu.Unlock()

	repo := strings.TrimSpace(releaseRepo)
	if repo == "" {
		repo = a.cfg.ReleaseRepo
	}
	a.logger.Info("Starting server-directed agent update",
		"current_version", a.cfg.AgentVersion,
		"target_version", targetTag,
		"repo", repo,
	)

	go func() {
		updateCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		err := a.cfg.ApplyUpdate(updateCtx, repo, targetTag)
		if err != nil {
			a.logger.Warn("Server-directed agent update failed; will retry after cooldown",
				"current_version", a.cfg.AgentVersion,
				"target_version", targetTag,
				"cooldown", a.cfg.UpdateRetryCooldown.String(),
				"err", err,
			)
			a.mu.Lock()
			a.nextUpdateAttempt = time.Now().Add(a.cfg.UpdateRetryCooldown)
			a.updating = false
			a.mu.Unlock()
			return
		}
		a.logger.Info("Updated agent to match Cloud Run server version",
			"from_version", a.cfg.AgentVersion,
			"to_version", targetTag,
		)
		if a.cfg.OnUpdated != nil {
			a.cfg.OnUpdated(targetTag)
		}
	}()
}

func (a *Agent) dispatchCommand(ctx context.Context, cmd cloudstore.Command) {
	a.mu.Lock()
	if _, running := a.activeCmds[cmd.ID]; running {
		a.mu.Unlock()
		return
	}
	a.activeCmds[cmd.ID] = struct{}{}
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			delete(a.activeCmds, cmd.ID)
			a.mu.Unlock()
		}()
		a.executeCommand(ctx, cmd)
	}()
}

func (a *Agent) executeCommand(ctx context.Context, cmd cloudstore.Command) {
	_ = a.reportCommand(ctx, cmd.ID, cloudstore.CommandRunning, "", "")
	if cmd.Type != "save_replay" {
		a.logger.Warn("Unsupported command type received", "cmd_id", cmd.ID, "type", cmd.Type, "requested_by", cmd.RequestedBy)
		_ = a.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, "", "Unsupported command type: "+cmd.Type)
		return
	}

	a.logger.Info("Executing authorized save_replay command", "cmd_id", cmd.ID, "requested_by", cmd.RequestedBy)
	savedPath, err := a.obs.SaveReplayBuffer(ctx)
	if err != nil {
		a.logger.Warn("save_replay command failed", "cmd_id", cmd.ID, "err", err)
		_ = a.reportCommand(ctx, cmd.ID, cloudstore.CommandFailed, "", err.Error())
		return
	}

	// Ensure directory is known, settle file flush, and sync the newly saved replay immediately.
	if dir := filepath.Dir(savedPath); dir != "" && dir != "." {
		a.library.SetDetectedDir(dir)
	}
	time.Sleep(400 * time.Millisecond)

	var matchedID string
	replays, listErr := a.library.List(ctx)
	if listErr != nil {
		a.logger.Warn("Failed to scan replay directory after save_replay", "cmd_id", cmd.ID, "saved_path", savedPath, "err", listErr)
	} else {
		for _, r := range replays {
			if strings.EqualFold(filepath.Clean(r.Path), filepath.Clean(savedPath)) {
				matchedID = r.ID
				if syncErr := a.syncSingleReplay(ctx, r); syncErr != nil {
					a.logger.Warn("Failed to sync newly saved replay immediately", "cmd_id", cmd.ID, "replay_id", r.ID, "file", r.Filename, "err", syncErr)
				} else {
					a.mu.Lock()
					a.syncedIDs[r.ID] = struct{}{}
					a.mu.Unlock()
				}
				break
			}
		}
		if matchedID == "" {
			a.logger.Warn("Saved replay file not found during post-save scan", "cmd_id", cmd.ID, "saved_path", savedPath)
		}
	}

	a.logger.Info("save_replay command completed", "cmd_id", cmd.ID, "replay_id", matchedID, "saved_path", savedPath)
	_ = a.reportCommand(ctx, cmd.ID, cloudstore.CommandDone, matchedID, "")
}

func (a *Agent) reportCommand(ctx context.Context, cmdID string, status cloudstore.CommandStatus, replayID, errMsg string) error {
	payload, err := json.Marshal(map[string]any{
		"status":           status,
		"result_replay_id": replayID,
		"error_message":    errMsg,
	})
	if err != nil {
		a.logger.Warn("Failed to marshal command status report", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/agent/v1/commands/"+cmdID+"/result", bytes.NewReader(payload))
	if err != nil {
		a.logger.Warn("Failed to build command status request", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		a.logger.Warn("Failed to report command status", "cmd_id", cmdID, "status", status, "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		a.logger.Warn("Server rejected command status report",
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

func (a *Agent) dispatchJob(ctx context.Context, job cloudstore.Job) {
	a.mu.Lock()
	if _, running := a.activeJobs[job.ID]; running {
		a.mu.Unlock()
		return
	}
	a.activeJobs[job.ID] = struct{}{}
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			delete(a.activeJobs, job.ID)
			a.mu.Unlock()
		}()

		select {
		case a.uploadSem <- struct{}{}:
			defer func() { <-a.uploadSem }()
		case <-ctx.Done():
			return
		}
		a.executeJob(ctx, job.ID)
	}()
}

type claimResponse struct {
	JobID       string `json:"job_id"`
	ReplayID    string `json:"replay_id"`
	Title       string `json:"title"`
	AccessToken string `json:"access_token"`
}

func (a *Agent) executeJob(ctx context.Context, jobID string) {
	claim, err := a.claimJob(ctx, jobID)
	if err != nil {
		a.logger.Warn("Could not claim job", "job_id", jobID, "err", err)
		return
	}
	a.logger.Info("Claimed upload job", "job_id", jobID, "replay_id", claim.ReplayID, "title", claim.Title)

	fail := func(code, msg string) {
		a.logger.Warn("Upload job failed on agent", "job_id", jobID, "replay_id", claim.ReplayID, "code", code, "err", msg)
		_ = a.reportProgress(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload failed",
			"error_code":    code,
			"error_message": msg,
		})
	}

	replay, err := a.library.Resolve(ctx, claim.ReplayID)
	if err != nil {
		a.logger.Warn("Failed to resolve replay for upload job", "job_id", jobID, "replay_id", claim.ReplayID, "err", err)
		fail("missing_file", "The OBS replay file is no longer on the cab PC.")
		return
	}

	// Step 1: Optional lossless start-trim to 14:55 (never modifies original OBS file).
	uploadPath := replay.Path
	trimmed := false
	durSec := replay.DurationSec
	if a.trimmer != nil {
		_ = a.reportProgress(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusTrimming,
			"status_detail": "Checking duration & trimming start if needed…",
		})
		prep, prepErr := a.trimmer.Prepare(ctx, replay.Path, jobID)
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
					a.logger.Warn("Failed to remove temporary trimmed file", "job_id", jobID, "path", prep.CleanupPath, "err", rmErr)
				}
			}()
		}
	}

	info, err := os.Stat(uploadPath)
	if err != nil {
		a.logger.Warn("Failed to stat video file before upload", "job_id", jobID, "replay_id", claim.ReplayID, "path", uploadPath, "err", err)
		fail("missing_file", "Could not read video file on cab PC.")
		return
	}

	detail := "Uploading directly from cab PC to YouTube…"
	if trimmed {
		detail = "Trimmed start to fit under 15:00 · uploading directly to YouTube…"
	}
	a.logger.Info("Starting direct YouTube upload",
		"job_id", jobID,
		"replay_id", claim.ReplayID,
		"file", replay.Filename,
		"size_bytes", info.Size(),
		"trimmed", trimmed,
		"duration_sec", durSec,
	)
	_ = a.reportProgress(ctx, jobID, map[string]any{
		"status":         cloudstore.JobStatusUploading,
		"status_detail":  detail,
		"bytes_uploaded": 0,
		"bytes_total":    info.Size(),
		"trimmed":        trimmed,
		"duration_sec":   durSec,
	})

	uploadStart := time.Now()
	lastReport := time.Time{}
	videoID, err := a.uploader.Upload(ctx, youtube.UploadRequest{
		AccessToken: claim.AccessToken,
		FilePath:    uploadPath,
		Title:       claim.Title,
		Description: "Exported from Pump It Up arcade OBS replay buffer.",
		CategoryID:  "20",
		Privacy:     "unlisted",
		OnProgress: func(uploaded, total int64) {
			if uploaded == total || time.Since(lastReport) >= 1500*time.Millisecond {
				lastReport = time.Now()
				_ = a.reportProgress(ctx, jobID, map[string]any{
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

	_ = a.reportProgress(ctx, jobID, map[string]any{
		"status":           cloudstore.JobStatusDone,
		"status_detail":    "Uploaded as unlisted",
		"bytes_uploaded":   info.Size(),
		"bytes_total":      info.Size(),
		"trimmed":          trimmed,
		"duration_sec":     durSec,
		"youtube_video_id": videoID,
	})
	a.logger.Info("Direct YouTube upload completed",
		"job_id", jobID,
		"replay_id", claim.ReplayID,
		"video_id", videoID,
		"size_bytes", info.Size(),
		"trimmed", trimmed,
		"duration_ms", time.Since(uploadStart).Milliseconds(),
	)
}

func (a *Agent) claimJob(ctx context.Context, jobID string) (claimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/agent/v1/jobs/"+jobID+"/claim", nil)
	if err != nil {
		return claimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.CabToken)
	resp, err := a.http.Do(req)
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

func (a *Agent) reportProgress(ctx context.Context, jobID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		a.logger.Warn("Failed to marshal job progress payload", "job_id", jobID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+"/agent/v1/jobs/"+jobID+"/progress", bytes.NewReader(raw))
	if err != nil {
		a.logger.Warn("Failed to build job progress request", "job_id", jobID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		a.logger.Warn("Failed to report job progress", "job_id", jobID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		a.logger.Warn("Server rejected job progress report",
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
