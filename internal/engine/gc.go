package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/state"
	"github.com/brian-nunez/gh-dispatch/internal/worktree"
)

const (
	defaultMaxLogAge        = 7 * 24 * time.Hour
	defaultStaleRunningAge  = 2 * time.Hour
	tempFileGraceWindow     = time.Minute
	defaultMaxServiceLogLen = 5 << 20
	serviceLogKeepBytes     = 64 << 10
	gcFilePerm              = 0o600
)

// GCOptions configures garbage collection thresholds and dry-run behavior.
type GCOptions struct {
	DryRun             bool
	Force              bool
	MaxLogAge          time.Duration
	StaleRunningAge    time.Duration
	MaxServiceLogBytes int64
	Now                time.Time
	PruneGitWorktrees  func(ctx context.Context, repoDir string) error
}

// DefaultGCOptions returns safe defaults for automatic and manual garbage collection.
func DefaultGCOptions() GCOptions {
	return GCOptions{
		DryRun:             false,
		Force:              false,
		MaxLogAge:          defaultMaxLogAge,
		StaleRunningAge:    defaultStaleRunningAge,
		MaxServiceLogBytes: defaultMaxServiceLogLen,
		Now:                time.Time{},
		PruneGitWorktrees:  nil,
	}
}

// GCReport summarizes everything removed, truncated, pruned, or reconciled during garbage collection.
type GCReport struct {
	DryRun               bool     `json:"dry_run"`
	WorktreesRemoved     int      `json:"worktrees_removed"`
	GitReposPruned       int      `json:"git_repos_pruned"`
	LogsRemoved          int      `json:"logs_removed"`
	TempFilesRemoved     int      `json:"temp_files_removed"`
	ServiceLogsTruncated int      `json:"service_logs_truncated"`
	StaleRunsReconciled  int      `json:"stale_runs_reconciled"`
	StaleStatePruned     int      `json:"stale_state_pruned"`
	ReclaimedBytes       int64    `json:"reclaimed_bytes"`
	Warnings             []string `json:"warnings,omitempty"`
}

// TotalCleaned returns the total count of cleaned or reconciled items across all categories.
func (r GCReport) TotalCleaned() int {
	return r.WorktreesRemoved +
		r.GitReposPruned +
		r.LogsRemoved +
		r.TempFilesRemoved +
		r.ServiceLogsTruncated +
		r.StaleRunsReconciled +
		r.StaleStatePruned
}

// RunGC cleans orphaned worktrees, git worktree metadata, stale/orphaned run logs,
// leftover temp files, oversized service logs, stale running records, and unreferenced repo state.
func RunGC(
	ctx context.Context,
	configDir string,
	cfg *config.Config,
	store *state.Store,
	opts GCOptions,
) (GCReport, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	pruneFn := opts.PruneGitWorktrees
	if pruneFn == nil {
		pruneFn = worktree.Prune
	}

	report := GCReport{
		DryRun:               opts.DryRun,
		WorktreesRemoved:     0,
		GitReposPruned:       0,
		LogsRemoved:          0,
		TempFilesRemoved:     0,
		ServiceLogsTruncated: 0,
		StaleRunsReconciled:  0,
		StaleStatePruned:     0,
		ReclaimedBytes:       0,
		Warnings:             nil,
	}

	stateDir := cfg.EffectiveStateDir()

	gcReconcileState(cfg, store, opts, now, &report)
	gcWorktrees(stateDir, store, opts, now, &report)
	gcGitRepos(ctx, cfg, opts.DryRun, pruneFn, &report)
	gcRunLogs(stateDir, store, opts, now, &report)
	gcTempFiles(stateDir, configDir, opts.DryRun, now, &report)
	gcServiceLogs(stateDir, opts, &report)

	if !opts.DryRun && store != nil {
		clearedLogs := store.ClearMissingLogPaths()
		if report.StaleRunsReconciled > 0 || report.StaleStatePruned > 0 || clearedLogs > 0 {
			if err := store.Save(); err != nil {
				return report, fmt.Errorf("save state after gc: %w", err)
			}
		}
	}

	return report, nil
}

