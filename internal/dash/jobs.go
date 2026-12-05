package dash

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/satoru-falkon/agents/internal/store"
)

// jobCheckpoint mirrors the work package's checkpoint JSON without importing
// the worker. Unknown fields are ignored so the dashboard tolerates a newer
// checkpoint.
type jobCheckpoint struct {
	Scope              string          `json:"scope"`
	AcceptanceCriteria []string        `json:"acceptance_criteria"`
	Questions          []string        `json:"questions"`
	Plan               string          `json:"plan"`
	Validation         []jobValidation `json:"validation"`
	Reviews            []jobReview     `json:"reviews"`
	CommitSHA          string          `json:"commit_sha"`
	ModelAttribution   []string        `json:"model_attribution"`
}

type jobValidation struct {
	Command    string `json:"command"`
	Status     string `json:"status"`
	Evidence   string `json:"evidence"`
	DurationMS int64  `json:"duration_ms"`
}

type jobReview struct {
	Agent       string       `json:"agent"`
	Blocking    []jobFinding `json:"blocking"`
	Important   []jobFinding `json:"important"`
	Suggestions []jobFinding `json:"suggestions"`
}

type jobFinding struct {
	Summary        string `json:"summary"`
	Details        string `json:"details"`
	Location       string `json:"location"`
	Recommendation string `json:"recommendation"`
}

// jobStages is the ordered happy-path pipeline. The stored state names the
// next step to run, so a job in "planning" has finished triage.
var jobStages = []struct {
	state string
	label string
}{
	{"queued", "Triage"},
	{"planning", "Plan"},
	{"reviewing_plan", "Plan review"},
	{"implementing", "Implement"},
	{"validating", "Validate"},
	{"reviewing_change", "Change review"},
	{"publishing", "Publish"},
}

type stageView struct {
	Label   string
	Done    bool
	Current bool
	Parked  bool
}

type jobRow struct {
	store.Job
	IssueURL   string
	Stage      string
	Duration   string
	Updated    string
	Started    string
	Finished   string
	Active     bool
	Checkpoint jobCheckpoint
	Stages     []stageView
}

type jobsView struct {
	Nav
	Active  []jobRow
	History []jobRow
}

type jobEventRow struct {
	State  string
	Detail string
	Time   string
}

type jobDetailView struct {
	Nav
	Job             jobRow
	Events          []jobEventRow
	ValidationOK    int
	ValidationFail  int
	BlockingCount   int
	ImportantCount  int
	SuggestionCount int
}

func parseJobCheckpoint(raw string) jobCheckpoint {
	var cp jobCheckpoint
	_ = json.Unmarshal([]byte(raw), &cp)
	return cp
}

func jobActive(state string) bool {
	switch state {
	case "done", "blocked", "needs_info":
		return false
	default:
		return true
	}
}

func stageIndex(state string) (int, bool) {
	for i, stage := range jobStages {
		if stage.state == state {
			return i, true
		}
	}
	return 0, false
}

// buildStages returns the stepper view and the current stage index. A parked
// job keeps the stage of its last real transition, so the operator can see
// where it stopped.
func buildStages(state string, events []store.JobEvent) ([]stageView, int, bool) {
	idx := 0
	parked := false
	if state == "done" {
		idx = len(jobStages)
	} else if i, ok := stageIndex(state); ok {
		idx = i
	} else {
		parked = true
		found := false
		for i := len(events) - 1; i >= 0; i-- {
			if j, ok := stageIndex(events[i].State); ok {
				idx, found = j, true
				break
			}
		}
		if !found {
			idx = 0
		}
	}
	out := make([]stageView, len(jobStages))
	for i, stage := range jobStages {
		v := stageView{Label: stage.label}
		switch {
		case i < idx:
			v.Done = true
		case i == idx && !parked && state != "done":
			v.Current = true
		case i == idx && parked:
			v.Current = true
			v.Parked = true
		}
		out[i] = v
	}
	return out, idx, parked
}

func stageName(state string, idx int, parked bool) string {
	if state == "done" {
		return "Complete"
	}
	label := "Triage"
	if idx >= 0 && idx < len(jobStages) {
		label = jobStages[idx].label
	}
	switch {
	case parked && state == "needs_info":
		return "Needs info at " + label
	case parked:
		return "Parked at " + label
	default:
		return label
	}
}

func formatTimestamp(value string) string {
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

func formatEventTime(value string) string {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return t.UTC().Format("01-02 15:04:05")
}

func jobDuration(job store.Job) string {
	start, err := time.Parse(time.RFC3339, job.CreatedAt)
	if err != nil {
		return ""
	}
	end := time.Now()
	if job.FinishedAt != "" {
		if t, err := time.Parse(time.RFC3339, job.FinishedAt); err == nil {
			end = t
		}
	}
	d := end.Sub(start)
	if d < 0 {
		return ""
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func (s *Server) makeJobRow(job *store.Job, events []store.JobEvent) jobRow {
	stages, idx, parked := buildStages(job.State, events)
	return jobRow{
		Job:        *job,
		IssueURL:   s.issueURL(job.IssueNumber),
		Stage:      stageName(job.State, idx, parked),
		Duration:   jobDuration(*job),
		Updated:    formatTimestamp(job.UpdatedAt),
		Started:    formatTimestamp(job.CreatedAt),
		Finished:   formatTimestamp(job.FinishedAt),
		Active:     jobActive(job.State),
		Checkpoint: parseJobCheckpoint(job.Checkpoint),
		Stages:     stages,
	}
}

// --- /jobs ---

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.st.ListJobs()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	view := jobsView{Nav: s.navFor(r)}
	for _, job := range jobs {
		events, err := s.st.ListJobEvents(job.IssueNumber)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		row := s.makeJobRow(job, events)
		if row.Active {
			view.Active = append(view.Active, row)
		} else {
			view.History = append(view.History, row)
		}
	}
	s.render(w, "jobs.html", view)
}

// --- /jobs/{issue} ---

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	issue, err := strconv.Atoi(r.PathValue("issue"))
	if err != nil || issue <= 0 {
		http.NotFound(w, r)
		return
	}
	job, err := s.st.GetJob(issue)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if job == nil {
		http.NotFound(w, r)
		return
	}
	events, err := s.st.ListJobEvents(issue)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	row := s.makeJobRow(job, events)
	view := jobDetailView{Nav: s.navFor(r), Job: row}
	for _, event := range events {
		view.Events = append(view.Events, jobEventRow{
			State: event.State, Detail: event.Detail, Time: formatEventTime(event.CreatedAt),
		})
	}
	for _, check := range row.Checkpoint.Validation {
		if check.Status == "passed" {
			view.ValidationOK++
		} else {
			view.ValidationFail++
		}
	}
	for _, review := range row.Checkpoint.Reviews {
		view.BlockingCount += len(review.Blocking)
		view.ImportantCount += len(review.Important)
		view.SuggestionCount += len(review.Suggestions)
	}
	s.render(w, "job.html", view)
}
