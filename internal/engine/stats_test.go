package engine_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

func TestBuildAndRenderStats(t *testing.T) {
	t.Parallel()

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	st.UpsertRun(state.RunRecord{
		ID:           "r1",
		Rule:         "pr-review",
		Repo:         "acme/api",
		EventType:    "pull_request.opened",
		Harness:      "claude-review",
		Status:       "ok",
		DurationMs:   10000,
		InputTokens:  2000,
		OutputTokens: 500,
		TotalTokens:  2500,
		CostUSD:      0.05,
		Verdict:      "APPROVE",
		Warnings:     1,
		StartedAt:    now.Add(-30 * time.Minute),
	})
	st.UpsertRun(state.RunRecord{
		ID:           "r2",
		Rule:         "pr-review",
		Repo:         "acme/api",
		EventType:    "pull_request.synchronize",
		Harness:      "claude-review",
		Status:       "ok",
		DurationMs:   20000,
		InputTokens:  3000,
		OutputTokens: 1000,
		TotalTokens:  4000,
		CostUSD:      0.10,
		Verdict:      "REQUEST_CHANGES",
		Blockers:     2,
		StartedAt:    now.Add(-15 * time.Minute),
	})
	st.UpsertRun(state.RunRecord{
		ID:         "r3",
		Rule:       "ci-triage",
		Repo:       "acme/api",
		EventType:  "workflow_run.completed",
		Harness:    "codex-default",
		Status:     "error",
		DurationMs: 5000,
		StartedAt:  now.Add(-10 * time.Minute),
	})
	st.UpsertRun(state.RunRecord{
		ID:         "r4-dry",
		Rule:       "pr-review",
		Repo:       "acme/api",
		EventType:  "pull_request.opened",
		Harness:    "claude-review",
		Status:     "dry_run",
		DurationMs: 10,
		StartedAt:  now.Add(-5 * time.Minute),
	})

	report := engine.BuildStats(st, engine.StatsOptions{Now: now})
	if report.Overall.TotalRuns != 3 || report.Overall.Succeeded != 2 ||
		report.Overall.Failed != 1 {
		t.Fatalf("unexpected overall totals: %+v", report.Overall)
	}

	if report.Overall.TotalTokens != 6500 || report.Overall.TotalBlockers != 2 ||
		report.Overall.TotalWarnings != 1 {
		t.Fatalf("unexpected tokens/findings: %+v", report.Overall)
	}

	if len(report.ByHarness) != 2 || report.ByHarness[0].Name != "claude-review" {
		t.Fatalf("unexpected harness breakdown: %+v", report.ByHarness)
	}

	filtered := engine.BuildStats(st, engine.StatsOptions{
		Now:     now,
		Harness: "codex-default",
	})
	if filtered.Overall.TotalRuns != 1 || filtered.Overall.ErrorRatePct != 100 {
		t.Fatalf("unexpected filtered stats: %+v", filtered.Overall)
	}

	// Zero StartedAt should be excluded when --since is set.
	st.UpsertRun(state.RunRecord{
		ID:      "r5-zero-time",
		Rule:    "pr-review",
		Repo:    "acme/api",
		Harness: "claude-review",
		Status:  "ok",
	})

	windowed := engine.BuildStats(st, engine.StatsOptions{
		Now:   now,
		Since: time.Hour,
	})
	if windowed.Overall.TotalRuns != 3 {
		t.Fatalf(
			"expected zero-timestamp run excluded from --since, got %d",
			windowed.Overall.TotalRuns,
		)
	}

	var buf bytes.Buffer
	engine.RenderStats(&buf, report)

	out := buf.String()
	for _, want := range []string{"gh-dispatch stats", "claude-review", "codex-default", "6.5k", "$0.1500", "APPROVE=1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected stats output to contain %q, got:\n%s", want, out)
		}
	}
}

func TestRenderStatsEmptyRunsWithT3Usage(t *testing.T) {
	t.Parallel()

	emptyReport := engine.StatsReport{
		Window: "all",
		T3Usage: &harness.T3UsageSummary{
			SinceDay:        "2027-01-02",
			UntilDay:        "2027-01-02",
			TotalTokens:     2500,
			CachedTokens:    1000,
			OutputTokens:    200,
			ReasoningTokens: 50,
			CostUSD:         1.50,
			CacheSavingsUSD: 3.00,
			Buckets: []harness.T3UsageBucket{
				{
					Day:                 "2027-01-02",
					Provider:            "antigravity",
					Model:               "gemini-4-neon",
					UncachedInputTokens: 1250,
					CachedInputTokens:   1000,
					OutputTokens:        200,
					ReasoningTokens:     50,
					TotalTokens:         2500,
					CostUSD:             1.50,
					Sessions:            2,
				},
			},
		},
	}

	var emptyBuf bytes.Buffer
	engine.RenderStats(&emptyBuf, emptyReport)

	emptyOut := emptyBuf.String()
	for _, want := range []string{"No matching runs recorded.", "T3 Code Local Usage", "out: 250", "gemini-4-neon"} {
		if !strings.Contains(emptyOut, want) {
			t.Fatalf("expected empty stats with T3Usage to contain %q, got:\n%s", want, emptyOut)
		}
	}
}
