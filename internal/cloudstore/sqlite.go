package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

var _ Store = (*SQLiteStore)(nil)

// SQLiteStore implements Store locally for zero-GCP development and unit/integration tests.
type SQLiteStore struct {
	db  *sql.DB
	box *crypto.Box
}

// OpenSQLite opens a local SQLite-backed Store.
func OpenSQLite(dbPath string, box *crypto.Box) (*SQLiteStore, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	s := &SQLiteStore{db: db, box: box}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *SQLiteStore) Close() error { return s.db.Close() }

func (s *SQLiteStore) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS platform_config (
	id TEXT PRIMARY KEY,
	approved_creators_json TEXT NOT NULL DEFAULT '[]',
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS arcades (
	slug TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	owner_emails_json TEXT NOT NULL DEFAULT '[]',
	admin_emails_json TEXT NOT NULL DEFAULT '[]',
	timezone TEXT NOT NULL DEFAULT '',
	title_prefix TEXT NOT NULL DEFAULT '',
	oauth_client_id TEXT NOT NULL DEFAULT '',
	oauth_client_secret_enc TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS user_oauth_tokens (
	google_sub TEXT NOT NULL,
	scope_key TEXT NOT NULL,
	refresh_token_enc TEXT NOT NULL DEFAULT '',
	access_token_enc TEXT NOT NULL DEFAULT '',
	token_expiry INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (google_sub, scope_key)
);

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

CREATE TABLE IF NOT EXISTS cabs (
	id TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL,
	daemon_token_hash TEXT NOT NULL,
	allowed_emails_json TEXT NOT NULL DEFAULT '[]',
	trigger_emails_json TEXT NOT NULL DEFAULT '[]',
	admin_emails_json TEXT NOT NULL DEFAULT '[]',
	obs_connected INTEGER NOT NULL DEFAULT 0,
	replay_buffer_active INTEGER NOT NULL DEFAULT 0,
	obs_version TEXT NOT NULL DEFAULT '',
	daemon_version TEXT NOT NULL DEFAULT '',
	last_seen_at INTEGER NOT NULL DEFAULT 0,
	active_until INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_cabs_token_hash ON cabs(daemon_token_hash);

CREATE TABLE IF NOT EXISTS replays (
	cab_id TEXT NOT NULL REFERENCES cabs(id) ON DELETE CASCADE,
	id TEXT NOT NULL,
	arcade_slug TEXT NOT NULL DEFAULT '',
	filename TEXT NOT NULL,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	duration_sec REAL NOT NULL DEFAULT 0,
	recorded_at INTEGER NOT NULL,
	has_thumb INTEGER NOT NULL DEFAULT 0,
	has_timelapse INTEGER NOT NULL DEFAULT 0,
	thumb_blob_key TEXT NOT NULL DEFAULT '',
	preview_blob_key TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	PRIMARY KEY (cab_id, id)
);
CREATE INDEX IF NOT EXISTS idx_replays_cab_recorded ON replays(cab_id, recorded_at DESC);

CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL DEFAULT '',
	cab_id TEXT NOT NULL,
	cab_name TEXT NOT NULL DEFAULT '',
	replay_id TEXT NOT NULL,
	user_sub TEXT NOT NULL,
	user_email TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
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
CREATE INDEX IF NOT EXISTS idx_jobs_user ON jobs(user_sub, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_cab_status ON jobs(cab_id, status, created_at ASC);

CREATE TABLE IF NOT EXISTS commands (
	id TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL DEFAULT '',
	cab_id TEXT NOT NULL,
	type TEXT NOT NULL,
	requested_by TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	status_detail TEXT NOT NULL DEFAULT '',
	result_replay_id TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_commands_cab_status ON commands(cab_id, status, created_at ASC);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// Backfill columns on pre-existing local SQLite databases.
	for _, stmt := range []string{
		`ALTER TABLE cabs ADD COLUMN arcade_slug TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE replays ADD COLUMN arcade_slug TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN arcade_slug TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commands ADD COLUMN arcade_slug TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commands ADD COLUMN status_detail TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.Exec(stmt); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return err
		}
	}
	const indexes = `
CREATE INDEX IF NOT EXISTS idx_cabs_arcade ON cabs(arcade_slug);
CREATE INDEX IF NOT EXISTS idx_jobs_user_arcade ON jobs(user_sub, arcade_slug, created_at DESC);
`
	_, err := s.db.Exec(indexes)
	return err
}

func isSQLiteUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "primary key constraint failed")
}

func (s *SQLiteStore) GetPlatformConfig(ctx context.Context) (PlatformConfig, error) {
	var raw string
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT approved_creators_json, updated_at FROM platform_config WHERE id = 'config'`).Scan(&raw, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return PlatformConfig{}, nil
	}
	if err != nil {
		return PlatformConfig{}, err
	}
	var creators []string
	_ = json.Unmarshal([]byte(raw), &creators)
	return PlatformConfig{
		ApprovedCreators: NormalizeEmails(creators),
		UpdatedAt:        time.Unix(updated, 0).UTC(),
	}, nil
}

func (s *SQLiteStore) SetApprovedCreators(ctx context.Context, emails []string) error {
	raw, _ := json.Marshal(NormalizeEmails(emails))
	now := time.Now().UTC().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO platform_config (id, approved_creators_json, updated_at)
VALUES ('config', ?, ?)
ON CONFLICT(id) DO UPDATE SET approved_creators_json=excluded.approved_creators_json, updated_at=excluded.updated_at
`, string(raw), now)
	return err
}

func (s *SQLiteStore) CreateArcade(ctx context.Context, a Arcade) error {
	slug, err := ValidateSlug(a.Slug)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Unix()
	created := now
	if !a.CreatedAt.IsZero() {
		created = a.CreatedAt.UTC().Unix()
	}
	ownersJSON, _ := json.Marshal(NormalizeEmails(a.OwnerEmails))
	adminsJSON, _ := json.Marshal(NormalizeEmails(a.AdminEmails))
	secretEnc, err := s.box.Encrypt(strings.TrimSpace(a.OAuthClientSecret))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO arcades (slug, name, owner_emails_json, admin_emails_json, timezone, title_prefix, oauth_client_id, oauth_client_secret_enc, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, slug, a.Name, string(ownersJSON), string(adminsJSON), a.Timezone, a.TitlePrefix, strings.TrimSpace(a.OAuthClientID), secretEnc, created, now)
	if isSQLiteUniqueErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *SQLiteStore) UpsertArcade(ctx context.Context, a Arcade) error {
	slug, err := ValidateSlug(a.Slug)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Unix()
	created := now
	if !a.CreatedAt.IsZero() {
		created = a.CreatedAt.UTC().Unix()
	} else if existing, err := s.GetArcade(ctx, slug); err == nil {
		created = existing.CreatedAt.UTC().Unix()
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	ownersJSON, _ := json.Marshal(NormalizeEmails(a.OwnerEmails))
	adminsJSON, _ := json.Marshal(NormalizeEmails(a.AdminEmails))
	secretEnc, err := s.box.Encrypt(strings.TrimSpace(a.OAuthClientSecret))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO arcades (slug, name, owner_emails_json, admin_emails_json, timezone, title_prefix, oauth_client_id, oauth_client_secret_enc, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(slug) DO UPDATE SET
	name=excluded.name, owner_emails_json=excluded.owner_emails_json, admin_emails_json=excluded.admin_emails_json,
	timezone=excluded.timezone, title_prefix=excluded.title_prefix,
	oauth_client_id=excluded.oauth_client_id, oauth_client_secret_enc=excluded.oauth_client_secret_enc,
	updated_at=excluded.updated_at
`, slug, a.Name, string(ownersJSON), string(adminsJSON), a.Timezone, a.TitlePrefix, strings.TrimSpace(a.OAuthClientID), secretEnc, created, now)
	return err
}

func (s *SQLiteStore) GetArcade(ctx context.Context, slug string) (Arcade, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return Arcade{}, ErrNotFound
	}
	return s.scanSQLiteArcade(s.db.QueryRowContext(ctx, `
SELECT slug, name, owner_emails_json, admin_emails_json, timezone, title_prefix, oauth_client_id, oauth_client_secret_enc, created_at, updated_at
FROM arcades WHERE slug = ?`, key))
}

func (s *SQLiteStore) ListArcades(ctx context.Context) ([]Arcade, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT slug, name, owner_emails_json, admin_emails_json, timezone, title_prefix, oauth_client_id, oauth_client_secret_enc, created_at, updated_at
FROM arcades ORDER BY name ASC, slug ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Arcade
	for rows.Next() {
		a, err := s.scanSQLiteArcade(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListArcadesByAdmin(ctx context.Context, email string) ([]Arcade, error) {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" {
		return nil, nil
	}
	all, err := s.ListArcades(ctx)
	if err != nil {
		return nil, err
	}
	var out []Arcade
	for _, a := range all {
		if containsEmail(a.OwnerEmails, target) || containsEmail(a.AdminEmails, target) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *SQLiteStore) DeleteArcade(ctx context.Context, slug string) error {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM arcades WHERE slug = ?`, key)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) scanSQLiteArcade(sc rowScanner) (Arcade, error) {
	var a Arcade
	var ownersJSON, adminsJSON, secretEnc string
	var created, updated int64
	err := sc.Scan(&a.Slug, &a.Name, &ownersJSON, &adminsJSON, &a.Timezone, &a.TitlePrefix, &a.OAuthClientID, &secretEnc, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Arcade{}, ErrNotFound
	}
	if err != nil {
		return Arcade{}, err
	}
	_ = json.Unmarshal([]byte(ownersJSON), &a.OwnerEmails)
	_ = json.Unmarshal([]byte(adminsJSON), &a.AdminEmails)
	a.OwnerEmails = NormalizeEmails(a.OwnerEmails)
	a.AdminEmails = NormalizeEmails(a.AdminEmails)
	if a.OAuthClientSecret, err = s.box.Decrypt(secretEnc); err != nil {
		return Arcade{}, err
	}
	a.CreatedAt = time.Unix(created, 0).UTC()
	a.UpdatedAt = time.Unix(updated, 0).UTC()
	return a, nil
}

func (s *SQLiteStore) GetUserOAuthToken(ctx context.Context, googleSub, scopeKey string) (UserOAuthToken, error) {
	if googleSub == "" || scopeKey == "" {
		return UserOAuthToken{}, ErrNotFound
	}
	var tok UserOAuthToken
	var refreshEnc, accessEnc string
	var exp, updated int64
	err := s.db.QueryRowContext(ctx, `
SELECT google_sub, scope_key, refresh_token_enc, access_token_enc, token_expiry, updated_at
FROM user_oauth_tokens WHERE google_sub = ? AND scope_key = ?`, googleSub, scopeKey).Scan(
		&tok.GoogleSub, &tok.ScopeKey, &refreshEnc, &accessEnc, &exp, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return UserOAuthToken{}, ErrNotFound
	}
	if err != nil {
		return UserOAuthToken{}, err
	}
	if tok.RefreshToken, err = s.box.Decrypt(refreshEnc); err != nil {
		return UserOAuthToken{}, err
	}
	if tok.AccessToken, err = s.box.Decrypt(accessEnc); err != nil {
		return UserOAuthToken{}, err
	}
	if exp > 0 {
		tok.TokenExpiry = time.Unix(exp, 0).UTC()
	}
	tok.UpdatedAt = time.Unix(updated, 0).UTC()
	return tok, nil
}

func (s *SQLiteStore) UpsertUserOAuthToken(ctx context.Context, tok UserOAuthToken) error {
	if tok.GoogleSub == "" || tok.ScopeKey == "" {
		return errors.New("google_sub and scope_key are required")
	}
	if tok.RefreshToken == "" {
		if existing, err := s.GetUserOAuthToken(ctx, tok.GoogleSub, tok.ScopeKey); err == nil {
			tok.RefreshToken = existing.RefreshToken
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	refreshEnc, err := s.box.Encrypt(tok.RefreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(tok.AccessToken)
	if err != nil {
		return err
	}
	var exp int64
	if !tok.TokenExpiry.IsZero() {
		exp = tok.TokenExpiry.UTC().Unix()
	}
	now := time.Now().UTC().Unix()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO user_oauth_tokens (google_sub, scope_key, refresh_token_enc, access_token_enc, token_expiry, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(google_sub, scope_key) DO UPDATE SET
	refresh_token_enc=excluded.refresh_token_enc, access_token_enc=excluded.access_token_enc,
	token_expiry=excluded.token_expiry, updated_at=excluded.updated_at
`, tok.GoogleSub, tok.ScopeKey, refreshEnc, accessEnc, exp, now)
	return err
}

func (s *SQLiteStore) ClearUserOAuthToken(ctx context.Context, googleSub, scopeKey string) error {
	if googleSub == "" || scopeKey == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE user_oauth_tokens SET refresh_token_enc='', access_token_enc='', token_expiry=0, updated_at=?
WHERE google_sub=? AND scope_key=?`, time.Now().UTC().Unix(), googleSub, scopeKey)
	return err
}

func (s *SQLiteStore) UpsertUser(ctx context.Context, u User) error {
	now := time.Now().UTC().Unix()
	if existing, err := s.GetUser(ctx, u.GoogleSub); err == nil {
		if u.RefreshToken == "" {
			u.RefreshToken = existing.RefreshToken
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	refreshEnc, err := s.box.Encrypt(u.RefreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(u.AccessToken)
	if err != nil {
		return err
	}
	var exp int64
	if !u.TokenExpiry.IsZero() {
		exp = u.TokenExpiry.UTC().Unix()
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO users (google_sub, email, name, picture, refresh_token_enc, access_token_enc, token_expiry, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(google_sub) DO UPDATE SET
	email=excluded.email, name=excluded.name, picture=excluded.picture,
	refresh_token_enc=excluded.refresh_token_enc, access_token_enc=excluded.access_token_enc,
	token_expiry=excluded.token_expiry, updated_at=excluded.updated_at
`, u.GoogleSub, u.Email, u.Name, u.Picture, refreshEnc, accessEnc, exp, now, now)
	return err
}

func (s *SQLiteStore) GetUser(ctx context.Context, googleSub string) (User, error) {
	var u User
	var refreshEnc, accessEnc string
	var exp, created, updated int64
	err := s.db.QueryRowContext(ctx, `
SELECT google_sub, email, name, picture, refresh_token_enc, access_token_enc, token_expiry, created_at, updated_at
FROM users WHERE google_sub = ?`, googleSub).Scan(
		&u.GoogleSub, &u.Email, &u.Name, &u.Picture, &refreshEnc, &accessEnc, &exp, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	if u.RefreshToken, err = s.box.Decrypt(refreshEnc); err != nil {
		return User{}, err
	}
	if u.AccessToken, err = s.box.Decrypt(accessEnc); err != nil {
		return User{}, err
	}
	if exp > 0 {
		u.TokenExpiry = time.Unix(exp, 0).UTC()
	}
	u.CreatedAt = time.Unix(created, 0).UTC()
	u.UpdatedAt = time.Unix(updated, 0).UTC()
	return u, nil
}

func (s *SQLiteStore) ListRecentUsers(ctx context.Context, limit int) ([]User, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT google_sub, email, name, picture, created_at, updated_at
FROM users ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var created, updated int64
		if err := rows.Scan(&u.GoogleSub, &u.Email, &u.Name, &u.Picture, &created, &updated); err != nil {
			return nil, err
		}
		u.CreatedAt = time.Unix(created, 0).UTC()
		u.UpdatedAt = time.Unix(updated, 0).UTC()
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) UpdateUserTokens(ctx context.Context, googleSub, accessToken, refreshToken string, expiry time.Time) error {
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
	var exp int64
	if !expiry.IsZero() {
		exp = expiry.UTC().Unix()
	}
	_, err = s.db.ExecContext(ctx, `
UPDATE users SET refresh_token_enc=?, access_token_enc=?, token_expiry=?, updated_at=? WHERE google_sub=?`,
		refreshEnc, accessEnc, exp, time.Now().UTC().Unix(), googleSub)
	return err
}

func (s *SQLiteStore) ClearUserTokens(ctx context.Context, googleSub string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE users SET refresh_token_enc='', access_token_enc='', token_expiry=0, updated_at=? WHERE google_sub=?`,
		time.Now().UTC().Unix(), googleSub)
	return err
}

func (s *SQLiteStore) CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error) {
	raw, err := crypto.RandomToken(32)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_sub, expires_at, created_at) VALUES (?, ?, ?, ?)`,
		crypto.HashToken(raw), userSub, now.Add(ttl).Unix(), now.Unix())
	return raw, err
}

func (s *SQLiteStore) GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error) {
	if rawToken == "" {
		return User{}, ErrNotFound
	}
	hash := crypto.HashToken(rawToken)
	var userSub string
	var expUnix int64
	err := s.db.QueryRowContext(ctx, `SELECT user_sub, expires_at FROM sessions WHERE token_hash = ?`, hash).Scan(&userSub, &expUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	now := time.Now().UTC()
	exp := time.Unix(expUnix, 0).UTC()
	if now.After(exp) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hash)
		return User{}, ErrNotFound
	}
	if time.Until(exp) < ttl/2 {
		_, _ = s.db.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, now.Add(ttl).Unix(), hash)
	}
	return s.GetUser(ctx, userSub)
}

