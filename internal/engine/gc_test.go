package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

type gcFixture struct {
	cfgDir    string
	stateDir  string
	cfg       *config.Config
	store     *state.Store
	now       time.Time
	wtActive  string
	wtOrphan  string
	keptLog   string
	orphanLog string
	tmpFile   string
	freshTmp  string
}

func seedGCFixture(t *testing.T) gcFixture {
	t.Helper()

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

	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	wtActive := filepath.Join(stateDir, "worktrees", "active-wt")
	wtOrphan := filepath.Join(stateDir, "worktrees", "orphan-wt")

	seedDirWithFile(t, wtActive)
	seedDirWithFile(t, wtOrphan)

	keptLog := mustWriteLog(t, st, "run-keep", "fresh log")
	orphanLog := mustWriteLog(t, st, "run-orphan", "orphan log")
	expiredLog := mustWriteLog(t, st, "run-old", "old log")

	oldTime := now.Add(-10 * 24 * time.Hour)
	if chErr := os.Chtimes(expiredLog, oldTime, oldTime); chErr != nil {
		t.Fatal(chErr)
	}

	seedGCRunsAndState(st, now, oldTime, wtActive, keptLog, expiredLog)

	tmpFile := filepath.Join(stateDir, "state.json.tmp")
	mustWriteFile(t, tmpFile, []byte("partial"))

	staleTmpTime := now.Add(-2 * time.Minute)
	if chErr := os.Chtimes(tmpFile, staleTmpTime, staleTmpTime); chErr != nil {
		t.Fatal(chErr)
	}

	freshTmp := filepath.Join(stateDir, "in-flight.tmp")
	mustWriteFile(t, freshTmp, []byte("writing"))

	svcLog := filepath.Join(stateDir, "gh-dispatch.out.log")
	mustWriteFile(t, svcLog, make([]byte, 128*1024))

	return gcFixture{
		cfgDir:    cfgDir,
		stateDir:  stateDir,
		cfg:       cfg,
		store:     st,
		now:       now,
		wtActive:  wtActive,
		wtOrphan:  wtOrphan,
		keptLog:   keptLog,
		orphanLog: orphanLog,
		tmpFile:   tmpFile,
		freshTmp:  freshTmp,
	}
}

func seedDirWithFile(t *testing.T, dir string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	mustWriteFile(t, filepath.Join(dir, "f.txt"), []byte("data"))
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()

	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustWriteLog(t *testing.T, st *state.Store, id, content string) string {
	t.Helper()

	p, err := st.WriteRunLog(id, content)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func seedGCRunsAndState(
	st *state.Store,
	now, oldTime time.Time,
	wtActive, keptLog, expiredLog string,
) {
	st.UpsertRun(state.RunRecord{
		ID:        "run-active",
		Rule:      "r",
		Repo:      "acme/api",
		Status:    "running",
		WorkDir:   wtActive,
		StartedAt: now.Add(-5 * time.Minute),
	})
	st.UpsertRun(state.RunRecord{
		ID:        "run-zombie",
		Rule:      "r",
		Repo:      "acme/api",
		Status:    "running",
		StartedAt: now.Add(-5 * time.Hour),
	})
	st.UpsertRun(state.RunRecord{
		ID:        "run-keep",
		Rule:      "r",
		Repo:      "acme/api",
		Status:    "ok",
		LogPath:   keptLog,
		StartedAt: now.Add(-10 * time.Minute),
	})
	st.UpsertRun(state.RunRecord{
		ID:        "run-old",
		Rule:      "r",
		Repo:      "acme/api",
		Status:    "ok",
		LogPath:   expiredLog,
		StartedAt: oldTime,
	})
	st.SetETag("events:acme/removed", `"etag"`)
	st.MarkSeen("acme/removed", "evt:1")
	st.MarkInitialized("acme/removed")
	st.RecordPollResult("acme/removed", true, false, now)
}

func TestRunGCCleansEverythingSafely(t *testing.T) {
	t.Parallel()

	f := seedGCFixture(t)

	opts := engine.DefaultGCOptions()
	opts.Now = f.now
	opts.MaxServiceLogBytes = 32 * 1024
	opts.PruneGitWorktrees = func(context.Context, string) error { return nil }

	dryOpts := opts
	dryOpts.DryRun = true

	dryReport, err := engine.RunGC(t.Context(), f.cfgDir, f.cfg, f.store, dryOpts)
	if err != nil {
		t.Fatalf("dry-run RunGC failed: %v", err)
	}

	if dryReport.StaleStatePruned != 4 || dryReport.StaleRunsReconciled != 1 ||
		dryReport.WorktreesRemoved != 1 {
		t.Fatalf("unexpected dry-run GC report: %+v", dryReport)
	}

	report, err := engine.RunGC(t.Context(), f.cfgDir, f.cfg, f.store, opts)
	if err != nil {
		t.Fatalf("RunGC failed: %v", err)
	}

	if report.WorktreesRemoved != 1 || report.LogsRemoved != 2 || report.TempFilesRemoved != 1 {
		t.Fatalf("unexpected file GC report: %+v", report)
	}

	if report.ServiceLogsTruncated != 1 || report.StaleRunsReconciled != 1 ||
		report.StaleStatePruned != 4 || report.GitReposPruned != 1 {
		t.Fatalf("unexpected state/repo GC report: %+v", report)
	}

	assertExists(t, f.wtActive, true)
	assertExists(t, f.wtOrphan, false)
	assertExists(t, f.keptLog, true)
	assertExists(t, f.orphanLog, false)
	assertExists(t, f.tmpFile, false)
	assertExists(t, f.freshTmp, true)
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()

	_, err := os.Stat(path)
	if want && err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}

	if !want && !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, err=%v", path, err)
	}
}
