package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kevinmost/piu-yt-uploader/internal/auth"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/obs"
	"github.com/kevinmost/piu-yt-uploader/internal/store"
	"github.com/kevinmost/piu-yt-uploader/internal/youtube"
)

// OBSStatusProvider exposes read-only OBS status for SSE and health endpoints.
type OBSStatusProvider interface {
	Status() obs.Status
}

// Event is pushed over Server-Sent Events (SSE) to connected browser tabs.
type Event struct {
	Type string `json:"type"` // "obs_status", "replays_changed", or "job"
	Data any    `json:"data"`
}

// Manager coordinates ffmpeg start-trimming, background YouTube uploads, and SSE fan-out.
type Manager struct {
	store       *store.Store
	google      *auth.GoogleClient
	trimmer     *media.Trimmer
	uploader    *youtube.Uploader
	titlePrefix string
	loc         *time.Location
	workers     int
	logger      *slog.Logger

	queue chan string

	subMu sync.RWMutex
	subs  map[string]map[chan Event]struct{} // userSub -> set of subscriber channels
}

// NewManager creates a job Manager. Call Start(ctx) to spawn background workers.
func NewManager(
	st *store.Store,
	g *auth.GoogleClient,
	trimmer *media.Trimmer,
	uploader *youtube.Uploader,
	titlePrefix string,
	loc *time.Location,
	workers int,
	logger *slog.Logger,
) *Manager {
	if workers < 1 {
		workers = 2
	}
	if loc == nil {
		loc = time.Local
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		store:       st,
		google:      g,
		trimmer:     trimmer,
		uploader:    uploader,
		titlePrefix: titlePrefix,
		loc:         loc,
		workers:     workers,
		logger:      logger,
		queue:       make(chan string, 128),
		subs:        make(map[string]map[chan Event]struct{}),
	}
}

// Start cleans up stale temp files, marks interrupted jobs as retryable, and starts upload workers.
func (m *Manager) Start(ctx context.Context) {
	if m.trimmer != nil {
		m.trimmer.CleanupStaleTempFiles()
	}
	if err := m.store.FailInterruptedJobs(ctx); err != nil {
		m.logger.Warn("Failed to clean up interrupted jobs on startup", "err", err)
	}

	for i := 0; i < m.workers; i++ {
		go m.workerLoop(ctx, i+1)
	}
}

// BroadcastOBSStatus pushes a live OBS status update to all connected SSE clients.
func (m *Manager) BroadcastOBSStatus(st obs.Status) {
	m.broadcastAll(Event{Type: "obs_status", Data: st})
}

// BroadcastReplaysChanged notifies all connected SSE clients that the physical cab button saved a new replay.
func (m *Manager) BroadcastReplaysChanged() {
	m.broadcastAll(Event{Type: "replays_changed", Data: map[string]any{"at": time.Now().UTC()}})
}

