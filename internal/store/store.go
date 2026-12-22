package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
)

var ErrNotFound = errors.New("not found")

// User represents an authenticated Google/YouTube user.
type User struct {
	GoogleSub    string    `json:"google_sub"`
	Email        string    `json:"email"`
	Name         string    `json:"name"`
	Picture      string    `json:"picture"`
	RefreshToken string    `json:"-"`
	AccessToken  string    `json:"-"`
	TokenExpiry  time.Time `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// JobStatus enumerates the lifecycle states of an upload job.
type JobStatus string

const (
	JobStatusQueued    JobStatus = "queued"
	JobStatusTrimming  JobStatus = "trimming"
	JobStatusUploading JobStatus = "uploading"
	JobStatusDone      JobStatus = "done"
	JobStatusFailed    JobStatus = "failed"
)

// Job represents a single replay export & YouTube upload job.
type Job struct {
	ID             string    `json:"id"`
	UserSub        string    `json:"user_sub"`
	Title          string    `json:"title"`
	SourcePath     string    `json:"-"`
	Status         JobStatus `json:"status"`
	StatusDetail   string    `json:"status_detail"`
	BytesUploaded  int64     `json:"bytes_uploaded"`
	BytesTotal     int64     `json:"bytes_total"`
	Trimmed        bool      `json:"trimmed"`
	DurationSec    float64   `json:"duration_sec"`
	YouTubeVideoID string    `json:"youtube_video_id,omitempty"`
	ErrorCode      string    `json:"error_code,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	CanRetry       bool      `json:"can_retry"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Store wraps SQLite persistence with encrypted token storage.
type Store struct {
	db  *sql.DB
	box *crypto.Box
}

// Open initializes the SQLite database at dbPath and runs schema migrations.
func Open(dbPath string, box *crypto.Box) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite works best with a single writer connection in Go.
	db.SetMaxOpenConns(1)

	s := &Store{db: db, box: box}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS users (
	google_sub TEXT PRIMARY KEY,
	email TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	picture TEXT NOT NULL DEFAULT '',
	refresh_token_enc TEXT NOT NULL DEFAULT '',
	access_token_enc TEXT NOT NULL DEFAULT '',
	token_expiry INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_sub TEXT NOT NULL REFERENCES users(google_sub) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_sub ON sessions(user_sub);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	user_sub TEXT NOT NULL REFERENCES users(google_sub) ON DELETE CASCADE,
	title TEXT NOT NULL,
	source_path TEXT NOT NULL,
	status TEXT NOT NULL,
	status_detail TEXT NOT NULL DEFAULT '',
	bytes_uploaded INTEGER NOT NULL DEFAULT 0,
	bytes_total INTEGER NOT NULL DEFAULT 0,
	trimmed INTEGER NOT NULL DEFAULT 0,
	duration_sec REAL NOT NULL DEFAULT 0,
	youtube_video_id TEXT NOT NULL DEFAULT '',
	error_code TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_jobs_user_created ON jobs(user_sub, created_at DESC);

CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	return nil
}

// GetMeta retrieves a persisted key-value setting (returns "", nil if unset).
func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return val, err
}

// SetMeta stores a key-value setting persistently in SQLite.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value
`, key, value)
	return err
}

// UpsertUser inserts or updates a user. If u.RefreshToken is empty on an existing user,
// the previously stored refresh token is preserved.
func (s *Store) UpsertUser(ctx context.Context, u User) error {
	now := time.Now().UTC().Unix()

	existing, err := s.GetUser(ctx, u.GoogleSub)
	if err == nil {
		if u.RefreshToken == "" {
			u.RefreshToken = existing.RefreshToken
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}

	refreshEnc, err := s.box.Encrypt(u.RefreshToken)
	if err != nil {
		return fmt.Errorf("encrypt refresh token: %w", err)
	}
	accessEnc, err := s.box.Encrypt(u.AccessToken)
	if err != nil {
		return fmt.Errorf("encrypt access token: %w", err)
	}

	var expiryUnix int64
	if !u.TokenExpiry.IsZero() {
		expiryUnix = u.TokenExpiry.UTC().Unix()
	}

	_, err = s.db.ExecContext(ctx, `
