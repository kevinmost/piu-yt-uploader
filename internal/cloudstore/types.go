package cloudstore

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
)

// PlatformConfig holds global platform settings managed by super-admins.
type PlatformConfig struct {
	ApprovedCreators []string  `json:"approved_creators" firestore:"approved_creators"`
	UpdatedAt        time.Time `json:"updated_at" firestore:"updated_at"`
}

// Arcade represents a hosted arcade tenant with its own slug, admins, defaults, and optional OAuth client.
type Arcade struct {
	Slug              string    `json:"slug" firestore:"slug"`
	Name              string    `json:"name" firestore:"name"`
	OwnerEmails       []string  `json:"owner_emails" firestore:"owner_emails"`
	AdminEmails       []string  `json:"admin_emails" firestore:"admin_emails"`
	Timezone          string    `json:"timezone" firestore:"timezone"`
	TitlePrefix       string    `json:"title_prefix" firestore:"title_prefix"`
	OAuthClientID     string    `json:"oauth_client_id,omitempty" firestore:"oauth_client_id,omitempty"`
	OAuthClientSecret string    `json:"-" firestore:"-"`
	CreatedAt         time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt         time.Time `json:"updated_at" firestore:"updated_at"`
}

// HasCustomOAuth reports whether the arcade has both a custom OAuth client ID and secret configured.
func (a Arcade) HasCustomOAuth() bool {
	return strings.TrimSpace(a.OAuthClientID) != "" && strings.TrimSpace(a.OAuthClientSecret) != ""
}

// OAuthScopeKey returns the token isolation scope key for this arcade.
func (a Arcade) OAuthScopeKey() string {
	if a.HasCustomOAuth() {
		return a.Slug
	}
	return "shared"
}

// EffectiveAdmins returns the deduplicated, normalized union of owner and admin emails.
func (a Arcade) EffectiveAdmins() []string {
	merged := make([]string, 0, len(a.OwnerEmails)+len(a.AdminEmails))
	merged = append(merged, a.OwnerEmails...)
	merged = append(merged, a.AdminEmails...)
	return NormalizeEmails(merged)
}

// CanAdmin reports whether email can administer this arcade.
func (a Arcade) CanAdmin(email string, superAdmins []string) bool {
	return containsEmail(superAdmins, email) || containsEmail(a.OwnerEmails, email) || containsEmail(a.AdminEmails, email)
}

// UserOAuthToken stores a user's encrypted Google OAuth tokens scoped by OAuth client key.
type UserOAuthToken struct {
	GoogleSub    string    `json:"google_sub" firestore:"google_sub"`
	ScopeKey     string    `json:"scope_key" firestore:"scope_key"`
	RefreshToken string    `json:"-" firestore:"-"`
	AccessToken  string    `json:"-" firestore:"-"`
	TokenExpiry  time.Time `json:"-" firestore:"token_expiry"`
	UpdatedAt    time.Time `json:"updated_at" firestore:"updated_at"`
}

// User represents a Google-authenticated user (OAuth tokens live strictly in the cloud store, never on cab PCs).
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
	ArcadeSlug         string    `json:"arcade_slug" firestore:"arcade_slug"`
	Name               string    `json:"name" firestore:"name"`
	DaemonTokenHash    string    `json:"-" firestore:"daemon_token_hash"`
	AllowedEmails      []string  `json:"allowed_emails" firestore:"allowed_emails"`
	TriggerEmails      []string  `json:"trigger_emails" firestore:"trigger_emails"`
	AdminEmails        []string  `json:"admin_emails" firestore:"admin_emails"`
	OBSConnected       bool      `json:"obs_connected" firestore:"obs_connected"`
	ReplayBufferActive bool      `json:"replay_buffer_active" firestore:"replay_buffer_active"`
	OBSVersion         string    `json:"obs_version,omitempty" firestore:"obs_version,omitempty"`
	DaemonVersion      string    `json:"daemon_version,omitempty" firestore:"daemon_version,omitempty"`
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
	ID             string    `json:"id" firestore:"id"`
	ArcadeSlug     string    `json:"arcade_slug" firestore:"arcade_slug"`
	CabID          string    `json:"cab_id" firestore:"cab_id"`
	Filename       string    `json:"filename" firestore:"filename"`
	SizeBytes      int64     `json:"size_bytes" firestore:"size_bytes"`
	DurationSec    float64   `json:"duration_sec" firestore:"duration_sec"`
	RecordedAt     time.Time `json:"recorded_at" firestore:"recorded_at"`
	HasThumb       bool      `json:"has_thumb" firestore:"has_thumb"`
	HasTimelapse   bool      `json:"has_timelapse" firestore:"has_timelapse"`
	ThumbBlobKey   string    `json:"-" firestore:"thumb_blob_key"`
	PreviewBlobKey string    `json:"-" firestore:"preview_blob_key"`
	CreatedAt      time.Time `json:"created_at" firestore:"created_at"`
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

