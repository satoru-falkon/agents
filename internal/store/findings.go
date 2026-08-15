package store

import (
	"database/sql"
	"errors"
)

// Finding represents a single scanner finding persisted across runs.
type Finding struct {
	Fingerprint    string
	Agent          string
	Category       string
	Title          string
	Severity       string
	FilesJSON      string
	Evidence       string
	Recommendation string
	Status         string
	VerdictSource  string
	IssueNumber    int
	RetroPending   bool
	FirstRunID     int64
	LastRunID      int64
}

type scanner interface {
	Scan(dest ...any) error
}

func scanFinding(row scanner) (*Finding, error) {
	var f Finding
	var retroPending int
	err := row.Scan(&f.Fingerprint, &f.Agent, &f.Category, &f.Title, &f.Severity,
		&f.FilesJSON, &f.Evidence, &f.Recommendation, &f.Status, &f.IssueNumber,
		&f.VerdictSource, &retroPending, &f.FirstRunID, &f.LastRunID)
	if err != nil {
		return nil, err
	}
	f.RetroPending = retroPending != 0
	return &f, nil
}

const findingColumns = `fingerprint, agent, category, title, severity, files, evidence,
	recommendation, status, issue_number, verdict_source, retro_pending, first_run_id, last_run_id`

func (s *Store) GetFinding(fp string) (*Finding, error) {
	row := s.DB.QueryRow(`SELECT `+findingColumns+` FROM findings WHERE fingerprint = ?`, fp)
	f, err := scanFinding(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

func (s *Store) InsertFinding(f *Finding, runID int64) error {
	ts := now()
	_, err := s.DB.Exec(`INSERT INTO findings (fingerprint, agent, category, title, severity,
		files, evidence, recommendation, status, issue_number, verdict_source, retro_pending,
		first_run_id, last_run_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending_file', 0, '', 0, ?, ?, ?, ?)`,
		f.Fingerprint, f.Agent, f.Category, f.Title, f.Severity, f.FilesJSON, f.Evidence,
		f.Recommendation, runID, runID, ts, ts)
	return err
}

func (s *Store) TouchFinding(fp string, runID int64) error {
	_, err := s.DB.Exec(`UPDATE findings SET last_run_id = ?, updated_at = ? WHERE fingerprint = ?`,
		runID, now(), fp)
	return err
}

func (s *Store) SetFindingStatus(fp, status, source string) error {
	retroPending := 0
	if status == "false_positive" {
		retroPending = 1
	}
	_, err := s.DB.Exec(`UPDATE findings SET status = ?, verdict_source = ?, retro_pending = ?,
		updated_at = ? WHERE fingerprint = ?`, status, source, retroPending, now(), fp)
	return err
}

func (s *Store) SetFindingIssue(fp string, issue int) error {
	_, err := s.DB.Exec(`UPDATE findings SET issue_number = ?, status = 'filed', updated_at = ?
		WHERE fingerprint = ?`, issue, now(), fp)
	return err
}

func (s *Store) ListFindingsByStatus(status string) ([]Finding, error) {
	rows, err := s.DB.Query(`SELECT `+findingColumns+` FROM findings WHERE status = ?`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *Store) FindingByIssue(issue int) (*Finding, error) {
	row := s.DB.QueryRow(`SELECT `+findingColumns+` FROM findings WHERE issue_number = ?`, issue)
	f, err := scanFinding(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

func (s *Store) ListRetroPending(agent string) ([]Finding, error) {
	rows, err := s.DB.Query(`SELECT `+findingColumns+` FROM findings WHERE agent = ? AND retro_pending = 1`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *Store) ClearRetroPending(agent string) error {
	_, err := s.DB.Exec(`UPDATE findings SET retro_pending = 0, updated_at = ? WHERE agent = ?`, now(), agent)
	return err
}
