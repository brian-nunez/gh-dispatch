package engine_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

func TestBuildAndRenderTopSnapshot(t *testing.T) {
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
	cfg.Repos["acme/api"] = config.RepoConfig{Path: "/tmp/api"}

	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	st.SetLastPoll(now.Add(-15 * time.Second))
	st.RecordPollResult("acme/api", true, false, now.Add(-15*time.Second))
	st.RecordPollResult("acme/api", true, false, now.Add(-75*time.Second))
	st.RecordPollResult("acme/api", false, false, now.Add(-135*time.Second))
	st.RecordPollResult("acme/api", false, true, now.Add(-195*time.Second))

	st.UpsertRun(state.RunRecord{
		ID:        "run-active",
		Rule:      "pr-review",
		Repo:      "acme/api",
		EventType: "pull_request.opened",
		Harness:   "codex-default",
		Status:    "running",
		StartedAt: now.Add(-45 * time.Second),
	})
	st.UpsertRun(state.RunRecord{
		ID:         "run-done",
		Rule:       "pr-review",
		Repo:       "acme/api",
		EventType:  "pull_request.opened",
		Harness:    "t3-default",
		Status:     "ok",
		StartedAt:  now.Add(-5 * time.Minute),
		DurationMs: 12000,
	})

	snap := engine.BuildTopSnapshot(cfg, st, now, 10)
	if snap.TotalPolls != 4 || snap.TotalNotModified != 2 || snap.TotalErrors != 1 {
		t.Fatalf("unexpected poll totals: %+v", snap)
	}

	if snap.HitRatePct != 50 {
		t.Fatalf("expected 50%% hit rate, got %.1f", snap.HitRatePct)
	}

	if len(snap.ActiveRuns) != 1 || len(snap.RecentRuns) != 1 {
		t.Fatalf(
			"unexpected run split: active=%d recent=%d",
			len(snap.ActiveRuns),
			len(snap.RecentRuns),
		)
	}

	var buf bytes.Buffer
	engine.RenderTop(&buf, snap)

	out := buf.String()
	for _, want := range []string{"gh-dispatch top", "50.0% (2/4)", "acme/api", "RUNNING", "run-active", "pr-review"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected top output to contain %q, got:\n%s", want, out)
		}
	}
}