// Job represents a YouTube upload job queued on the server and executed directly by the Cab Daemon.
type Job struct {
	ID             string    `json:"id" firestore:"id"`
	ArcadeSlug     string    `json:"arcade_slug" firestore:"arcade_slug"`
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

// Command represents a short-lived control command from the server to a Cab Daemon.
type Command struct {
	ID             string        `json:"id" firestore:"id"`
	ArcadeSlug     string        `json:"arcade_slug" firestore:"arcade_slug"`
	CabID          string        `json:"cab_id" firestore:"cab_id"`
	Type           string        `json:"type" firestore:"type"` // "save_replay"
	RequestedBy    string        `json:"requested_by" firestore:"requested_by"`
	Status         CommandStatus `json:"status" firestore:"status"`
	StatusDetail   string        `json:"status_detail,omitempty" firestore:"status_detail"`
	ResultReplayID string        `json:"result_replay_id,omitempty" firestore:"result_replay_id"`
	ErrorMessage   string        `json:"error_message,omitempty" firestore:"error_message"`
	CreatedAt      time.Time     `json:"created_at" firestore:"created_at"`
	UpdatedAt      time.Time     `json:"updated_at" firestore:"updated_at"`
	ExpiresAt      time.Time     `json:"expires_at" firestore:"expires_at"`
}

// Store abstracts persistence across Firestore (production) and SQLite (local dev/tests).
type Store interface {
	Close() error

	// Platform config
	GetPlatformConfig(ctx context.Context) (PlatformConfig, error)
	SetApprovedCreators(ctx context.Context, emails []string) error

	// Arcades
	CreateArcade(ctx context.Context, a Arcade) error
	UpsertArcade(ctx context.Context, a Arcade) error
	GetArcade(ctx context.Context, slug string) (Arcade, error)
	ListArcades(ctx context.Context) ([]Arcade, error)
	ListArcadesByAdmin(ctx context.Context, email string) ([]Arcade, error)
	DeleteArcade(ctx context.Context, slug string) error

	// Users, OAuth tokens & sessions
	UpsertUser(ctx context.Context, u User) error
	GetUser(ctx context.Context, googleSub string) (User, error)
	ListRecentUsers(ctx context.Context, limit int) ([]User, error)
	UpdateUserTokens(ctx context.Context, googleSub, accessToken, refreshToken string, expiry time.Time) error
	ClearUserTokens(ctx context.Context, googleSub string) error
	GetUserOAuthToken(ctx context.Context, googleSub, scopeKey string) (UserOAuthToken, error)
	UpsertUserOAuthToken(ctx context.Context, tok UserOAuthToken) error
	ClearUserOAuthToken(ctx context.Context, googleSub, scopeKey string) error
	CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error)
	GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error)
	DeleteSession(ctx context.Context, rawToken string) error

	// Cabs
	UpsertCab(ctx context.Context, c Cab) error
	GetCab(ctx context.Context, cabID string) (Cab, error)
	GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error)
	ListCabs(ctx context.Context) ([]Cab, error)
	ListCabsByArcade(ctx context.Context, arcadeSlug string) ([]Cab, error)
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
	ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error)
	ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error)

	// Remote Cab Commands (gated by trigger_emails)
	CreateCommand(ctx context.Context, cmd Command) error
	GetCommand(ctx context.Context, cmdID string) (Command, error)
	UpdateCommand(ctx context.Context, cmd Command) error
	ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error)
}

// BlobStore stores small preview artifacts (JPEG thumbnails & ~1 MB 5-minute time-lapse MP4s)
// in object storage (R2 in production) or local disk (dev/tests).
type BlobStore interface {
	Put(ctx context.Context, key, contentType string, r io.Reader) error
	Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error)
	Close() error
}

// PresigningBlobStore extends BlobStore with presigned GET/PUT URL generation for direct object access.
type PresigningBlobStore interface {
	BlobStore
	PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
	PresignPut(ctx context.Context, key, contentType string, expiry time.Duration) (string, error)
	PublicHost() string
}