INSERT INTO users (google_sub, email, name, picture, refresh_token_enc, access_token_enc, token_expiry, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(google_sub) DO UPDATE SET
	email = excluded.email,
	name = excluded.name,
	picture = excluded.picture,
	refresh_token_enc = excluded.refresh_token_enc,
	access_token_enc = excluded.access_token_enc,
	token_expiry = excluded.token_expiry,
	updated_at = excluded.updated_at
`, u.GoogleSub, u.Email, u.Name, u.Picture, refreshEnc, accessEnc, expiryUnix, now, now)
	return err
}

// UpdateUserTokens updates only the encrypted OAuth tokens for a user.
func (s *Store) UpdateUserTokens(ctx context.Context, googleSub, accessToken, refreshToken string, expiry time.Time) error {
	existing, err := s.GetUser(ctx, googleSub)
	if err != nil {
		return err
	}
	if refreshToken == "" {
		refreshToken = existing.RefreshToken
	}
	refreshEnc, err := s.box.Encrypt(refreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(accessToken)
	if err != nil {
		return err
	}
	var expiryUnix int64
	if !expiry.IsZero() {
		expiryUnix = expiry.UTC().Unix()
	}
	_, err = s.db.ExecContext(ctx, `
UPDATE users SET refresh_token_enc = ?, access_token_enc = ?, token_expiry = ?, updated_at = ?
WHERE google_sub = ?
`, refreshEnc, accessEnc, expiryUnix, time.Now().UTC().Unix(), googleSub)
	return err
}

// ClearUserTokens wipes stored OAuth tokens (e.g., when Google returns invalid_grant).
func (s *Store) ClearUserTokens(ctx context.Context, googleSub string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE users SET refresh_token_enc = '', access_token_enc = '', token_expiry = 0, updated_at = ?
WHERE google_sub = ?
`, time.Now().UTC().Unix(), googleSub)
	return err
}

// GetUser fetches a user and decrypts their OAuth tokens.
func (s *Store) GetUser(ctx context.Context, googleSub string) (User, error) {
	var u User
	var refreshEnc, accessEnc string
	var expiryUnix, createdUnix, updatedUnix int64

	err := s.db.QueryRowContext(ctx, `
SELECT google_sub, email, name, picture, refresh_token_enc, access_token_enc, token_expiry, created_at, updated_at
FROM users WHERE google_sub = ?
`, googleSub).Scan(
		&u.GoogleSub, &u.Email, &u.Name, &u.Picture,
		&refreshEnc, &accessEnc, &expiryUnix, &createdUnix, &updatedUnix,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}

	u.RefreshToken, err = s.box.Decrypt(refreshEnc)
	if err != nil {
		return User{}, fmt.Errorf("decrypt refresh token: %w", err)
	}
	u.AccessToken, err = s.box.Decrypt(accessEnc)
	if err != nil {
		return User{}, fmt.Errorf("decrypt access token: %w", err)
	}
	if expiryUnix > 0 {
		u.TokenExpiry = time.Unix(expiryUnix, 0).UTC()
	}
	u.CreatedAt = time.Unix(createdUnix, 0).UTC()
	u.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
	return u, nil
}

