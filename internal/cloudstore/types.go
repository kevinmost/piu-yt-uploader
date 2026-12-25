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
	ErrNotFound       = errors.New("not found")
	ErrAlreadyExists  = errors.New("already exists")
	ErrInviteInvalid  = errors.New("invite code invalid")
	ErrLastSuperAdmin = errors.New("cannot remove the last super-admin")
)

// NormalizeIDs trims, skips empties, and deduplicates opaque IDs while preserving order and case.
func NormalizeIDs(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func containsID(list []string, id string) bool {
	target := strings.TrimSpace(id)
	if target == "" {
		return false
	}
	return slices.ContainsFunc(list, func(s string) bool {
		return strings.TrimSpace(s) == target
	})
}

func normalizeInviteCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// InviteKind enumerates single-use invite code purposes.
type InviteKind string

const (
	InviteSuperAdmin    InviteKind = "super_admin"
	InviteArcadeCreate  InviteKind = "arcade_create"
	InviteArcadeCoAdmin InviteKind = "arcade_coadmin"
)

// InviteCode represents a single-use invite code for creating an arcade or joining as a co-admin.
type InviteCode struct {
	Code          string     `json:"code" firestore:"code"`
	Kind          InviteKind `json:"kind" firestore:"kind"`
	ArcadeSlug    string     `json:"arcade_slug,omitempty" firestore:"arcade_slug"`
	Label         string     `json:"label,omitempty" firestore:"label"`
	CreatedBySub  string     `json:"created_by_sub,omitempty" firestore:"created_by_sub"`
	RedeemedBySub string     `json:"redeemed_by_sub,omitempty" firestore:"redeemed_by_sub"`
	RedeemedAt    time.Time  `json:"redeemed_at,omitempty" firestore:"redeemed_at"`
	CreatedAt     time.Time  `json:"created_at" firestore:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at" firestore:"expires_at"`
}

// Arcade represents a hosted arcade tenant keyed by opaque Google sub identifiers.
type Arcade struct {
	Slug        string    `json:"slug" firestore:"slug"`
	Name        string    `json:"name" firestore:"name"`
	OwnerSub    string    `json:"owner_sub" firestore:"owner_sub"`
	AdminSubs   []string  `json:"admin_subs" firestore:"admin_subs"`
	Timezone    string    `json:"timezone" firestore:"timezone"`
	TitlePrefix string    `json:"title_prefix" firestore:"title_prefix"`
	CreatedAt   time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt   time.Time `json:"updated_at" firestore:"updated_at"`
}

// IsOwner reports whether sub is the arcade owner or a platform super-admin.
func (a Arcade) IsOwner(sub string, superAdminSubs []string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return containsID(superAdminSubs, target) || strings.TrimSpace(a.OwnerSub) == target
}

// CanAdmin reports whether sub can administer this arcade.
func (a Arcade) CanAdmin(sub string, superAdminSubs []string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return a.IsOwner(target, superAdminSubs) || containsID(a.AdminSubs, target)
}

// User stores only an opaque Google sub and encrypted OAuth tokens (zero Google PII).
type User struct {
	GoogleSub    string    `json:"google_sub" firestore:"google_sub"`
	RefreshToken string    `json:"-" firestore:"-"`
	AccessToken  string    `json:"-" firestore:"-"`
	TokenExpiry  time.Time `json:"-" firestore:"token_expiry"`
	CreatedAt    time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt    time.Time `json:"updated_at" firestore:"updated_at"`
}

// ArcadeProfile stores a user's single chosen display name and optional YouTube OAuth tokens for an arcade location (zero Google PII).
type ArcadeProfile struct {
	ArcadeSlug          string            `json:"arcade_slug" firestore:"arcade_slug"`
	UserSub             string            `json:"user_sub" firestore:"user_sub"`
	DisplayName         string            `json:"display_name" firestore:"display_name"`
	GameTags            map[string]string `json:"game_tags,omitempty" firestore:"game_tags,omitempty"`
	AutoSaveSessions    bool              `json:"auto_save_sessions,omitempty" firestore:"auto_save_sessions,omitempty"`
	AutoSaveEnabledAt   time.Time         `json:"auto_save_enabled_at,omitempty" firestore:"auto_save_enabled_at,omitempty"`
	YouTubeRefreshToken string            `json:"-" firestore:"-"`
	YouTubeAccessToken  string            `json:"-" firestore:"-"`
	YouTubeTokenExpiry  time.Time         `json:"-" firestore:"youtube_token_expiry"`
	CreatedAt           time.Time         `json:"created_at" firestore:"created_at"`
	UpdatedAt           time.Time         `json:"updated_at" firestore:"updated_at"`
}

// MemberStatus enumerates per-cab membership approval states.
type MemberStatus string

const (
	MemberPending  MemberStatus = "pending"
	MemberApproved MemberStatus = "approved"
	MemberBlocked  MemberStatus = "blocked"
)

// MemberRole enumerates per-cab membership roles.
type MemberRole string

const (
	RoleMember MemberRole = "member"
	RoleAdmin  MemberRole = "admin"
)

// CabMember represents a player's per-cab membership and self-chosen display name.
type CabMember struct {
	CabID       string       `json:"cab_id" firestore:"cab_id"`
	ArcadeSlug  string       `json:"arcade_slug" firestore:"arcade_slug"`
	UserSub     string       `json:"user_sub" firestore:"user_sub"`
	DisplayName string       `json:"display_name" firestore:"display_name"`
	Status      MemberStatus `json:"status" firestore:"status"`
	Role        MemberRole   `json:"role" firestore:"role"`
	CreatedAt   time.Time    `json:"created_at" firestore:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at" firestore:"updated_at"`
}

// CabHeartbeat reports live daemon, OBS continuous recording, and local DVR status.
type CabHeartbeat struct {
	OBSConnected      bool      `json:"obs_connected"`
	RecordingActive   bool      `json:"recording_active"`
	SplitSupported    bool      `json:"split_supported"`
	RecordingError    string    `json:"recording_error,omitempty"`
	DVRRetentionHours int       `json:"dvr_retention_hours"`
	DVRChunkCount     int       `json:"dvr_chunk_count"`
	DVRSpanSec        float64   `json:"dvr_span_sec"`
	OBSVersion        string    `json:"obs_version,omitempty"`
	DaemonVersion     string    `json:"daemon_version,omitempty"`
	OBSSources        []string  `json:"obs_sources,omitempty"`
	SeenAt            time.Time `json:"seen_at"`
}

// Cab represents one arcade capture PC and its live DVR recording state.
type Cab struct {
	ID                string    `json:"id" firestore:"-"`
	ArcadeSlug        string    `json:"arcade_slug" firestore:"arcade_slug"`
	Name              string    `json:"name" firestore:"name"`
	GameType          string    `json:"game_type,omitempty" firestore:"game_type,omitempty"`
	OBSCaptureSource  string    `json:"obs_capture_source,omitempty" firestore:"obs_capture_source,omitempty"`
	OBSSources        []string  `json:"obs_sources,omitempty" firestore:"obs_sources,omitempty"`
	AutoSaveDisabled  bool      `json:"auto_save_disabled,omitempty" firestore:"auto_save_disabled,omitempty"`
	TunnelEnabled     bool      `json:"tunnel_enabled,omitempty" firestore:"tunnel_enabled,omitempty"`
	DaemonTokenHash   string    `json:"-" firestore:"daemon_token_hash"`
	OBSConnected      bool      `json:"obs_connected" firestore:"obs_connected"`
	RecordingActive   bool      `json:"recording_active" firestore:"recording_active"`
	SplitSupported    bool      `json:"split_supported" firestore:"split_supported"`
	RecordingError    string    `json:"recording_error,omitempty" firestore:"recording_error"`
	DVRRetentionHours int       `json:"dvr_retention_hours" firestore:"dvr_retention_hours"`
	DVRChunkCount     int       `json:"dvr_chunk_count" firestore:"dvr_chunk_count"`
	DVRSpanSec        float64   `json:"dvr_span_sec" firestore:"dvr_span_sec"`
	OBSVersion        string    `json:"obs_version,omitempty" firestore:"obs_version"`
	DaemonVersion     string    `json:"daemon_version,omitempty" firestore:"daemon_version"`
	LastSeenAt        time.Time `json:"last_seen_at" firestore:"last_seen_at"`
	ActiveUntil       time.Time `json:"-" firestore:"active_until"`
	LastSplitAt       time.Time `json:"last_split_at" firestore:"last_split_at"`
	CreatedAt         time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt         time.Time `json:"updated_at" firestore:"updated_at"`
}

// Online reports whether the cab daemon checked in within the last 45 seconds.
func (c Cab) Online(now time.Time) bool {
	return !c.LastSeenAt.IsZero() && now.Sub(c.LastSeenAt) < 45*time.Second
}

// CabSettings lists the admin-editable cab settings to change. A nil field leaves the stored
// value alone; a non-nil empty string or false is stored.
type CabSettings struct {
	Name             *string
	GameType         *string
	OBSCaptureSource *string
	AutoSaveDisabled *bool
	TunnelEnabled    *bool
}

// DVRChunkMeta describes one completed local recording chunk and its R2 sprite sheet metadata.
type DVRChunkMeta struct {
	ID                 string    `json:"id" firestore:"id"`
	Filename           string    `json:"filename" firestore:"filename"`
	StartTime          time.Time `json:"start_time" firestore:"start_time"`
	EndTime            time.Time `json:"end_time" firestore:"end_time"`
	DurationSec        float64   `json:"duration_sec" firestore:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes" firestore:"size_bytes"`
	SpriteBlobKey      string    `json:"-" firestore:"sprite_blob_key"`
	SpriteCols         int       `json:"sprite_cols" firestore:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows" firestore:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w" firestore:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h" firestore:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec" firestore:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames" firestore:"sprite_frames"`
	SpriteByteLen      int64     `json:"-" firestore:"sprite_byte_len,omitempty"`
	FrameSizes         []int     `json:"-" firestore:"frame_sizes,omitempty"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty" firestore:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty" firestore:"waveform_interval_ms,omitempty"`
}

// DVRAnnotation represents a contiguous time span where one or more raw game tags were detected.
type DVRAnnotation struct {
	StartTime time.Time `json:"start_time" firestore:"start_time"`
	EndTime   time.Time `json:"end_time" firestore:"end_time"`
	Side      int       `json:"side,omitempty" firestore:"side,omitempty"`
	RawTags   []string  `json:"raw_tags" firestore:"raw_tags"`
}

// DVRSongPlayer represents one non-rival player's chart and score on a Stage Result screen.
type DVRSongPlayer struct {
	RawTag string `json:"raw_tag,omitempty" firestore:"raw_tag,omitempty"`
	Side   int    `json:"side,omitempty" firestore:"side,omitempty"`
	Chart  string `json:"chart,omitempty" firestore:"chart,omitempty"`
	Score  int    `json:"score,omitempty" firestore:"score,omitempty"`
}

// DVRSongAnnotation represents a single played song span detected from a Stage Result screen.
type DVRSongAnnotation struct {
	StartTime time.Time       `json:"start_time" firestore:"start_time"`
	EndTime   time.Time       `json:"end_time" firestore:"end_time"`
	Title     string          `json:"title,omitempty" firestore:"title,omitempty"`
	Players   []DVRSongPlayer `json:"players,omitempty" firestore:"players,omitempty"`
}

// CabTimeline holds the latest rolling DVR chunk manifest and annotations synced by a cab daemon.
type CabTimeline struct {
	CabID       string              `json:"cab_id" firestore:"cab_id"`
	ArcadeSlug  string              `json:"arcade_slug" firestore:"arcade_slug"`
	Chunks      []DVRChunkMeta      `json:"chunks" firestore:"chunks"`
	Annotations []DVRAnnotation     `json:"annotations,omitempty" firestore:"annotations,omitempty"`
	Songs       []DVRSongAnnotation `json:"songs,omitempty" firestore:"songs,omitempty"`
	UpdatedAt   time.Time           `json:"updated_at" firestore:"updated_at"`
}

// ClipStatus enumerates private extracted clip lifecycle states.
type ClipStatus string

const (
	ClipStatusQueued     ClipStatus = "queued"
	ClipStatusExtracting ClipStatus = "extracting"
	ClipStatusUploading  ClipStatus = "uploading"
	ClipStatusReady      ClipStatus = "ready"
	ClipStatusFailed     ClipStatus = "failed"
)

// Clip represents a private, 24-hour player-extracted MP4 clip stored in R2.
type Clip struct {
	ID            string     `json:"id" firestore:"id"`
	ArcadeSlug    string     `json:"arcade_slug" firestore:"arcade_slug"`
	CabID         string     `json:"cab_id" firestore:"cab_id"`
	CabName       string     `json:"cab_name,omitempty" firestore:"cab_name"`
	UserSub       string     `json:"user_sub" firestore:"user_sub"`
	Title         string     `json:"title" firestore:"title"`
	StartTime     time.Time  `json:"start_time" firestore:"start_time"`
	EndTime       time.Time  `json:"end_time" firestore:"end_time"`
	DurationSec   float64    `json:"duration_sec" firestore:"duration_sec"`
	SizeBytes     int64      `json:"size_bytes" firestore:"size_bytes"`
	BytesUploaded int64      `json:"bytes_uploaded" firestore:"bytes_uploaded"`
	Status        ClipStatus `json:"status" firestore:"status"`
	StatusDetail  string     `json:"status_detail" firestore:"status_detail"`
	VideoBlobKey  string     `json:"-" firestore:"video_blob_key"`
	ErrorMessage  string     `json:"error_message,omitempty" firestore:"error_message"`
	AutoSaved     bool       `json:"auto_saved,omitempty" firestore:"auto_saved,omitempty"`
	CreatedAt     time.Time  `json:"created_at" firestore:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at" firestore:"updated_at"`
	ExpiresAt     time.Time  `json:"expires_at" firestore:"expires_at"`
}

// JobStatus enumerates YouTube upload job lifecycle states.
type JobStatus string

const (
	JobStatusQueued    JobStatus = "queued"
	JobStatusUploading JobStatus = "uploading"
	JobStatusDone      JobStatus = "done"
	JobStatusFailed    JobStatus = "failed"
)

// Job represents a YouTube upload job queued on the server and executed directly by the cab daemon.
type Job struct {
	ID             string    `json:"id" firestore:"id"`
	ArcadeSlug     string    `json:"arcade_slug" firestore:"arcade_slug"`
	CabID          string    `json:"cab_id" firestore:"cab_id"`
	CabName        string    `json:"cab_name,omitempty" firestore:"cab_name"`
	ClipID         string    `json:"clip_id" firestore:"clip_id"`
	UserSub        string    `json:"user_sub" firestore:"user_sub"`
	Title          string    `json:"title" firestore:"title"`
	Status         JobStatus `json:"status" firestore:"status"`
	StatusDetail   string    `json:"status_detail" firestore:"status_detail"`
	BytesUploaded  int64     `json:"bytes_uploaded" firestore:"bytes_uploaded"`
	BytesTotal     int64     `json:"bytes_total" firestore:"bytes_total"`
	DurationSec    float64   `json:"duration_sec" firestore:"duration_sec"`
	YouTubeVideoID string    `json:"youtube_video_id,omitempty" firestore:"youtube_video_id"`
	ErrorCode      string    `json:"error_code,omitempty" firestore:"error_code"`
	ErrorMessage   string    `json:"error_message,omitempty" firestore:"error_message"`
	Archived       bool      `json:"archived,omitempty" firestore:"archived,omitempty"`
	CanRetry       bool      `json:"can_retry" firestore:"-"`
	CreatedAt      time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt      time.Time `json:"updated_at" firestore:"updated_at"`
}

// CommandStatus enumerates remote cab command states.
type CommandStatus string

const (
	CommandPending CommandStatus = "pending"
	CommandRunning CommandStatus = "running"
	CommandDone    CommandStatus = "done"
	CommandFailed  CommandStatus = "failed"
)

// Command represents a short-lived control command from the server to a cab daemon.
type Command struct {
	ID             string        `json:"id" firestore:"id"`
	ArcadeSlug     string        `json:"arcade_slug" firestore:"arcade_slug"`
	CabID          string        `json:"cab_id" firestore:"cab_id"`
	Type           string        `json:"type" firestore:"type"`
	RequestedBySub string        `json:"requested_by_sub" firestore:"requested_by_sub"`
	Status         CommandStatus `json:"status" firestore:"status"`
	StatusDetail   string        `json:"status_detail,omitempty" firestore:"status_detail"`
	ErrorMessage   string        `json:"error_message,omitempty" firestore:"error_message"`
	ResultJSON     string        `json:"result_json,omitempty" firestore:"result_json,omitempty"`
	CreatedAt      time.Time     `json:"created_at" firestore:"created_at"`
	UpdatedAt      time.Time     `json:"updated_at" firestore:"updated_at"`
	ExpiresAt      time.Time     `json:"expires_at" firestore:"expires_at"`
}

// Store abstracts persistence across Firestore (production) and SQLite (local dev/tests).
type Store interface {
	Close() error

	// Platform super-admins
	ListSuperAdminSubs(ctx context.Context) ([]string, error)
	AddSuperAdmin(ctx context.Context, userSub string) error
	RemoveSuperAdmin(ctx context.Context, userSub string) error

	// Invite codes
	CreateInviteCode(ctx context.Context, inv InviteCode) error
	GetInviteCode(ctx context.Context, code string) (InviteCode, error)
	ListInviteCodes(ctx context.Context, kind InviteKind, arcadeSlug string) ([]InviteCode, error)
	RedeemInviteCode(ctx context.Context, code, userSub string, expectedKind InviteKind, expectedSlug string) (InviteCode, error)
	DeleteInviteCode(ctx context.Context, code string) error

	// Arcades
	CreateArcade(ctx context.Context, a Arcade) error
	UpsertArcade(ctx context.Context, a Arcade) error
	GetArcade(ctx context.Context, slug string) (Arcade, error)
	ListArcades(ctx context.Context) ([]Arcade, error)
	ListArcadesByAdminSub(ctx context.Context, userSub string) ([]Arcade, error)
	DeleteArcade(ctx context.Context, slug string) error

	// Arcade profiles
	UpsertArcadeProfile(ctx context.Context, p ArcadeProfile) error
	GetArcadeProfile(ctx context.Context, arcadeSlug, userSub string) (ArcadeProfile, error)
	ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]ArcadeProfile, error)
	SetArcadeProfileGameTag(ctx context.Context, arcadeSlug, userSub, gameType, tag string) error
	SetArcadeProfileAutoSave(ctx context.Context, arcadeSlug, userSub string, enabled bool, enabledAt time.Time) error
	UpdateArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub, accessToken, refreshToken string, expiry time.Time) error
	ClearArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub string) error

	// Users & sessions
	UpsertUser(ctx context.Context, u User) error
	GetUser(ctx context.Context, googleSub string) (User, error)
	UpdateUserTokens(ctx context.Context, googleSub, accessToken, refreshToken string, expiry time.Time) error
	ClearUserTokens(ctx context.Context, googleSub string) error
	CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error)
	GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error)
	DeleteSession(ctx context.Context, rawToken string) error

	// Cabs
	// UpsertCab creates a cab or replaces an existing one's values. It must not be used to save a
	// loaded cab, because that can restore stale settings or an old token.
	UpsertCab(ctx context.Context, c Cab) error
	// UpdateCabSettings changes only the supplied settings and updated_at. It never creates a cab
	// and returns ErrNotFound if the cab is missing.
	UpdateCabSettings(ctx context.Context, cabID string, settings CabSettings) error
	// SetCabTokenHash changes only the daemon token hash and updated_at. It never creates a cab
	// and returns ErrNotFound if the cab is missing.
	SetCabTokenHash(ctx context.Context, cabID, hash string) error
	GetCab(ctx context.Context, cabID string) (Cab, error)
	GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error)
	ListCabs(ctx context.Context) ([]Cab, error)
	ListCabsByArcade(ctx context.Context, arcadeSlug string) ([]Cab, error)
	DeleteCab(ctx context.Context, cabID string) error
	UpdateCabHeartbeat(ctx context.Context, cabID string, hb CabHeartbeat) error
	TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error
	TouchCabSplit(ctx context.Context, cabID string, splitAt time.Time) error

	// Cab members
	UpsertCabMember(ctx context.Context, m CabMember) error
	GetCabMember(ctx context.Context, cabID, userSub string) (CabMember, error)
	ListCabMembers(ctx context.Context, cabID string) ([]CabMember, error)
	ListCabMembershipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string) ([]CabMember, error)
	DeleteCabMember(ctx context.Context, cabID, userSub string) error

	// Cab timelines
	UpsertCabTimeline(ctx context.Context, tl CabTimeline) error
	GetCabTimeline(ctx context.Context, cabID string) (CabTimeline, error)

	// Private clips
	CreateClip(ctx context.Context, c Clip) error
	UpdateClip(ctx context.Context, c Clip) error
	GetClip(ctx context.Context, clipID string) (Clip, error)
	DeleteClip(ctx context.Context, clipID string) error
	ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Clip, error)
	ListPendingClipsByCab(ctx context.Context, cabID string, limit int) ([]Clip, error)

	// Auto-save claims
	RecordAutoSaveClaim(ctx context.Context, claimID string, expiresAt time.Time) (bool, error)
	DeleteAutoSaveClaim(ctx context.Context, claimID string) error

	// YouTube upload jobs
	CreateJob(ctx context.Context, j Job) error
	UpdateJob(ctx context.Context, j Job) error
	GetJob(ctx context.Context, jobID string) (Job, error)
	ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error)
	ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error)

	// Remote cab commands
	CreateCommand(ctx context.Context, cmd Command) error
	GetCommand(ctx context.Context, cmdID string) (Command, error)
	UpdateCommand(ctx context.Context, cmd Command) error
	ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error)
}

