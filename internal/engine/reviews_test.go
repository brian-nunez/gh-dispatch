package engine_test

import (
	"context"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

type fakePRFetcher struct {
	statuses map[string]github.PullRequestStatus
}

func (f *fakePRFetcher) FetchPullRequestStatus(
	_ context.Context,
	repo string,
	number int,
) (github.PullRequestStatus, error) {
	return f.statuses[state.PRKey(repo, number)], nil
}

func TestCollectReviewsAcknowledgeOnceSemantics(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	fiveDaysAgo := time.Now().Add(-5 * 24 * time.Hour)

	st.RecordRun(state.RunRecord{
		ID:          "r1",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventType:   "pull_request.opened",
		EventNumber: 1,
		EventURL:    "https://github.com/acme/api/pull/1",
		HeadSHA:     "sha-old",
		Harness:     "t3-default",
		Status:      "ok",
		StartedAt:   fiveDaysAgo,
	})
	st.RecordRun(state.RunRecord{
		ID:          "r2",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventType:   "pull_request.opened",
		EventNumber: 2,
		EventURL:    "https://github.com/acme/api/pull/2",
		HeadSHA:     "sha-2",
		Harness:     "t3-default",
		Status:      "ok",
		StartedAt:   fiveDaysAgo,
	})
	st.RecordRun(state.RunRecord{
		ID:          "r3",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventType:   "pull_request.opened",
		EventNumber: 3,
		EventURL:    "https://github.com/acme/api/pull/3",
		HeadSHA:     "sha-3",
		Harness:     "t3-default",
		Status:      "ok",
		StartedAt:   fiveDaysAgo,
	})

	fetcher := &fakePRFetcher{
		statuses: map[string]github.PullRequestStatus{
			"acme/api#1": {Repo: "acme/api", Number: 1, State: "open", HeadSHA: "sha-new"},
			"acme/api#2": {Repo: "acme/api", Number: 2, State: "merged", HeadSHA: "sha-2"},
			"acme/api#3": {Repo: "acme/api", Number: 3, State: "closed", HeadSHA: "sha-3"},
		},
	}

	// First call: reports open PR #1 (stale!) AND reports merged PR #2 + closed PR #3 once.
	first, err := engine.CollectReviews(t.Context(), st, fetcher, engine.ReviewOptions{})
	if err != nil {
		t.Fatalf("first CollectReviews failed: %v", err)
	}

	if len(first.Open) != 1 || first.Open[0].Number != 1 || !first.Open[0].Stale {
		t.Fatalf("expected 1 stale open PR (#1), got %+v", first.Open)
	}

	if len(first.Completed) != 2 {
		t.Fatalf("expected 2 newly completed PRs (#2 merged, #3 closed), got %+v", first.Completed)
	}

	// Second call: PR #1 still open, PR #2 and PR #3 acknowledged and omitted!
	second, err := engine.CollectReviews(t.Context(), st, fetcher, engine.ReviewOptions{})
	if err != nil {
		t.Fatalf("second CollectReviews failed: %v", err)
	}

	if len(second.Open) != 1 || second.Open[0].Number != 1 {
		t.Fatalf("expected PR #1 still open, got %+v", second.Open)
	}

	if len(second.Completed) != 0 {
		t.Fatalf("expected 0 completed PRs after acknowledgment, got %+v", second.Completed)
	}

	// --all includes previously acknowledged merged/closed PRs again.
	all, err := engine.CollectReviews(
		t.Context(),
		st,
		fetcher,
		engine.ReviewOptions{IncludeAll: true},
	)
	if err != nil {
		t.Fatalf("CollectReviews --all failed: %v", err)
	}

	if len(all.Completed) != 2 {
		t.Fatalf("expected 2 completed PRs with IncludeAll, got %+v", all.Completed)
	}
}
