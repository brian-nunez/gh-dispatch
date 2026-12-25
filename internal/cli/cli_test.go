package cli_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/cli"
)

func mustRunCLI(t *testing.T, cfgDir string, args ...string) string {
	t.Helper()

	var out, errBuf bytes.Buffer

	full := append([]string{"--config-dir", cfgDir, "--json"}, args...)

	if code := cli.Run(full, &out, &errBuf); code != 0 {
		t.Fatalf("cli %v failed (%d): %s %s", args, code, out.String(), errBuf.String())
	}

	return out.String()
}

func TestCLIGenerateAndManageWorkflow(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()

	mustRunCLI(t, cfgDir, "init")
	mustRunCLI(
		t,
		cfgDir,
		"repo",
		"add",
		"acme/api",
		"--path",
		"/tmp/acme-api",
		"--poll-interval",
		"30s",
	)
	mustRunCLI(
		t,
		cfgDir,
		"harness",
		"add",
		"codex-no-wt",
		"--type",
		"codex",
		"--worktree=false",
		"--model",
		"gpt-5.4",
	)
	mustRunCLI(
		t,
		cfgDir,
		"prompt",
		"set",
		"custom-review",
		"--content",
		"Review PR #{{.Number}} in {{.Repo}}",
	)
	mustRunCLI(
		t,
		cfgDir,
		"rule", "add", "pr-review",
		"--repo", "acme/api",
		"--event", "pull_request.opened",
		"--event", "pull_request.ready_for_review",
		"--harness", "t3-default",
		"--prompt-file", "prompts/custom-review.md",
		"--ignore-drafts",
		"--ignore-bots",
	)
	mustRunCLI(t, cfgDir, "validate")

	out := mustRunCLI(
		t,
		cfgDir,
		"test",
		"--repo",
		"acme/api",
		"--event",
		"pull_request.opened",
		"--number",
		"77",
	)

	var resp struct {
		OK      bool `json:"ok"`
		Matched int  `json:"matched"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("parse test json: %v\n%s", err, out)
	}

	if !resp.OK || resp.Matched != 1 {
		t.Fatalf("expected 1 matched rule, got %+v", resp)
	}
}
