package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/config"
)

func TestInitAndValidate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	created, err := config.InitDir(dir, false)
	if err != nil {
		t.Fatalf("InitDir failed: %v", err)
	}

	if len(created) < 4 {
		t.Fatalf("expected config + 3 prompts, got %d files", len(created))
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if valErr := cfg.Validate(dir); valErr != nil {
		t.Fatalf("Validate failed: %v", valErr)
	}
}

func TestWorktreeTogglePerHarness(t *testing.T) {
	t.Parallel()

	h := config.HarnessConfig{Type: "codex"}
	if !h.WorktreeEnabled() {
		t.Fatal("expected worktree enabled by default")
	}

	h.Worktree = config.BoolPtr(false)
	if h.WorktreeEnabled() {
		t.Fatal("expected worktree disabled when set to false")
	}
}

func TestValidateRejectsInvalidRuleAndBrokenPromptFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if _, err := config.InitDir(dir, false); err != nil {
		t.Fatalf("InitDir failed: %v", err)
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	cfg.Rules = append(cfg.Rules, config.RuleConfig{
		Name:       "bad-rule",
		Repos:      []string{"acme/app"},
		Events:     []string{"pull_request.opened"},
		Harness:    "t3-default",
		PromptFile: "prompts/does-not-exist.md",
	})
	if valErr := cfg.Validate(dir); valErr == nil {
		t.Fatal("expected validation error for missing prompt_file")
	}

	cfg.Rules[0].PromptFile = "prompts/pr-review.md"
	if valErr := cfg.Validate(dir); valErr != nil {
		t.Fatalf("expected valid config with relative prompt_file, got: %v", valErr)
	}

	if saveErr := config.Save(dir, cfg); saveErr != nil {
		t.Fatalf("Save failed: %v", saveErr)
	}

	if _, statErr := os.Stat(filepath.Join(dir, config.ConfigFileName)); statErr != nil {
		t.Fatalf("config file missing: %v", statErr)
	}

	reloaded, err := config.Load(dir)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	if len(reloaded.Rules) != 1 || reloaded.Rules[0].PromptFile != "prompts/pr-review.md" {
		t.Fatalf("unexpected reloaded rules: %+v", reloaded.Rules)
	}
}
