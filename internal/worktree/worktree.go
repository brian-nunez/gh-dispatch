// Package worktree manages isolated detached git worktrees for harness runs.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	dirPerm     = 0o750
	maxSlugLen  = 48
	defaultRef  = "HEAD"
	defaultSlug = "run"
)

// ErrEmptyRepoDir is returned when Create is called without a repository path.
var ErrEmptyRepoDir = errors.New("repoDir is empty")

// ErrInvalidPRNumber is returned when FetchPRHead is called with a non-positive PR number.
var ErrInvalidPRNumber = errors.New("PR number must be positive")

var (
	repoFetchLocksMu sync.Mutex
	repoFetchLocks   = map[string]*sync.Mutex{}
)

func canonicalRepoKey(repoDir string) string {
	key := filepath.Clean(repoDir)

	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}

	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}

	return key
}

func lockRepoFetch(repoDir string) func() {
	key := canonicalRepoKey(repoDir)

	repoFetchLocksMu.Lock()

	mu, ok := repoFetchLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		repoFetchLocks[key] = mu
	}

	repoFetchLocksMu.Unlock()

	mu.Lock()

	return mu.Unlock
}

// Handle tracks an isolated detached git worktree created for a single run.
type Handle struct {
	Path    string
	RepoDir string
}

// IsGitRepo verifies that repoDir exists and is a valid git repository.
func IsGitRepo(ctx context.Context, repoDir string) error {
	if repoDir == "" {
		return ErrEmptyRepoDir
	}

	check := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--git-dir")
	if out, err := check.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"%s is not a git repository: %w (%s)",
			repoDir,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	return nil
}

// FetchPRHead fetches refs/pull/<prNumber>/head from origin into a per-PR ref
// and returns the resolved commit SHA.
func FetchPRHead(ctx context.Context, repoDir string, prNumber int) (string, error) {
	if err := IsGitRepo(ctx, repoDir); err != nil {
		return "", err
	}

	if prNumber <= 0 {
		return "", fmt.Errorf("%w: %d", ErrInvalidPRNumber, prNumber)
	}

	unlock := lockRepoFetch(repoDir)
	defer unlock()

	localRef := fmt.Sprintf("refs/gh-dispatch/pr/%d", prNumber)
	refspec := fmt.Sprintf("+refs/pull/%d/head:%s", prNumber, localRef)
	fetch := exec.CommandContext(ctx, "git", "-C", repoDir, "fetch", "--no-tags", "origin", refspec)

	if out, err := fetch.CombinedOutput(); err != nil {
		return "", fmt.Errorf(
			"git fetch origin %s: %w (%s)",
			refspec,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	rev := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", localRef)

	out, err := rev.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(
			"resolve %s for PR #%d: %w (%s)",
			localRef,
			prNumber,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	return strings.TrimSpace(string(out)), nil
}

// Prune runs `git worktree prune` on repoDir to remove stale worktree admin metadata.
func Prune(ctx context.Context, repoDir string) error {
	if err := IsGitRepo(ctx, repoDir); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "worktree", "prune")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"git worktree prune %s: %w (%s)",
			repoDir,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	return nil
}

// Create creates an isolated detached git worktree under <stateDir>/worktrees/ for repoDir.
func Create(ctx context.Context, repoDir, stateDir, slug, baseRef string) (*Handle, error) {
	if err := IsGitRepo(ctx, repoDir); err != nil {
		return nil, err
	}

	wtRoot := filepath.Join(stateDir, "worktrees")
	if err := os.MkdirAll(wtRoot, dirPerm); err != nil {
		return nil, fmt.Errorf("create worktree root: %w", err)
	}

	safeSlug := sanitizeSlug(slug)
	wtDir := filepath.Join(wtRoot, fmt.Sprintf("%s-%d", safeSlug, time.Now().UnixNano()))

	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = defaultRef
	}

	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "worktree", "add", "--detach", wtDir, ref)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf(
			"git worktree add %s: %w (%s)",
			wtDir,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	return &Handle{Path: wtDir, RepoDir: repoDir}, nil
}

// Remove deletes the isolated git worktree and prunes stale git worktree metadata.
func (h *Handle) Remove(ctx context.Context) error {
	if h == nil || h.Path == "" {
		return nil
	}

	cmd := exec.CommandContext(
		ctx,
		"git",
		"-C",
		h.RepoDir,
		"worktree",
		"remove",
		"--force",
		h.Path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		rmErr := os.RemoveAll(h.Path)
		pruneErr := exec.CommandContext(ctx, "git", "-C", h.RepoDir, "worktree", "prune").Run()

		return errors.Join(
			fmt.Errorf(
				"git worktree remove %s: %w (%s)",
				h.Path,
				err,
				strings.TrimSpace(string(out)),
			),
			rmErr,
			pruneErr,
		)
	}

	return nil
}

func sanitizeSlug(s string) string {
	var b strings.Builder

	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			_, _ = b.WriteRune(r)
		default:
			_ = b.WriteByte('-')
		}
	}

	res := strings.Trim(b.String(), "-")
	if res == "" {
		return defaultSlug
	}

	if len(res) > maxSlugLen {
		res = res[:maxSlugLen]
	}

	return res
}