func (s *SQLiteStore) DeleteSession(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, crypto.HashToken(rawToken))
	return err
}

func (s *SQLiteStore) UpsertCab(ctx context.Context, c Cab) error {
	now := time.Now().UTC().Unix()
	allowedJSON, _ := json.Marshal(NormalizeEmails(c.AllowedEmails))
	triggerJSON, _ := json.Marshal(NormalizeEmails(c.TriggerEmails))
	adminJSON, _ := json.Marshal(NormalizeEmails(c.AdminEmails))
	var created, lastSeen, activeUntil int64
	if !c.CreatedAt.IsZero() {
		created = c.CreatedAt.UTC().Unix()
	} else {
		created = now
	}
	if !c.LastSeenAt.IsZero() {
		lastSeen = c.LastSeenAt.UTC().Unix()
	}
	if !c.ActiveUntil.IsZero() {
		activeUntil = c.ActiveUntil.UTC().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO cabs (id, arcade_slug, name, daemon_token_hash, allowed_emails_json, trigger_emails_json, admin_emails_json,
                  obs_connected, replay_buffer_active, obs_version, daemon_version, last_seen_at, active_until, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, name=excluded.name, daemon_token_hash=excluded.daemon_token_hash,
	allowed_emails_json=excluded.allowed_emails_json, trigger_emails_json=excluded.trigger_emails_json,
	admin_emails_json=excluded.admin_emails_json, updated_at=excluded.updated_at
`, c.ID, c.ArcadeSlug, c.Name, c.DaemonTokenHash, string(allowedJSON), string(triggerJSON), string(adminJSON),
		boolToInt(c.OBSConnected), boolToInt(c.ReplayBufferActive), c.OBSVersion, c.DaemonVersion,
		lastSeen, activeUntil, created, now)
	return err
}

func (s *SQLiteStore) GetCab(ctx context.Context, cabID string) (Cab, error) {
	return scanSQLiteCab(s.db.QueryRowContext(ctx, `
SELECT id, arcade_slug, name, daemon_token_hash, allowed_emails_json, trigger_emails_json, admin_emails_json,
       obs_connected, replay_buffer_active, obs_version, daemon_version, last_seen_at, active_until, created_at, updated_at
FROM cabs WHERE id = ?`, cabID))
}

func (s *SQLiteStore) GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error) {
	if tokenHash == "" {
		return Cab{}, ErrNotFound
	}
	return scanSQLiteCab(s.db.QueryRowContext(ctx, `
SELECT id, arcade_slug, name, daemon_token_hash, allowed_emails_json, trigger_emails_json, admin_emails_json,
       obs_connected, replay_buffer_active, obs_version, daemon_version, last_seen_at, active_until, created_at, updated_at
FROM cabs WHERE daemon_token_hash = ?`, tokenHash))
}

func (s *SQLiteStore) ListCabs(ctx context.Context) ([]Cab, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, arcade_slug, name, daemon_token_hash, allowed_emails_json, trigger_emails_json, admin_emails_json,
       obs_connected, replay_buffer_active, obs_version, daemon_version, last_seen_at, active_until, created_at, updated_at
FROM cabs ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cab
	for rows.Next() {
		c, err := scanSQLiteCab(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListCabsByArcade(ctx context.Context, arcadeSlug string) ([]Cab, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, arcade_slug, name, daemon_token_hash, allowed_emails_json, trigger_emails_json, admin_emails_json,
       obs_connected, replay_buffer_active, obs_version, daemon_version, last_seen_at, active_until, created_at, updated_at
FROM cabs WHERE arcade_slug = ? ORDER BY name ASC`, arcadeSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cab
	for rows.Next() {
		c, err := scanSQLiteCab(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteCab(ctx context.Context, cabID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM cabs WHERE id = ?`, cabID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) UpdateCabHeartbeat(ctx context.Context, cabID string, obsConnected, replayActive bool, obsVersion, daemonVersion string, seenAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE cabs SET obs_connected=?, replay_buffer_active=?, obs_version=?, daemon_version=?, last_seen_at=? WHERE id=?`,
		boolToInt(obsConnected), boolToInt(replayActive), obsVersion, daemonVersion, seenAt.UTC().Unix(), cabID)
	return err
}

func (s *SQLiteStore) TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE cabs SET active_until=? WHERE id=?`, activeUntil.UTC().Unix(), cabID)
	return err
}

func (s *SQLiteStore) UpsertReplay(ctx context.Context, r ReplayMeta) error {
	now := time.Now().UTC().Unix()
	created := now
	if !r.CreatedAt.IsZero() {
		created = r.CreatedAt.UTC().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO replays (cab_id, id, arcade_slug, filename, size_bytes, duration_sec, recorded_at, has_thumb, has_timelapse, thumb_blob_key, preview_blob_key, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cab_id, id) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, filename=excluded.filename, size_bytes=excluded.size_bytes, duration_sec=excluded.duration_sec,
	recorded_at=excluded.recorded_at, has_thumb=excluded.has_thumb, has_timelapse=excluded.has_timelapse,
	thumb_blob_key=excluded.thumb_blob_key, preview_blob_key=excluded.preview_blob_key
`, r.CabID, r.ID, r.ArcadeSlug, r.Filename, r.SizeBytes, r.DurationSec, r.RecordedAt.UTC().Unix(),
		boolToInt(r.HasThumb), boolToInt(r.HasTimelapse), r.ThumbBlobKey, r.PreviewBlobKey, created)
	return err
}

func (s *SQLiteStore) GetReplay(ctx context.Context, cabID, replayID string) (ReplayMeta, error) {
	return scanSQLiteReplay(s.db.QueryRowContext(ctx, `
SELECT cab_id, id, arcade_slug, filename, size_bytes, duration_sec, recorded_at, has_thumb, has_timelapse, thumb_blob_key, preview_blob_key, created_at
FROM replays WHERE cab_id = ? AND id = ?`, cabID, replayID))
}

func (s *SQLiteStore) ListReplaysByCab(ctx context.Context, cabID string, maxAge time.Duration, limit int) ([]ReplayMeta, error) {
	if limit <= 0 {
		limit = 20
	}
	var cutoff int64
	if maxAge > 0 {
		cutoff = time.Now().UTC().Add(-maxAge).Unix()
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT cab_id, id, arcade_slug, filename, size_bytes, duration_sec, recorded_at, has_thumb, has_timelapse, thumb_blob_key, preview_blob_key, created_at
FROM replays WHERE cab_id = ? AND recorded_at >= ?
ORDER BY recorded_at DESC LIMIT ?`, cabID, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReplayMeta
	for rows.Next() {
		r, err := scanSQLiteReplay(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) CreateJob(ctx context.Context, j Job) error {
	now := time.Now().UTC().Unix()
	created := now
	if !j.CreatedAt.IsZero() {
		created = j.CreatedAt.UTC().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (id, arcade_slug, cab_id, cab_name, replay_id, user_sub, user_email, title, status, status_detail,
                  bytes_uploaded, bytes_total, trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.ArcadeSlug, j.CabID, j.CabName, j.ReplayID, j.UserSub, j.UserEmail, j.Title, string(j.Status), j.StatusDetail,
		j.BytesUploaded, j.BytesTotal, boolToInt(j.Trimmed), j.DurationSec, j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage,
		created, now)
	return err
}

func (s *SQLiteStore) UpdateJob(ctx context.Context, j Job) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET arcade_slug=?, status=?, status_detail=?, bytes_uploaded=?, bytes_total=?, trimmed=?, duration_sec=?,
                youtube_video_id=?, error_code=?, error_message=?, updated_at=?
WHERE id=?`,
		j.ArcadeSlug, string(j.Status), j.StatusDetail, j.BytesUploaded, j.BytesTotal, boolToInt(j.Trimmed), j.DurationSec,
		j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage, time.Now().UTC().Unix(), j.ID)
	return err
}

func (s *SQLiteStore) GetJob(ctx context.Context, jobID string) (Job, error) {
	return scanSQLiteJob(s.db.QueryRowContext(ctx, `
SELECT id, arcade_slug, cab_id, cab_name, replay_id, user_sub, user_email, title, status, status_detail,
       bytes_uploaded, bytes_total, trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at
FROM jobs WHERE id = ?`, jobID))
}

func (s *SQLiteStore) ListJobsByUser(ctx context.Context, userSub string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, arcade_slug, cab_id, cab_name, replay_id, user_sub, user_email, title, status, status_detail,
       bytes_uploaded, bytes_total, trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at
FROM jobs WHERE user_sub = ? ORDER BY created_at DESC LIMIT ?`, userSub, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanSQLiteJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, arcade_slug, cab_id, cab_name, replay_id, user_sub, user_email, title, status, status_detail,
       bytes_uploaded, bytes_total, trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at
FROM jobs WHERE user_sub = ? AND arcade_slug = ? ORDER BY created_at DESC LIMIT ?`, userSub, arcadeSlug, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanSQLiteJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, arcade_slug, cab_id, cab_name, replay_id, user_sub, user_email, title, status, status_detail,
       bytes_uploaded, bytes_total, trimmed, duration_sec, youtube_video_id, error_code, error_message, created_at, updated_at
FROM jobs WHERE cab_id = ? AND status = ? ORDER BY created_at ASC LIMIT ?`, cabID, string(JobStatusQueued), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanSQLiteJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) CreateCommand(ctx context.Context, cmd Command) error {
	now := time.Now().UTC().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO commands (id, arcade_slug, cab_id, type, requested_by, status, status_detail, result_replay_id, error_message, created_at, updated_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cmd.ID, cmd.ArcadeSlug, cmd.CabID, cmd.Type, cmd.RequestedBy, string(cmd.Status), cmd.StatusDetail, cmd.ResultReplayID, cmd.ErrorMessage,
		now, now, cmd.ExpiresAt.UTC().Unix())
	return err
}

func (s *SQLiteStore) GetCommand(ctx context.Context, cmdID string) (Command, error) {
	return scanSQLiteCommand(s.db.QueryRowContext(ctx, `
SELECT id, arcade_slug, cab_id, type, requested_by, status, status_detail, result_replay_id, error_message, created_at, updated_at, expires_at
FROM commands WHERE id = ?`, cmdID))
}

func (s *SQLiteStore) UpdateCommand(ctx context.Context, cmd Command) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE commands SET arcade_slug=?, status=?, status_detail=?, result_replay_id=?, error_message=?, updated_at=? WHERE id=?`,
		cmd.ArcadeSlug, string(cmd.Status), cmd.StatusDetail, cmd.ResultReplayID, cmd.ErrorMessage, time.Now().UTC().Unix(), cmd.ID)
	return err
}

func (s *SQLiteStore) ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, arcade_slug, cab_id, type, requested_by, status, status_detail, result_replay_id, error_message, created_at, updated_at, expires_at
FROM commands WHERE cab_id = ? AND status = ? ORDER BY created_at ASC LIMIT 10`, cabID, string(CommandPending))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Command
	for rows.Next() {
		cmd, err := scanSQLiteCommand(rows)
		if err != nil {
			return nil, err
		}
		if !cmd.ExpiresAt.IsZero() && now.After(cmd.ExpiresAt) {
			cmd.Status = CommandFailed
			cmd.ErrorMessage = "Timed out waiting for cab daemon"
			cmd.StatusDetail = cmd.ErrorMessage
			_ = s.UpdateCommand(ctx, cmd)
			continue
		}
		out = append(out, cmd)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSQLiteCab(sc rowScanner) (Cab, error) {
	var c Cab
	var allowedJSON, triggerJSON, adminJSON string
	var obsConn, rbAct int
	var lastSeen, activeUntil, created, updated int64
	err := sc.Scan(&c.ID, &c.ArcadeSlug, &c.Name, &c.DaemonTokenHash, &allowedJSON, &triggerJSON, &adminJSON,
		&obsConn, &rbAct, &c.OBSVersion, &c.DaemonVersion, &lastSeen, &activeUntil, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Cab{}, ErrNotFound
	}
	if err != nil {
		return Cab{}, err
	}
	_ = json.Unmarshal([]byte(allowedJSON), &c.AllowedEmails)
	_ = json.Unmarshal([]byte(triggerJSON), &c.TriggerEmails)
	_ = json.Unmarshal([]byte(adminJSON), &c.AdminEmails)
	c.OBSConnected = obsConn != 0
	c.ReplayBufferActive = rbAct != 0
	if lastSeen > 0 {
		c.LastSeenAt = time.Unix(lastSeen, 0).UTC()
	}
	if activeUntil > 0 {
		c.ActiveUntil = time.Unix(activeUntil, 0).UTC()
	}
	c.CreatedAt = time.Unix(created, 0).UTC()
	c.UpdatedAt = time.Unix(updated, 0).UTC()
	return c, nil
}

func scanSQLiteReplay(sc rowScanner) (ReplayMeta, error) {
	var r ReplayMeta
	var recorded, created int64
	var hasThumb, hasTL int
	err := sc.Scan(&r.CabID, &r.ID, &r.ArcadeSlug, &r.Filename, &r.SizeBytes, &r.DurationSec, &recorded,
		&hasThumb, &hasTL, &r.ThumbBlobKey, &r.PreviewBlobKey, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return ReplayMeta{}, ErrNotFound
	}
	if err != nil {
		return ReplayMeta{}, err
	}
	r.RecordedAt = time.Unix(recorded, 0).UTC()
	r.CreatedAt = time.Unix(created, 0).UTC()
	r.HasThumb = hasThumb != 0
	r.HasTimelapse = hasTL != 0
	return r, nil
}

func scanSQLiteJob(sc rowScanner) (Job, error) {
	var j Job
	var status string
	var trimmed int
	var created, updated int64
	err := sc.Scan(&j.ID, &j.ArcadeSlug, &j.CabID, &j.CabName, &j.ReplayID, &j.UserSub, &j.UserEmail, &j.Title,
		&status, &j.StatusDetail, &j.BytesUploaded, &j.BytesTotal, &trimmed, &j.DurationSec,
		&j.YouTubeVideoID, &j.ErrorCode, &j.ErrorMessage, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j.Status = JobStatus(status)
	j.Trimmed = trimmed != 0
	j.CreatedAt = time.Unix(created, 0).UTC()
	j.UpdatedAt = time.Unix(updated, 0).UTC()
	j.CanRetry = j.Status == JobStatusFailed
	return j, nil
}

func scanSQLiteCommand(sc rowScanner) (Command, error) {
	var c Command
	var status string
	var created, updated, expires int64
	err := sc.Scan(&c.ID, &c.ArcadeSlug, &c.CabID, &c.Type, &c.RequestedBy, &status, &c.StatusDetail, &c.ResultReplayID, &c.ErrorMessage,
		&created, &updated, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	c.Status = CommandStatus(status)
	c.CreatedAt = time.Unix(created, 0).UTC()
	c.UpdatedAt = time.Unix(updated, 0).UTC()
	c.ExpiresAt = time.Unix(expires, 0).UTC()
	return c, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
