package store

import (
	"database/sql"
	"errors"
)

func (s *Store) AddSkillRevision(agent, content, diff, trigger string) (int, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var revision int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM skill_revisions WHERE agent = ?`,
		agent).Scan(&revision); err != nil {
		return 0, err
	}
	revision++

	if _, err := tx.Exec(`INSERT INTO skill_revisions (agent, revision, content, diff, trigger, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, agent, revision, content, diff, trigger, now()); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return revision, nil
}

func (s *Store) LatestSkillRevision(agent string) (revision int, content string, err error) {
	err = s.DB.QueryRow(`SELECT revision, content FROM skill_revisions WHERE agent = ?
		ORDER BY revision DESC LIMIT 1`, agent).Scan(&revision, &content)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", nil
		}
		return 0, "", err
	}
	return revision, content, nil
}
