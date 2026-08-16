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