func (m *Manager) broadcastAll(ev Event) {
	m.subMu.RLock()
	defer m.subMu.RUnlock()
	for _, userSubs := range m.subs {
		for ch := range userSubs {
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func (m *Manager) broadcastJob(j store.Job) {
	ev := Event{Type: "job", Data: j}
	m.subMu.RLock()
	defer m.subMu.RUnlock()
	for ch := range m.subs[j.UserSub] {
		select {
		case ch <- ev:
		default:
		}
	}
}

// Subscribe registers an SSE event channel for a single signed-in user.
func (m *Manager) Subscribe(userSub string) (<-chan Event, func()) {
	ch := make(chan Event, 32)
	m.subMu.Lock()
	if m.subs[userSub] == nil {
		m.subs[userSub] = make(map[chan Event]struct{})
	}
	m.subs[userSub][ch] = struct{}{}
	m.subMu.Unlock()

	unsubscribe := func() {
		m.subMu.Lock()
		if userSubs := m.subs[userSub]; userSubs != nil {
			delete(userSubs, ch)
			if len(userSubs) == 0 {
				delete(m.subs, userSub)
			}
		}
		m.subMu.Unlock()
	}
	return ch, unsubscribe
}

// StartUpload queues an existing saved OBS replay file for upload to the user's YouTube channel.
func (m *Manager) StartUpload(ctx context.Context, user store.User, replay media.Replay) (store.Job, error) {
	// Verify the user has usable credentials before queueing.
	if _, err := m.google.ValidAccessToken(ctx, m.store, user.GoogleSub); err != nil {
		return store.Job{}, err
	}

	if _, err := os.Stat(replay.Path); err != nil {
		return store.Job{}, errors.New("replay file is no longer on disk")
	}

	recordedAt := replay.RecordedAt
	if recordedAt.IsZero() {
		recordedAt = time.Now()
	}
	title := fmt.Sprintf("%s — %s", m.titlePrefix, recordedAt.In(m.loc).Format("2006-01-02 3:04 PM"))

	now := time.Now().UTC()
	job := store.Job{
		ID:           uuid.NewString(),
		UserSub:      user.GoogleSub,
		Title:        title,
		SourcePath:   replay.Path,
		Status:       store.JobStatusQueued,
		StatusDetail: "Queued for upload",
		BytesTotal:   replay.SizeBytes,
		DurationSec:  replay.DurationSec,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := m.store.CreateJob(ctx, job); err != nil {
		return store.Job{}, fmt.Errorf("create job: %w", err)
	}

	m.broadcastJob(job)
	m.enqueue(job.ID)
	return job, nil
}

// RetryJob re-queues a failed job owned by user using the existing OBS file on disk.
func (m *Manager) RetryJob(ctx context.Context, user store.User, jobID string) (store.Job, error) {
	job, err := m.store.GetJob(ctx, jobID)
	if err != nil {
		return store.Job{}, err
	}
	if job.UserSub != user.GoogleSub {
		return store.Job{}, store.ErrNotFound
	}
	if job.Status != store.JobStatusFailed {
		return store.Job{}, errors.New("only failed uploads can be retried")
	}
	if _, err := os.Stat(job.SourcePath); err != nil {
		return store.Job{}, errors.New("the original OBS replay file is no longer on disk")
	}
	if _, err := m.google.ValidAccessToken(ctx, m.store, user.GoogleSub); err != nil {
		return store.Job{}, err
	}

	job.Status = store.JobStatusQueued
	job.StatusDetail = "Queued for retry"
	job.BytesUploaded = 0
	job.ErrorCode = ""
	job.ErrorMessage = ""
	job.CanRetry = false
	job.UpdatedAt = time.Now().UTC()

	if err := m.store.UpdateJob(ctx, job); err != nil {
		return store.Job{}, err
	}
	m.broadcastJob(job)
	m.enqueue(job.ID)
	return job, nil
}

func (m *Manager) enqueue(jobID string) {
	select {
	case m.queue <- jobID:
	default:
		go func() { m.queue <- jobID }()
	}
}

func (m *Manager) workerLoop(ctx context.Context, workerID int) {
	m.logger.Info("Upload worker started", "worker", workerID)
	for {
		select {
		case <-ctx.Done():
			return
		case jobID := <-m.queue:
			m.processJob(ctx, jobID)
		}
	}
}

func (m *Manager) processJob(ctx context.Context, jobID string) {
	job, err := m.store.GetJob(ctx, jobID)
	if err != nil {
		m.logger.Error("Worker could not load job", "job_id", jobID, "err", err)
		return
	}

	fail := func(code, msg string) {
		job.Status = store.JobStatusFailed
		job.StatusDetail = "Upload failed"
		job.ErrorCode = code
		job.ErrorMessage = msg
		job.UpdatedAt = time.Now().UTC()
		_, statErr := os.Stat(job.SourcePath)
		job.CanRetry = statErr == nil
		_ = m.store.UpdateJob(ctx, job)
		m.broadcastJob(job)
		m.logger.Warn("Upload job failed", "job_id", job.ID, "code", code, "err", msg)
	}

	// Step 1: Optional start-trim via ffmpeg so clips stay under YouTube's 15:00 cap.
	uploadPath := job.SourcePath
	var cleanupPath string
	if m.trimmer != nil {
		job.Status = store.JobStatusTrimming
		job.StatusDetail = "Checking duration & trimming start if needed…"
		job.UpdatedAt = time.Now().UTC()
		_ = m.store.UpdateJob(ctx, job)
		m.broadcastJob(job)

		prep, prepErr := m.trimmer.Prepare(ctx, job.SourcePath, job.ID)
		if prepErr != nil {
			fail("trim_failed", fmt.Sprintf("Failed to trim replay before upload: %v", prepErr))
			return
		}
		uploadPath = prep.UploadPath
		cleanupPath = prep.CleanupPath
		job.Trimmed = prep.Trimmed
		if prep.DurationSec > 0 {
			job.DurationSec = prep.DurationSec
		}
		if cleanupPath != "" {
			defer func() {
				if rmErr := os.Remove(cleanupPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					m.logger.Warn("Failed to remove temp trimmed file", "path", cleanupPath, "err", rmErr)
				}
			}()
		}
	}

	info, err := os.Stat(uploadPath)
	if err != nil {
		fail("missing_file", "The OBS replay file could not be read on disk.")
		return
	}

	// Step 2: Obtain fresh Google access token for the job owner.
	accessToken, err := m.google.ValidAccessToken(ctx, m.store, job.UserSub)
	if err != nil {
		if errors.Is(err, auth.ErrReauthRequired) {
			fail("reauth_required", "Your Google session expired or was revoked. Sign in again and tap Retry.")
			return
		}
		fail("auth_error", fmt.Sprintf("Could not refresh Google access token: %v", err))
		return
	}

	// Step 3: Stream-upload to YouTube as an unlisted video.
	job.Status = store.JobStatusUploading
	job.BytesTotal = info.Size()
	job.BytesUploaded = 0
	if job.Trimmed {
		job.StatusDetail = "Trimmed start to fit under 15:00 · uploading to YouTube…"
	} else {
		job.StatusDetail = "Uploading to YouTube…"
	}
	job.UpdatedAt = time.Now().UTC()
	_ = m.store.UpdateJob(ctx, job)
	m.broadcastJob(job)

	lastBroadcast := time.Time{}
	videoID, err := m.uploader.Upload(ctx, youtube.UploadRequest{
		AccessToken: accessToken,
		FilePath:    uploadPath,
		Title:       job.Title,
		Description: "Exported from Pump It Up arcade OBS replay buffer.",
		CategoryID:  "20",
		Privacy:     "unlisted",
		OnProgress: func(uploaded, total int64) {
			job.BytesUploaded = uploaded
			job.BytesTotal = total
			job.UpdatedAt = time.Now().UTC()
			if uploaded == total || time.Since(lastBroadcast) >= 400*time.Millisecond {
				lastBroadcast = time.Now()
				_ = m.store.UpdateJob(ctx, job)
				m.broadcastJob(job)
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

	job.Status = store.JobStatusDone
	job.StatusDetail = "Uploaded as unlisted"
	job.BytesUploaded = job.BytesTotal
	job.YouTubeVideoID = videoID
	job.CanRetry = false
	job.UpdatedAt = time.Now().UTC()
	_ = m.store.UpdateJob(ctx, job)
	m.broadcastJob(job)
	m.logger.Info("Upload job completed", "job_id", job.ID, "video_id", videoID, "trimmed", job.Trimmed)
}

// MarshalEvent encodes an Event as JSON for SSE streaming.
func MarshalEvent(ev Event) ([]byte, error) {
	return json.Marshal(ev)
}
