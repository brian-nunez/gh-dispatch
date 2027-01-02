package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/cli"
	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/state"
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

func TestCLILogsAndDoctor(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate_limit" {
			w.Header().Set("Content-Type", "application/json")

			if _, wrErr := w.Write(
				[]byte(`{"resources":{"core":{"limit":5000,"remaining":4800,"reset":1900000000}}}`),
			); wrErr != nil {
				t.Errorf("write rate limit response: %v", wrErr)
			}

			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	stateDir := t.TempDir()

	mustRunCLI(t, cfgDir, "init")

	cfg, err := config.Load(cfgDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Runtime.StateDir = stateDir
	cfg.GitHub.APIBaseURL = srv.URL
	cfg.GitHub.Auth = "env"
	cfg.GitHub.TokenEnv = "PATH" // always non-empty in test environment

	if saveErr := config.Save(cfgDir, cfg); saveErr != nil {
		t.Fatal(saveErr)
	}

	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	logPath, err := st.WriteRunLog("run-42", "line1\nline2\nline3")
	if err != nil {
		t.Fatal(err)
	}

	st.UpsertRun(state.RunRecord{
		ID:        "run-42",
		Rule:      "pr-review",
		Repo:      "acme/api",
		Status:    "ok",
		LogPath:   logPath,
		StartedAt: time.Now(),
	})

	if saveErr := st.Save(); saveErr != nil {
		t.Fatal(saveErr)
	}

	logOut := mustRunCLI(t, cfgDir, "logs", "run-42", "--tail", "2")
	if !strings.Contains(logOut, "line2\\nline3") {
		t.Fatalf("expected tailed log JSON, got %s", logOut)
	}

	if wrErr := os.WriteFile(
		filepath.Join(stateDir, "gh-dispatch.out.log"),
		[]byte("svc-out\n"),
		0o600,
	); wrErr != nil {
		t.Fatal(wrErr)
	}

	svcLogOut := mustRunCLI(t, cfgDir, "logs", "--service")
	if !strings.Contains(svcLogOut, "svc-out") {
		t.Fatalf("expected service log output, got %s", svcLogOut)
	}

	var out, errBuf bytes.Buffer

	_ = cli.Run([]string{"--config-dir", cfgDir, "--json", "doctor"}, &out, &errBuf)

	var report struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	if unmarshalErr := json.Unmarshal(out.Bytes(), &report); unmarshalErr != nil {
		t.Fatalf("parse doctor json: %v\n%s", unmarshalErr, out.String())
	}

	if len(report.Checks) == 0 {
		t.Fatalf("expected doctor checks, got %+v", report)
	}
}

func TestCLILogsEmptyEdgeCases(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	stateDir := t.TempDir()

	mustRunCLI(t, cfgDir, "init")

	cfg, err := config.Load(cfgDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Runtime.StateDir = stateDir

	if saveErr := config.Save(cfgDir, cfg); saveErr != nil {
		t.Fatal(saveErr)
	}

	var out, errBuf bytes.Buffer

	code := cli.Run([]string{"--config-dir", cfgDir, "--json", "logs"}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected non-zero exit for empty run history, got stdout=%s", out.String())
	}

	if !strings.Contains(out.String(), "no runs recorded") {
		t.Fatalf("expected 'no runs recorded' message, got %s", out.String())
	}

	if wrErr := os.WriteFile(
		filepath.Join(stateDir, "gh-dispatch.out.log"),
		nil,
		0o600,
	); wrErr != nil {
		t.Fatal(wrErr)
	}

	svcOut := mustRunCLI(t, cfgDir, "logs", "--service")
	if !strings.Contains(svcOut, `"ok": true`) {
		t.Fatalf("expected empty existing service log file to succeed, got %s", svcOut)
	}
}

func TestCLITopAndGC(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	stateDir := t.TempDir()

	mustRunCLI(t, cfgDir, "init")

	cfg, err := config.Load(cfgDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Runtime.StateDir = stateDir
	if saveErr := config.Save(cfgDir, cfg); saveErr != nil {
		t.Fatal(saveErr)
	}

	topOut := mustRunCLI(t, cfgDir, "top", "--once")
	if !strings.Contains(topOut, `"repos"`) {
		t.Fatalf("expected top JSON snapshot, got %s", topOut)
	}

	gcOut := mustRunCLI(t, cfgDir, "gc", "--dry-run")
	if !strings.Contains(gcOut, `"dry_run": true`) {
		t.Fatalf("expected gc dry-run JSON, got %s", gcOut)
	}

	statsOut := mustRunCLI(t, cfgDir, "stats", "--since", "24h")
	if !strings.Contains(statsOut, `"by_harness"`) {
		t.Fatalf("expected stats JSON report, got %s", statsOut)
	}
}
