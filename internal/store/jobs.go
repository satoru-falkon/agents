package store

import (
	"database/sql"
	"errors"
)

// Job is one work-mode issue and the checkpoint of the last completed step.
type Job struct {
	IssueNumber int
	Title       string
	State       string
	Branch      string
	Worktree    string
	PRURL       string
	Checkpoint  string
	Error       string
	Attempts    int
	CreatedAt   string
	UpdatedAt   string
	FinishedAt  string
}

func (s *Store) CreateJob(issueNumber int, title, state string) (*Job, error) {
	ts := now()
	_, err := s.DB.Exec(`INSERT INTO jobs (issue_number, title, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`, issueNumber, title, state, ts, ts)
	if err != nil {
		return nil, err
	}
	return s.GetJob(issueNumber)
}

func (s *Store) GetJob(issueNumber int) (*Job, error) {
	row := s.DB.QueryRow(`SELECT issue_number, title, state, branch, worktree, pr_url,
		checkpoint, error, attempts, created_at, updated_at, COALESCE(finished_at, '')
		FROM jobs WHERE issue_number = ?`, issueNumber)
	var j Job
	err := row.Scan(&j.IssueNumber, &j.Title, &j.State, &j.Branch, &j.Worktree, &j.PRURL,
		&j.Checkpoint, &j.Error, &j.Attempts, &j.CreatedAt, &j.UpdatedAt, &j.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func (s *Store) ListJobs() ([]*Job, error) {
	rows, err := s.DB.Query(`SELECT issue_number, title, state, branch, worktree, pr_url,
		checkpoint, error, attempts, created_at, updated_at, COALESCE(finished_at, '')
		FROM jobs ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.IssueNumber, &j.Title, &j.State, &j.Branch, &j.Worktree, &j.PRURL,
			&j.Checkpoint, &j.Error, &j.Attempts, &j.CreatedAt, &j.UpdatedAt, &j.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, &j)
	}
	return out, rows.Err()
}

// UpdateJob persists the fields a work step may change. Empty strings are
// written as-is; callers pass the full current values.
func (s *Store) UpdateJob(j *Job) error {
	_, err := s.DB.Exec(`UPDATE jobs SET title = ?, state = ?, branch = ?, worktree = ?,
		pr_url = ?, checkpoint = ?, error = ?, attempts = ?, updated_at = ?
		WHERE issue_number = ?`,
		j.Title, j.State, j.Branch, j.Worktree, j.PRURL, j.Checkpoint, j.Error,
		j.Attempts, now(), j.IssueNumber)
	return err
}

// FinishJob parks or completes a job. A finished job records finished_at so
// the dashboard can separate active from historical jobs.
func (s *Store) FinishJob(issueNumber int, state, errMsg string) error {
	ts := now()
	_, err := s.DB.Exec(`UPDATE jobs SET state = ?, error = ?, updated_at = ?, finished_at = ?
		WHERE issue_number = ?`, state, errMsg, ts, ts, issueNumber)
	return err
}

// SetJobState moves a job to a stage for an operator-driven resume, clearing a
// previous park. It never touches the GitHub issue or its worktree.
func (s *Store) SetJobState(issueNumber int, state string) error {
	_, err := s.DB.Exec(`UPDATE jobs SET state = ?, error = '', finished_at = NULL,
		updated_at = ? WHERE issue_number = ?`, state, now(), issueNumber)
	return err
}

// ResetJob discards a job and its transition log so an operator can retry an
// issue from scratch. It never touches the GitHub issue or its worktree.
func (s *Store) ResetJob(issueNumber int) error {
	if _, err := s.DB.Exec(`DELETE FROM jobs WHERE issue_number = ?`, issueNumber); err != nil {
		return err
	}
	_, err := s.DB.Exec(`DELETE FROM job_events WHERE issue_number = ?`, issueNumber)
	return err
}

func (s *Store) AddJobEvent(issueNumber int, state, detail string) error {
	_, err := s.DB.Exec(`INSERT INTO job_events (issue_number, state, detail, created_at)
		VALUES (?, ?, ?, ?)`, issueNumber, state, detail, now())
	return err
}

// JobEvent is one recorded transition in a work job.
type JobEvent struct {
	State     string
	Detail    string
	CreatedAt string
}

// ListJobEvents returns the transition log for one issue, oldest first.
func (s *Store) ListJobEvents(issueNumber int) ([]JobEvent, error) {
	rows, err := s.DB.Query(`SELECT state, detail, created_at FROM job_events
		WHERE issue_number = ? ORDER BY id`, issueNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobEvent
	for rows.Next() {
		var e JobEvent
		if err := rows.Scan(&e.State, &e.Detail, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
