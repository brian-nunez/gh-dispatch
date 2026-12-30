package harness_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
)

func TestDryRunBuildsExpectedCommands(t *testing.T) {
	t.Parallel()

	d := harness.NewDispatcher()
	ctx := t.Context()

	t3Res, err := d.Run(ctx, harness.Request{
		Harness: config.HarnessConfig{
			Type:     "t3code",
			Provider: "codex",
			Model:    "gpt-5.4",
			Worktree: new(true),
		},
		WorkDir:    "/tmp/repo",
		BaseBranch: "main",
		Prompt:     "Review PR #1",
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("t3code dry-run failed: %v", err)
	}

	joined := strings.Join(t3Res.Command, " ")
	if !strings.Contains(
		joined,
		"t3 thread start --json --generate-title --provider codex --model gpt-5.4 --worktree main /tmp/repo -",
	) {
		t.Fatalf("unexpected t3code command: %s", joined)
	}

	t3NoWT, err := d.Run(ctx, harness.Request{
		Harness: config.HarnessConfig{
			Type:     "t3code",
			Worktree: new(false),
		},
		WorkDir: "/tmp/repo",
		Prompt:  "Review PR #1",
		DryRun:  true,
	})
	if err != nil {
		t.Fatalf("t3code no-worktree dry-run failed: %v", err)
	}

	if strings.Contains(strings.Join(t3NoWT.Command, " "), "--worktree") {
		t.Fatalf("expected --worktree omitted, got: %v", t3NoWT.Command)
	}
}

func TestWebhookDispatchAndEnvExpansion(t *testing.T) {
	t.Setenv("TEST_HOOK_SECRET", "top-secret")

	var (
		gotAuth string
		gotBody map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}

		w.WriteHeader(http.StatusAccepted)

		if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
			t.Errorf("write webhook response: %v", err)
		}
	}))
	defer srv.Close()

	d := harness.NewDispatcher()

	res, err := d.Run(t.Context(), harness.Request{
		RuleName:    "pr-review",
		HarnessName: "local-hook",
		Harness: config.HarnessConfig{
			Type: "webhook",
			URL:  srv.URL,
			Headers: map[string]string{
				"Authorization": "Bearer ${TEST_HOOK_SECRET}",
			},
		},
		Event:  github.Event{Repo: "acme/api", Type: "pull_request.opened", Number: 7},
		Prompt: "Review PR #7",
	})
	if err != nil {
		t.Fatalf("webhook run failed: %v", err)
	}

	if gotAuth != "Bearer top-secret" {
		t.Fatalf("expected expanded auth header, got %q", gotAuth)
	}

	if gotBody["prompt"] != "Review PR #7" || res.Output != `{"ok":true}` {
		t.Fatalf("unexpected webhook payload/output: body=%+v out=%q", gotBody, res.Output)
	}
}

func TestCommandDispatch(t *testing.T) {
	t.Parallel()

	d := harness.NewDispatcher()

	res, err := d.Run(t.Context(), harness.Request{
		RuleName: "custom",
		Harness: config.HarnessConfig{
			Type: "command",
			Argv: []string{
				"sh",
				"-c",
				"printf '%s|%s' \"$GH_DISPATCH_REPO\" \"$GH_DISPATCH_EVENT_TYPE\"",
			},
		},
		Event:  github.Event{Repo: "acme/api", Type: "issues.opened"},
		Prompt: "Triage",
	})
	if err != nil {
		t.Fatalf("command run failed: %v", err)
	}

	if res.Output != "acme/api|issues.opened" {
		t.Fatalf("unexpected output: %q", res.Output)
	}
}