func gcReconcileState(
	cfg *config.Config,
	store *state.Store,
	opts GCOptions,
	now time.Time,
	report *GCReport,
) {
	if store == nil {
		return
	}

	activeRepos := collectActiveRepos(cfg)

	if opts.DryRun {
		report.StaleRunsReconciled = countStaleRunning(store, opts.StaleRunningAge, now)
		report.StaleStatePruned = store.CountStaleRepos(activeRepos)

		return
	}

	report.StaleRunsReconciled = store.ReconcileStaleRunningOlderThan(opts.StaleRunningAge, now)
	report.StaleStatePruned = store.PruneStaleRepos(activeRepos)
}

func countStaleRunning(store *state.Store, maxAge time.Duration, now time.Time) int {
	if maxAge <= 0 {
		return 0
	}

	count := 0

	for _, r := range store.RecentRuns(0) {
		if r.Status == statusRunning && !r.StartedAt.IsZero() && now.Sub(r.StartedAt) >= maxAge {
			count++
		}
	}

	return count
}

func collectActiveRepos(cfg *config.Config) map[string]bool {
	active := map[string]bool{}
	for repo := range cfg.Repos {
		active[repo] = true
	}

	for _, rule := range cfg.Rules {
		for _, repo := range rule.Repos {
			if repo != "*" {
				active[repo] = true
			}
		}
	}

	return active
}

func gcWorktrees(
	stateDir string,
	store *state.Store,
	opts GCOptions,
	now time.Time,
	report *GCReport,
) {
	wtRoot := filepath.Join(stateDir, "worktrees")

	entries, err := os.ReadDir(wtRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			report.Warnings = append(report.Warnings, fmt.Sprintf("read worktrees dir: %v", err))
		}

		return
	}

	activeDirs := activeWorkDirsForGC(store, opts, now)

	for _, entry := range entries {
		fullPath := filepath.Join(wtRoot, entry.Name())
		if activeDirs[fullPath] {
			continue
		}

		size := dirSize(fullPath)
		if !opts.DryRun {
			if rmErr := os.RemoveAll(fullPath); rmErr != nil {
				report.Warnings = append(
					report.Warnings,
					fmt.Sprintf("remove worktree %s: %v", fullPath, rmErr),
				)

				continue
			}
		}

		report.WorktreesRemoved++
		report.ReclaimedBytes += size
	}
}

func activeWorkDirsForGC(store *state.Store, opts GCOptions, now time.Time) map[string]bool {
	if opts.Force || store == nil {
		return map[string]bool{}
	}

	if !opts.DryRun || opts.StaleRunningAge <= 0 {
		return store.ActiveWorkDirs()
	}

	active := map[string]bool{}

	for _, r := range store.RecentRuns(0) {
		if r.Status != statusRunning || r.WorkDir == "" {
			continue
		}

		if !r.StartedAt.IsZero() && now.Sub(r.StartedAt) >= opts.StaleRunningAge {
			continue
		}

		active[r.WorkDir] = true
	}

	return active
}

func gcGitRepos(
	ctx context.Context,
	cfg *config.Config,
	dryRun bool,
	pruneFn func(context.Context, string) error,
	report *GCReport,
) {
	slugs := make([]string, 0, len(cfg.Repos))
	for slug := range cfg.Repos {
		slugs = append(slugs, slug)
	}

	sort.Strings(slugs)

	for _, slug := range slugs {
		rawPath := strings.TrimSpace(cfg.Repos[slug].Path)
		if rawPath == "" {
			continue
		}

		repoDir := config.ExpandPath(rawPath)
		if _, err := os.Stat(repoDir); err != nil {
			continue
		}

		if dryRun {
			report.GitReposPruned++

			continue
		}

		if err := pruneFn(ctx, repoDir); err != nil {
			report.Warnings = append(
				report.Warnings,
				fmt.Sprintf("prune git worktrees in %s: %v", repoDir, err),
			)

			continue
		}

		report.GitReposPruned++
	}
}

func gcRunLogs(
	stateDir string,
	store *state.Store,
	opts GCOptions,
	now time.Time,
	report *GCReport,
) {
	logsDir := filepath.Join(stateDir, "logs")

	entries, err := os.ReadDir(logsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			report.Warnings = append(report.Warnings, fmt.Sprintf("read logs dir: %v", err))
		}

		return
	}

	referenced := map[string]bool{}
	if store != nil {
		referenced = store.ReferencedLogFiles()
	}

	for _, entry := range entries {
		gcSingleLog(logsDir, entry, referenced, opts, now, report)
	}
}

