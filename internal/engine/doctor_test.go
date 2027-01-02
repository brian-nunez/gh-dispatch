package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/github"
)

type fakeRateLimiter struct {
	status github.RateLimitStatus
	err    error
}

func (f fakeRateLimiter) CheckRateLimit(context.Context) (github.RateLimitStatus, error) {
	return f.status, f.err
}

func TestRunDoctorAllOK(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	stateDir := t.TempDir()
	repoDir := t.TempDir()

	if _, err := config.InitDir(cfgDir, false); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Runtime.StateDir = stateDir
	cfg.Repos["acme/api"] = config.RepoConfig{Path: repoDir}
	cfg.Rules = []config.RuleConfig{
		{
			Name:       "review",
			Repos:      []string{"acme/api"},
			Events:     []string{"pull_request.opened"},
			Harness:    "t3-default",
			PromptFile: "prompts/pr-review.md",
		},
	}

	report := engine.RunDoctor(t.Context(), cfgDir, cfg, engine.DoctorDeps{
		GitHub: fakeRateLimiter{
			status: github.RateLimitStatus{
				Limit:     5000,
				Remaining: 4900,
				ResetAt:   time.Now().Add(time.Hour),
			},
		},
		LookPath: func(bin string) (string, error) {
			return "/usr/local/bin/" + bin, nil
		},
		CheckGitRepo: func(context.Context, string) error {
			return nil
		},
		InspectService: func(context.Context) (engine.ServiceProbe, error) {
			return engine.ServiceProbe{Installed: true, Path: "/tmp/svc", Detail: "active"}, nil
		},
	})

	if !report.OK {
		t.Fatalf("expected OK report, got %+v", report)
	}
}

func TestRunDoctorReportsErrorsAndWarnings(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	stateDir := t.TempDir()

	if _, err := config.InitDir(cfgDir, false); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgDir)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Runtime.StateDir = stateDir
	cfg.Repos["acme/missing"] = config.RepoConfig{Path: "/nonexistent/path/for-doctor-test"}
	cfg.Rules = []config.RuleConfig{
		{
			Name:       "review",
			Repos:      []string{"acme/missing"},
			Events:     []string{"pull_request.opened"},
			Harness:    "t3-default",
			PromptFile: "prompts/pr-review.md",
		},
	}

	report := engine.RunDoctor(t.Context(), cfgDir, cfg, engine.DoctorDeps{
		GitHub: fakeRateLimiter{
			status: github.RateLimitStatus{Limit: 5000, Remaining: 10, ResetAt: time.Now()},
		},
		LookPath: func(bin string) (string, error) {
			return "", errors.New("not found: " + bin)
		},
		InspectService: func(context.Context) (engine.ServiceProbe, error) {
			return engine.ServiceProbe{Installed: false}, nil
		},
	})

	if report.OK {
		t.Fatalf("expected doctor failure, got %+v", report)
	}

	statuses := map[string]string{}
	for _, c := range report.Checks {
		statuses[c.Name] = c.Status
	}

	if statuses["github_auth"] != "warn" {
		t.Fatalf("expected low rate limit warn, got %q", statuses["github_auth"])
	}

	if statuses["harness:t3-default"] != "error" {
		t.Fatalf("expected used missing harness to error, got %q", statuses["harness:t3-default"])
	}

	if statuses["harness:codex-default"] != "warn" {
		t.Fatalf(
			"expected unused missing harness to warn, got %q",
			statuses["harness:codex-default"],
		)
	}

	if statuses["repo:acme/missing"] != "error" {
		t.Fatalf("expected missing repo path to error, got %q", statuses["repo:acme/missing"])
	}

	if statuses["service"] != "warn" {
		t.Fatalf("expected uninstalled service to warn, got %q", statuses["service"])
	}
}
