package engine_test

import (
	"context"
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