func gcSingleLog(
	logsDir string,
	entry fs.DirEntry,
	referenced map[string]bool,
	opts GCOptions,
	now time.Time,
	report *GCReport,
) {
	if entry.IsDir() {
		return
	}

	info, infoErr := entry.Info()
	if infoErr != nil {
		return
	}

	orphaned := !referenced[entry.Name()]
	expired := opts.MaxLogAge > 0 && now.Sub(info.ModTime()) >= opts.MaxLogAge

	if !orphaned && !expired {
		return
	}

	fullPath := filepath.Join(logsDir, entry.Name())
	if !opts.DryRun {
		if rmErr := os.Remove(fullPath); rmErr != nil {
			report.Warnings = append(
				report.Warnings,
				fmt.Sprintf("remove log %s: %v", fullPath, rmErr),
			)

			return
		}
	}

	report.LogsRemoved++
	report.ReclaimedBytes += info.Size()
}

func gcTempFiles(stateDir, configDir string, dryRun bool, now time.Time, report *GCReport) {
	gcTempFilesInDir(stateDir, dryRun, now, report)

	if configDir != "" && configDir != stateDir {
		gcTempFilesInDir(configDir, dryRun, now, report)
	}
}

func gcTempFilesInDir(dir string, dryRun bool, now time.Time, report *GCReport) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}

		info, infoErr := entry.Info()
		if infoErr != nil || now.Sub(info.ModTime()) < tempFileGraceWindow {
			continue
		}

		fullPath := filepath.Join(dir, entry.Name())
		if !dryRun {
			if rmErr := os.Remove(fullPath); rmErr != nil {
				report.Warnings = append(
					report.Warnings,
					fmt.Sprintf("remove temp file %s: %v", fullPath, rmErr),
				)

				continue
			}
		}

		report.TempFilesRemoved++
		report.ReclaimedBytes += info.Size()
	}
}

func gcServiceLogs(stateDir string, opts GCOptions, report *GCReport) {
	if opts.MaxServiceLogBytes <= 0 {
		return
	}

	for _, name := range []string{"gh-dispatch.out.log", "gh-dispatch.err.log"} {
		fullPath := filepath.Join(stateDir, name)

		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() || info.Size() <= opts.MaxServiceLogBytes {
			continue
		}

		reclaimed := max(0, info.Size()-serviceLogKeepBytes)

		if !opts.DryRun {
			if truncErr := truncateLogTail(stateDir, name, serviceLogKeepBytes); truncErr != nil {
				report.Warnings = append(
					report.Warnings,
					fmt.Sprintf("truncate %s: %v", fullPath, truncErr),
				)

				continue
			}
		}

		report.ServiceLogsTruncated++
		report.ReclaimedBytes += reclaimed
	}
}

func truncateLogTail(dir, name string, keepBytes int64) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open root %s: %w", dir, err)
	}

	defer func() { _ = root.Close() }()

	tail, err := readFileTail(root, name, keepBytes)
	if err != nil {
		return err
	}

	tmpName := name + ".gc-trim"
	if wrErr := root.WriteFile(tmpName, tail, gcFilePerm); wrErr != nil {
		return fmt.Errorf("write trimmed %s: %w", tmpName, wrErr)
	}

	if rnErr := root.Rename(tmpName, name); rnErr != nil {
		return errors.Join(fmt.Errorf("replace trimmed %s: %w", name, rnErr), root.Remove(tmpName))
	}

	return nil
}

func readFileTail(root *os.Root, name string, keepBytes int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", name, err)
	}

	if info.Size() > keepBytes {
		if _, seekErr := f.Seek(info.Size()-keepBytes, io.SeekStart); seekErr != nil {
			return nil, fmt.Errorf("seek %s: %w", name, seekErr)
		}
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read tail %s: %w", name, err)
	}

	return data, nil
}

func dirSize(root string) int64 {
	var total int64

	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if d.IsDir() {
			return nil
		}

		if info, infoErr := d.Info(); infoErr == nil {
			total += info.Size()
		}

		return nil
	})
	if err != nil {
		return total
	}

	return total
}
