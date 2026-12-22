package cloudstore

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

var ErrNotFound = errors.New("not found")

// User represents a Google-authenticated user (OAuth tokens live strictly in GCP, never on cab PCs).
type User struct {
	GoogleSub    string    `json:"google_sub" firestore:"google_sub"`
	Email        string    `json:"email" firestore:"email"`
	Name         string    `json:"name" firestore:"name"`
	Picture      string    `json:"picture" firestore:"picture"`
	RefreshToken string    `json:"-" firestore:"-"`
	AccessToken  string    `json:"-" firestore:"-"`
	TokenExpiry  time.Time `json:"-" firestore:"token_expiry"`
	CreatedAt    time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt    time.Time `json:"updated_at" firestore:"updated_at"`
}

// Cab represents one Pump It Up capture PC and its per-cab allowlists.
// Designed to be cleanly readable and editable both in the in-app Admin UI and directly in Firestore Console.
type Cab struct {
	ID                 string    `json:"id" firestore:"-"`
	Name               string    `json:"name" firestore:"name"`
	DaemonTokenHash     string    `json:"-" firestore:"daemon_token_hash"`
	AllowedEmails      []string  `json:"allowed_emails" firestore:"allowed_emails"`
	TriggerEmails      []string  `json:"trigger_emails" firestore:"trigger_emails"`
	AdminEmails        []string  `json:"admin_emails" firestore:"admin_emails"`
	OBSConnected       bool      `json:"obs_connected" firestore:"obs_connected"`
	ReplayBufferActive bool      `json:"replay_buffer_active" firestore:"replay_buffer_active"`
	OBSVersion         string    `json:"obs_version,omitempty" firestore:"obs_version,omitempty"`
	DaemonVersion       string    `json:"daemon_version,omitempty" firestore:"daemon_version,omitempty"`
	LastSeenAt         time.Time `json:"last_seen_at" firestore:"last_seen_at"`
	ActiveUntil        time.Time `json:"-" firestore:"active_until"`
	CreatedAt          time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt          time.Time `json:"updated_at" firestore:"updated_at"`
}

// Online reports whether the cab daemon checked in within the last 45 seconds.
func (c Cab) Online(now time.Time) bool {
	return !c.LastSeenAt.IsZero() && now.Sub(c.LastSeenAt) < 45*time.Second
}

// NormalizeEmails trims, lowercases, and deduplicates an email list.
func NormalizeEmails(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	return out
}

func containsEmail(list []string, email string) bool {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" {
		return false
	}
	return slices.ContainsFunc(list, func(s string) bool {
		return strings.ToLower(strings.TrimSpace(s)) == target
	})
}

// CanAdmin reports whether email can edit this cab's allowlists and daemon token.
func (c Cab) CanAdmin(email string, globalAdmins []string) bool {
	return containsEmail(globalAdmins, email) || containsEmail(c.AdminEmails, email)
}

// CanTrigger reports whether email can remotely trigger OBS SaveReplayBuffer on this cab.
func (c Cab) CanTrigger(email string, globalAdmins []string) bool {
	return c.CanAdmin(email, globalAdmins) || containsEmail(c.TriggerEmails, email)
}

// CanAccess reports whether email can view replays and upload them from this cab.
func (c Cab) CanAccess(email string, globalAdmins []string) bool {
	return c.CanTrigger(email, globalAdmins) || containsEmail(c.AllowedEmails, email)
}

// ReplayMeta describes a replay saved on a cab PC, along with references to its thumbnail and 5-min time-lapse preview.
type ReplayMeta struct {
	ID            string    `json:"id" firestore:"id"`
	CabID         string    `json:"cab_id" firestore:"cab_id"`
	Filename      string    `json:"filename" firestore:"filename"`
	SizeBytes     int64     `json:"size_bytes" firestore:"size_bytes"`
	DurationSec   float64   `json:"duration_sec" firestore:"duration_sec"`
	RecordedAt    time.Time `json:"recorded_at" firestore:"recorded_at"`
	HasThumb      bool      `json:"has_thumb" firestore:"has_thumb"`
	HasTimelapse  bool      `json:"has_timelapse" firestore:"has_timelapse"`
	ThumbBlobKey  string    `json:"-" firestore:"thumb_blob_key"`
	PreviewBlobKey string   `json:"-" firestore:"preview_blob_key"`
	CreatedAt     time.Time `json:"created_at" firestore:"created_at"`
}

// JobStatus enumerates upload job lifecycle states.
type JobStatus string

const (
	JobStatusQueued    JobStatus = "queued"
	JobStatusTrimming  JobStatus = "trimming"
	JobStatusUploading JobStatus = "uploading"
	JobStatusDone      JobStatus = "done"
	JobStatusFailed    JobStatus = "failed"
)