// CreateSession stores a new hashed session token and returns the raw cookie value.
func (s *Store) CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error) {
	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO sessions (token_hash, user_sub, expires_at, created_at)
VALUES (?, ?, ?, ?)
`, crypto.HashToken(rawToken), userSub, now.Add(ttl).Unix(), now.Unix())
	if err != nil {
		return "", err
	}
	return rawToken, nil
}

// GetUserBySession validates a raw session token, slides its expiration if past halfway, and returns the user.
func (s *Store) GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error) {
	if rawToken == "" {
		return User{}, ErrNotFound
	}
	hash := crypto.HashToken(rawToken)
	var userSub string
	var expiresUnix int64
	err := s.db.QueryRowContext(ctx, `
SELECT user_sub, expires_at FROM sessions WHERE token_hash = ?
`, hash).Scan(&userSub, &expiresUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}

	now := time.Now().UTC()
	expiresAt := time.Unix(expiresUnix, 0).UTC()
	if now.After(expiresAt) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hash)
		return User{}, ErrNotFound
	}

	// Sliding refresh if less than half the TTL remains.
	if time.Until(expiresAt) < ttl/2 {
		_, _ = s.db.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, now.Add(ttl).Unix(), hash)
	}

	return s.GetUser(ctx, userSub)
}

// DeleteSession removes a session token.
func (s *Store) DeleteSession(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, crypto.HashToken(rawToken))
	return err
}

// PruneExpiredSessions deletes expired sessions from SQLite.
func (s *Store) PruneExpiredSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, time.Now().UTC().Unix())
	return err
}

// CreateJob inserts a new upload job.
func (s *Store) CreateJob(ctx context.Context, j Job) error {
	now := time.Now().UTC().Unix()
	if j.CreatedAt.IsZero() {
		j.CreatedAt = time.Unix(now, 0).UTC()
	}
	if j.UpdatedAt.IsZero() {
		j.UpdatedAt = time.Unix(now, 0).UTC()
	}
	trimmedInt := 0
	if j.Trimmed {
		trimmedInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (id, user_sub, title, source_path, status, status_detail, bytes_uploaded, bytes_total, trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, j.ID, j.UserSub, j.Title, j.SourcePath, string(j.Status), j.StatusDetail,
		j.BytesUploaded, j.BytesTotal, trimmedInt, j.DurationSec,
		j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage,
		j.CreatedAt.UTC().Unix(), j.UpdatedAt.UTC().Unix())
	return err
}

// UpdateJob saves updated status, progress, and outcome fields for a job.
func (s *Store) UpdateJob(ctx context.Context, j Job) error {
	trimmedInt := 0
	if j.Trimmed {
		trimmedInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET
	status = ?,
	status_detail = ?,
	bytes_uploaded = ?,
	bytes_total = ?,
	trimmed = ?,
	duration_sec = ?,
	youtube_video_id = ?,
	error_code = ?,
	error_message = ?,
	updated_at = ?
WHERE id = ?
`, string(j.Status), j.StatusDetail, j.BytesUploaded, j.BytesTotal,
		trimmedInt, j.DurationSec, j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage,
		time.Now().UTC().Unix(), j.ID)
	return err
}

// GetJob retrieves a single job by ID.
func (s *Store) GetJob(ctx context.Context, id string) (Job, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, user_sub, title, source_path, status, status_detail, bytes_uploaded, bytes_total,
       trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at
FROM jobs WHERE id = ?
`, id)
	return scanJob(row)
}

// ListJobsByUser returns up to limit recent jobs for a user, newest first.
func (s *Store) ListJobsByUser(ctx context.Context, userSub string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, user_sub, title, source_path, status, status_detail, bytes_uploaded, bytes_total,
       trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at
FROM jobs WHERE user_sub = ?
ORDER BY created_at DESC
LIMIT ?
`, userSub, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// FailInterruptedJobs marks any in-progress jobs from a previous server run as failed so users can retry them.
func (s *Store) FailInterruptedJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?, status_detail = 'Interrupted by server restart', error_code = 'interrupted',
    error_message = 'Upload was interrupted when the server restarted. Tap Retry to upload again.',
    updated_at = ?
WHERE status IN (?, ?, ?)
`, string(JobStatusFailed), time.Now().UTC().Unix(),
		string(JobStatusQueued), string(JobStatusTrimming), string(JobStatusUploading))
	return err
}

type scanner interface {
	Scan(dest ...any) error
}

func scanJob(sc scanner) (Job, error) {
	var j Job
	var status string
	var trimmedInt int
	var createdUnix, updatedUnix int64
	err := sc.Scan(
		&j.ID, &j.UserSub, &j.Title, &j.SourcePath, &status, &j.StatusDetail,
		&j.BytesUploaded, &j.BytesTotal, &trimmedInt, &j.DurationSec,
		&j.YouTubeVideoID, &j.ErrorCode, &j.ErrorMessage, &createdUnix, &updatedUnix,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j.Status = JobStatus(status)
	j.Trimmed = trimmedInt != 0
	j.CreatedAt = time.Unix(createdUnix, 0).UTC()
	j.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
	j.CanRetry = j.Status == JobStatusFailed && fileExists(j.SourcePath)
	return j, nil
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
