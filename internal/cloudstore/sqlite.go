package cloudstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	game_tag_linked_at_json TEXT NOT NULL DEFAULT '',
	auto_save_sessions INTEGER NOT NULL DEFAULT 0,
	auto_save_enabled_at INTEGER NOT NULL DEFAULT 0,
	access_status TEXT NOT NULL DEFAULT '',
	access_auto_save INTEGER NOT NULL DEFAULT 0,
	access_live_view INTEGER NOT NULL DEFAULT 0,
	access_live_view_level TEXT NOT NULL DEFAULT '',
	access_requested_at INTEGER NOT NULL DEFAULT 0,
	youtube_refresh_token_enc TEXT NOT NULL DEFAULT '',
	youtube_access_token_enc TEXT NOT NULL DEFAULT '',
	youtube_token_expiry INTEGER NOT NULL DEFAULT 0,
	youtube_default_title_template TEXT NOT NULL DEFAULT '',
	youtube_default_description TEXT NOT NULL DEFAULT '',
	youtube_default_privacy TEXT NOT NULL DEFAULT '',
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
	low_bitrate_preview INTEGER NOT NULL DEFAULT 0,
	setup_game_skipped INTEGER NOT NULL DEFAULT 0,
	live_retention_hours INTEGER NOT NULL DEFAULT 0,
	clip_retention_days INTEGER NOT NULL DEFAULT 0,
	max_clips_per_user INTEGER NOT NULL DEFAULT 0,
	split_minutes INTEGER NOT NULL DEFAULT 0,
	keep_recording INTEGER,
	log_upload INTEGER NOT NULL DEFAULT 0,
	report_json TEXT NOT NULL DEFAULT '',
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

