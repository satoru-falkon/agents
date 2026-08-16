package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Session represents an authenticated dashboard session, joined with the
// owning admin's username for display.
type Session struct {
	TokenHash string
	AdminID   int64
	Username  string
	CSRFToken string
	ExpiresAt time.Time
}

// AuditEntry is a single dashboard audit-log row.
type AuditEntry struct {
	Admin     string
	Action    string
	Detail    string
	CreatedAt string
}

func (s *Store) CreateAdmin(username, passwordHash string) error {
	_, err := s.DB.Exec(`INSERT INTO admins (username, password_hash, created_at) VALUES (?, ?, ?)`,
		username, passwordHash, now())
	if err != nil {
		return fmt.Errorf("create admin %q: %w", username, err)
	}
	return nil
}

func (s *Store) GetAdmin(username string) (id int64, passwordHash string, err error) {
	err = s.DB.QueryRow(`SELECT id, password_hash FROM admins WHERE username = ?`, username).
		Scan(&id, &passwordHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", nil
		}
		return 0, "", err
	}
	return id, passwordHash, nil
}

func (s *Store) CreateSession(tokenHash string, adminID int64, csrfToken string, expiresAt time.Time) error {
	_, err := s.DB.Exec(`INSERT INTO sessions (token_hash, admin_id, csrf_token, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)`,
		tokenHash, adminID, csrfToken, expiresAt.UTC().Format(time.RFC3339), now())
	return err
}

func (s *Store) GetSession(tokenHash string) (*Session, error) {
	var sess Session
	var expiresAtStr string
	err := s.DB.QueryRow(`SELECT sessions.token_hash, sessions.admin_id, admins.username,
		sessions.csrf_token, sessions.expires_at
		FROM sessions JOIN admins ON admins.id = sessions.admin_id
		WHERE sessions.token_hash = ?`, tokenHash).
		Scan(&sess.TokenHash, &sess.AdminID, &sess.Username, &sess.CSRFToken, &expiresAtStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	expiresAt, err := time.Parse(time.RFC3339, expiresAtStr)
	if err != nil {
		return nil, err
	}
	if expiresAt.Before(time.Now().UTC()) {
		return nil, nil
	}
	sess.ExpiresAt = expiresAt
	return &sess, nil
}

func (s *Store) DeleteSession(tokenHash string) error {
	_, err := s.DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// PruneSessions deletes expired sessions and returns how many were removed.
func (s *Store) PruneSessions() (int64, error) {
	res, err := s.DB.Exec(`DELETE FROM sessions WHERE expires_at < ?`, now())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) AddAudit(admin, action, detail string) error {
	_, err := s.DB.Exec(`INSERT INTO audit_log (admin, action, detail, created_at) VALUES (?, ?, ?, ?)`,
		admin, action, detail, now())
	return err
}

func (s *Store) ListAudit(limit int) ([]AuditEntry, error) {
	rows, err := s.DB.Query(`SELECT admin, action, detail, created_at FROM audit_log
		ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.Admin, &e.Action, &e.Detail, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
