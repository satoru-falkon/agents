package gitrepo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Repo struct{ dir string }

func (r *Repo) Dir() string { return r.dir }

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func Ensure(ctx context.Context, cloneURL, dir string) (*Repo, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		if _, err := git(ctx, dir, "fetch", "origin", "--prune"); err != nil {
			return nil, err
		}
		return &Repo{dir}, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if _, err := git(ctx, filepath.Dir(dir), "clone", cloneURL, dir); err != nil {
		return nil, err
	}
	return &Repo{dir}, nil
}

// Open uses an existing clone at dir without performing any network
// operations. It errors if dir does not look like a git repo (no .git).
func Open(dir string) (*Repo, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return nil, fmt.Errorf("open %s: not a git repository: %w", dir, err)
	}
	return &Repo{dir}, nil
}

type Snapshot struct {
	Dir  string
	SHA  string
	repo *Repo
}

// Snapshot resolves baseBranch to a SHA and checks out a detached worktree
// at that SHA. When fetch is true, it fetches origin --prune first. Ref
// resolution tries the remote-tracking ref (origin/<baseBranch>) first and
// falls back to the local branch ref, so it also works against mounted
// clones that have no remote-tracking refs.
func (r *Repo) Snapshot(ctx context.Context, baseBranch string, fetch bool) (*Snapshot, error) {
	if fetch {
		if _, err := git(ctx, r.dir, "fetch", "origin", "--prune"); err != nil {
			return nil, err
		}
	}
	sha, err := git(ctx, r.dir, "rev-parse", "origin/"+baseBranch)
	if err != nil {
		sha, err = git(ctx, r.dir, "rev-parse", baseBranch)
		if err != nil {
			return nil, err
		}
	}
	wt, err := os.MkdirTemp("", "agents-snapshot-*")
	if err != nil {
		return nil, err
	}
	if _, err := git(ctx, r.dir, "worktree", "add", "--detach", wt, sha); err != nil {
		os.RemoveAll(wt)
		return nil, err
	}
	return &Snapshot{Dir: wt, SHA: sha, repo: r}, nil
}

func (s *Snapshot) Remove() error {
	_, err := git(context.Background(), s.repo.dir, "worktree", "remove", "--force", s.Dir)
	if err != nil {
		os.RemoveAll(s.Dir) // best effort; prune metadata later
	}
	_, _ = git(context.Background(), s.repo.dir, "worktree", "prune")
	if _, statErr := os.Stat(s.Dir); statErr == nil {
		return fmt.Errorf("worktree %s not removed", s.Dir)
	}
	return nil
}

func (r *Repo) ChangedFiles(ctx context.Context, fromSHA, toSHA string) ([]string, error) {
	out, err := git(ctx, r.dir, "diff", "--name-only", fromSHA+".."+toSHA)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// ResolveBase resolves a branch to a SHA, preferring the remote-tracking ref.
func (r *Repo) ResolveBase(ctx context.Context, branch string) (string, error) {
	sha, err := git(ctx, r.dir, "rev-parse", "origin/"+branch)
	if err == nil {
		return sha, nil
	}
	return git(ctx, r.dir, "rev-parse", branch)
}

// AddWorktree creates (or reuses) a worktree for branch at dir. The branch is
// created from baseSHA when it does not exist yet.
func (r *Repo) AddWorktree(ctx context.Context, dir, branch, baseSHA string) error {
	if _, err := os.Stat(dir); err == nil {
		if _, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err == nil {
			return nil
		}
	}
	if _, err := git(ctx, r.dir, "show-ref", "--verify", "refs/heads/"+branch); err == nil {
		_, err := git(ctx, r.dir, "worktree", "add", dir, branch)
		return err
	}
	_, err := git(ctx, r.dir, "worktree", "add", "-b", branch, dir, baseSHA)
	return err
}

// RemoveWorktree removes a worktree without touching its commits.
func (r *Repo) RemoveWorktree(ctx context.Context, dir string) error {
	_, err := git(ctx, r.dir, "worktree", "remove", "--force", dir)
	_, _ = git(ctx, r.dir, "worktree", "prune")
	return err
}

func (r *Repo) HeadSHA(ctx context.Context, dir string) (string, error) {
	return git(ctx, dir, "rev-parse", "HEAD")
}

func (r *Repo) Dirty(ctx context.Context, dir string) (bool, error) {
	out, err := git(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// Diff returns the working-tree diff including untracked files.
func (r *Repo) Diff(ctx context.Context, dir string) (string, error) {
	if _, err := git(ctx, dir, "add", "--intent-to-add", "."); err != nil {
		return "", err
	}
	return git(ctx, dir, "diff", "HEAD", "--no-ext-diff")
}

// DiffFrom returns the committed diff between baseSHA and HEAD. Reviewers use
// it after the worker has checkpointed the implementation: the working tree is
// then clean, and a working-tree diff would be empty.
func (r *Repo) DiffFrom(ctx context.Context, dir, baseSHA string) (string, error) {
	return git(ctx, dir, "diff", baseSHA+"..HEAD", "--no-ext-diff")
}

// ChangedSince lists the paths committed in dir since baseSHA.
func (r *Repo) ChangedSince(ctx context.Context, dir, baseSHA string) ([]string, error) {
	out, err := git(ctx, dir, "diff", "--name-only", baseSHA+"..HEAD")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// MergeBase returns the commit where dir's HEAD and ref diverged. The
// validation wrapper may rebase onto a newer origin/main, so the worker
// refreshes its base before capturing evidence and scope.
func (r *Repo) MergeBase(ctx context.Context, dir, ref string) (string, error) {
	return git(ctx, dir, "merge-base", "HEAD", ref)
}

// CommitAll stages every change and commits it with the configured identity.
// The message goes over stdin so backticks and quotes in model-generated text
// are never interpreted.
func (r *Repo) CommitAll(ctx context.Context, dir, message, userName, userEmail string) (string, error) {
	if _, err := git(ctx, dir, "add", "-A"); err != nil {
		return "", err
	}
	if _, err := gitInput(ctx, dir, message,
		"-c", "user.name="+userName, "-c", "user.email="+userEmail,
		"commit", "-F", "-"); err != nil {
		return "", err
	}
	return r.HeadSHA(ctx, dir)
}

// Push pushes branch to origin and sets its upstream.
func (r *Repo) Push(ctx context.Context, dir, branch string) error {
	_, err := git(ctx, dir, "push", "-u", "origin", branch)
	return err
}

func gitInput(ctx context.Context, dir, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