CREATE TABLE IF NOT EXISTS cab_timelines (
	cab_id TEXT PRIMARY KEY REFERENCES cabs(id) ON DELETE CASCADE,
	arcade_slug TEXT NOT NULL DEFAULT '',
	chunks_json TEXT NOT NULL DEFAULT '[]',
	hls_generations_json TEXT NOT NULL DEFAULT '[]',
	hls_media_sequence INTEGER NOT NULL DEFAULT 0,
	hls_discontinuity_sequence INTEGER NOT NULL DEFAULT 0,
	hls_playlist_epoch INTEGER NOT NULL DEFAULT 0,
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
	result TEXT NOT NULL DEFAULT '',
	song_json TEXT NOT NULL DEFAULT '',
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
	description TEXT NOT NULL DEFAULT '',
	privacy TEXT NOT NULL DEFAULT '',
	youtube_privacy TEXT NOT NULL DEFAULT '',
	error_code TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	archived INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0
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
	if _, err := s.db.Exec(schema + logsSchema); err != nil {
		return err
	}
	alters := []string{
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_refresh_token_enc TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_access_token_enc TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_token_expiry INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_default_title_template TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_default_description TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN youtube_default_privacy TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN game_tags_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN game_tag_linked_at_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN auto_save_sessions INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN auto_save_enabled_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN access_status TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN access_auto_save INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN access_live_view INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE arcade_profiles ADD COLUMN access_live_view_level TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE arcade_profiles ADD COLUMN access_requested_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN game_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cabs ADD COLUMN obs_capture_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cabs ADD COLUMN obs_sources_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cabs ADD COLUMN auto_save_disabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN low_bitrate_preview INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN setup_game_skipped INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN live_retention_hours INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN clip_retention_days INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN max_clips_per_user INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN split_minutes INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN keep_recording INTEGER`,
		`ALTER TABLE cabs ADD COLUMN log_upload INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cabs ADD COLUMN report_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cab_timelines ADD COLUMN hls_generations_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE cab_timelines ADD COLUMN hls_media_sequence INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cab_timelines ADD COLUMN hls_discontinuity_sequence INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cab_timelines ADD COLUMN hls_playlist_epoch INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE cab_timelines ADD COLUMN annotations_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE cab_timelines ADD COLUMN songs_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE clips ADD COLUMN auto_saved INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE clips ADD COLUMN result TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE clips ADD COLUMN song_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commands ADD COLUMN result_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN privacy TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN youtube_privacy TEXT NOT NULL DEFAULT ''`,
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

func (s *SQLiteStore) UpdateArcade(ctx context.Context, slug string, update func(*Arcade) error) (Arcade, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return Arcade{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Arcade{}, err
	}
	defer func() { _ = tx.Rollback() }()

	a, err := scanSQLiteArcade(tx.QueryRowContext(ctx, `
SELECT slug, name, owner_sub, admin_subs_json, timezone, title_prefix, created_at, updated_at
FROM arcades WHERE slug = ?`, key))
	if err != nil {
		return Arcade{}, err
	}
	if err := update(&a); err != nil {
		return Arcade{}, err
	}
	a.Slug = key
	a.OwnerSub = strings.TrimSpace(a.OwnerSub)
	a.AdminSubs = NormalizeIDs(a.AdminSubs)
	now := time.Now().UTC()
	a.UpdatedAt = now
	adminsJSON, _ := json.Marshal(a.AdminSubs)
	if _, err := tx.ExecContext(ctx, `
UPDATE arcades SET name=?, owner_sub=?, admin_subs_json=?, timezone=?, title_prefix=?, updated_at=?
WHERE slug=?`,
		a.Name, a.OwnerSub, string(adminsJSON), a.Timezone, a.TitlePrefix, unixNanoOrZero(now), key); err != nil {
		return Arcade{}, err
	}
	if err := tx.Commit(); err != nil {
		return Arcade{}, err
	}
	return a, nil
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM arcades WHERE slug = ?`, key)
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM arcade_profiles WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM invite_codes WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cab_timelines WHERE arcade_slug = ? OR cab_id IN (SELECT id FROM cabs WHERE arcade_slug = ?)`, key, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cabs WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM clips WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM commands WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM problem_reports WHERE arcade_slug = ?`, key); err != nil {
		return err
	}
	return tx.Commit()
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
	id, arcade_slug, name, game_type, obs_capture_source, obs_sources_json, auto_save_disabled, low_bitrate_preview, setup_game_skipped,
	live_retention_hours, clip_retention_days, max_clips_per_user, split_minutes, keep_recording, log_upload, report_json, daemon_token_hash,
	obs_connected, recording_active, split_supported, recording_error,
	dvr_retention_hours, dvr_chunk_count, dvr_span_sec,
	obs_version, daemon_version, last_seen_at, active_until, last_split_at, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, name=excluded.name,
	game_type=excluded.game_type, obs_capture_source=excluded.obs_capture_source,
	auto_save_disabled=excluded.auto_save_disabled, low_bitrate_preview=excluded.low_bitrate_preview,
	setup_game_skipped=excluded.setup_game_skipped,
	live_retention_hours=excluded.live_retention_hours, clip_retention_days=excluded.clip_retention_days,
	max_clips_per_user=excluded.max_clips_per_user, split_minutes=excluded.split_minutes, keep_recording=excluded.keep_recording,
	log_upload=excluded.log_upload,
	daemon_token_hash=excluded.daemon_token_hash,
	updated_at=excluded.updated_at`,
		c.ID, c.ArcadeSlug, c.Name, c.GameType, c.OBSCaptureSource, sourcesJSON, boolToInt(c.AutoSaveDisabled), boolToInt(c.LowBitratePreview), boolToInt(c.SetupGameSkipped),
		c.LiveRetentionHours, c.ClipRetentionDays, c.MaxClipsPerUser, c.SplitMinutes, c.KeepRecording, boolToInt(c.LogUpload), marshalCabReport(c.Report), c.DaemonTokenHash,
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
	auto_save_disabled=COALESCE(?, auto_save_disabled), low_bitrate_preview=COALESCE(?, low_bitrate_preview),
	setup_game_skipped=COALESCE(?, setup_game_skipped),
	live_retention_hours=COALESCE(?, live_retention_hours), clip_retention_days=COALESCE(?, clip_retention_days),
	max_clips_per_user=COALESCE(?, max_clips_per_user), split_minutes=COALESCE(?, split_minutes),
	keep_recording=COALESCE(?, keep_recording), log_upload=COALESCE(?, log_upload),
	updated_at=?
WHERE id=?`,
		settings.Name, settings.GameType, settings.OBSCaptureSource, settings.AutoSaveDisabled, settings.LowBitratePreview, settings.SetupGameSkipped,
		settings.LiveRetentionHours, settings.ClipRetentionDays, settings.MaxClipsPerUser, settings.SplitMinutes, settings.KeepRecording, settings.LogUpload,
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

const cabSelectCols = `id, arcade_slug, name, game_type, obs_capture_source, obs_sources_json, auto_save_disabled, low_bitrate_preview, setup_game_skipped,
	live_retention_hours, clip_retention_days, max_clips_per_user, split_minutes, keep_recording, log_upload, report_json, daemon_token_hash,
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM cabs WHERE id = ?`, cabID)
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM cab_timelines WHERE cab_id = ?`, cabID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM clips WHERE cab_id = ?`, cabID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE cab_id = ?`, cabID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM commands WHERE cab_id = ?`, cabID); err != nil {
		return err
	}
	return tx.Commit()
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
	obs_version=?, daemon_version=?, obs_sources_json=?, report_json=?, last_seen_at=?
