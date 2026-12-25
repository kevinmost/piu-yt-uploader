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
CREATE TABLE IF NOT EXISTS super_admins (
	user_sub TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS invite_codes (
	code TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	arcade_slug TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	created_by_sub TEXT NOT NULL DEFAULT '',
	redeemed_by_sub TEXT NOT NULL DEFAULT '',
	redeemed_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_invite_codes_kind_slug ON invite_codes(kind, arcade_slug);

CREATE TABLE IF NOT EXISTS arcades (
	slug TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	owner_sub TEXT NOT NULL DEFAULT '',
	admin_subs_json TEXT NOT NULL DEFAULT '[]',
	timezone TEXT NOT NULL DEFAULT '',
	title_prefix TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS arcade_profiles (
	arcade_slug TEXT NOT NULL,
	user_sub TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	game_tags_json TEXT NOT NULL DEFAULT '',
	auto_save_sessions INTEGER NOT NULL DEFAULT 0,
	auto_save_enabled_at INTEGER NOT NULL DEFAULT 0,
	youtube_refresh_token_enc TEXT NOT NULL DEFAULT '',
	youtube_access_token_enc TEXT NOT NULL DEFAULT '',
	youtube_token_expiry INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (arcade_slug, user_sub)
);

CREATE TABLE IF NOT EXISTS users (
	google_sub TEXT PRIMARY KEY,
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
	game_type TEXT NOT NULL DEFAULT '',
	obs_capture_source TEXT NOT NULL DEFAULT '',
	obs_sources_json TEXT NOT NULL DEFAULT '',
	auto_save_disabled INTEGER NOT NULL DEFAULT 0,
	tunnel_enabled INTEGER NOT NULL DEFAULT 0,
	daemon_token_hash TEXT NOT NULL,
	join_pin_hash TEXT NOT NULL DEFAULT '',
	obs_connected INTEGER NOT NULL DEFAULT 0,
	recording_active INTEGER NOT NULL DEFAULT 0,
	split_supported INTEGER NOT NULL DEFAULT 0,
	recording_error TEXT NOT NULL DEFAULT '',
	dvr_retention_hours INTEGER NOT NULL DEFAULT 0,
	dvr_chunk_count INTEGER NOT NULL DEFAULT 0,
	dvr_span_sec REAL NOT NULL DEFAULT 0,
	obs_version TEXT NOT NULL DEFAULT '',
	daemon_version TEXT NOT NULL DEFAULT '',
	last_seen_at INTEGER NOT NULL DEFAULT 0,
	active_until INTEGER NOT NULL DEFAULT 0,
	last_split_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_cabs_token_hash ON cabs(daemon_token_hash);
CREATE INDEX IF NOT EXISTS idx_cabs_arcade ON cabs(arcade_slug);

CREATE TABLE IF NOT EXISTS cab_members (
	cab_id TEXT NOT NULL REFERENCES cabs(id) ON DELETE CASCADE,
	arcade_slug TEXT NOT NULL DEFAULT '',
	user_sub TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	role TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (cab_id, user_sub)
);
CREATE INDEX IF NOT EXISTS idx_cab_members_user_arcade ON cab_members(user_sub, arcade_slug);

CREATE TABLE IF NOT EXISTS cab_timelines (
	cab_id TEXT PRIMARY KEY REFERENCES cabs(id) ON DELETE CASCADE,
	arcade_slug TEXT NOT NULL DEFAULT '',
	chunks_json TEXT NOT NULL DEFAULT '[]',
	annotations_json TEXT NOT NULL DEFAULT '[]',
	songs_json TEXT NOT NULL DEFAULT '[]',
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS clips (
	id TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL DEFAULT '',
	cab_id TEXT NOT NULL,
	cab_name TEXT NOT NULL DEFAULT '',
	user_sub TEXT NOT NULL,
	title TEXT NOT NULL,
	start_time INTEGER NOT NULL DEFAULT 0,
	end_time INTEGER NOT NULL DEFAULT 0,
	duration_sec REAL NOT NULL DEFAULT 0,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	bytes_uploaded INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	status_detail TEXT NOT NULL DEFAULT '',
	video_blob_key TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	auto_saved INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_clips_user_arcade ON clips(user_sub, arcade_slug, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_clips_cab_status ON clips(cab_id, status, created_at ASC);

CREATE TABLE IF NOT EXISTS auto_save_claims (
	id TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_auto_save_claims_expires ON auto_save_claims(expires_at);

CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL DEFAULT '',
	cab_id TEXT NOT NULL,
	cab_name TEXT NOT NULL DEFAULT '',
	clip_id TEXT NOT NULL,
	user_sub TEXT NOT NULL,
	title TEXT NOT NULL,
	status TEXT NOT NULL,
	status_detail TEXT NOT NULL DEFAULT '',
	bytes_uploaded INTEGER NOT NULL DEFAULT 0,
	bytes_total INTEGER NOT NULL DEFAULT 0,
	duration_sec REAL NOT NULL DEFAULT 0,
	youtube_video_id TEXT NOT NULL DEFAULT '',
	error_code TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	archived INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_jobs_user_arcade ON jobs(user_sub, arcade_slug, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_cab_status ON jobs(cab_id, status, created_at ASC);

CREATE TABLE IF NOT EXISTS commands (
	id TEXT PRIMARY KEY,
	arcade_slug TEXT NOT NULL DEFAULT '',
	cab_id TEXT NOT NULL,
	type TEXT NOT NULL,
	requested_by_sub TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	status_detail TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	result_json TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_commands_cab_status ON commands(cab_id, status, created_at ASC);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	alters := []string{
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_refresh_token_enc TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_access_token_enc TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_token_expiry INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN game_tags_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN auto_save_sessions INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN auto_save_enabled_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN game_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cabs ADD COLUMN obs_capture_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cabs ADD COLUMN obs_sources_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cabs ADD COLUMN auto_save_disabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN tunnel_enabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cab_timelines ADD COLUMN annotations_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE cab_timelines ADD COLUMN songs_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE clips ADD COLUMN auto_saved INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE commands ADD COLUMN result_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`,
	}
	for _, stmt := range alters {
		if _, err := s.db.Exec(stmt); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return err
		}
	}
	return nil
}

func isSQLiteUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "primary key constraint failed")
}

func unixNanoOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixNano()
}

func fromUnixNano(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

// --- Platform super-admins ---

func (s *SQLiteStore) ListSuperAdminSubs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_sub FROM super_admins ORDER BY created_at ASC, user_sub ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(sub); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return NormalizeIDs(out), nil
}

func (s *SQLiteStore) AddSuperAdmin(ctx context.Context, userSub string) error {
	sub := strings.TrimSpace(userSub)
	if sub == "" {
		return errors.New("super-admin sub is required")
	}
	_, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO super_admins (user_sub, created_at) VALUES (?, ?)`,
		sub, unixNanoOrZero(time.Now().UTC()),
	)
	return err
}

func (s *SQLiteStore) RemoveSuperAdmin(ctx context.Context, userSub string) error {
	sub := strings.TrimSpace(userSub)
	if sub == "" {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM super_admins WHERE user_sub = ?`, sub).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM super_admins`).Scan(&count); err != nil {
		return err
	}
	if count <= 1 {
		return ErrLastSuperAdmin
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM super_admins WHERE user_sub = ?`, sub); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Invite codes ---

func (s *SQLiteStore) CreateInviteCode(ctx context.Context, inv InviteCode) error {
	code := normalizeInviteCode(inv.Code)
	if code == "" {
		return errors.New("invite code is required")
	}
	if inv.Kind == "" {
		return errors.New("invite kind is required")
	}
	created := inv.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO invite_codes (code, kind, arcade_slug, label, created_by_sub, redeemed_by_sub, redeemed_at, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		code,
		string(inv.Kind),
		strings.ToLower(strings.TrimSpace(inv.ArcadeSlug)),
		inv.Label,
		strings.TrimSpace(inv.CreatedBySub),
		strings.TrimSpace(inv.RedeemedBySub),
		unixNanoOrZero(inv.RedeemedAt),
		unixNanoOrZero(created),
		unixNanoOrZero(inv.ExpiresAt),
	)
	if isSQLiteUniqueErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *SQLiteStore) GetInviteCode(ctx context.Context, code string) (InviteCode, error) {
	key := normalizeInviteCode(code)
	if key == "" {
		return InviteCode{}, ErrNotFound
	}
	return scanSQLiteInviteCode(s.db.QueryRowContext(ctx, `
SELECT code, kind, arcade_slug, label, created_by_sub, redeemed_by_sub, redeemed_at, created_at, expires_at
FROM invite_codes WHERE code = ?`, key))
}

func (s *SQLiteStore) ListInviteCodes(ctx context.Context, kind InviteKind, arcadeSlug string) ([]InviteCode, error) {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	var (
		clauses []string
		args    []any
	)
	if kind != "" {
		clauses = append(clauses, "kind = ?")
		args = append(args, string(kind))
	}
	if slug != "" {
		clauses = append(clauses, "arcade_slug = ?")
		args = append(args, slug)
	}
	query := `SELECT code, kind, arcade_slug, label, created_by_sub, redeemed_by_sub, redeemed_at, created_at, expires_at FROM invite_codes`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, code ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InviteCode
	for rows.Next() {
		inv, err := scanSQLiteInviteCode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) RedeemInviteCode(ctx context.Context, code, userSub string, expectedKind InviteKind, expectedSlug string) (InviteCode, error) {
	key := normalizeInviteCode(code)
	sub := strings.TrimSpace(userSub)
	slug := strings.ToLower(strings.TrimSpace(expectedSlug))
	if key == "" || sub == "" {
		return InviteCode{}, fmt.Errorf("%w: invite code and user are required", ErrInviteInvalid)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InviteCode{}, err
	}
	defer func() { _ = tx.Rollback() }()

	inv, err := scanSQLiteInviteCode(tx.QueryRowContext(ctx, `
SELECT code, kind, arcade_slug, label, created_by_sub, redeemed_by_sub, redeemed_at, created_at, expires_at
FROM invite_codes WHERE code = ?`, key))
	if errors.Is(err, ErrNotFound) {
		return InviteCode{}, fmt.Errorf("%w: invite code not found", ErrInviteInvalid)
	}
	if err != nil {
		return InviteCode{}, err
	}
	if inv.Kind != expectedKind {
		return InviteCode{}, fmt.Errorf("%w: invite code is for %s, not %s", ErrInviteInvalid, inv.Kind, expectedKind)
	}
	if slug != "" && strings.ToLower(strings.TrimSpace(inv.ArcadeSlug)) != slug {
		return InviteCode{}, fmt.Errorf("%w: invite code is not valid for arcade %q", ErrInviteInvalid, slug)
	}
	if strings.TrimSpace(inv.RedeemedBySub) != "" {
		return InviteCode{}, fmt.Errorf("%w: invite code has already been redeemed", ErrInviteInvalid)
	}
	now := time.Now().UTC()
	nowNS := unixNanoOrZero(now)
	if !inv.ExpiresAt.IsZero() && now.After(inv.ExpiresAt) {
		return InviteCode{}, fmt.Errorf("%w: invite code has expired", ErrInviteInvalid)
	}

	res, err := tx.ExecContext(ctx, `
UPDATE invite_codes
SET redeemed_by_sub = ?, redeemed_at = ?
WHERE code = ? AND kind = ? AND (? = '' OR arcade_slug = ?) AND redeemed_by_sub = '' AND (expires_at = 0 OR expires_at >= ?)`,
		sub, nowNS, key, string(expectedKind), slug, slug, nowNS)
	if err != nil {
		return InviteCode{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return InviteCode{}, err
	}
	if n != 1 {
		return InviteCode{}, fmt.Errorf("%w: invite code is no longer valid", ErrInviteInvalid)
	}
	if err := tx.Commit(); err != nil {
		return InviteCode{}, err
	}
	inv.RedeemedBySub = sub
	inv.RedeemedAt = now
	return inv, nil
}

func (s *SQLiteStore) DeleteInviteCode(ctx context.Context, code string) error {
	key := normalizeInviteCode(code)
	if key == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM invite_codes WHERE code = ?`, key)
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

// --- Arcades ---

func (s *SQLiteStore) CreateArcade(ctx context.Context, a Arcade) error {
	slug, err := ValidateSlug(a.Slug)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	created := a.CreatedAt
	if created.IsZero() {
		created = now
	}
	adminsJSON, _ := json.Marshal(NormalizeIDs(a.AdminSubs))
	_, err = s.db.ExecContext(ctx, `
INSERT INTO arcades (slug, name, owner_sub, admin_subs_json, timezone, title_prefix, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		slug, a.Name, strings.TrimSpace(a.OwnerSub), string(adminsJSON), a.Timezone, a.TitlePrefix,
		unixNanoOrZero(created), unixNanoOrZero(now))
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
	now := time.Now().UTC()
	created := a.CreatedAt
	if created.IsZero() {
		if existing, err := s.GetArcade(ctx, slug); err == nil {
			created = existing.CreatedAt
		} else if !errors.Is(err, ErrNotFound) {
			return err
		} else {
			created = now
		}
	}
	adminsJSON, _ := json.Marshal(NormalizeIDs(a.AdminSubs))
	_, err = s.db.ExecContext(ctx, `
INSERT INTO arcades (slug, name, owner_sub, admin_subs_json, timezone, title_prefix, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(slug) DO UPDATE SET
	name=excluded.name, owner_sub=excluded.owner_sub, admin_subs_json=excluded.admin_subs_json,
	timezone=excluded.timezone, title_prefix=excluded.title_prefix, updated_at=excluded.updated_at`,
		slug, a.Name, strings.TrimSpace(a.OwnerSub), string(adminsJSON), a.Timezone, a.TitlePrefix,
		unixNanoOrZero(created), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) GetArcade(ctx context.Context, slug string) (Arcade, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return Arcade{}, ErrNotFound
	}
	return scanSQLiteArcade(s.db.QueryRowContext(ctx, `
SELECT slug, name, owner_sub, admin_subs_json, timezone, title_prefix, created_at, updated_at
FROM arcades WHERE slug = ?`, key))
}

func (s *SQLiteStore) ListArcades(ctx context.Context) ([]Arcade, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT slug, name, owner_sub, admin_subs_json, timezone, title_prefix, created_at, updated_at
FROM arcades ORDER BY name ASC, slug ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Arcade
	for rows.Next() {
		a, err := scanSQLiteArcade(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListArcadesByAdminSub(ctx context.Context, userSub string) ([]Arcade, error) {
	target := strings.TrimSpace(userSub)
	if target == "" {
		return nil, nil
	}
	all, err := s.ListArcades(ctx)
	if err != nil {
		return nil, err
	}
	var out []Arcade
	for _, a := range all {
		if strings.TrimSpace(a.OwnerSub) == target || containsID(a.AdminSubs, target) {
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

// --- Users & sessions ---

func (s *SQLiteStore) UpsertUser(ctx context.Context, u User) error {
	now := time.Now().UTC()
	created := u.CreatedAt
	if existing, err := s.GetUser(ctx, u.GoogleSub); err == nil {
		if u.RefreshToken == "" {
			u.RefreshToken = existing.RefreshToken
		}
		if created.IsZero() {
			created = existing.CreatedAt
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if created.IsZero() {
		created = now
	}
	refreshEnc, err := s.box.Encrypt(u.RefreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(u.AccessToken)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO users (google_sub, refresh_token_enc, access_token_enc, token_expiry, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(google_sub) DO UPDATE SET
	refresh_token_enc=excluded.refresh_token_enc, access_token_enc=excluded.access_token_enc,
	token_expiry=excluded.token_expiry, updated_at=excluded.updated_at`,
		u.GoogleSub, refreshEnc, accessEnc, unixNanoOrZero(u.TokenExpiry), unixNanoOrZero(created), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) GetUser(ctx context.Context, googleSub string) (User, error) {
	if strings.TrimSpace(googleSub) == "" {
		return User{}, ErrNotFound
	}
	var u User
	var refreshEnc, accessEnc string
	var exp, created, updated int64
	err := s.db.QueryRowContext(ctx, `
SELECT google_sub, refresh_token_enc, access_token_enc, token_expiry, created_at, updated_at
FROM users WHERE google_sub = ?`, googleSub).Scan(
		&u.GoogleSub, &refreshEnc, &accessEnc, &exp, &created, &updated,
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
	u.TokenExpiry = fromUnixNano(exp)
	u.CreatedAt = fromUnixNano(created)
	u.UpdatedAt = fromUnixNano(updated)
	return u, nil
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
	_, err = s.db.ExecContext(ctx, `
UPDATE users SET refresh_token_enc=?, access_token_enc=?, token_expiry=?, updated_at=? WHERE google_sub=?`,
		refreshEnc, accessEnc, unixNanoOrZero(expiry), unixNanoOrZero(time.Now().UTC()), googleSub)
	return err
}

func (s *SQLiteStore) ClearUserTokens(ctx context.Context, googleSub string) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE users SET refresh_token_enc='', access_token_enc='', token_expiry=0, updated_at=? WHERE google_sub=?`,
		unixNanoOrZero(time.Now().UTC()), googleSub)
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

func (s *SQLiteStore) CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error) {
	raw, err := crypto.RandomToken(32)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_sub, expires_at, created_at) VALUES (?, ?, ?, ?)`,
		crypto.HashToken(raw), userSub, unixNanoOrZero(now.Add(ttl)), unixNanoOrZero(now))
	return raw, err
}

func (s *SQLiteStore) GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error) {
	if rawToken == "" {
		return User{}, ErrNotFound
	}
	hash := crypto.HashToken(rawToken)
	var userSub string
	var expNS int64
	err := s.db.QueryRowContext(ctx, `SELECT user_sub, expires_at FROM sessions WHERE token_hash = ?`, hash).Scan(&userSub, &expNS)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	now := time.Now().UTC()
	exp := fromUnixNano(expNS)
	if now.After(exp) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hash)
		return User{}, ErrNotFound
	}
	if time.Until(exp) < ttl/2 {
		_, _ = s.db.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, unixNanoOrZero(now.Add(ttl)), hash)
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

// --- Cabs ---

func (s *SQLiteStore) UpsertCab(ctx context.Context, c Cab) error {
	now := time.Now().UTC()
	created := c.CreatedAt
	if created.IsZero() {
		created = now
	}
	sourcesJSON := "[]"
	if len(c.OBSSources) > 0 {
		if b, err := json.Marshal(c.OBSSources); err == nil {
			sourcesJSON = string(b)
		}
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO cabs (
	id, arcade_slug, name, game_type, obs_capture_source, obs_sources_json, auto_save_disabled, tunnel_enabled, daemon_token_hash,
	obs_connected, recording_active, split_supported, recording_error,
	dvr_retention_hours, dvr_chunk_count, dvr_span_sec,
	obs_version, daemon_version, last_seen_at, active_until, last_split_at, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, name=excluded.name,
	game_type=excluded.game_type, obs_capture_source=excluded.obs_capture_source,
	auto_save_disabled=excluded.auto_save_disabled, tunnel_enabled=excluded.tunnel_enabled,
	daemon_token_hash=excluded.daemon_token_hash,
	updated_at=excluded.updated_at`,
		c.ID, c.ArcadeSlug, c.Name, c.GameType, c.OBSCaptureSource, sourcesJSON, boolToInt(c.AutoSaveDisabled), boolToInt(c.TunnelEnabled), c.DaemonTokenHash,
		boolToInt(c.OBSConnected), boolToInt(c.RecordingActive), boolToInt(c.SplitSupported), c.RecordingError,
		c.DVRRetentionHours, c.DVRChunkCount, c.DVRSpanSec,
		c.OBSVersion, c.DaemonVersion, unixNanoOrZero(c.LastSeenAt), unixNanoOrZero(c.ActiveUntil), unixNanoOrZero(c.LastSplitAt),
		unixNanoOrZero(created), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) UpdateCabSettings(ctx context.Context, cabID string, settings CabSettings) error {
	// A nil pointer binds as NULL, so COALESCE keeps the stored value.
	res, err := s.db.ExecContext(ctx, `
UPDATE cabs SET
	name=COALESCE(?, name), game_type=COALESCE(?, game_type),
	obs_capture_source=COALESCE(?, obs_capture_source),
	auto_save_disabled=COALESCE(?, auto_save_disabled), tunnel_enabled=COALESCE(?, tunnel_enabled),
	updated_at=?
WHERE id=?`,
		settings.Name, settings.GameType, settings.OBSCaptureSource, settings.AutoSaveDisabled, settings.TunnelEnabled,
		unixNanoOrZero(time.Now().UTC()), cabID)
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

func (s *SQLiteStore) SetCabTokenHash(ctx context.Context, cabID, hash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE cabs SET daemon_token_hash=?, updated_at=? WHERE id=?`,
		hash, unixNanoOrZero(time.Now().UTC()), cabID)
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

const cabSelectCols = `id, arcade_slug, name, game_type, obs_capture_source, obs_sources_json, auto_save_disabled, tunnel_enabled, daemon_token_hash,
	obs_connected, recording_active, split_supported, recording_error,
	dvr_retention_hours, dvr_chunk_count, dvr_span_sec,
	obs_version, daemon_version, last_seen_at, active_until, last_split_at, created_at, updated_at`

func (s *SQLiteStore) GetCab(ctx context.Context, cabID string) (Cab, error) {
	return scanSQLiteCab(s.db.QueryRowContext(ctx, `SELECT `+cabSelectCols+` FROM cabs WHERE id = ?`, cabID))
}

func (s *SQLiteStore) GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error) {
	if tokenHash == "" {
		return Cab{}, ErrNotFound
	}
	return scanSQLiteCab(s.db.QueryRowContext(ctx, `SELECT `+cabSelectCols+` FROM cabs WHERE daemon_token_hash = ?`, tokenHash))
}

func (s *SQLiteStore) ListCabs(ctx context.Context) ([]Cab, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cabSelectCols+` FROM cabs ORDER BY name ASC, id ASC`)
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
	rows, err := s.db.QueryContext(ctx, `SELECT `+cabSelectCols+` FROM cabs WHERE arcade_slug = ? ORDER BY name ASC, id ASC`, arcadeSlug)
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

func (s *SQLiteStore) UpdateCabHeartbeat(ctx context.Context, cabID string, hb CabHeartbeat) error {
	seen := hb.SeenAt
	if seen.IsZero() {
		seen = time.Now().UTC()
	}
	sourcesJSON := "[]"
	if len(hb.OBSSources) > 0 {
		if b, err := json.Marshal(hb.OBSSources); err == nil {
			sourcesJSON = string(b)
		}
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE cabs SET
	obs_connected=?, recording_active=?, split_supported=?, recording_error=?,
	dvr_retention_hours=?, dvr_chunk_count=?, dvr_span_sec=?,
	obs_version=?, daemon_version=?, obs_sources_json=?, last_seen_at=?
WHERE id=?`,
		boolToInt(hb.OBSConnected), boolToInt(hb.RecordingActive), boolToInt(hb.SplitSupported), hb.RecordingError,
		hb.DVRRetentionHours, hb.DVRChunkCount, hb.DVRSpanSec,
		hb.OBSVersion, hb.DaemonVersion, sourcesJSON, unixNanoOrZero(seen), cabID)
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

func (s *SQLiteStore) TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE cabs SET active_until=? WHERE id=?`, unixNanoOrZero(activeUntil), cabID)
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

func (s *SQLiteStore) TouchCabSplit(ctx context.Context, cabID string, splitAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE cabs SET last_split_at=? WHERE id=?`, unixNanoOrZero(splitAt), cabID)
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

// --- Arcade profiles ---

func (s *SQLiteStore) UpsertArcadeProfile(ctx context.Context, p ArcadeProfile) error {
	p.ArcadeSlug = strings.ToLower(strings.TrimSpace(p.ArcadeSlug))
	p.UserSub = strings.TrimSpace(p.UserSub)
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	if p.ArcadeSlug == "" || p.UserSub == "" || p.DisplayName == "" {
		return errors.New("arcade_slug, user_sub, and display_name are required")
	}
	now := time.Now().UTC()
	created := p.CreatedAt
	if created.IsZero() {
		created = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO arcade_profiles (arcade_slug, user_sub, display_name, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(arcade_slug, user_sub) DO UPDATE SET
	display_name=excluded.display_name, updated_at=excluded.updated_at`,
		p.ArcadeSlug, p.UserSub, p.DisplayName, unixNanoOrZero(created), unixNanoOrZero(now))
	return err
}

func decodeGameTagsJSON(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return nil
	}
	return m
}

func (s *SQLiteStore) GetArcadeProfile(ctx context.Context, arcadeSlug, userSub string) (ArcadeProfile, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return ArcadeProfile{}, ErrNotFound
	}
	var (
		p                      ArcadeProfile
		refreshEnc, accessEnc  string
		gameTagsJSON           string
		autoSaveInt            int
		autoSaveEnabledAt      int64
		ytExpiry               int64
		created, updated       int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT arcade_slug, user_sub, display_name, game_tags_json, auto_save_sessions, auto_save_enabled_at, youtube_refresh_token_enc, youtube_access_token_enc, youtube_token_expiry, created_at, updated_at
FROM arcade_profiles WHERE arcade_slug = ? AND user_sub = ?`, arcadeSlug, userSub).
		Scan(&p.ArcadeSlug, &p.UserSub, &p.DisplayName, &gameTagsJSON, &autoSaveInt, &autoSaveEnabledAt, &refreshEnc, &accessEnc, &ytExpiry, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return ArcadeProfile{}, ErrNotFound
	}
	if err != nil {
		return ArcadeProfile{}, err
	}
	if p.YouTubeRefreshToken, err = s.box.Decrypt(refreshEnc); err != nil {
		return ArcadeProfile{}, fmt.Errorf("decrypt arcade youtube refresh token: %w", err)
	}
	if p.YouTubeAccessToken, err = s.box.Decrypt(accessEnc); err != nil {
		return ArcadeProfile{}, fmt.Errorf("decrypt arcade youtube access token: %w", err)
	}
	p.GameTags = decodeGameTagsJSON(gameTagsJSON)
	p.AutoSaveSessions = autoSaveInt != 0
	p.AutoSaveEnabledAt = fromUnixNano(autoSaveEnabledAt)
	p.YouTubeTokenExpiry = fromUnixNano(ytExpiry)
	p.CreatedAt = fromUnixNano(created)
	p.UpdatedAt = fromUnixNano(updated)
	return p, nil
}

func (s *SQLiteStore) SetArcadeProfileGameTag(ctx context.Context, arcadeSlug, userSub, gameType, tag string) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	gameType = strings.ToLower(strings.TrimSpace(gameType))
	tag = strings.TrimSpace(tag)
	if arcadeSlug == "" || userSub == "" || gameType == "" {
		return errors.New("arcade_slug, user_sub, and game_type are required")
	}
	tags := map[string]string{}
	if existing, err := s.GetArcadeProfile(ctx, arcadeSlug, userSub); err == nil {
		for k, v := range existing.GameTags {
			tags[k] = v
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if tag == "" {
		delete(tags, gameType)
	} else {
		tags[gameType] = tag
	}
	tagsJSON := ""
	if len(tags) > 0 {
		b, err := json.Marshal(tags)
		if err != nil {
			return err
		}
		tagsJSON = string(b)
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO arcade_profiles (arcade_slug, user_sub, display_name, game_tags_json, created_at, updated_at)
VALUES (?, ?, '', ?, ?, ?)
ON CONFLICT(arcade_slug, user_sub) DO UPDATE SET
	game_tags_json=excluded.game_tags_json,
	updated_at=excluded.updated_at`,
		arcadeSlug, userSub, tagsJSON, unixNanoOrZero(now), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) SetArcadeProfileAutoSave(ctx context.Context, arcadeSlug, userSub string, enabled bool, enabledAt time.Time) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return errors.New("arcade_slug and user_sub are required")
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO arcade_profiles (arcade_slug, user_sub, display_name, auto_save_sessions, auto_save_enabled_at, created_at, updated_at)
VALUES (?, ?, '', ?, ?, ?, ?)
ON CONFLICT(arcade_slug, user_sub) DO UPDATE SET
	auto_save_sessions=excluded.auto_save_sessions,
	auto_save_enabled_at=excluded.auto_save_enabled_at,
	updated_at=excluded.updated_at`,
		arcadeSlug, userSub, boolToInt(enabled), unixNanoOrZero(enabledAt), unixNanoOrZero(now), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) UpdateArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub, accessToken, refreshToken string, expiry time.Time) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return errors.New("arcade_slug and user_sub are required")
	}
	existing, err := s.GetArcadeProfile(ctx, arcadeSlug, userSub)
	if err == nil {
		if refreshToken == "" {
			refreshToken = existing.YouTubeRefreshToken
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	refreshEnc, err := s.box.Encrypt(refreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(accessToken)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO arcade_profiles (arcade_slug, user_sub, display_name, youtube_refresh_token_enc, youtube_access_token_enc, youtube_token_expiry, created_at, updated_at)
VALUES (?, ?, '', ?, ?, ?, ?, ?)
ON CONFLICT(arcade_slug, user_sub) DO UPDATE SET
	youtube_refresh_token_enc=excluded.youtube_refresh_token_enc,
	youtube_access_token_enc=excluded.youtube_access_token_enc,
	youtube_token_expiry=excluded.youtube_token_expiry,
	updated_at=excluded.updated_at`,
		arcadeSlug, userSub, refreshEnc, accessEnc, unixNanoOrZero(expiry), unixNanoOrZero(now), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) ClearArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub string) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE arcade_profiles SET youtube_refresh_token_enc='', youtube_access_token_enc='', youtube_token_expiry=0, updated_at=?
WHERE arcade_slug = ? AND user_sub = ?`,
		unixNanoOrZero(time.Now().UTC()), arcadeSlug, userSub)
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

func (s *SQLiteStore) ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]ArcadeProfile, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	if arcadeSlug == "" {
		return []ArcadeProfile{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT arcade_slug, user_sub, display_name, game_tags_json, auto_save_sessions, auto_save_enabled_at, created_at, updated_at
FROM arcade_profiles WHERE arcade_slug = ? ORDER BY display_name ASC, user_sub ASC`, arcadeSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ArcadeProfile{}
	for rows.Next() {
		var (
			p                 ArcadeProfile
			gameTagsJSON      string
			autoSaveInt       int
			autoSaveEnabledAt int64
			created, updated  int64
		)
		if err := rows.Scan(&p.ArcadeSlug, &p.UserSub, &p.DisplayName, &gameTagsJSON, &autoSaveInt, &autoSaveEnabledAt, &created, &updated); err != nil {
			return nil, err
		}
		p.GameTags = decodeGameTagsJSON(gameTagsJSON)
		p.AutoSaveSessions = autoSaveInt != 0
		p.AutoSaveEnabledAt = fromUnixNano(autoSaveEnabledAt)
		p.CreatedAt = fromUnixNano(created)
		p.UpdatedAt = fromUnixNano(updated)
		out = append(out, p)
	}
	return out, rows.Err()
}

// --- Cab members ---

func (s *SQLiteStore) UpsertCabMember(ctx context.Context, m CabMember) error {
	m.CabID = strings.TrimSpace(m.CabID)
	m.UserSub = strings.TrimSpace(m.UserSub)
	if m.CabID == "" || m.UserSub == "" {
		return errors.New("cab_id and user_sub are required")
	}
	now := time.Now().UTC()
	created := m.CreatedAt
	if created.IsZero() {
		if existing, err := s.GetCabMember(ctx, m.CabID, m.UserSub); err == nil {
			created = existing.CreatedAt
		} else if !errors.Is(err, ErrNotFound) {
			return err
		} else {
			created = now
		}
	}
	if m.Status == "" {
		m.Status = MemberPending
	}
	if m.Role == "" {
		m.Role = RoleMember
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO cab_members (cab_id, arcade_slug, user_sub, display_name, status, role, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cab_id, user_sub) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, display_name=excluded.display_name,
	status=excluded.status, role=excluded.role, updated_at=excluded.updated_at`,
		m.CabID, m.ArcadeSlug, m.UserSub, m.DisplayName, string(m.Status), string(m.Role),
		unixNanoOrZero(created), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) GetCabMember(ctx context.Context, cabID, userSub string) (CabMember, error) {
	cabID = strings.TrimSpace(cabID)
	userSub = strings.TrimSpace(userSub)
	if cabID == "" || userSub == "" {
		return CabMember{}, ErrNotFound
	}
	return scanSQLiteCabMember(s.db.QueryRowContext(ctx, `
SELECT cab_id, arcade_slug, user_sub, display_name, status, role, created_at, updated_at
FROM cab_members WHERE cab_id = ? AND user_sub = ?`, cabID, userSub))
}

func (s *SQLiteStore) ListCabMembers(ctx context.Context, cabID string) ([]CabMember, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT cab_id, arcade_slug, user_sub, display_name, status, role, created_at, updated_at
FROM cab_members WHERE cab_id = ? ORDER BY created_at ASC, user_sub ASC`, cabID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CabMember
	for rows.Next() {
		m, err := scanSQLiteCabMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListCabMembershipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string) ([]CabMember, error) {
	userSub = strings.TrimSpace(userSub)
	if userSub == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT cab_id, arcade_slug, user_sub, display_name, status, role, created_at, updated_at
FROM cab_members WHERE user_sub = ? AND arcade_slug = ? ORDER BY cab_id ASC`, userSub, arcadeSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CabMember
	for rows.Next() {
		m, err := scanSQLiteCabMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteCabMember(ctx context.Context, cabID, userSub string) error {
	cabID = strings.TrimSpace(cabID)
	userSub = strings.TrimSpace(userSub)
	if cabID == "" || userSub == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM cab_members WHERE cab_id = ? AND user_sub = ?`, cabID, userSub)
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

// --- Cab timelines ---

type sqliteDVRChunkMeta struct {
	ID                string    `json:"id"`
	Filename          string    `json:"filename"`
	StartTime         time.Time `json:"start_time"`
	EndTime           time.Time `json:"end_time"`
	DurationSec       float64   `json:"duration_sec"`
	SizeBytes         int64     `json:"size_bytes"`
	SpriteBlobKey     string    `json:"sprite_blob_key"`
	SpriteCols        int       `json:"sprite_cols"`
	SpriteRows        int       `json:"sprite_rows"`
	SpriteTileW       int       `json:"sprite_tile_w"`
	SpriteTileH       int       `json:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames"`
	SpriteByteLen      int64     `json:"sprite_byte_len,omitempty"`
	FrameSizes         []int     `json:"frame_sizes,omitempty"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty"`
}

func (s *SQLiteStore) UpsertCabTimeline(ctx context.Context, tl CabTimeline) error {
	tl.CabID = strings.TrimSpace(tl.CabID)
	if tl.CabID == "" {
		return errors.New("cab_id is required")
	}
	rawChunks := make([]sqliteDVRChunkMeta, len(tl.Chunks))
	for i, ch := range tl.Chunks {
		rawChunks[i] = sqliteDVRChunkMeta{
			ID:                 ch.ID,
			Filename:           ch.Filename,
			StartTime:          ch.StartTime.UTC(),
			EndTime:            ch.EndTime.UTC(),
			DurationSec:        ch.DurationSec,
			SizeBytes:          ch.SizeBytes,
			SpriteBlobKey:      ch.SpriteBlobKey,
			SpriteCols:         ch.SpriteCols,
			SpriteRows:         ch.SpriteRows,
			SpriteTileW:        ch.SpriteTileW,
			SpriteTileH:        ch.SpriteTileH,
			SpriteIntervalSec:  ch.SpriteIntervalSec,
			SpriteFrames:       ch.SpriteFrames,
			SpriteByteLen:      ch.SpriteByteLen,
			FrameSizes:         ch.FrameSizes,
			WaveformPeaks:      ch.WaveformPeaks,
			WaveformIntervalMs: ch.WaveformIntervalMs,
		}
	}
	chunksJSON, err := json.Marshal(rawChunks)
	if err != nil {
		return err
	}
	annJSON := "[]"
	if len(tl.Annotations) > 0 {
		if b, err := json.Marshal(tl.Annotations); err == nil {
			annJSON = string(b)
		}
	}
	songsJSON := "[]"
	if len(tl.Songs) > 0 {
		if b, err := json.Marshal(tl.Songs); err == nil {
			songsJSON = string(b)
		}
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO cab_timelines (cab_id, arcade_slug, chunks_json, annotations_json, songs_json, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(cab_id) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, chunks_json=excluded.chunks_json, annotations_json=excluded.annotations_json, songs_json=excluded.songs_json, updated_at=excluded.updated_at`,
		tl.CabID, tl.ArcadeSlug, string(chunksJSON), annJSON, songsJSON, unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) GetCabTimeline(ctx context.Context, cabID string) (CabTimeline, error) {
	cabID = strings.TrimSpace(cabID)
	if cabID == "" {
		return CabTimeline{}, ErrNotFound
	}
	var (
		tl         CabTimeline
		chunksJSON string
		annJSON    string
		songsJSON  string
		updated    int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT cab_id, arcade_slug, chunks_json, annotations_json, songs_json, updated_at
FROM cab_timelines WHERE cab_id = ?`, cabID).Scan(&tl.CabID, &tl.ArcadeSlug, &chunksJSON, &annJSON, &songsJSON, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return CabTimeline{}, ErrNotFound
	}
	if err != nil {
		return CabTimeline{}, err
	}
	var rawChunks []sqliteDVRChunkMeta
	if err := json.Unmarshal([]byte(chunksJSON), &rawChunks); err != nil {
		return CabTimeline{}, fmt.Errorf("decode timeline chunks: %w", err)
	}
	tl.Chunks = make([]DVRChunkMeta, len(rawChunks))
	for i, ch := range rawChunks {
		tl.Chunks[i] = DVRChunkMeta{
			ID:                 ch.ID,
			Filename:           ch.Filename,
			StartTime:          ch.StartTime.UTC(),
			EndTime:            ch.EndTime.UTC(),
			DurationSec:        ch.DurationSec,
			SizeBytes:          ch.SizeBytes,
			SpriteBlobKey:      ch.SpriteBlobKey,
			SpriteCols:         ch.SpriteCols,
			SpriteRows:         ch.SpriteRows,
			SpriteTileW:        ch.SpriteTileW,
			SpriteTileH:        ch.SpriteTileH,
			SpriteIntervalSec:  ch.SpriteIntervalSec,
			SpriteFrames:       ch.SpriteFrames,
			SpriteByteLen:      ch.SpriteByteLen,
			FrameSizes:         ch.FrameSizes,
			WaveformPeaks:      ch.WaveformPeaks,
			WaveformIntervalMs: ch.WaveformIntervalMs,
		}
	}
	if strings.TrimSpace(annJSON) != "" && annJSON != "[]" {
		var anns []DVRAnnotation
		if err := json.Unmarshal([]byte(annJSON), &anns); err == nil {
			for i := range anns {
				anns[i].StartTime = anns[i].StartTime.UTC()
				anns[i].EndTime = anns[i].EndTime.UTC()
			}
			tl.Annotations = anns
		}
	}
	if strings.TrimSpace(songsJSON) != "" && songsJSON != "[]" {
		var songs []DVRSongAnnotation
		if err := json.Unmarshal([]byte(songsJSON), &songs); err == nil {
			for i := range songs {
				songs[i].StartTime = songs[i].StartTime.UTC()
				songs[i].EndTime = songs[i].EndTime.UTC()
			}
			tl.Songs = songs
		}
	}
	tl.UpdatedAt = fromUnixNano(updated)
	return tl, nil
}

// --- Clips ---

const clipSelectCols = `id, arcade_slug, cab_id, cab_name, user_sub, title,
	start_time, end_time, duration_sec, size_bytes, bytes_uploaded,
	status, status_detail, video_blob_key, error_message, auto_saved, created_at, updated_at, expires_at`

func (s *SQLiteStore) CreateClip(ctx context.Context, c Clip) error {
	now := time.Now().UTC()
	created := c.CreatedAt
	if created.IsZero() {
		created = now
	}
	statusVal := c.Status
	if statusVal == "" {
		statusVal = ClipStatusQueued
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO clips (`+clipSelectCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.ArcadeSlug, c.CabID, c.CabName, c.UserSub, c.Title,
		unixNanoOrZero(c.StartTime), unixNanoOrZero(c.EndTime), c.DurationSec, c.SizeBytes, c.BytesUploaded,
		string(statusVal), c.StatusDetail, c.VideoBlobKey, c.ErrorMessage, boolToInt(c.AutoSaved),
		unixNanoOrZero(created), unixNanoOrZero(now), unixNanoOrZero(c.ExpiresAt))
	return err
}

func (s *SQLiteStore) UpdateClip(ctx context.Context, c Clip) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE clips SET
	arcade_slug=?, cab_name=?, title=?, start_time=?, end_time=?, duration_sec=?,
	size_bytes=?, bytes_uploaded=?, status=?, status_detail=?, video_blob_key=?,
	error_message=?, auto_saved=?, updated_at=?, expires_at=?
WHERE id=?`,
		c.ArcadeSlug, c.CabName, c.Title, unixNanoOrZero(c.StartTime), unixNanoOrZero(c.EndTime), c.DurationSec,
		c.SizeBytes, c.BytesUploaded, string(c.Status), c.StatusDetail, c.VideoBlobKey,
		c.ErrorMessage, boolToInt(c.AutoSaved), unixNanoOrZero(time.Now().UTC()), unixNanoOrZero(c.ExpiresAt), c.ID)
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

func (s *SQLiteStore) GetClip(ctx context.Context, clipID string) (Clip, error) {
	if strings.TrimSpace(clipID) == "" {
		return Clip{}, ErrNotFound
	}
	return scanSQLiteClip(s.db.QueryRowContext(ctx, `SELECT `+clipSelectCols+` FROM clips WHERE id = ?`, clipID))
}

func (s *SQLiteStore) DeleteClip(ctx context.Context, clipID string) error {
	clipID = strings.TrimSpace(clipID)
	if clipID == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM clips WHERE id = ?`, clipID)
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

func (s *SQLiteStore) ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Clip, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+clipSelectCols+` FROM clips WHERE user_sub = ? AND arcade_slug = ? ORDER BY created_at DESC LIMIT ?`,
		userSub, arcadeSlug, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Clip
	for rows.Next() {
		c, err := scanSQLiteClip(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListPendingClipsByCab(ctx context.Context, cabID string, limit int) ([]Clip, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+clipSelectCols+` FROM clips WHERE cab_id = ? AND status = ? ORDER BY auto_saved ASC, created_at ASC LIMIT ?`,
		cabID, string(ClipStatusQueued), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Clip
	for rows.Next() {
		c, err := scanSQLiteClip(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Auto-save claims ---

func (s *SQLiteStore) RecordAutoSaveClaim(ctx context.Context, claimID string, expiresAt time.Time) (bool, error) {
	claimID = strings.TrimSpace(claimID)
	if claimID == "" {
		return false, errors.New("claim id is required")
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM auto_save_claims WHERE expires_at > 0 AND expires_at < ?`, unixNanoOrZero(time.Now().UTC()))
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO auto_save_claims (id, expires_at) VALUES (?, ?)`,
		claimID, unixNanoOrZero(expiresAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *SQLiteStore) DeleteAutoSaveClaim(ctx context.Context, claimID string) error {
	claimID = strings.TrimSpace(claimID)
	if claimID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM auto_save_claims WHERE id = ?`, claimID)
	return err
}

// --- Upload jobs ---

const jobSelectCols = `id, arcade_slug, cab_id, cab_name, clip_id, user_sub, title,
	status, status_detail, bytes_uploaded, bytes_total, duration_sec,
	youtube_video_id, error_code, error_message, archived, created_at, updated_at`

func (s *SQLiteStore) CreateJob(ctx context.Context, j Job) error {
	now := time.Now().UTC()
	created := j.CreatedAt
	if created.IsZero() {
		created = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (`+jobSelectCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.ArcadeSlug, j.CabID, j.CabName, j.ClipID, j.UserSub, j.Title,
		string(j.Status), j.StatusDetail, j.BytesUploaded, j.BytesTotal, j.DurationSec,
		j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage, boolToInt(j.Archived), unixNanoOrZero(created), unixNanoOrZero(now))
	return err
}

func (s *SQLiteStore) UpdateJob(ctx context.Context, j Job) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE jobs SET arcade_slug=?, status=?, status_detail=?, bytes_uploaded=?, bytes_total=?, duration_sec=?,
                youtube_video_id=?, error_code=?, error_message=?, archived=?, updated_at=?
WHERE id=?`,
		j.ArcadeSlug, string(j.Status), j.StatusDetail, j.BytesUploaded, j.BytesTotal, j.DurationSec,
		j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage, boolToInt(j.Archived), unixNanoOrZero(time.Now().UTC()), j.ID)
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

func (s *SQLiteStore) GetJob(ctx context.Context, jobID string) (Job, error) {
	if strings.TrimSpace(jobID) == "" {
		return Job{}, ErrNotFound
	}
	return scanSQLiteJob(s.db.QueryRowContext(ctx, `SELECT `+jobSelectCols+` FROM jobs WHERE id = ?`, jobID))
}

func (s *SQLiteStore) ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+jobSelectCols+` FROM jobs WHERE user_sub = ? AND arcade_slug = ? ORDER BY created_at DESC LIMIT ?`,
		userSub, arcadeSlug, limit)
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
SELECT `+jobSelectCols+` FROM jobs WHERE cab_id = ? AND status = ? ORDER BY created_at ASC LIMIT ?`,
		cabID, string(JobStatusQueued), limit)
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

// --- Commands ---

const commandSelectCols = `id, arcade_slug, cab_id, type, requested_by_sub, status, status_detail, error_message, result_json, created_at, updated_at, expires_at`

func (s *SQLiteStore) CreateCommand(ctx context.Context, cmd Command) error {
	now := time.Now().UTC()
	created := cmd.CreatedAt
	if created.IsZero() {
		created = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO commands (`+commandSelectCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cmd.ID, cmd.ArcadeSlug, cmd.CabID, cmd.Type, cmd.RequestedBySub,
		string(cmd.Status), cmd.StatusDetail, cmd.ErrorMessage, cmd.ResultJSON,
		unixNanoOrZero(created), unixNanoOrZero(now), unixNanoOrZero(cmd.ExpiresAt))
	return err
}

func (s *SQLiteStore) GetCommand(ctx context.Context, cmdID string) (Command, error) {
	if strings.TrimSpace(cmdID) == "" {
		return Command{}, ErrNotFound
	}
	return scanSQLiteCommand(s.db.QueryRowContext(ctx, `SELECT `+commandSelectCols+` FROM commands WHERE id = ?`, cmdID))
}

func (s *SQLiteStore) UpdateCommand(ctx context.Context, cmd Command) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE commands SET arcade_slug=?, status=?, status_detail=?, error_message=?, result_json=?, updated_at=? WHERE id=?`,
		cmd.ArcadeSlug, string(cmd.Status), cmd.StatusDetail, cmd.ErrorMessage, cmd.ResultJSON, unixNanoOrZero(time.Now().UTC()), cmd.ID)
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

func (s *SQLiteStore) ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+commandSelectCols+` FROM commands WHERE cab_id = ? AND status = ? ORDER BY created_at ASC LIMIT 10`,
		cabID, string(CommandPending))
	if err != nil {
		return nil, err
	}
	var scanned []Command
	for rows.Next() {
		cmd, err := scanSQLiteCommand(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		scanned = append(scanned, cmd)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	// Close rows before issuing UPDATE statements on the single-connection SQLite pool.
	_ = rows.Close()

	var out []Command
	for _, cmd := range scanned {
		if !cmd.ExpiresAt.IsZero() && now.After(cmd.ExpiresAt) {
			cmd.Status = CommandFailed
			cmd.ErrorMessage = "Timed out waiting for cab daemon"
			cmd.StatusDetail = "Timed out waiting for cab daemon"
			_ = s.UpdateCommand(ctx, cmd)
			continue
		}
		out = append(out, cmd)
	}
	return out, nil
}

// --- Row scanners ---

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSQLiteInviteCode(sc rowScanner) (InviteCode, error) {
	var (
		inv                     InviteCode
		kind                    string
		redeemedAt, created, exp int64
	)
	err := sc.Scan(&inv.Code, &kind, &inv.ArcadeSlug, &inv.Label, &inv.CreatedBySub, &inv.RedeemedBySub, &redeemedAt, &created, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return InviteCode{}, ErrNotFound
	}
	if err != nil {
		return InviteCode{}, err
	}
	inv.Kind = InviteKind(kind)
	inv.RedeemedAt = fromUnixNano(redeemedAt)
	inv.CreatedAt = fromUnixNano(created)
	inv.ExpiresAt = fromUnixNano(exp)
	return inv, nil
}

func scanSQLiteArcade(sc rowScanner) (Arcade, error) {
	var (
		a                Arcade
		adminsJSON       string
		created, updated int64
	)
	err := sc.Scan(&a.Slug, &a.Name, &a.OwnerSub, &adminsJSON, &a.Timezone, &a.TitlePrefix, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Arcade{}, ErrNotFound
	}
	if err != nil {
		return Arcade{}, err
	}
	_ = json.Unmarshal([]byte(adminsJSON), &a.AdminSubs)
	a.AdminSubs = NormalizeIDs(a.AdminSubs)
	a.CreatedAt = fromUnixNano(created)
	a.UpdatedAt = fromUnixNano(updated)
	return a, nil
}

func scanSQLiteCab(sc rowScanner) (Cab, error) {
	var (
		c                                                  Cab
		obsSourcesJSON                                     string
		autoSaveDisabled, tunnelEnabled                    int
		obsConn, recAct, splitSup                          int
		lastSeen, activeUntil, lastSplit, created, updated int64
	)
	err := sc.Scan(
		&c.ID, &c.ArcadeSlug, &c.Name, &c.GameType, &c.OBSCaptureSource, &obsSourcesJSON, &autoSaveDisabled, &tunnelEnabled, &c.DaemonTokenHash,
		&obsConn, &recAct, &splitSup, &c.RecordingError,
		&c.DVRRetentionHours, &c.DVRChunkCount, &c.DVRSpanSec,
		&c.OBSVersion, &c.DaemonVersion, &lastSeen, &activeUntil, &lastSplit, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Cab{}, ErrNotFound
	}
	if err != nil {
		return Cab{}, err
	}
	if strings.TrimSpace(obsSourcesJSON) != "" && obsSourcesJSON != "[]" {
		_ = json.Unmarshal([]byte(obsSourcesJSON), &c.OBSSources)
	}
	c.AutoSaveDisabled = autoSaveDisabled != 0
	c.TunnelEnabled = tunnelEnabled != 0
	c.OBSConnected = obsConn != 0
	c.RecordingActive = recAct != 0
	c.SplitSupported = splitSup != 0
	c.LastSeenAt = fromUnixNano(lastSeen)
	c.ActiveUntil = fromUnixNano(activeUntil)
	c.LastSplitAt = fromUnixNano(lastSplit)
	c.CreatedAt = fromUnixNano(created)
	c.UpdatedAt = fromUnixNano(updated)
	return c, nil
}

func scanSQLiteCabMember(sc rowScanner) (CabMember, error) {
	var (
		m                CabMember
		status, role     string
		created, updated int64
	)
	err := sc.Scan(&m.CabID, &m.ArcadeSlug, &m.UserSub, &m.DisplayName, &status, &role, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return CabMember{}, ErrNotFound
	}
	if err != nil {
		return CabMember{}, err
	}
	m.Status = MemberStatus(status)
	m.Role = MemberRole(role)
	m.CreatedAt = fromUnixNano(created)
	m.UpdatedAt = fromUnixNano(updated)
	return m, nil
}

func scanSQLiteClip(sc rowScanner) (Clip, error) {
	var (
		c                                     Clip
		status                                string
		autoSaved                             int
		start, end, created, updated, expires int64
	)
	err := sc.Scan(
		&c.ID, &c.ArcadeSlug, &c.CabID, &c.CabName, &c.UserSub, &c.Title,
		&start, &end, &c.DurationSec, &c.SizeBytes, &c.BytesUploaded,
		&status, &c.StatusDetail, &c.VideoBlobKey, &c.ErrorMessage, &autoSaved, &created, &updated, &expires,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Clip{}, ErrNotFound
	}
	if err != nil {
		return Clip{}, err
	}
	c.Status = ClipStatus(status)
	c.AutoSaved = autoSaved != 0
	c.StartTime = fromUnixNano(start)
	c.EndTime = fromUnixNano(end)
	c.CreatedAt = fromUnixNano(created)
	c.UpdatedAt = fromUnixNano(updated)
	c.ExpiresAt = fromUnixNano(expires)
	return c, nil
}

func scanSQLiteJob(sc rowScanner) (Job, error) {
	var (
		j                Job
		status           string
		archived         int
		created, updated int64
	)
	err := sc.Scan(
		&j.ID, &j.ArcadeSlug, &j.CabID, &j.CabName, &j.ClipID, &j.UserSub, &j.Title,
		&status, &j.StatusDetail, &j.BytesUploaded, &j.BytesTotal, &j.DurationSec,
		&j.YouTubeVideoID, &j.ErrorCode, &j.ErrorMessage, &archived, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j.Status = JobStatus(status)
	j.Archived = archived != 0
	j.CreatedAt = fromUnixNano(created)
	j.UpdatedAt = fromUnixNano(updated)
	j.CanRetry = j.Status == JobStatusFailed
	return j, nil
}

func scanSQLiteCommand(sc rowScanner) (Command, error) {
	var (
		c                         Command
		status                    string
		created, updated, expires int64
	)
	err := sc.Scan(
		&c.ID, &c.ArcadeSlug, &c.CabID, &c.Type, &c.RequestedBySub,
		&status, &c.StatusDetail, &c.ErrorMessage, &c.ResultJSON, &created, &updated, &expires,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	c.Status = CommandStatus(status)
	c.CreatedAt = fromUnixNano(created)
	c.UpdatedAt = fromUnixNano(updated)
	c.ExpiresAt = fromUnixNano(expires)
	return c, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
