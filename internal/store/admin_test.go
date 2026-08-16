package store

import (
	"testing"
	"time"
)

// --- admins ---

func TestAdminCreateGetRoundtrip(t *testing.T) {
	s := openTest(t)
	if err := s.CreateAdmin("alice", "hash1"); err != nil {
		t.Fatal(err)
	}
	id, hash, err := s.GetAdmin("alice")
	if err != nil {
		t.Fatal(err)
	}
	if id <= 0 {
		t.Fatalf("id = %d, want > 0", id)
	}
	if hash != "hash1" {
		t.Fatalf("hash = %q, want %q", hash, "hash1")
	}
}

func TestGetAdminAbsent(t *testing.T) {
	s := openTest(t)
	id, hash, err := s.GetAdmin("nobody")
	if err != nil {
		t.Fatal(err)
	}
	if id != 0 || hash != "" {
		t.Fatalf("absent admin = (%d, %q), want (0, \"\")", id, hash)
	}
}

func TestCreateAdminDuplicateUsername(t *testing.T) {
	s := openTest(t)
	if err := s.CreateAdmin("bob", "hash1"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAdmin("bob", "hash2"); err == nil {
		t.Fatal("want error for duplicate username")
	}
}

// --- sessions ---

func TestSessionRoundtrip(t *testing.T) {
	s := openTest(t)
	if err := s.CreateAdmin("carol", "hash1"); err != nil {
		t.Fatal(err)
	}
	adminID, _, err := s.GetAdmin("carol")
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().UTC().Add(1 * time.Hour)
	if err := s.CreateSession("tok1", adminID, "csrf1", expires); err != nil {
		t.Fatal(err)
	}
	sess, err := s.GetSession("tok1")
	if err != nil {
		t.Fatal(err)
	}
	if sess == nil {
		t.Fatal("session = nil, want present")
	}
	if sess.TokenHash != "tok1" || sess.AdminID != adminID || sess.Username != "carol" || sess.CSRFToken != "csrf1" {
		t.Fatalf("session = %+v", sess)
	}
	if !sess.ExpiresAt.Equal(expires) {
		// allow for RFC3339 second-level truncation
		if sess.ExpiresAt.Sub(expires).Abs() > time.Second {
			t.Fatalf("expiresAt = %v, want %v", sess.ExpiresAt, expires)
		}
	}
}

func TestGetSessionAbsent(t *testing.T) {
	s := openTest(t)
	sess, err := s.GetSession("nope")
	if err != nil {
		t.Fatal(err)
	}
	if sess != nil {
		t.Fatalf("session = %+v, want nil", sess)
	}
}

func TestGetSessionExpired(t *testing.T) {
	s := openTest(t)
	if err := s.CreateAdmin("dave", "hash1"); err != nil {
		t.Fatal(err)
	}
	adminID, _, _ := s.GetAdmin("dave")
	past := time.Now().UTC().Add(-1 * time.Hour)
	if err := s.CreateSession("tok-expired", adminID, "csrf1", past); err != nil {
		t.Fatal(err)
	}
	sess, err := s.GetSession("tok-expired")
	if err != nil {
		t.Fatal(err)
	}
	if sess != nil {
		t.Fatalf("session = %+v, want nil for expired session", sess)
	}
}

func TestPruneSessions(t *testing.T) {
	s := openTest(t)
	if err := s.CreateAdmin("erin", "hash1"); err != nil {
		t.Fatal(err)
	}
	adminID, _, _ := s.GetAdmin("erin")
	past := time.Now().UTC().Add(-1 * time.Hour)
	future := time.Now().UTC().Add(1 * time.Hour)
	if err := s.CreateSession("tok-old1", adminID, "csrf1", past); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("tok-old2", adminID, "csrf2", past); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("tok-live", adminID, "csrf3", future); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneSessions()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("pruned = %d, want 2", n)
	}
	var count int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("remaining sessions = %d, want 1", count)
	}
}

func TestDeleteSession(t *testing.T) {
	s := openTest(t)
	if err := s.CreateAdmin("frank", "hash1"); err != nil {
		t.Fatal(err)
	}
	adminID, _, _ := s.GetAdmin("frank")
	future := time.Now().UTC().Add(1 * time.Hour)
	if err := s.CreateSession("tok-del", adminID, "csrf1", future); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession("tok-del"); err != nil {
		t.Fatal(err)
	}
	sess, err := s.GetSession("tok-del")
	if err != nil {
		t.Fatal(err)
	}
	if sess != nil {
		t.Fatalf("session after delete = %+v, want nil", sess)
	}
}

// --- audit log ---

