package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	base  string
	repo  string
	token string
	hc    *http.Client
}

type Option func(*Client)

func WithBaseURL(u string) Option { return func(c *Client) { c.base = u } }

func New(repo, token string, opts ...Option) *Client {
	c := &Client{base: "https://api.github.com", repo: repo, token: token,
		hc: &http.Client{Timeout: 30 * time.Second}}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("github %s %s: %w", method, path, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("github %s %s: %w", method, path,
			&StatusError{Code: resp.StatusCode, Body: string(msg)})
	}
	if out != nil {
		err := json.NewDecoder(resp.Body).Decode(out)
		if err != nil {
			return fmt.Errorf("github %s %s: %w", method, path, err)
		}
	}
	return nil
}

// StatusError wraps a non-2xx GitHub API response so callers can inspect the
// status code and raw body without parsing the formatted error string.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%d: %s", e.Code, e.Body)
}

type Issue struct {
	Number      int
	Title       string
	State       string
	StateReason string
	Body        string
	Labels      []string
	UpdatedAt   time.Time
}

type wireIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	State       string    `json:"state"`
	StateReason string    `json:"state_reason"`
	Body        string    `json:"body"`
	UpdatedAt   time.Time `json:"updated_at"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (c *Client) EnsureLabels(ctx context.Context, labels []string) error {
	var existing []struct {
		Name string `json:"name"`
	}
	if err := c.do(ctx, "GET", "/repos/"+c.repo+"/labels?per_page=100", nil, &existing); err != nil {
		return err
	}
	have := map[string]bool{}
	for _, l := range existing {
		have[l.Name] = true
	}
	for _, l := range labels {
		if have[l] {
			continue
		}
		if err := c.do(ctx, "POST", "/repos/"+c.repo+"/labels",
			map[string]string{"name": l, "color": "ededed"}, nil); err != nil {
			var se *StatusError
			if errors.As(err, &se) && se.Code == http.StatusUnprocessableEntity &&
				strings.Contains(se.Body, "already_exists") {
				// The GET label listing is capped at 100 results, so on a
				// repo with >100 labels our "missing" check can be wrong;
				// a 422 telling us the label already exists is success.
				continue
			}
			return err
		}
	}
	return nil
}

func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	var out struct {
		Number int `json:"number"`
	}
	err := c.do(ctx, "POST", "/repos/"+c.repo+"/issues",
		map[string]any{"title": title, "body": body, "labels": labels}, &out)
	return out.Number, err
}

func (c *Client) ListUpdatedIssues(ctx context.Context, label string, since time.Time) ([]Issue, error) {
	q := url.Values{"labels": {label}, "state": {"all"}, "per_page": {"100"}, "sort": {"updated"}, "direction": {"asc"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	var wire []wireIssue
	if err := c.do(ctx, "GET", "/repos/"+c.repo+"/issues?"+q.Encode(), nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(wire))
	for _, w := range wire {
		i := Issue{Number: w.Number, Title: w.Title, State: w.State, StateReason: w.StateReason,
			Body: w.Body, UpdatedAt: w.UpdatedAt}
		for _, l := range w.Labels {
			i.Labels = append(i.Labels, l.Name)
		}
		out = append(out, i)
	}
	return out, nil
}

// ListOpenIssues returns open issues carrying label, oldest first.
func (c *Client) ListOpenIssues(ctx context.Context, label string) ([]Issue, error) {
	q := url.Values{"labels": {label}, "state": {"open"}, "per_page": {"100"},
		"sort": {"created"}, "direction": {"asc"}}
	var wire []wireIssue
	if err := c.do(ctx, "GET", "/repos/"+c.repo+"/issues?"+q.Encode(), nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(wire))
	for _, w := range wire {
		i := Issue{Number: w.Number, Title: w.Title, State: w.State, StateReason: w.StateReason,
			Body: w.Body, UpdatedAt: w.UpdatedAt}
		for _, l := range w.Labels {
			i.Labels = append(i.Labels, l.Name)
		}
		out = append(out, i)
	}
	return out, nil
}

func (c *Client) GetIssue(ctx context.Context, number int) (*Issue, error) {
	var w wireIssue
	if err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%d", c.repo, number), nil, &w); err != nil {
		return nil, err
	}
	i := &Issue{Number: w.Number, Title: w.Title, State: w.State, StateReason: w.StateReason,
		Body: w.Body, UpdatedAt: w.UpdatedAt}
	for _, l := range w.Labels {
		i.Labels = append(i.Labels, l.Name)
	}
	return i, nil
}

func (c *Client) AddLabels(ctx context.Context, number int, labels ...string) error {
	if len(labels) == 0 {
		return nil
	}
	return c.do(ctx, "POST", fmt.Sprintf("/repos/%s/issues/%d/labels", c.repo, number),
		map[string][]string{"labels": labels}, nil)
}

func (c *Client) RemoveLabel(ctx context.Context, number int, label string) error {
	err := c.do(ctx, "DELETE", fmt.Sprintf("/repos/%s/issues/%d/labels/%s", c.repo, number, url.PathEscape(label)), nil, nil)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return nil
	}
	return err
}

func (c *Client) Comment(ctx context.Context, number int, body string) error {
	var out map[string]any
	return c.do(ctx, "POST", fmt.Sprintf("/repos/%s/issues/%d/comments", c.repo, number),
		map[string]string{"body": body}, &out)
}

// CreatePullRequest opens a pull request and returns its number and URL.
func (c *Client) CreatePullRequest(ctx context.Context, title, head, base, body string, draft bool) (int, string, error) {
	var out struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	err := c.do(ctx, "POST", "/repos/"+c.repo+"/pulls", map[string]any{
		"title": title, "head": head, "base": base, "body": body, "draft": draft,
	}, &out)
	return out.Number, out.HTMLURL, err
}

func (c *Client) Reopen(ctx context.Context, number int) error {
	return c.do(ctx, "PATCH", fmt.Sprintf("/repos/%s/issues/%d", c.repo, number),
		map[string]string{"state": "open"}, nil)
}
