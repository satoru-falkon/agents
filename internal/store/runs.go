package store

import (
	"database/sql"
	"errors"
	"time"
)

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func (s *Store) CreateRun(group, scope string) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO runs (grp, scope, state, started_at) VALUES (?, ?, 'pending', ?)`,
		group, scope, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) SetRunState(id int64, state string) error {
	_, err := s.DB.Exec(`UPDATE runs SET state = ? WHERE id = ?`, state, id)
	return err
}

func (s *Store) SetRunCommit(id int64, sha string) error {
	_, err := s.DB.Exec(`UPDATE runs SET commit_sha = ? WHERE id = ?`, sha, id)
	return err
}

func (s *Store) FinishRun(id int64, state, errMsg string) error {
	_, err := s.DB.Exec(`UPDATE runs SET state = ?, error = ?, finished_at = ? WHERE id = ?`,
		state, errMsg, now(), id)
	return err
}

func (s *Store) AppendRunWarning(id int64, warning string) error {
	_, err := s.DB.Exec(`UPDATE runs SET warnings = warnings || ? WHERE id = ?`, warning+"\n", id)
	return err
}

func (s *Store) RecordSkippedRun(group, scope, reason string) (int64, error) {
	ts := now()
	res, err := s.DB.Exec(`INSERT INTO runs (grp, scope, state, error, started_at, finished_at)
		VALUES (?, ?, 'skipped', ?, ?, ?)`, group, scope, reason, ts, ts)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) LastSuccessfulCommit(group string) (string, error) {
	var sha string
	err := s.DB.QueryRow(`SELECT commit_sha FROM runs
		WHERE grp = ? AND state IN ('done','partial') AND commit_sha != ''
		ORDER BY id DESC LIMIT 1`, group).Scan(&sha)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return sha, nil
}

// MarkInterrupted recovers from a crash mid-scan: any run row not yet in a
// terminal state ('done', 'partial', 'failed') was interrupted, so it's
// marked failed. It also fails any stray agent_runs rows left in state
// 'running' by the same crash — CreateAgentRun writes a live row for the
// duration of an agent's call, so a crash mid-call leaves that row stuck
// "running" forever unless this cleans it up too. The return value is the
// number of runs rows affected (not agent_runs), matching callers that
// report "N interrupted runs recovered".
func (s *Store) MarkInterrupted() (int64, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() // no-op once Commit succeeds

	ts := now()
	res, err := tx.Exec(`UPDATE runs SET state='failed', error='interrupted', finished_at=?
		WHERE state NOT IN ('done','partial','failed')`, ts)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE agent_runs SET state='failed', error='interrupted', finished_at=?
		WHERE state='running'`, ts); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) PruneFinishedRuns(days int) (int64, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
	if _, err := s.DB.Exec(`DELETE FROM agent_runs WHERE run_id IN (
		SELECT id FROM runs WHERE state IN ('done','partial','failed') AND finished_at < ?)`, cutoff); err != nil {
		return 0, err
	}
	res, err := s.DB.Exec(`DELETE FROM runs WHERE state IN ('done','partial','failed') AND finished_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CreateAgentRun inserts a live agent_runs row in state "running" so the
// row exists (and is visible to dashboards/queries) for the full duration of
// the agent's call, not just after it finishes.
func (s *Store) CreateAgentRun(runID int64, agent, model string) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO agent_runs (run_id, agent, state, model, started_at)
		VALUES (?, ?, 'running', ?, ?)`, runID, agent, model, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishAgentRun finishes an agent_runs row. model is the model that
// actually answered; pass "" to leave the column at the value CreateAgentRun
// set (e.g. when the run failed before any model produced output).
func (s *Store) FinishAgentRun(id int64, state, model string, findingsCount int, notes, errMsg, rawOutput string) error {
	const maxRawOutput = 65536
	if len(rawOutput) > maxRawOutput {
		rawOutput = rawOutput[:maxRawOutput]
	}
	_, err := s.DB.Exec(`UPDATE agent_runs SET state = ?, model = CASE WHEN ? = '' THEN model ELSE ? END,
		findings_count = ?, notes = ?, error = ?, raw_output = ?, finished_at = ? WHERE id = ?`,
		state, model, model, findingsCount, notes, errMsg, rawOutput, now(), id)
	return err
}