func TestAuditAddAndList(t *testing.T) {
	s := openTest(t)
	if err := s.AddAudit("alice", "login", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAudit("alice", "trigger-scan", "group=regular"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAudit("bob", "logout", ""); err != nil {
		t.Fatal(err)
	}
	entries, err := s.ListAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	// newest first
	if entries[0].Admin != "bob" || entries[0].Action != "logout" {
		t.Fatalf("entries[0] = %+v, want bob/logout first", entries[0])
	}
	if entries[2].Admin != "alice" || entries[2].Action != "login" {
		t.Fatalf("entries[2] = %+v, want alice/login last", entries[2])
	}
	if entries[1].Detail != "group=regular" {
		t.Fatalf("entries[1].Detail = %q", entries[1].Detail)
	}
	if entries[0].CreatedAt == "" {
		t.Fatal("CreatedAt empty")
	}
}

func TestListAuditLimit(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 5; i++ {
		if err := s.AddAudit("alice", "action", ""); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := s.ListAudit(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
}

// --- dashboard: runs ---

func TestListRunsOrderingAndFinishedAt(t *testing.T) {
	s := openTest(t)
	id1, err := s.CreateRun("regular", "diff")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(id1, "done", ""); err != nil {
		t.Fatal(err)
	}
	id2, err := s.CreateRun("regular", "full")
	if err != nil {
		t.Fatal(err)
	}
	// id2 left unfinished (still running)

	runs, err := s.ListRuns(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	// newest first: id2 before id1
	if runs[0].ID != id2 {
		t.Fatalf("runs[0].ID = %d, want %d (newest first)", runs[0].ID, id2)
	}
	if runs[0].FinishedAt != "" {
		t.Fatalf("runs[0].FinishedAt = %q, want empty for unfinished run", runs[0].FinishedAt)
	}
	if runs[1].ID != id1 {
		t.Fatalf("runs[1].ID = %d, want %d", runs[1].ID, id1)
	}
	if runs[1].FinishedAt == "" {
		t.Fatal("runs[1].FinishedAt empty, want set for finished run")
	}
	if runs[1].State != "done" {
		t.Fatalf("runs[1].State = %q, want done", runs[1].State)
	}
	if runs[1].Group != "regular" || runs[1].Scope != "diff" {
		t.Fatalf("runs[1] group/scope = %q/%q", runs[1].Group, runs[1].Scope)
	}
}

func TestGetRun(t *testing.T) {
	s := openTest(t)
	id, err := s.CreateRun("weekly", "full")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunCommit(id, "deadbeef"); err != nil {
		t.Fatal(err)
	}
	run, err := s.GetRun(id)
	if err != nil {
		t.Fatal(err)
	}
	if run == nil {
		t.Fatal("run = nil, want present")
	}
	if run.ID != id || run.Group != "weekly" || run.Scope != "full" || run.CommitSHA != "deadbeef" {
		t.Fatalf("run = %+v", run)
	}
}

func TestGetRunAbsent(t *testing.T) {
	s := openTest(t)
	run, err := s.GetRun(999)
	if err != nil {
		t.Fatal(err)
	}
	if run != nil {
		t.Fatalf("run = %+v, want nil", run)
	}
}

func TestListAgentRunsByRun(t *testing.T) {
	s := openTest(t)
	run, err := s.CreateRun("regular", "full")
	if err != nil {
		t.Fatal(err)
	}
	otherRun, err := s.CreateRun("regular", "full")
	if err != nil {
		t.Fatal(err)
	}
	ar1, err := s.CreateAgentRun(run, "security", "model-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAgentRun(ar1, "done", "model-a", 3, "notes1", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAgentRun(run, "correctness", "model-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAgentRun(otherRun, "security", "model-a"); err != nil {
		t.Fatal(err)
	}

	rows, err := s.ListAgentRunsByRun(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	found := map[string]AgentRunRow{}
	for _, r := range rows {
		found[r.Agent] = r
	}
	sec, ok := found["security"]
	if !ok {
		t.Fatal("missing security row")
	}
	if sec.State != "done" || sec.Model != "model-a" || sec.FindingsCount != 3 || sec.Notes != "notes1" {
		t.Fatalf("security row = %+v", sec)
	}
	if sec.FinishedAt == "" {
		t.Fatal("FinishedAt empty for finished agent run")
	}
	corr, ok := found["correctness"]
	if !ok {
		t.Fatal("missing correctness row")
	}
	if corr.FinishedAt != "" {
		t.Fatalf("FinishedAt = %q, want empty for unfinished agent run", corr.FinishedAt)
	}
}

// --- dashboard: findings ---

func seedFindings(t *testing.T, s *Store, run int64) {
	t.Helper()
	fs := []*Finding{
		{Fingerprint: "f1", Agent: "security", Category: "sqli", Title: "t1", Severity: "high", FilesJSON: "[]", Evidence: "e", Recommendation: "r"},
		{Fingerprint: "f2", Agent: "security", Category: "xss", Title: "t2", Severity: "med", FilesJSON: "[]", Evidence: "e", Recommendation: "r"},
		{Fingerprint: "f3", Agent: "correctness", Category: "bug", Title: "t3", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"},
	}
	for _, f := range fs {
		if err := s.InsertFinding(f, run); err != nil {
			t.Fatal(err)
		}
	}
	// f2 gets filed, changing its status away from pending_file
	if err := s.SetFindingIssue("f2", 7); err != nil {
		t.Fatal(err)
	}
}

func TestListFindingsNoFilter(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	seedFindings(t, s, run)

	all, err := s.ListFindings("", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("all = %d, want 3", len(all))
	}
}

func TestListFindingsStatusFilter(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	seedFindings(t, s, run)

	pending, err := s.ListFindings("pending_file", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2", len(pending))
	}
	filed, err := s.ListFindings("filed", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filed) != 1 || filed[0].Fingerprint != "f2" {
		t.Fatalf("filed = %+v", filed)
	}
}

func TestListFindingsAgentFilter(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	seedFindings(t, s, run)

	sec, err := s.ListFindings("", "security", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sec) != 2 {
		t.Fatalf("security findings = %d, want 2", len(sec))
	}
	corr, err := s.ListFindings("", "correctness", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(corr) != 1 || corr[0].Fingerprint != "f3" {
		t.Fatalf("correctness findings = %+v", corr)
	}
}

func TestListFindingsBothFilters(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	seedFindings(t, s, run)

	got, err := s.ListFindings("filed", "security", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Fingerprint != "f2" {
		t.Fatalf("filed+security = %+v", got)
	}
	none, err := s.ListFindings("filed", "correctness", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("filed+correctness = %+v, want none", none)
	}
}

func TestListFindingsNewestUpdatedFirst(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	f1 := &Finding{Fingerprint: "old", Agent: "security", Category: "c", Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}
	if err := s.InsertFinding(f1, run); err != nil {
		t.Fatal(err)
	}
	f2 := &Finding{Fingerprint: "new", Agent: "security", Category: "c", Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}
	if err := s.InsertFinding(f2, run); err != nil {
		t.Fatal(err)
	}
	// touch the older one so it becomes the most recently updated
	if err := s.TouchFinding("old", run); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListFindings("", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got = %d, want 2", len(got))
	}
	if got[0].Fingerprint != "old" {
		t.Fatalf("got[0] = %q, want %q (most recently updated first)", got[0].Fingerprint, "old")
	}
}

// --- dashboard: skill revisions ---

func TestListSkillAgentsAndRevisions(t *testing.T) {
	s := openTest(t)
	if _, err := s.AddSkillRevision("security", "v1", "", "retrospective"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddSkillRevision("security", "v2", "diff1", "retrospective"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddSkillRevision("correctness", "w1", "", "retrospective"); err != nil {
		t.Fatal(err)
	}

	agents, err := s.ListSkillAgents()
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 2 {
		t.Fatalf("agents = %v, want 2 distinct", agents)
	}

	revs, err := s.ListSkillRevisions("security")
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 2 {
		t.Fatalf("revs = %d, want 2", len(revs))
	}
	if revs[0].Revision != 2 || revs[0].Content != "v2" {
		t.Fatalf("revs[0] = %+v, want newest (revision 2) first", revs[0])
	}
	if revs[1].Revision != 1 || revs[1].Content != "v1" {
		t.Fatalf("revs[1] = %+v", revs[1])
	}
}

func TestGetSkillRevision(t *testing.T) {
	s := openTest(t)
	if _, err := s.AddSkillRevision("security", "v1", "d1", "retrospective"); err != nil {
		t.Fatal(err)
	}
	rev, err := s.GetSkillRevision("security", 1)
	if err != nil {
		t.Fatal(err)
	}
	if rev == nil {
		t.Fatal("rev = nil, want present")
	}
	if rev.Content != "v1" || rev.Diff != "d1" || rev.Trigger != "retrospective" || rev.CreatedAt == "" {
		t.Fatalf("rev = %+v", rev)
	}
}

func TestGetSkillRevisionAbsent(t *testing.T) {
	s := openTest(t)
	if _, err := s.AddSkillRevision("security", "v1", "", "retrospective"); err != nil {
		t.Fatal(err)
	}
	rev, err := s.GetSkillRevision("security", 99)
	if err != nil {
		t.Fatal(err)
	}
	if rev != nil {
		t.Fatalf("rev = %+v, want nil", rev)
	}
	rev, err = s.GetSkillRevision("nonexistent-agent", 1)
	if err != nil {
		t.Fatal(err)
	}
	if rev != nil {
		t.Fatalf("rev = %+v, want nil", rev)
	}
}
