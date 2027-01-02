package engine

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
	"github.com/brian-nunez/gh-dispatch/internal/state"
	"github.com/brian-nunez/gh-dispatch/internal/worktree"
)

const (
	checkStatusOK       = "ok"
	checkStatusWarn     = "warn"
	checkStatusError    = "error"
	checkNameGitHubAuth = "github_auth"
	checkNameService    = "service"
	lowRateLimitFloor   = 100
)

// RateLimitChecker verifies GitHub API auth and returns current rate-limit headroom.
type RateLimitChecker interface {
	CheckRateLimit(ctx context.Context) (github.RateLimitStatus, error)
}

// ServiceProbe summarizes background service health for doctor diagnostics.
type ServiceProbe struct {
	Installed bool
	Path      string
	Detail    string
}

// DoctorDeps injects external environment probes so RunDoctor is testable offline.
type DoctorDeps struct {
	GitHub         RateLimitChecker
	LookPath       func(bin string) (string, error)
	CheckGitRepo   func(ctx context.Context, dir string) error
	InspectService func(ctx context.Context) (ServiceProbe, error)
}

// DoctorCheck represents a single diagnostic check in a doctor report.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "ok" | "warn" | "error"
	Detail string `json:"detail"`
}

// DoctorReport aggregates all environment and configuration checks.
type DoctorReport struct {
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

// RunDoctor validates config, state storage, GitHub auth/rate-limit, harness binaries,
// repo checkouts, and background service status.
func RunDoctor(
	ctx context.Context,
	configDir string,
	cfg *config.Config,
	deps DoctorDeps,
) DoctorReport {
	lookPath := deps.LookPath
	if lookPath == nil {
		lookPath = harness.LookPath
	}

	checkGit := deps.CheckGitRepo
	if checkGit == nil {
		checkGit = worktree.IsGitRepo
	}

	var checks []DoctorCheck

	checks = append(checks, checkConfig(configDir, cfg))
	checks = append(checks, checkStateDir(cfg))

	if deps.GitHub != nil {
		checks = append(checks, checkGitHubAuth(ctx, deps.GitHub))
	}

	checks = append(checks, checkHarnesses(cfg, lookPath)...)
	checks = append(checks, checkRepos(ctx, cfg, checkGit)...)

	if deps.InspectService != nil {
		checks = append(checks, checkService(ctx, deps.InspectService))
	}

	ok := true

	for _, c := range checks {
		if c.Status == checkStatusError {
			ok = false

			break
		}
	}

	return DoctorReport{
		OK:     ok,
		Checks: checks,
	}
}

func checkConfig(configDir string, cfg *config.Config) DoctorCheck {
	if err := cfg.Validate(configDir); err != nil {
		return DoctorCheck{
			Name:   "config",
			Status: checkStatusError,
			Detail: err.Error(),
		}
	}

	return DoctorCheck{
		Name:   "config",
		Status: checkStatusOK,
		Detail: fmt.Sprintf(
			"%s (%d repos, %d harnesses, %d rules)",
			config.Path(configDir),
			len(cfg.Repos),
			len(cfg.Harnesses),
			len(cfg.Rules),
		),
	}
}

func checkStateDir(cfg *config.Config) DoctorCheck {
	stateDir := cfg.EffectiveStateDir()
	if _, err := state.Open(stateDir); err != nil {
		return DoctorCheck{
			Name:   "state_dir",
			Status: checkStatusError,
			Detail: fmt.Sprintf("%s: %v", stateDir, err),
		}
	}

	return DoctorCheck{
		Name:   "state_dir",
		Status: checkStatusOK,
		Detail: stateDir,
	}
}

func checkGitHubAuth(ctx context.Context, gh RateLimitChecker) DoctorCheck {
	rl, err := gh.CheckRateLimit(ctx)
	if err != nil {
		return DoctorCheck{
			Name:   checkNameGitHubAuth,
			Status: checkStatusError,
			Detail: err.Error(),
		}
	}

	detail := fmt.Sprintf(
		"authenticated (core rate limit: %d/%d remaining, resets %s)",
		rl.Remaining,
		rl.Limit,
		rl.ResetAt.Format(time.RFC3339),
	)

	if rl.Limit > 0 && rl.Remaining < lowRateLimitFloor {
		return DoctorCheck{
			Name:   checkNameGitHubAuth,
			Status: checkStatusWarn,
			Detail: detail,
		}
	}

	return DoctorCheck{
		Name:   checkNameGitHubAuth,
		Status: checkStatusOK,
		Detail: detail,
	}
}

func checkHarnesses(
	cfg *config.Config,
	lookPath func(string) (string, error),
) []DoctorCheck {
	used := map[string]bool{}

	for _, r := range cfg.Rules {
		if r.IsEnabled() {
			used[r.Harness] = true
		}
	}

	names := make([]string, 0, len(cfg.Harnesses))
	for name := range cfg.Harnesses {
		names = append(names, name)
	}

	sort.Strings(names)

	checks := make([]DoctorCheck, 0, len(names))
	for _, name := range names {
		h := cfg.Harnesses[name]
		checks = append(checks, checkSingleHarness(name, h, used[name], lookPath))
	}

	return checks
}

func checkSingleHarness(
	name string,
	h config.HarnessConfig,
	isUsed bool,
	lookPath func(string) (string, error),
) DoctorCheck {
	checkName := "harness:" + name

	if h.Type == "webhook" {
		if u, err := url.ParseRequestURI(h.URL); err != nil || u.Scheme == "" || u.Host == "" {
			return DoctorCheck{
				Name:   checkName,
				Status: checkStatusError,
				Detail: fmt.Sprintf("invalid webhook URL %q", h.URL),
			}
		}

		return DoctorCheck{
			Name:   checkName,
			Status: checkStatusOK,
			Detail: "webhook " + h.URL,
		}
	}

	bin := harness.BinaryName(h)
	if bin == "" {
		return DoctorCheck{
			Name:   checkName,
			Status: checkStatusError,
			Detail: fmt.Sprintf("cannot determine executable for type %q", h.Type),
		}
	}

	resolved, err := lookPath(bin)
	if err != nil {
		status := checkStatusWarn
		if isUsed {
			status = checkStatusError
		}

		return DoctorCheck{
			Name:   checkName,
			Status: status,
			Detail: fmt.Sprintf("binary %q not found on PATH", bin),
		}
	}

	return DoctorCheck{
		Name:   checkName,
		Status: checkStatusOK,
		Detail: fmt.Sprintf("%s -> %s", bin, resolved),
	}
}

func checkRepos(
	ctx context.Context,
	cfg *config.Config,
	checkGit func(context.Context, string) error,
) []DoctorCheck {
	slugs := make([]string, 0, len(cfg.Repos))
	for slug := range cfg.Repos {
		slugs = append(slugs, slug)
	}

	sort.Strings(slugs)

	checks := make([]DoctorCheck, 0, len(slugs))
	for _, slug := range slugs {
		rc := cfg.Repos[slug]
		checks = append(checks, checkSingleRepo(ctx, slug, rc, checkGit))
	}

	return checks
}

func checkSingleRepo(
	ctx context.Context,
	slug string,
	rc config.RepoConfig,
	checkGit func(context.Context, string) error,
) DoctorCheck {
	checkName := "repo:" + slug
	if strings.TrimSpace(rc.Path) == "" {
		return DoctorCheck{
			Name:   checkName,
			Status: checkStatusOK,
			Detail: "no local checkout configured (remote-only)",
		}
	}

	expanded := config.ExpandPath(rc.Path)
	if _, err := os.Stat(expanded); err != nil {
		return DoctorCheck{
			Name:   checkName,
			Status: checkStatusError,
			Detail: fmt.Sprintf("path %s does not exist: %v", expanded, err),
		}
	}

	if err := checkGit(ctx, expanded); err != nil {
		return DoctorCheck{
			Name:   checkName,
			Status: checkStatusError,
			Detail: err.Error(),
		}
	}

	return DoctorCheck{
		Name:   checkName,
		Status: checkStatusOK,
		Detail: expanded,
	}
}

func checkService(
	ctx context.Context,
	inspect func(context.Context) (ServiceProbe, error),
) DoctorCheck {
	probe, err := inspect(ctx)
	if err != nil {
		return DoctorCheck{
			Name:   checkNameService,
			Status: checkStatusWarn,
			Detail: err.Error(),
		}
	}

	if !probe.Installed {
		return DoctorCheck{
			Name:   checkNameService,
			Status: checkStatusWarn,
			Detail: "not installed (run `gh-dispatch service install` for background polling)",
		}
	}

	detail := probe.Path
	if probe.Detail != "" {
		detail = fmt.Sprintf("%s (%s)", probe.Path, probe.Detail)
	}

	return DoctorCheck{
		Name:   checkNameService,
		Status: checkStatusOK,
		Detail: detail,
	}
}
