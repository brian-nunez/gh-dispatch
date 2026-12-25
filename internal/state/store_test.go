package state_test

import (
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
