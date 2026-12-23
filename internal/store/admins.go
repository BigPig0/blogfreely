package store

import (
	"database/sql"

	"blogfreely/internal/model"
)

const adminCols = `id, username, password_hash, created_at, updated_at, last_login_at`

func scanAdmin(sc scanner) (*model.Admin, error) {
	var a model.Admin
	if err := sc.Scan(&a.ID, &a.Username, &a.PasswordHash, &a.CreatedAt, &a.UpdatedAt, &a.LastLoginAt); err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) CountAdmins() (int, error) {
	var n int
	err := s.DB().QueryRow(`SELECT COUNT(*) FROM admins`).Scan(&n)
	return n, err
}

func (s *Store) CreateAdmin(a *model.Admin) (int64, error) {
	now := nowRFC()
	if a.CreatedAt == "" {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	res, err := s.DB().Exec(`INSERT INTO admins(username,password_hash,created_at,updated_at)
		VALUES(?,?,?,?)`, a.Username, a.PasswordHash, a.CreatedAt, a.UpdatedAt)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	a.ID = id
	return id, err
}

func (s *Store) AdminByID(id int64) (*model.Admin, error) {
	return scanAdmin(s.DB().QueryRow(`SELECT `+adminCols+` FROM admins WHERE id=?`, id))
}

func (s *Store) AdminByUsername(username string) (*model.Admin, error) {
	return scanAdmin(s.DB().QueryRow(`SELECT `+adminCols+` FROM admins WHERE username=?`, username))
}

func (s *Store) ListAdmins() ([]*model.Admin, error) {
	rows, err := s.DB().Query(`SELECT ` + adminCols + ` FROM admins ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Admin
	for rows.Next() {
		a, err := scanAdmin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) SetAdminPassword(id int64, hash string) error {
	_, err := s.DB().Exec(`UPDATE admins SET password_hash=?, updated_at=? WHERE id=?`, hash, nowRFC(), id)
	return err
}

// DeleteAdmin removes an administrator and their sessions/tokens. It refuses
// to delete the last remaining admin so the back office cannot be locked out.
func (s *Store) DeleteAdmin(id int64) error {
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM admins`).Scan(&n); err != nil {
		return err
	}
	if n <= 1 {
		return sql.ErrNoRows
	}
	_, err := s.DB().Exec(`DELETE FROM admins WHERE id=?`, id)
	return err
}

func (s *Store) TouchAdminLogin(id int64) {
	_, _ = s.DB().Exec(`UPDATE admins SET last_login_at=? WHERE id=?`, nowRFC(), id)
}

// ---------- admin sessions ----------

func (s *Store) CreateAdminSession(sess *model.AdminSession) error {
	if sess.CreatedAt == "" {
		sess.CreatedAt = nowRFC()
	}
	_, err := s.DB().Exec(`INSERT INTO admin_sessions(token_hash,admin_id,csrf_token,ip,user_agent,created_at,expires_at)
		VALUES(?,?,?,?,?,?,?)`, sess.TokenHash, sess.AdminID, sess.CSRFToken, sess.IP, sess.UserAgent, sess.CreatedAt, sess.ExpiresAt)
	return err
}

func (s *Store) AdminSessionWithAdmin(tokenHash string) (*model.AdminSession, *model.Admin, error) {
	var sess model.AdminSession
	err := s.DB().QueryRow(`SELECT token_hash,admin_id,csrf_token,ip,user_agent,created_at,expires_at
		FROM admin_sessions WHERE token_hash=? AND expires_at > ?`, tokenHash, nowRFC()).
		Scan(&sess.TokenHash, &sess.AdminID, &sess.CSRFToken, &sess.IP, &sess.UserAgent, &sess.CreatedAt, &sess.ExpiresAt)
	if err != nil {
		return nil, nil, err
	}
	admin, err := s.AdminByID(sess.AdminID)
	if err != nil {
		return nil, nil, err
	}
	return &sess, admin, nil
}

func (s *Store) DeleteAdminSession(tokenHash string) error {
	_, err := s.DB().Exec(`DELETE FROM admin_sessions WHERE token_hash=?`, tokenHash)
	return err
}

func (s *Store) CleanupAdminSessions() error {
	_, err := s.DB().Exec(`DELETE FROM admin_sessions WHERE expires_at <= ?`, nowRFC())
	return err
}

// ---------- admin API tokens ----------

func (s *Store) CreateAdminToken(adminID int64, name, hash, value string) error {
	_, err := s.DB().Exec(`INSERT INTO admin_tokens(token_hash,admin_id,name,created_at,token_value) VALUES(?,?,?,?,?)`,
		hash, adminID, name, nowRFC(), value)
	return err
}

func (s *Store) AdminByAPIToken(hash string) (*model.Admin, error) {
	var adminID int64
	if err := s.DB().QueryRow(`SELECT admin_id FROM admin_tokens WHERE token_hash=?`, hash).Scan(&adminID); err != nil {
		return nil, err
	}
	_, _ = s.DB().Exec(`UPDATE admin_tokens SET last_used_at=? WHERE token_hash=?`, nowRFC(), hash)
	return s.AdminByID(adminID)
}

func (s *Store) ListAdminTokens(adminID int64) ([]map[string]string, error) {
	rows, err := s.DB().Query(`SELECT name, created_at, last_used_at, token_value FROM admin_tokens
		WHERE admin_id=? ORDER BY created_at DESC`, adminID)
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

func (s *Store) DeleteAdminToken(adminID int64, name string) error {
	_, err := s.DB().Exec(`DELETE FROM admin_tokens WHERE admin_id=? AND name=?`, adminID, name)
	return err
}
