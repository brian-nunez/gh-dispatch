package state_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/state"
)

func TestStoreETagAndSeenPersistence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	st, err := state.Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	st.SetETag("events:acme/api", `"abc"`)
	st.MarkInitialized("acme/api")
	st.MarkSeen("acme/api", "evt:1")

	if saveErr := st.Save(); saveErr != nil {
		t.Fatalf("Save failed: %v", saveErr)
	}

	reloaded, err := state.Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}

	if reloaded.ETag("events:acme/api") != `"abc"` {
		t.Fatal("ETag not persisted")
	}

	if !reloaded.IsInitialized("acme/api") || !reloaded.HasSeen("acme/api", "evt:1") {
		t.Fatal("seen/initialized state not persisted")
	}
}

func TestStoreRunHistoryPersistence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	st, err := state.Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	st.RecordRun(state.RunRecord{
		ID:        "run-1",
		Rule:      "pr-review",
		Repo:      "acme/api",
		EventID:   "evt:1",
		EventType: "pull_request.opened",
		Harness:   "t3-default",
		Status:    "ok",
		StartedAt: time.Now(),
	})

	if saveErr := st.Save(); saveErr != nil {
		t.Fatalf("Save failed: %v", saveErr)
	}

	reloaded, err := state.Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}

	runs := reloaded.RecentRuns(10)
	if len(runs) != 1 || runs[0].Rule != "pr-review" {
		t.Fatalf("unexpected runs: %+v", runs)
	}
}

func TestStoreUpsertAndDedupe(t *testing.T) {
	t.Parallel()

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	now := time.Now()
	st.UpsertRun(state.RunRecord{
		ID:          "run-1",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventNumber: 12,
		HeadSHA:     "deadbeef",
		Status:      "running",
		StartedAt:   now,
	})

	if !st.HasRunForSHA("pr-review", "acme/api", 12, "deadbeef") {
		t.Fatal("expected running record to satisfy HasRunForSHA")
	}

	st.UpsertRun(state.RunRecord{
		ID:          "run-1",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventNumber: 12,
		HeadSHA:     "deadbeef",
		Status:      "ok",
		StartedAt:   now,
	})

	if got := st.RecentRuns(10); len(got) != 1 || got[0].Status != "ok" {
		t.Fatalf("expected upsert to replace in place, got %+v", got)
	}

	if last, ok := st.LastRunForTarget("pr-review", "acme/api", 12); !ok || last.ID != "run-1" {
		t.Fatalf("unexpected LastRunForTarget: ok=%v rec=%+v", ok, last)
	}
}

func TestStoreLogsAndFindRun(t *testing.T) {
	t.Parallel()

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	logPath, err := st.WriteRunLog("run-1", "review output line")
	if err != nil {
		t.Fatalf("WriteRunLog failed: %v", err)
	}

	st.UpsertRun(state.RunRecord{
		ID:        "run-1",
		Rule:      "pr-review",
		Repo:      "acme/api",
		Status:    "ok",
		LogPath:   logPath,
		StartedAt: time.Now(),
	})

	found, ok := st.FindRun("")
	if !ok || found.ID != "run-1" || found.LogPath != logPath {
		t.Fatalf("unexpected FindRun latest: ok=%v rec=%+v", ok, found)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(raw), "review output line") {
		t.Fatalf("unexpected log contents: %q err=%v", string(raw), err)
	}
}

func TestStoreReconcileStaleRunning(t *testing.T) {
	t.Parallel()

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	now := time.Now()
	st.UpsertRun(state.RunRecord{
		ID:          "run-stale",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventNumber: 7,
		HeadSHA:     "abc123",
		Status:      "running",
		StartedAt:   now,
	})
	st.UpsertRun(state.RunRecord{
		ID:          "run-ok",
		Rule:        "pr-review",
		Repo:        "acme/api",
		EventNumber: 8,
		HeadSHA:     "def456",
		Status:      "ok",
		StartedAt:   now,
	})

	n := st.ReconcileStaleRunning("interrupted")
	if n != 1 {
		t.Fatalf("expected 1 reconciled record, got %d", n)
	}

	if st.HasRunForSHA("pr-review", "acme/api", 7, "abc123") {
		t.Fatal("reconciled stale run should no longer satisfy HasRunForSHA")
	}

	if _, ok := st.LastRunForTarget("pr-review", "acme/api", 7); ok {
		t.Fatal("reconciled stale run should no longer satisfy LastRunForTarget")
	}

	rec, ok := st.FindRun("run-stale")
	if !ok || rec.Status != "error" || rec.Error != "interrupted" {
		t.Fatalf("unexpected reconciled record: ok=%v rec=%+v", ok, rec)
	}

	if !st.HasRunForSHA("pr-review", "acme/api", 8, "def456") {
		t.Fatal("completed ok run should remain unaffected")
	}
}
