package worktree_test

import (
	"os"
	"os/exec"
	"path/filepath"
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
