// Package store contains all SQLite access for Blogfreely.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"blogfreely/internal/model"
)

// Store wraps the database. The handle is kept in an atomic pointer so a
// running server can swap in a restored snapshot without racing goroutines
// that are resolving the database for their next query.
type Store struct {
	db atomic.Pointer[sql.DB]
}

func New(db *sql.DB) *Store {
	s := &Store{}
	s.db.Store(db)
	return s
}

// DB returns the current database handle.
func (s *Store) DB() *sql.DB { return s.db.Load() }

// SwapDB atomically installs a new handle and returns the previous one.
func (s *Store) SwapDB(database *sql.DB) *sql.DB { return s.db.Swap(database) }

func (s *Store) Close() error {
	if database := s.DB(); database != nil {
		return database.Close()
	}
	return nil
}

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339) }
func futureRFC(d time.Duration) string {
	return time.Now().UTC().Add(d).Format(time.RFC3339)
}

// ---------- users ----------

const userCols = `u.id, u.username, u.email, u.password_hash, u.display_name, u.role, u.status,
	u.language, u.email_verified, u.created_by_admin, u.created_at, u.updated_at, u.last_login_at,
	u.description, u.theme, u.custom_css, u.ap_enabled, u.ap_private_key, u.ap_public_key,
	u.comments_enabled, u.comments_guest, u.comments_moderation,
	(SELECT COUNT(*) FROM posts p WHERE p.author_id=u.id AND p.status='published'),
	(SELECT COUNT(*) FROM follows f WHERE f.followee_id=u.id)`

type scanner interface{ Scan(dest ...any) error }

func scanUser(sc scanner) (*model.User, error) {
	var u model.User
	var verified, byAdmin, ap, ce, cg, cm int
	err := sc.Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash, &u.DisplayName,
		&u.Role, &u.Status, &u.Language, &verified, &byAdmin,
		&u.CreatedAt, &u.UpdatedAt, &u.LastLoginAt,
		&u.Description, &u.Theme, &u.CustomCSS, &ap, &u.APPrivateKey, &u.APPublicKey,
		&ce, &cg, &cm, &u.PostCount, &u.Followers)
	if err != nil {
		return nil, err
	}
	u.EmailVerified = verified == 1
	u.CreatedByAdmin = byAdmin == 1
	u.APEnabled = ap == 1
	u.CommentsEnabled = ce == 1
	u.CommentsGuest = cg == 1
	u.CommentsModeration = cm == 1
	return &u, nil
}

func (s *Store) CreateUser(u *model.User) (int64, error) {
	now := nowRFC()
	if u.CreatedAt == "" {
		u.CreatedAt = now
	}
	u.UpdatedAt = now
	if u.Role == "" {
		u.Role = "author"
	}
	if u.Status == "" {
		u.Status = "active"
	}
	if u.DisplayName == "" {
		u.DisplayName = u.Username
	}
	if u.Theme == "" {
		u.Theme = "default"
		u.CommentsEnabled = true
		u.CommentsModeration = true
	}
	res, err := s.DB().Exec(`INSERT INTO users
		(username,email,password_hash,display_name,role,status,language,email_verified,
		created_by_admin,created_at,updated_at,description,theme,custom_css,ap_enabled,
		ap_private_key,ap_public_key,comments_enabled,comments_guest,comments_moderation)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		u.Username, u.Email, u.PasswordHash, u.DisplayName, u.Role, u.Status, u.Language,
		boolInt(u.EmailVerified), boolInt(u.CreatedByAdmin), u.CreatedAt, u.UpdatedAt,
		u.Description, u.Theme, u.CustomCSS, boolInt(u.APEnabled),
		u.APPrivateKey, u.APPublicKey, boolInt(u.CommentsEnabled), boolInt(u.CommentsGuest),
		boolInt(u.CommentsModeration))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CountSelfRegisteredUsersSince counts accounts created through the public
// registration form since the given time. Imports and administrator-created
// accounts are excluded so they never consume the public daily quota.
func (s *Store) CountSelfRegisteredUsersSince(since string) (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM users
		WHERE created_by_admin=0 AND created_at>=?`, since).Scan(&n)
	return n, err
}

func (s *Store) UserByID(id int64) (*model.User, error) {
	return scanUser(s.DB().QueryRow(`SELECT `+userCols+` FROM users u WHERE u.id=?`, id))
}

func (s *Store) UserByUsername(username string) (*model.User, error) {
	return scanUser(s.DB().QueryRow(`SELECT `+userCols+` FROM users u WHERE u.username=?`, username))
}

func (s *Store) UserByEmail(email string) (*model.User, error) {
	return scanUser(s.DB().QueryRow(`SELECT `+userCols+` FROM users u WHERE u.email=?`, email))
}