WHERE id=?`,
		boolToInt(hb.OBSConnected), boolToInt(hb.RecordingActive), boolToInt(hb.SplitSupported), hb.RecordingError,
		hb.DVRRetentionHours, hb.DVRChunkCount, hb.DVRSpanSec,
		hb.OBSVersion, hb.DaemonVersion, sourcesJSON, marshalCabReport(hb.Report), unixNanoOrZero(seen), cabID)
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

func decodeGameTagLinkedAtJSON(raw string) map[string]time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var m map[string]time.Time
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return nil
	}
	return normalizeGameTagLinkedAt(m)
}

func normalizeGameTagLinkedAt(in map[string]time.Time) map[string]time.Time {
	if len(in) == 0 {
		return nil
	}
	var out map[string]time.Time
	for k, v := range in {
		if v.IsZero() {
			continue
		}
		if out == nil {
			out = make(map[string]time.Time, len(in))
		}
		out[k] = v.UTC()
	}
	return out
}

func encodeGameTagLinkedAtJSON(m map[string]time.Time) (string, error) {
	m = normalizeGameTagLinkedAt(m)
	if len(m) == 0 {
		return "", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (s *SQLiteStore) GetArcadeProfile(ctx context.Context, arcadeSlug, userSub string) (ArcadeProfile, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return ArcadeProfile{}, ErrNotFound
	}
	var (
		p                     ArcadeProfile
		refreshEnc, accessEnc string
		gameTagsJSON          string
		gameTagLinkedAtJSON   string
		autoSaveInt           int
		autoSaveEnabledAt     int64
		accessRequestedAt     int64
		ytExpiry              int64
		created, updated      int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT arcade_slug, user_sub, display_name, game_tags_json, game_tag_linked_at_json, auto_save_sessions, auto_save_enabled_at, access_status, access_auto_save, access_live_view, access_live_view_level, access_requested_at, youtube_refresh_token_enc, youtube_access_token_enc, youtube_token_expiry, youtube_default_title_template, youtube_default_description, youtube_default_privacy, created_at, updated_at
FROM arcade_profiles WHERE arcade_slug = ? AND user_sub = ?`, arcadeSlug, userSub).
		Scan(&p.ArcadeSlug, &p.UserSub, &p.DisplayName, &gameTagsJSON, &gameTagLinkedAtJSON, &autoSaveInt, &autoSaveEnabledAt, &p.Access.Status, &p.Access.AutoSave, &p.Access.LiveView, &p.Access.LiveViewLevel, &accessRequestedAt, &refreshEnc, &accessEnc, &ytExpiry, &p.YouTubeDefaults.TitleTemplate, &p.YouTubeDefaults.Description, &p.YouTubeDefaults.Privacy, &created, &updated)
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
	p.GameTagLinkedAt = decodeGameTagLinkedAtJSON(gameTagLinkedAtJSON)
	p.AutoSaveSessions = autoSaveInt != 0
	p.AutoSaveEnabledAt = fromUnixNano(autoSaveEnabledAt)
	p.Access.RequestedAt = fromUnixNano(accessRequestedAt)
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingTagsJSON, existingLinkedJSON string
	err = tx.QueryRowContext(ctx, `
SELECT game_tags_json, game_tag_linked_at_json FROM arcade_profiles WHERE arcade_slug = ? AND user_sub = ?`,
		arcadeSlug, userSub).Scan(&existingTagsJSON, &existingLinkedJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	tags := decodeGameTagsJSON(existingTagsJSON)
	if tags == nil {
		tags = map[string]string{}
	}
	linkedAt := decodeGameTagLinkedAtJSON(existingLinkedJSON)
	if linkedAt == nil {
		linkedAt = map[string]time.Time{}
	}

	now := time.Now().UTC()
	if tag == "" {
		delete(tags, gameType)
		delete(linkedAt, gameType)
	} else if tags[gameType] != tag {
		tags[gameType] = tag
		linkedAt[gameType] = now
	}

	tagsJSON := ""
	if len(tags) > 0 {
		b, err := json.Marshal(tags)
		if err != nil {
			return err
		}
		tagsJSON = string(b)
	}
	linkedJSON, err := encodeGameTagLinkedAtJSON(linkedAt)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO arcade_profiles (arcade_slug, user_sub, display_name, game_tags_json, game_tag_linked_at_json, created_at, updated_at)
VALUES (?, ?, '', ?, ?, ?, ?)
ON CONFLICT(arcade_slug, user_sub) DO UPDATE SET
	game_tags_json=excluded.game_tags_json,
	game_tag_linked_at_json=excluded.game_tag_linked_at_json,
	updated_at=excluded.updated_at`,
		arcadeSlug, userSub, tagsJSON, linkedJSON, unixNanoOrZero(now), unixNanoOrZero(now)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) EnsureArcadeProfileGameTagLinkedAt(ctx context.Context, arcadeSlug, userSub, gameType string, at time.Time) (time.Time, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	gameType = strings.ToLower(strings.TrimSpace(gameType))
	if arcadeSlug == "" || userSub == "" || gameType == "" {
		return time.Time{}, errors.New("arcade_slug, user_sub, and game_type are required")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingLinkedJSON string
	err = tx.QueryRowContext(ctx, `
SELECT game_tag_linked_at_json FROM arcade_profiles WHERE arcade_slug = ? AND user_sub = ?`,
		arcadeSlug, userSub).Scan(&existingLinkedJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	linkedAt := decodeGameTagLinkedAtJSON(existingLinkedJSON)
	if existing := linkedAt[gameType]; !existing.IsZero() {
		return existing, nil
	}
	if linkedAt == nil {
		linkedAt = map[string]time.Time{}
	}
	linkedAt[gameType] = at
	linkedJSON, err := encodeGameTagLinkedAtJSON(linkedAt)
	if err != nil {
		return time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE arcade_profiles SET game_tag_linked_at_json=?, updated_at=? WHERE arcade_slug = ? AND user_sub = ?`,
		linkedJSON, unixNanoOrZero(time.Now().UTC()), arcadeSlug, userSub); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return at, nil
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