// Job represents a YouTube upload job queued on GCP and executed directly by the Cab Daemon.
type Job struct {
	ID             string    `json:"id" firestore:"id"`
	CabID          string    `json:"cab_id" firestore:"cab_id"`
	CabName        string    `json:"cab_name,omitempty" firestore:"cab_name"`
	ReplayID       string    `json:"replay_id" firestore:"replay_id"`
	UserSub        string    `json:"user_sub" firestore:"user_sub"`
	UserEmail      string    `json:"user_email,omitempty" firestore:"user_email"`
	Title          string    `json:"title" firestore:"title"`
	Status         JobStatus `json:"status" firestore:"status"`
	StatusDetail   string    `json:"status_detail" firestore:"status_detail"`
	BytesUploaded  int64     `json:"bytes_uploaded" firestore:"bytes_uploaded"`
	BytesTotal     int64     `json:"bytes_total" firestore:"bytes_total"`
	Trimmed        bool      `json:"trimmed" firestore:"trimmed"`
	DurationSec    float64   `json:"duration_sec" firestore:"duration_sec"`
	YouTubeVideoID string    `json:"youtube_video_id,omitempty" firestore:"youtube_video_id"`
	ErrorCode      string    `json:"error_code,omitempty" firestore:"error_code"`
	ErrorMessage   string    `json:"error_message,omitempty" firestore:"error_message"`
	CanRetry       bool      `json:"can_retry" firestore:"-"`
	CreatedAt      time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt      time.Time `json:"updated_at" firestore:"updated_at"`
}

// CommandStatus enumerates remote cab command states (such as gated SaveReplayBuffer triggers).
type CommandStatus string

const (
	CommandPending CommandStatus = "pending"
	CommandRunning CommandStatus = "running"
	CommandDone    CommandStatus = "done"
	CommandFailed  CommandStatus = "failed"
)

// Command represents a short-lived control command from Cloud Run to a Cab Daemon.
type Command struct {
	ID            string        `json:"id" firestore:"id"`
	CabID         string        `json:"cab_id" firestore:"cab_id"`
	Type          string        `json:"type" firestore:"type"` // "save_replay"
	RequestedBy   string        `json:"requested_by" firestore:"requested_by"`
	Status        CommandStatus `json:"status" firestore:"status"`
	ResultReplayID string       `json:"result_replay_id,omitempty" firestore:"result_replay_id"`
	ErrorMessage  string        `json:"error_message,omitempty" firestore:"error_message"`
	CreatedAt     time.Time     `json:"created_at" firestore:"created_at"`
	UpdatedAt     time.Time     `json:"updated_at" firestore:"updated_at"`
	ExpiresAt     time.Time     `json:"expires_at" firestore:"expires_at"`
}

// Store abstracts persistence across Firestore (GCP production) and SQLite (local dev/tests).
type Store interface {
	Close() error

	// Users & sessions
	UpsertUser(ctx context.Context, u User) error
	GetUser(ctx context.Context, googleSub string) (User, error)
	ListRecentUsers(ctx context.Context, limit int) ([]User, error)
	UpdateUserTokens(ctx context.Context, googleSub, accessToken, refreshToken string, expiry time.Time) error
	ClearUserTokens(ctx context.Context, googleSub string) error
	CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error)
	GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error)
	DeleteSession(ctx context.Context, rawToken string) error

	// Cabs
	UpsertCab(ctx context.Context, c Cab) error
	GetCab(ctx context.Context, cabID string) (Cab, error)
	GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error)
	ListCabs(ctx context.Context) ([]Cab, error)
	DeleteCab(ctx context.Context, cabID string) error
	UpdateCabHeartbeat(ctx context.Context, cabID string, obsConnected, replayActive bool, obsVersion, daemonVersion string, seenAt time.Time) error
	TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error

	// Replays
	UpsertReplay(ctx context.Context, r ReplayMeta) error
	GetReplay(ctx context.Context, cabID, replayID string) (ReplayMeta, error)
	ListReplaysByCab(ctx context.Context, cabID string, maxAge time.Duration, limit int) ([]ReplayMeta, error)

	// Upload Jobs
	CreateJob(ctx context.Context, j Job) error
	UpdateJob(ctx context.Context, j Job) error
	GetJob(ctx context.Context, jobID string) (Job, error)
	ListJobsByUser(ctx context.Context, userSub string, limit int) ([]Job, error)
	ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error)

	// Remote Cab Commands (gated by trigger_emails)
	CreateCommand(ctx context.Context, cmd Command) error
	GetCommand(ctx context.Context, cmdID string) (Command, error)
	UpdateCommand(ctx context.Context, cmd Command) error
	ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error)
}

// BlobStore stores small preview artifacts (JPEG thumbnails & ~1 MB 5-minute time-lapse MP4s)
// in Google Cloud Storage (GCP production) or local disk (dev/tests).
type BlobStore interface {
	Put(ctx context.Context, key, contentType string, r io.Reader) error
	Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error)
	Close() error
}