// UserByLogin matches username or email, case-insensitively.
func (s *Store) UserByLogin(login string) (*model.User, error) {
	return scanUser(s.DB().QueryRow(`SELECT `+userCols+` FROM users u WHERE u.username=? OR u.email=?`, login, login))
}

func (s *Store) CountUsers() (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) ListUsers() ([]*model.User, error) {
	rows, err := s.DB().Query(`SELECT ` + userCols + ` FROM users u ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UpdateUserProfile(id int64, display, email, lang string) error {
	_, err := s.DB().Exec(`UPDATE users SET display_name=?, language=?,
		email_verified=CASE WHEN lower(email)=lower(?) THEN email_verified ELSE 0 END,
		email=?, updated_at=? WHERE id=?`,
		display, lang, email, email, nowRFC(), id)
	return err
}

func (s *Store) SetPassword(id int64, hash string) error {
	_, err := s.DB().Exec(`UPDATE users SET password_hash=?, updated_at=? WHERE id=?`, hash, nowRFC(), id)
	return err
}

func (s *Store) SetUserRoleStatus(id int64, role, status string) error {
	_, err := s.DB().Exec(`UPDATE users SET role=?, status=?, updated_at=? WHERE id=?`, role, status, nowRFC(), id)
	if err != nil || status == "active" {
		return err
	}
	// A disabled account must not keep usable credentials.
	_, _ = s.DB().Exec(`DELETE FROM api_tokens WHERE user_id=?`, id)
	_, _ = s.DB().Exec(`DELETE FROM sessions WHERE user_id=?`, id)
	return nil
}

// UpdateUserSettings updates the profile/blog fields that used to live on a
// separate blog row.
func (s *Store) UpdateUserSettings(u *model.User) error {
	_, err := s.DB().Exec(`UPDATE users SET description=?, theme=?, custom_css=?, language=?,
		ap_enabled=?, comments_enabled=?, comments_guest=?, comments_moderation=?, updated_at=?
		WHERE id=?`,
		u.Description, u.Theme, u.CustomCSS, u.Language, boolInt(u.APEnabled),
		boolInt(u.CommentsEnabled), boolInt(u.CommentsGuest), boolInt(u.CommentsModeration),
		nowRFC(), u.ID)
	return err
}

func (s *Store) SetEmailVerified(id int64) error {
	_, err := s.DB().Exec(`UPDATE users SET email_verified=1, updated_at=? WHERE id=?`, nowRFC(), id)
	return err
}

func (s *Store) TouchLogin(id int64) {
	_, _ = s.DB().Exec(`UPDATE users SET last_login_at=? WHERE id=?`, nowRFC(), id)
}

func (s *Store) DeleteUser(id int64) error {
	_, err := s.DB().Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

// ---------- settings ----------

func (s *Store) Setting(key, def string) string {
	var v string
	err := s.DB().QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return def
	}
	return v
}

func (s *Store) BoolSetting(key string, def bool) bool {
	v := s.Setting(key, "")
	if v == "" {
		return def
	}
	return v == "1" || strings.EqualFold(v, "true")
}

func (s *Store) IntSetting(key string, def int) int {
	v := s.Setting(key, "")
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		return def
	}
	return n
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB().Exec(`INSERT INTO settings(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) SetSettings(kv map[string]string) error {
	tx, err := s.DB().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range kv {
		if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Settings() (map[string]string, error) {
	rows, err := s.DB().Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// ---------- sessions ----------

func (s *Store) CreateSession(sess *model.Session) error {
	if sess.CreatedAt == "" {
		sess.CreatedAt = nowRFC()
	}
	_, err := s.DB().Exec(`INSERT INTO sessions(token_hash,user_id,csrf_token,ip,user_agent,created_at,expires_at)
		VALUES(?,?,?,?,?,?,?)`, sess.TokenHash, sess.UserID, sess.CSRFToken, sess.IP, sess.UserAgent, sess.CreatedAt, sess.ExpiresAt)
	return err
}

// SessionWithUser returns the session and its user, or sql.ErrNoRows.
func (s *Store) SessionWithUser(tokenHash string) (*model.Session, *model.User, error) {
	var sess model.Session
	var uid int64
	err := s.DB().QueryRow(`SELECT token_hash,user_id,csrf_token,ip,user_agent,created_at,expires_at
		FROM sessions WHERE token_hash=? AND expires_at > ?`, tokenHash, nowRFC()).
		Scan(&sess.TokenHash, &uid, &sess.CSRFToken, &sess.IP, &sess.UserAgent, &sess.CreatedAt, &sess.ExpiresAt)
	if err != nil {
		return nil, nil, err
	}
	u, err := s.UserByID(uid)
	if err != nil {
		return nil, nil, err
	}
	sess.UserID = uid
	return &sess, u, nil
}

func (s *Store) DeleteSession(tokenHash string) error {
	_, err := s.DB().Exec(`DELETE FROM sessions WHERE token_hash=?`, tokenHash)
	return err
}

func (s *Store) DeleteUserSessions(userID int64) error {
	_, err := s.DB().Exec(`DELETE FROM sessions WHERE user_id=?`, userID)
	return err
}

// ListSessions returns a user's unexpired sessions, newest first. The CSRF
// token is deliberately not loaded: only device metadata is needed for the
// profile page.
func (s *Store) ListSessions(userID int64) ([]*model.Session, error) {
	rows, err := s.DB().Query(`SELECT token_hash,user_id,ip,user_agent,created_at,expires_at
		FROM sessions WHERE user_id=? AND expires_at > ? ORDER BY created_at DESC, token_hash`,
		userID, nowRFC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Session
	for rows.Next() {
		var sess model.Session
		if err := rows.Scan(&sess.TokenHash, &sess.UserID, &sess.IP, &sess.UserAgent,
			&sess.CreatedAt, &sess.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, &sess)
	}
	return out, rows.Err()
}

// DeleteSessionForUser removes one session only when it belongs to userID.
func (s *Store) DeleteSessionForUser(userID int64, tokenHash string) error {
	_, err := s.DB().Exec(`DELETE FROM sessions WHERE token_hash=? AND user_id=?`, tokenHash, userID)
	return err
}

// DeleteOtherSessions signs a user out everywhere except keepTokenHash.
func (s *Store) DeleteOtherSessions(userID int64, keepTokenHash string) (int64, error) {
	res, err := s.DB().Exec(`DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, userID, keepTokenHash)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) CleanupSessions() error {
	_, err := s.DB().Exec(`DELETE FROM sessions WHERE expires_at <= ?`, nowRFC())
	return err
}

// ---------- one-time tokens ----------

func (s *Store) CreateToken(userID int64, kind, hash string, d time.Duration) error {
	_, err := s.DB().Exec(`INSERT INTO tokens(token_hash,user_id,kind,expires_at,created_at)
		VALUES(?,?,?,?,?)`, hash, userID, kind, futureRFC(d), nowRFC())
	return err
}

// PeekToken validates a token without consuming it.
func (s *Store) PeekToken(hash, kind string) (int64, error) {
	var uid int64
	err := s.DB().QueryRow(`SELECT user_id FROM tokens
		WHERE token_hash=? AND kind=? AND used_at='' AND expires_at > ?`, hash, kind, nowRFC()).Scan(&uid)
	return uid, err
}

// ConsumeToken atomically marks a token used and returns its user.
func (s *Store) ConsumeToken(hash, kind string) (int64, error) {
	tx, err := s.DB().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var uid int64
	err = tx.QueryRow(`SELECT user_id FROM tokens
		WHERE token_hash=? AND kind=? AND used_at='' AND expires_at > ?`, hash, kind, nowRFC()).Scan(&uid)
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE tokens SET used_at=? WHERE token_hash=? AND used_at=''`, nowRFC(), hash)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, sql.ErrNoRows
	}
	return uid, tx.Commit()
}

func (s *Store) CleanupTokens() error {
	_, err := s.DB().Exec(`DELETE FROM tokens WHERE expires_at <= ? OR used_at <> ''`, nowRFC())
	return err
}

// ---------- API tokens ----------

func (s *Store) CreateAPIToken(userID int64, name, hash, value string) error {
	_, err := s.DB().Exec(`INSERT INTO api_tokens(token_hash,user_id,name,created_at,token_value) VALUES(?,?,?,?,?)`,
		hash, userID, name, nowRFC(), value)
	return err
}

func (s *Store) UserByAPIToken(hash string) (*model.User, error) {
	var uid int64
	err := s.DB().QueryRow(`SELECT u.id FROM api_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.token_hash=? AND u.status='active'`, hash).Scan(&uid)
	if err != nil {
		return nil, err
	}
	_, _ = s.DB().Exec(`UPDATE api_tokens SET last_used_at=? WHERE token_hash=?`, nowRFC(), hash)
	return s.UserByID(uid)
}

func (s *Store) ListAPITokens(userID int64) ([]map[string]string, error) {
	rows, err := s.DB().Query(`SELECT name, created_at, last_used_at, token_value FROM api_tokens WHERE user_id=? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		var name, created, used, value string
		if err := rows.Scan(&name, &created, &used, &value); err != nil {
			return nil, err
		}
		out = append(out, map[string]string{"name": name, "created": created, "used": used, "token": value})
	}
	return out, rows.Err()
}

func (s *Store) DeleteAPIToken(userID int64, name string) error {
	_, err := s.DB().Exec(`DELETE FROM api_tokens WHERE user_id=? AND name=?`, userID, name)
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
