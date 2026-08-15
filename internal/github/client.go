package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
		return fmt.Errorf("github %s %s: %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil {
		err := json.NewDecoder(resp.Body).Decode(out)
		if err != nil {
			return fmt.Errorf("github %s %s: %w", method, path, err)
		}
	}
	return nil
}

type Issue struct {
	Number      int
	State       string
	StateReason string
	Body        string
	Labels      []string
	UpdatedAt   time.Time
}

type wireIssue struct {
	Number      int       `json:"number"`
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
		i := Issue{Number: w.Number, State: w.State, StateReason: w.StateReason,
			Body: w.Body, UpdatedAt: w.UpdatedAt}
		for _, l := range w.Labels {
			i.Labels = append(i.Labels, l.Name)
		}
		out = append(out, i)
	}
	return out, nil
}

func (c *Client) Reopen(ctx context.Context, number int) error {
	return c.do(ctx, "PATCH", fmt.Sprintf("/repos/%s/issues/%d", c.repo, number),
		map[string]string{"state": "open"}, nil)
}
