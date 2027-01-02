package engine_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

type fakePoller struct {
	events       []github.Event
	workflowRuns []github.Event
}

func (f *fakePoller) PollRepoEvents(_ context.Context, _, _ string) (github.PollResult, error) {
	return github.PollResult{Events: f.events, ETag: `"e1"`}, nil
}

func (f *fakePoller) PollWorkflowRuns(_ context.Context, _, _ string) (github.PollResult, error) {
	return github.PollResult{Events: f.workflowRuns, ETag: `"w1"`}, nil
}

type fakeRunner struct {
	requests []harness.Request
}

func (r *fakeRunner) Run(_ context.Context, req harness.Request) (harness.Result, error) {
	r.requests = append(r.requests, req)

	return harness.Result{SessionID: "sess-123", ResumeCmd: "t3 thread show sess-123"}, nil
}

func TestMatcherAllEventsAndFilters(t *testing.T) {
	t.Parallel()

	rule := config.RuleConfig{
		Name:    "pr",
		Repos:   []string{"acme/api"},
		Events:  []string{"pull_request.*"},
		Harness: "t3-default",
		Filters: config.FilterConfig{
			IgnoreDrafts:   true,
			IgnoreBots:     true,
			AuthorsExclude: []string{"spammer"},
		},
	}

	ev := github.Event{
		Repo:     "acme/api",
		Category: "pull_request",
		Action:   "opened",
		Type:     "pull_request.opened",
		Author:   "alice",
	}
	if !engine.MatchRule(rule, ev) {
		t.Fatal("expected wildcard pull_request.* to match")
	}

	ev.IsDraft = true
	if engine.MatchRule(rule, ev) {
		t.Fatal("expected draft PR to be filtered out")
	}

	ev.IsDraft = false
	ev.IsBot = true

	if engine.MatchRule(rule, ev) {
		t.Fatal("expected bot event to be filtered out")
	}
}

func TestEngineStartupSkipAndDispatch(t *testing.T) {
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
	cfg.Runtime.Notify = new(false)
	cfg.Rules = []config.RuleConfig{
		{
			Name:       "review",
			Repos:      []string{"acme/api"},
			Events:     []string{"pull_request.opened"},
			Harness:    "t3-default",
			PromptFile: "prompts/pr-review.md",
		},
	}

	poller := &fakePoller{
		events: []github.Event{
			{
				ID:        "evt:old",
				Repo:      "acme/api",
				Category:  "pull_request",
				Action:    "opened",
				Type:      "pull_request.opened",
				Number:    1,
				Author:    "alice",
				CreatedAt: time.Now().Add(-5 * time.Minute),
			},
		},
	}

	store, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{}
	eng := engine.New(cfgDir, cfg, poller, store, runner, nil)

	recs, err := eng.PollOnce(t.Context(), false, true)
	if err != nil {
		t.Fatalf("first poll failed: %v", err)
	}

	if len(recs) != 0 || len(runner.requests) != 0 {
		t.Fatalf("expected 0 dispatches on baseline, got %d", len(runner.requests))
	}

	poller.events = append(poller.events, github.Event{
		ID:        "evt:new",
		Repo:      "acme/api",
		Category:  "pull_request",
		Action:    "opened",
		Type:      "pull_request.opened",
		Number:    2,
		Author:    "bob",
		URL:       "https://github.com/acme/api/pull/2",
		CreatedAt: time.Now(),
	})

	recs, err = eng.PollOnce(t.Context(), false, true)
	if err != nil {
		t.Fatalf("second poll failed: %v", err)
	}

	if len(recs) != 1 || len(runner.requests) != 1 {
		t.Fatalf("expected 1 dispatch, got recs=%d reqs=%d", len(recs), len(runner.requests))
	}

	if recs[0].SessionID != "sess-123" {
		t.Fatalf("expected session ID recorded, got %+v", recs[0])
	}
}

type inspectRunningRunner struct {
	store          *state.Store
	sawRunning     bool
	returnedOutput string
}

func (r *inspectRunningRunner) Run(_ context.Context, _ harness.Request) (harness.Result, error) {
	runs := r.store.RecentRuns(1)
	if len(runs) == 1 && runs[0].Status == "running" {
		r.sawRunning = true
	}

	return harness.Result{
		SessionID: "sess-live",
		ResumeCmd: "codex resume sess-live",
		Output:    r.returnedOutput,
	}, nil
}