func (s *SQLiteStore) UpdateArcadeProfileAccess(ctx context.Context, arcadeSlug, userSub string, update func(*PlayerAccess) error) (PlayerAccess, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlayerAccess{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var access PlayerAccess
	var requestedAt int64
	err = tx.QueryRowContext(ctx, `
SELECT access_status, access_auto_save, access_live_view, access_live_view_level, access_requested_at
FROM arcade_profiles WHERE arcade_slug = ? AND user_sub = ?`, arcadeSlug, userSub).
		Scan(&access.Status, &access.AutoSave, &access.LiveView, &access.LiveViewLevel, &requestedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PlayerAccess{}, ErrNotFound
	}
	if err != nil {
		return PlayerAccess{}, err
	}
	access.RequestedAt = fromUnixNano(requestedAt)
	if err := update(&access); err != nil {
		return PlayerAccess{}, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE arcade_profiles SET access_status = ?, access_auto_save = ?, access_live_view = ?, access_live_view_level = ?, access_requested_at = ?, updated_at = ?
WHERE arcade_slug = ? AND user_sub = ?`,
		string(access.Status), boolToInt(access.AutoSave), boolToInt(access.LiveView), string(access.LiveViewLevel), unixNanoOrZero(access.RequestedAt),
		unixNanoOrZero(time.Now()), arcadeSlug, userSub); err != nil {
		return PlayerAccess{}, err
	}
	return access, tx.Commit()
}

func (s *SQLiteStore) UpdateArcadeProfileYouTubeDefaults(ctx context.Context, arcadeSlug, userSub string, update func(*YouTubeDefaults) error) (YouTubeDefaults, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return YouTubeDefaults{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var d YouTubeDefaults
	err = tx.QueryRowContext(ctx, `
SELECT youtube_default_title_template, youtube_default_description, youtube_default_privacy
FROM arcade_profiles WHERE arcade_slug = ? AND user_sub = ?`, arcadeSlug, userSub).Scan(&d.TitleTemplate, &d.Description, &d.Privacy)
	if errors.Is(err, sql.ErrNoRows) {
		return YouTubeDefaults{}, ErrNotFound
	}
	if err != nil {
		return YouTubeDefaults{}, err
	}
	if err := update(&d); err != nil {
		return YouTubeDefaults{}, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE arcade_profiles SET youtube_default_title_template = ?, youtube_default_description = ?, youtube_default_privacy = ?, updated_at = ?
WHERE arcade_slug = ? AND user_sub = ?`,
		d.TitleTemplate, d.Description, string(d.Privacy), unixNanoOrZero(time.Now()), arcadeSlug, userSub); err != nil {
		return YouTubeDefaults{}, err
	}
	return d, tx.Commit()
}

func (s *SQLiteStore) ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]ArcadeProfile, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	if arcadeSlug == "" {
		return []ArcadeProfile{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT arcade_slug, user_sub, display_name, game_tags_json, game_tag_linked_at_json, auto_save_sessions, auto_save_enabled_at, access_status, access_auto_save, access_live_view, access_live_view_level, access_requested_at, created_at, updated_at
FROM arcade_profiles WHERE arcade_slug = ? ORDER BY display_name ASC, user_sub ASC`, arcadeSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ArcadeProfile{}
	for rows.Next() {
		var (
			p                   ArcadeProfile
			gameTagsJSON        string
			gameTagLinkedAtJSON string
			autoSaveInt         int
			autoSaveEnabledAt   int64
			accessRequestedAt   int64
			created, updated    int64
		)
		if err := rows.Scan(&p.ArcadeSlug, &p.UserSub, &p.DisplayName, &gameTagsJSON, &gameTagLinkedAtJSON, &autoSaveInt, &autoSaveEnabledAt, &p.Access.Status, &p.Access.AutoSave, &p.Access.LiveView, &p.Access.LiveViewLevel, &accessRequestedAt, &created, &updated); err != nil {
			return nil, err
		}
		p.GameTags = decodeGameTagsJSON(gameTagsJSON)
		p.GameTagLinkedAt = decodeGameTagLinkedAtJSON(gameTagLinkedAtJSON)
		p.AutoSaveSessions = autoSaveInt != 0
		p.AutoSaveEnabledAt = fromUnixNano(autoSaveEnabledAt)
		p.Access.RequestedAt = fromUnixNano(accessRequestedAt)
		p.CreatedAt = fromUnixNano(created)
		p.UpdatedAt = fromUnixNano(updated)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListArcadeProfilesByUser(ctx context.Context, userSub string) ([]ArcadeProfile, error) {
	userSub = strings.TrimSpace(userSub)
	if userSub == "" {
		return []ArcadeProfile{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT arcade_slug, user_sub, display_name, game_tags_json, game_tag_linked_at_json,
       auto_save_sessions, auto_save_enabled_at,
       access_status, access_auto_save, access_live_view, access_live_view_level, access_requested_at,
       youtube_refresh_token_enc, youtube_access_token_enc, youtube_token_expiry,
       created_at, updated_at
FROM arcade_profiles
WHERE user_sub = ?
ORDER BY arcade_slug ASC`, userSub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ArcadeProfile{}
	for rows.Next() {
		var (
			p                        ArcadeProfile
			gameTagsJSON             string
			gameTagLinkedAtJSON      string
			autoSaveInt              int
			autoSaveEnabledAt        int64
			accessRequestedAt        int64
			refreshEnc, accessEnc    string
			ytExpiry, created, upd   int64
		)
		if err := rows.Scan(
			&p.ArcadeSlug, &p.UserSub, &p.DisplayName, &gameTagsJSON, &gameTagLinkedAtJSON,
			&autoSaveInt, &autoSaveEnabledAt,
			&p.Access.Status, &p.Access.AutoSave, &p.Access.LiveView, &p.Access.LiveViewLevel, &accessRequestedAt,
			&refreshEnc, &accessEnc, &ytExpiry,
			&created, &upd,
		); err != nil {
			return nil, err
		}
		refresh, err := s.box.Decrypt(refreshEnc)
		if err != nil {
			return nil, fmt.Errorf("decrypt arcade youtube refresh token: %w", err)
		}
		access, err := s.box.Decrypt(accessEnc)
		if err != nil {
			return nil, fmt.Errorf("decrypt arcade youtube access token: %w", err)
		}
		p.GameTags = decodeGameTagsJSON(gameTagsJSON)
		p.GameTagLinkedAt = decodeGameTagLinkedAtJSON(gameTagLinkedAtJSON)
		p.AutoSaveSessions = autoSaveInt != 0
		p.AutoSaveEnabledAt = fromUnixNano(autoSaveEnabledAt)
		p.Access.RequestedAt = fromUnixNano(accessRequestedAt)
		p.YouTubeRefreshToken = refresh
		p.YouTubeAccessToken = access
		p.YouTubeTokenExpiry = fromUnixNano(ytExpiry)
		p.CreatedAt = fromUnixNano(created)
		p.UpdatedAt = fromUnixNano(upd)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteUser(ctx context.Context, userSub string) ([]Clip, error) {
	userSub = strings.TrimSpace(userSub)
	if userSub == "" {
		return nil, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var owned int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM arcades WHERE owner_sub = ?`, userSub).Scan(&owned); err != nil {
		return nil, err
	}
	if owned > 0 {
		return nil, ErrOwnsArcades
	}

	var isSuper, superCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM super_admins WHERE user_sub = ?`, userSub).Scan(&isSuper); err != nil {
		return nil, err
	}
	if isSuper > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM super_admins`).Scan(&superCount); err != nil {
			return nil, err
		}
		if superCount <= 1 {
			return nil, ErrLastSuperAdmin
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM super_admins WHERE user_sub = ?`, userSub); err != nil {
			return nil, err
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT `+clipSelectCols+` FROM clips WHERE user_sub = ?`, userSub)
	if err != nil {
		return nil, err
	}
	var deletedClips []Clip
	for rows.Next() {
		cl, err := scanSQLiteClip(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		deletedClips = append(deletedClips, cl)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for _, stmt := range []string{
		`DELETE FROM sessions WHERE user_sub = ?`,
		`DELETE FROM clips WHERE user_sub = ?`,
		`DELETE FROM jobs WHERE user_sub = ?`,
		`DELETE FROM problem_reports WHERE user_sub = ?`,
		`DELETE FROM arcade_profiles WHERE user_sub = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, userSub); err != nil {
			return nil, err
		}
	}

	type arcadeAdminsRow struct {
		slug string
		raw  string
	}
	arcRows, err := tx.QueryContext(ctx, `SELECT slug, admin_subs_json FROM arcades`)
	if err != nil {
		return nil, err
	}
	var toUpdate []arcadeAdminsRow
	for arcRows.Next() {
		var r arcadeAdminsRow
		if err := arcRows.Scan(&r.slug, &r.raw); err != nil {
			_ = arcRows.Close()
			return nil, err
		}
		toUpdate = append(toUpdate, r)
	}
	if err := arcRows.Err(); err != nil {
		_ = arcRows.Close()
		return nil, err
	}
	_ = arcRows.Close()

	nowNano := unixNanoOrZero(time.Now().UTC())
	for _, r := range toUpdate {
		var subs []string
		if err := json.Unmarshal([]byte(r.raw), &subs); err != nil {
			continue
		}
		if !containsID(subs, userSub) {
			continue
		}
		next := make([]string, 0, len(subs))
		for _, id := range NormalizeIDs(subs) {
			if id != userSub {
				next = append(next, id)
			}
		}
		enc, err := json.Marshal(next)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE arcades SET admin_subs_json = ?, updated_at = ? WHERE slug = ?`, string(enc), nowNano, r.slug); err != nil {
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE google_sub = ?`, userSub); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deletedClips, nil
}

func (s *SQLiteStore) PurgeExpired(ctx context.Context, now time.Time) (int64, error) {
	cutoff := unixNanoOrZero(now.UTC())
	var total int64
	stmts := []string{
		`DELETE FROM sessions WHERE expires_at > 0 AND expires_at < ?`,
		`DELETE FROM auto_save_claims WHERE expires_at > 0 AND expires_at < ?`,
		`DELETE FROM clips WHERE expires_at > 0 AND expires_at < ?`,
		`DELETE FROM commands WHERE expires_at > 0 AND expires_at < ?`,
		`DELETE FROM problem_reports WHERE expires_at < ?`,
		`DELETE FROM invite_codes WHERE redeemed_by_sub = '' AND expires_at > 0 AND expires_at < ?`,
		`DELETE FROM jobs WHERE status IN ('done', 'failed') AND expires_at > 0 AND expires_at < ?`,
	}
	for _, stmt := range stmts {
		res, err := s.db.ExecContext(ctx, stmt, cutoff)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	legacyCutoff := unixNanoOrZero(now.UTC().Add(-JobRetention))
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM jobs WHERE status IN ('done', 'failed') AND expires_at = 0 AND updated_at > 0 AND updated_at < ?`,
		legacyCutoff,
	)
	if err != nil {
		return total, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		total += n
	}
	return total, nil
}

// --- Cab timelines ---

type sqliteDVRChunkMeta struct {
	ID                 string    `json:"id"`
	Filename           string    `json:"filename"`
	StartTime          time.Time `json:"start_time"`
	EndTime            time.Time `json:"end_time"`
	DurationSec        float64   `json:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes"`
	SpriteFile         string    `json:"sprite_file,omitempty"`
	SpriteRev          string    `json:"sprite_rev,omitempty"`
	Live               bool      `json:"live,omitempty"`
	SpriteCols         int       `json:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames"`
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
			SpriteFile:         ch.SpriteFile,
			SpriteRev:          ch.SpriteRev,
			Live:               ch.Live,
			SpriteCols:         ch.SpriteCols,
			SpriteRows:         ch.SpriteRows,
			SpriteTileW:        ch.SpriteTileW,
			SpriteTileH:        ch.SpriteTileH,
			SpriteIntervalSec:  ch.SpriteIntervalSec,
			SpriteFrames:       ch.SpriteFrames,
			WaveformPeaks:      ch.WaveformPeaks,
			WaveformIntervalMs: ch.WaveformIntervalMs,
		}
	}
	chunksJSON, err := json.Marshal(rawChunks)
	if err != nil {
		return err
	}
	hlsJSON := "[]"
	if len(tl.HLSGenerations) > 0 {
		if b, err := json.Marshal(tl.HLSGenerations); err == nil {
			hlsJSON = string(b)
		}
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
INSERT INTO cab_timelines (cab_id, arcade_slug, chunks_json, hls_generations_json, hls_media_sequence, hls_discontinuity_sequence, hls_playlist_epoch, annotations_json, songs_json, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cab_id) DO UPDATE SET
	arcade_slug=excluded.arcade_slug, chunks_json=excluded.chunks_json, hls_generations_json=excluded.hls_generations_json,
	hls_media_sequence=excluded.hls_media_sequence, hls_discontinuity_sequence=excluded.hls_discontinuity_sequence, hls_playlist_epoch=excluded.hls_playlist_epoch,
	annotations_json=excluded.annotations_json, songs_json=excluded.songs_json, updated_at=excluded.updated_at`,
		tl.CabID, tl.ArcadeSlug, string(chunksJSON), hlsJSON, tl.HLSMediaSequence, tl.HLSDiscontinuitySequence, tl.HLSPlaylistEpoch, annJSON, songsJSON, unixNanoOrZero(now))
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
		hlsJSON    string
		annJSON    string
		songsJSON  string
		updated    int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT cab_id, arcade_slug, chunks_json, hls_generations_json, hls_media_sequence, hls_discontinuity_sequence, hls_playlist_epoch, annotations_json, songs_json, updated_at
FROM cab_timelines WHERE cab_id = ?`, cabID).Scan(&tl.CabID, &tl.ArcadeSlug, &chunksJSON, &hlsJSON, &tl.HLSMediaSequence, &tl.HLSDiscontinuitySequence, &tl.HLSPlaylistEpoch, &annJSON, &songsJSON, &updated)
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
			SpriteFile:         ch.SpriteFile,
			SpriteRev:          ch.SpriteRev,
			Live:               ch.Live,
			SpriteCols:         ch.SpriteCols,
			SpriteRows:         ch.SpriteRows,
			SpriteTileW:        ch.SpriteTileW,
			SpriteTileH:        ch.SpriteTileH,
			SpriteIntervalSec:  ch.SpriteIntervalSec,
			SpriteFrames:       ch.SpriteFrames,
			WaveformPeaks:      ch.WaveformPeaks,
			WaveformIntervalMs: ch.WaveformIntervalMs,
		}
	}
	if strings.TrimSpace(hlsJSON) != "" && hlsJSON != "[]" {
		var gens []HLSGeneration
		if err := json.Unmarshal([]byte(hlsJSON), &gens); err == nil {
			for i := range gens {
				gens[i].StartTime = gens[i].StartTime.UTC()
			}
			tl.HLSGenerations = gens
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
				songs[i].ResultAt = songs[i].ResultAt.UTC()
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
	status, status_detail, error_message, auto_saved, result, song_json, created_at, updated_at, expires_at`

func (s *SQLiteStore) CreateClip(ctx context.Context, c Clip) error {
	return insertClip(ctx, s.db, c)
}

// insertClip takes the database or a transaction.
func insertClip(ctx context.Context, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, c Clip) error {
	now := time.Now().UTC()
	created := c.CreatedAt
	if created.IsZero() {
		created = now
	}
	statusVal := c.Status
	if statusVal == "" {
		statusVal = ClipStatusQueued
	}
	_, err := db.ExecContext(ctx, `
INSERT INTO clips (`+clipSelectCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.ArcadeSlug, c.CabID, c.CabName, c.UserSub, c.Title,
		unixNanoOrZero(c.StartTime), unixNanoOrZero(c.EndTime), c.DurationSec, c.SizeBytes, c.BytesUploaded,
		string(statusVal), c.StatusDetail, c.ErrorMessage, boolToInt(c.AutoSaved), c.Result, marshalClipSong(c.Song),
		unixNanoOrZero(created), unixNanoOrZero(now), unixNanoOrZero(c.ExpiresAt))
	return err
}

func (s *SQLiteStore) UpdateClip(ctx context.Context, c Clip) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE clips SET
	arcade_slug=?, cab_name=?, title=?, start_time=?, end_time=?, duration_sec=?,
	size_bytes=?, bytes_uploaded=?, status=?, status_detail=?,
	error_message=?, auto_saved=?, result=?, song_json=?, updated_at=?, expires_at=?
WHERE id=?`,
		c.ArcadeSlug, c.CabName, c.Title, unixNanoOrZero(c.StartTime), unixNanoOrZero(c.EndTime), c.DurationSec,
		c.SizeBytes, c.BytesUploaded, string(c.Status), c.StatusDetail,
		c.ErrorMessage, boolToInt(c.AutoSaved), c.Result, marshalClipSong(c.Song), unixNanoOrZero(time.Now().UTC()), unixNanoOrZero(c.ExpiresAt), c.ID)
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

func (s *SQLiteStore) RequeueStaleExtractingClips(ctx context.Context, cabID string, staleBefore, now time.Time) (int, error) {
	cabID = strings.TrimSpace(cabID)
	if cabID == "" {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE clips SET status = ?, status_detail = ?, updated_at = ?
WHERE cab_id = ? AND status = ? AND updated_at > 0 AND updated_at < ?`,
		string(ClipStatusQueued), "Re-queued after interruption", unixNanoOrZero(now.UTC()),
		cabID, string(ClipStatusExtracting), unixNanoOrZero(staleBefore.UTC()))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// --- Auto-save claims ---

func (s *SQLiteStore) ListAutoSaveClaims(ctx context.Context, claimIDs []string) (map[string]bool, error) {
	found := map[string]bool{}
	now := unixNanoOrZero(time.Now().UTC())
	for ids := range slices.Chunk(claimIDs, 500) {
		args := []any{now}
		for _, id := range ids {
			args = append(args, id)
		}
		err := func() error {
			rows, err := s.db.QueryContext(ctx, `SELECT id FROM auto_save_claims WHERE (expires_at = 0 OR expires_at >= ?) AND id IN (?`+
				strings.Repeat(`, ?`, len(ids)-1)+`)`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				found[id] = true
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

func (s *SQLiteStore) CreateAutoSavedClip(ctx context.Context, c Clip, claimID string, claimExpiresAt time.Time) (bool, error) {
	if claimID == "" {
		return false, errors.New("claim id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM auto_save_claims WHERE id = ? AND expires_at > 0 AND expires_at < ?`,
		claimID, unixNanoOrZero(time.Now().UTC())); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO auto_save_claims (id, expires_at) VALUES (?, ?)`,
		claimID, unixNanoOrZero(claimExpiresAt))
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := insertClip(ctx, tx, c); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// --- Upload jobs ---

const jobSelectCols = `id, arcade_slug, cab_id, cab_name, clip_id, user_sub, title,
	status, status_detail, bytes_uploaded, bytes_total, duration_sec,
	youtube_video_id, error_code, error_message, archived, created_at, updated_at, expires_at,
	description, privacy, youtube_privacy`

func (s *SQLiteStore) CreateJob(ctx context.Context, j Job) error {
	now := time.Now().UTC()
	created := j.CreatedAt
	if created.IsZero() {
		created = now
	}
	updated := j.UpdatedAt
	if updated.IsZero() {
		updated = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (`+jobSelectCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.ArcadeSlug, j.CabID, j.CabName, j.ClipID, j.UserSub, j.Title,
		string(j.Status), j.StatusDetail, j.BytesUploaded, j.BytesTotal, j.DurationSec,
		j.YouTubeVideoID, j.ErrorCode, j.ErrorMessage, boolToInt(j.Archived), unixNanoOrZero(created), unixNanoOrZero(updated), unixNanoOrZero(j.ExpiresAt),
		j.Description, string(j.Privacy), string(j.YouTubePrivacy))
	return err
}

func (s *SQLiteStore) UpdateJob(ctx context.Context, j Job) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE jobs SET arcade_slug=?, status=?, status_detail=?, bytes_uploaded=?, bytes_total=?, duration_sec=?,
                youtube_video_id=?, youtube_privacy=?, error_code=?, error_message=?, archived=?, updated_at=?, expires_at=?
WHERE id=?`,
		j.ArcadeSlug, string(j.Status), j.StatusDetail, j.BytesUploaded, j.BytesTotal, j.DurationSec,
		j.YouTubeVideoID, string(j.YouTubePrivacy), j.ErrorCode, j.ErrorMessage, boolToInt(j.Archived), unixNanoOrZero(time.Now().UTC()), unixNanoOrZero(j.ExpiresAt), j.ID)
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

func (s *SQLiteStore) ListActiveJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+jobSelectCols+` FROM jobs WHERE cab_id = ? AND status IN (?, ?) ORDER BY created_at ASC LIMIT ?`,
		cabID, string(JobStatusQueued), string(JobStatusUploading), limit)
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
		inv                      InviteCode
		kind                     string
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

func marshalClipSong(song *ClipSong) string {
	if song == nil {
		return ""
	}
	b, err := json.Marshal(song)
	if err != nil {
		return ""
	}
	return string(b)
}

func marshalCabReport(r *CabReport) string {
	if r == nil {
		return ""
	}
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(b)
}

func scanSQLiteCab(sc rowScanner) (Cab, error) {
	var (
		c                                                    Cab
		obsSourcesJSON                                       string
		autoSaveDisabled, lowBitratePreview, setupGameSkip   int
		reportJSON                                           string
		obsConn, recAct, splitSup                            int
		lastSeen, activeUntil, lastSplit, created, updated   int64
	)
	err := sc.Scan(
		&c.ID, &c.ArcadeSlug, &c.Name, &c.GameType, &c.OBSCaptureSource, &obsSourcesJSON, &autoSaveDisabled, &lowBitratePreview, &setupGameSkip,
		&c.LiveRetentionHours, &c.ClipRetentionDays, &c.MaxClipsPerUser, &c.SplitMinutes, &c.KeepRecording, &c.LogUpload, &reportJSON, &c.DaemonTokenHash,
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
	if reportJSON != "" {
		_ = json.Unmarshal([]byte(reportJSON), &c.Report)
	}
	c.AutoSaveDisabled = autoSaveDisabled != 0
	c.LowBitratePreview = lowBitratePreview != 0
	c.SetupGameSkipped = setupGameSkip != 0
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

func scanSQLiteClip(sc rowScanner) (Clip, error) {
	var (
		c                                     Clip
		status                                string
		autoSaved                             int
		songJSON                              string
		start, end, created, updated, expires int64
	)
	err := sc.Scan(
		&c.ID, &c.ArcadeSlug, &c.CabID, &c.CabName, &c.UserSub, &c.Title,
		&start, &end, &c.DurationSec, &c.SizeBytes, &c.BytesUploaded,
		&status, &c.StatusDetail, &c.ErrorMessage, &autoSaved, &c.Result, &songJSON, &created, &updated, &expires,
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
	if songJSON != "" {
		if err := json.Unmarshal([]byte(songJSON), &c.Song); err != nil {
			return Clip{}, fmt.Errorf("decode clip song: %w", err)
		}
	}
	return c, nil
}

func scanSQLiteJob(sc rowScanner) (Job, error) {
	var (
		j                         Job
		status                    string
		archived                  int
		created, updated, expires int64
	)
	err := sc.Scan(
		&j.ID, &j.ArcadeSlug, &j.CabID, &j.CabName, &j.ClipID, &j.UserSub, &j.Title,
		&status, &j.StatusDetail, &j.BytesUploaded, &j.BytesTotal, &j.DurationSec,
		&j.YouTubeVideoID, &j.ErrorCode, &j.ErrorMessage, &archived, &created, &updated, &expires,
		&j.Description, &j.Privacy, &j.YouTubePrivacy,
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
	j.ExpiresAt = fromUnixNano(expires)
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
