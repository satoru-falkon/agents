package store

import (
	"database/sql"
	"errors"
)

// RunRow is a dashboard-facing view of a runs row. FinishedAt is "" when the
// run hasn't finished yet (NULL in the database).
type RunRow struct {
	ID         int64
	Group      string
	Scope      string
	CommitSHA  string
	State      string
	Error      string
	Warnings   string
	StartedAt  string
	FinishedAt string
}

// AgentRunRow is a dashboard-facing view of an agent_runs row. FinishedAt is
// "" when the agent run hasn't finished yet (NULL in the database).
type AgentRunRow struct {
	ID            int64
	Agent         string
	State         string
	Model         string
	FindingsCount int
	Notes         string
	Error         string
	StartedAt     string
	FinishedAt    string
}

// SkillRevision is a single stored revision of an agent's skill file.
type SkillRevision struct {
	Revision  int
	Content   string
	Diff      string
	Trigger   string
	CreatedAt string
}

const runRowColumns = `id, grp, scope, commit_sha, state, error, warnings, started_at,
	COALESCE(finished_at, '')`

func scanRunRow(row scanner) (*RunRow, error) {
	var r RunRow
	err := row.Scan(&r.ID, &r.Group, &r.Scope, &r.CommitSHA, &r.State, &r.Error, &r.Warnings,
		&r.StartedAt, &r.FinishedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRuns returns the most recent runs, newest first.
func (s *Store) ListRuns(limit int) ([]RunRow, error) {
	rows, err := s.DB.Query(`SELECT `+runRowColumns+` FROM runs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunRow
	for rows.Next() {
		r, err := scanRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *Store) GetRun(id int64) (*RunRow, error) {
	row := s.DB.QueryRow(`SELECT `+runRowColumns+` FROM runs WHERE id = ?`, id)
	r, err := scanRunRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return r, nil
}

// ListAgentRunsByRun returns the agent_runs rows for a given run.
func (s *Store) ListAgentRunsByRun(runID int64) ([]AgentRunRow, error) {
	rows, err := s.DB.Query(`SELECT id, agent, state, model, findings_count, notes, error,
		started_at, COALESCE(finished_at, '') FROM agent_runs WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentRunRow
	for rows.Next() {
		var a AgentRunRow
		if err := rows.Scan(&a.ID, &a.Agent, &a.State, &a.Model, &a.FindingsCount, &a.Notes,
			&a.Error, &a.StartedAt, &a.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListFindings lists findings, newest updated_at first. An empty status or
// agent filter matches all values for that column.
func (s *Store) ListFindings(status, agent string, limit int) ([]Finding, error) {
	rows, err := s.DB.Query(`SELECT `+findingColumns+` FROM findings
		WHERE (? = '' OR status = ?) AND (? = '' OR agent = ?)
		ORDER BY updated_at DESC LIMIT ?`,
		status, status, agent, agent, limit)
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

// ListSkillAgents returns the distinct agents with at least one skill revision.
func (s *Store) ListSkillAgents() ([]string, error) {
	rows, err := s.DB.Query(`SELECT DISTINCT agent FROM skill_revisions ORDER BY agent`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var agent string
		if err := rows.Scan(&agent); err != nil {
			return nil, err
		}
		out = append(out, agent)
	}
	return out, rows.Err()
}

// ListSkillRevisions returns an agent's skill revisions, newest first.
func (s *Store) ListSkillRevisions(agent string) ([]SkillRevision, error) {
	rows, err := s.DB.Query(`SELECT revision, content, diff, trigger, created_at
		FROM skill_revisions WHERE agent = ? ORDER BY revision DESC`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SkillRevision
	for rows.Next() {
		var r SkillRevision
		if err := rows.Scan(&r.Revision, &r.Content, &r.Diff, &r.Trigger, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetSkillRevision(agent string, revision int) (*SkillRevision, error) {
	var r SkillRevision
	err := s.DB.QueryRow(`SELECT revision, content, diff, trigger, created_at
		FROM skill_revisions WHERE agent = ? AND revision = ?`, agent, revision).
		Scan(&r.Revision, &r.Content, &r.Diff, &r.Trigger, &r.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}