func TestEngineDedupeCooldownRunningStateAndLogs(t *testing.T) {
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
	cfg.Runtime.Notify = new(false)
	cfg.Rules = []config.RuleConfig{
		{
			Name:        "review",
			Repos:       []string{"acme/api"},
			Events:      []string{"pull_request.*"},
			Harness:     "t3-default",
			PromptFile:  "prompts/pr-review.md",
			DedupeBySHA: true,
			Cooldown:    config.Duration{Duration: 10 * time.Minute},
		},
	}

	store, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	runner := &inspectRunningRunner{store: store, returnedOutput: "agent log body"}
	eng := engine.New(cfgDir, cfg, &fakePoller{}, store, runner, nil)

	ev1 := github.Event{
		ID:       "evt:1",
		Repo:     "acme/api",
		Category: "pull_request",
		Action:   "opened",
		Type:     "pull_request.opened",
		Number:   9,
		HeadSHA:  "sha-aaa",
	}

	recs := eng.DispatchEvent(t.Context(), ev1, false)
	if len(recs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(recs))
	}

	if !runner.sawRunning {
		t.Fatal("expected run to be recorded with status=running while executing")
	}

	if recs[0].LogPath == "" {
		t.Fatal("expected log path to be persisted")
	}

	rawLog, readErr := os.ReadFile(recs[0].LogPath)
	if readErr != nil || !strings.Contains(string(rawLog), "agent log body") {
		t.Fatalf("unexpected saved log: %q err=%v", string(rawLog), readErr)
	}

	// Same SHA should be skipped by dedupe_by_sha.
	evSameSHA := ev1
	evSameSHA.ID = "evt:2"
	evSameSHA.Type = "pull_request.ready_for_review"

	if skipped := eng.DispatchEvent(t.Context(), evSameSHA, false); len(skipped) != 0 {
		t.Fatalf("expected duplicate SHA to be skipped, got %d runs", len(skipped))
	}

	// New SHA within cooldown window should still be skipped by cooldown.
	evNewSHA := ev1
	evNewSHA.ID = "evt:3"
	evNewSHA.HeadSHA = "sha-bbb"

	if skipped := eng.DispatchEvent(t.Context(), evNewSHA, false); len(skipped) != 0 {
		t.Fatalf("expected cooldown to skip rapid re-run, got %d runs", len(skipped))
	}
}

func TestEngineWatchReconcilesStaleRunningRecords(t *testing.T) {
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
	cfg.Runtime.Notify = new(false)
	cfg.Rules = []config.RuleConfig{
		{
			Name:        "review",
			Repos:       []string{"acme/api"},
			Events:      []string{"pull_request.*"},
			Harness:     "t3-default",
			PromptFile:  "prompts/pr-review.md",
			DedupeBySHA: true,
			Cooldown:    config.Duration{Duration: 10 * time.Minute},
		},
	}

	store, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	store.UpsertRun(state.RunRecord{
		ID:          "run-crashed",
		Rule:        "review",
		Repo:        "acme/api",
		EventNumber: 15,
		HeadSHA:     "sha-15",
		Status:      "running",
		StartedAt:   time.Now(),
	})

	if saveErr := store.Save(); saveErr != nil {
		t.Fatal(saveErr)
	}

	runner := &inspectRunningRunner{store: store, returnedOutput: "recovered"}
	eng := engine.New(cfgDir, cfg, &fakePoller{}, store, runner, nil)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Dry-run watch must not mutate or reconcile active running records.
	if watchErr := eng.Watch(ctx, true); watchErr != nil {
		t.Fatalf("dry-run Watch failed: %v", watchErr)
	}

	if !store.HasRunForSHA("review", "acme/api", 15, "sha-15") {
		t.Fatal("dry-run Watch should not reconcile running records")
	}

	if watchErr := eng.Watch(ctx, false); watchErr != nil {
		t.Fatalf("Watch failed: %v", watchErr)
	}

	ev := github.Event{
		ID:       "evt:15",
		Repo:     "acme/api",
		Category: "pull_request",
		Action:   "opened",
		Type:     "pull_request.opened",
		Number:   15,
		HeadSHA:  "sha-15",
	}

	recs := eng.DispatchEvent(t.Context(), ev, false)
	if len(recs) != 1 || recs[0].Status != "ok" {
		t.Fatalf("expected event to dispatch after stale running reconciliation, got %+v", recs)
	}
}
