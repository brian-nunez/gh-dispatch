package worktree_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/worktree"
)

func TestCreateAndRemoveWorktree(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repo := t.TempDir()
	stateDir := t.TempDir()

	runGit := func(args ...string) {
		t.Helper()

		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runGit("add", "README.md")
	runGit("commit", "-m", "initial")

	handle, err := worktree.Create(ctx, repo, stateDir, "acme/api-pr-42", "")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(handle.Path, "README.md")); statErr != nil {
		t.Fatalf("expected README.md in worktree: %v", statErr)
	}

	if rmErr := handle.Remove(ctx); rmErr != nil {
		t.Fatalf("Remove failed: %v", rmErr)
	}

	if _, statErr := os.Stat(handle.Path); !os.IsNotExist(statErr) {
		t.Fatalf("expected worktree dir removed, got err=%v", statErr)
	}
}

func TestIsGitRepo(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	if err := worktree.IsGitRepo(ctx, ""); err == nil {
		t.Fatal("expected error for empty repo dir")
	}

	if err := worktree.IsGitRepo(ctx, t.TempDir()); err == nil {
		t.Fatal("expected error for non-git dir")
	}
}

func runGitHelper(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, string(out))
	}
}

func TestFetchPRHeadAndCreateWorktree(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	origin := t.TempDir()
	work := t.TempDir()
	clone := t.TempDir()
	stateDir := t.TempDir()

	runGitHelper(t, origin, "init", "--bare")
	runGitHelper(t, work, "init")
	runGitHelper(t, work, "remote", "add", "origin", origin)

	if err := os.WriteFile(filepath.Join(work, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, work, "add", "base.txt")
	runGitHelper(t, work, "commit", "-m", "base")
	runGitHelper(t, work, "push", "origin", "HEAD:refs/heads/main")

	cloneCmd := exec.CommandContext(ctx, "git", "clone", origin, clone)
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}

	runGitHelper(t, work, "checkout", "-b", "feat/pr-42")

	if err := os.WriteFile(filepath.Join(work, "pr.txt"), []byte("pr42\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, work, "add", "pr.txt")
	runGitHelper(t, work, "commit", "-m", "pr 42 change")
	runGitHelper(t, work, "push", "origin", "HEAD:refs/pull/42/head")

	sha, err := worktree.FetchPRHead(ctx, clone, 42)
	if err != nil {
		t.Fatalf("FetchPRHead failed: %v", err)
	}

	if len(sha) < 7 {
		t.Fatalf("expected commit SHA, got %q", sha)
	}

	handle, err := worktree.Create(ctx, clone, stateDir, "pr-42", sha)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(handle.Path, "pr.txt")); statErr != nil {
		t.Fatalf("expected pr.txt from PR head in worktree: %v", statErr)
	}

	if rmErr := handle.Remove(ctx); rmErr != nil {
		t.Fatalf("Remove failed: %v", rmErr)
	}
}

func gitRevParse(t *testing.T, dir, ref string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", ref)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse %s failed: %v\n%s", ref, err, string(out))
	}

	return strings.TrimSpace(string(out))
}

func TestFetchPRHeadConcurrentDistinctPRs(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	origin := t.TempDir()
	work := t.TempDir()
	clone := t.TempDir()

	runGitHelper(t, origin, "init", "--bare")
	runGitHelper(t, work, "init")
	runGitHelper(t, work, "remote", "add", "origin", origin)

	if err := os.WriteFile(filepath.Join(work, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, work, "add", "base.txt")
	runGitHelper(t, work, "commit", "-m", "base")
	runGitHelper(t, work, "push", "origin", "HEAD:refs/heads/main")

	cloneCmd := exec.CommandContext(ctx, "git", "clone", origin, clone)
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}

	runGitHelper(t, work, "checkout", "-b", "feat/pr-10")

	if err := os.WriteFile(filepath.Join(work, "pr10.txt"), []byte("10\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, work, "add", "pr10.txt")
	runGitHelper(t, work, "commit", "-m", "pr 10")
	runGitHelper(t, work, "push", "origin", "HEAD:refs/pull/10/head")

	want10 := gitRevParse(t, work, "HEAD")

	runGitHelper(t, work, "checkout", "main")
	runGitHelper(t, work, "checkout", "-b", "feat/pr-11")

	if err := os.WriteFile(filepath.Join(work, "pr11.txt"), []byte("11\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, work, "add", "pr11.txt")
	runGitHelper(t, work, "commit", "-m", "pr 11")
	runGitHelper(t, work, "push", "origin", "HEAD:refs/pull/11/head")

	want11 := gitRevParse(t, work, "HEAD")

	if want10 == want11 {
		t.Fatalf("expected distinct PR SHAs, got %s", want10)
	}

	symlinkClone := filepath.Join(t.TempDir(), "clone-link")
	if err := os.Symlink(clone, symlinkClone); err != nil {
		t.Fatal(err)
	}

	var (
		wg           sync.WaitGroup
		got10, got11 string
		err10, err11 error
	)

	wg.Add(2)

	go func() {
		defer wg.Done()

		got10, err10 = worktree.FetchPRHead(ctx, clone, 10)
	}()

	go func() {
		defer wg.Done()

		got11, err11 = worktree.FetchPRHead(ctx, symlinkClone, 11)
	}()

	wg.Wait()

	if err10 != nil || got10 != want10 {
		t.Fatalf("PR #10: got sha=%q err=%v, want %q", got10, err10, want10)
	}

	if err11 != nil || got11 != want11 {
		t.Fatalf("PR #11: got sha=%q err=%v, want %q", got11, err11, want11)
	}
}