// BlobStore stores sprite sheets and private MP4 clips in object storage (R2 in production) or local disk (dev/tests).
type BlobStore interface {
	Put(ctx context.Context, key, contentType string, r io.Reader) error
	Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error)
	Close() error
}

// DeletingBlobStore extends BlobStore with object deletion for explicit clip cleanup.
type DeletingBlobStore interface {
	BlobStore
	Delete(ctx context.Context, key string) error
}

// RangeBlobStore extends BlobStore with inclusive byte-range reads [start, end] for packed previews.
type RangeBlobStore interface {
	BlobStore
	OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, string, int64, error)
}

// PresigningBlobStore extends BlobStore with presigned GET/PUT URL generation for direct object access.
type PresigningBlobStore interface {
	BlobStore
	PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
	PresignPut(ctx context.Context, key, contentType string, expiry time.Duration) (string, error)
	PublicHost() string
}

// CompletedPart identifies an uploaded S3/R2 multipart upload chunk.
type CompletedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
}

// MultipartBlobStore extends PresigningBlobStore with download dispositions and S3 multipart uploads.
type MultipartBlobStore interface {
	PresigningBlobStore
	PresignGetWithDisposition(ctx context.Context, key, contentDisposition string, expiry time.Duration) (string, error)
	CreateMultipartUpload(ctx context.Context, key, contentType string) (string, error)
	PresignUploadPart(ctx context.Context, key, uploadID string, partNumber int, expiry time.Duration) (string, error)
	CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []CompletedPart) error
	AbortMultipartUpload(ctx context.Context, key, uploadID string) error
}
