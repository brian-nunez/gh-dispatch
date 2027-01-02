package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
	"github.com/brian-nunez/gh-dispatch/internal/notify"
	"github.com/brian-nunez/gh-dispatch/internal/state"
	"github.com/brian-nunez/gh-dispatch/internal/worktree"
)

const (
	minTickInterval        = 5 * time.Second
	worktreeCleanupTimeout = 15 * time.Second
	pollJitterTolerance    = 500 * time.Millisecond
	statusError            = "error"
	statusRunning          = "running"
	categoryPullRequest    = "pull_request"
)

// ErrRuleNotFound is returned when DispatchRule is asked to run an unknown rule name.
var ErrRuleNotFound = errors.New("rule not found")

// Poller fetches repository events and workflow runs from GitHub.
type Poller interface {
	PollRepoEvents(ctx context.Context, repo, etag string) (github.PollResult, error)
	PollWorkflowRuns(ctx context.Context, repo, etag string) (github.PollResult, error)
}

// Engine coordinates polling, rule matching, worktree lifecycle, and harness dispatch.
type Engine struct {
	ConfigDir string
	Config    *config.Config
	Poller    Poller
	Store     *state.Store
	Runner    harness.Runner
	Logger    io.Writer
	Notify    func(ctx context.Context, title, body string)

	lastRepoPoll  map[string]time.Time
	configModTime time.Time
}

// New constructs an Engine with default desktop notification wiring.
func New(
	configDir string,
	cfg *config.Config,
	poller Poller,
	store *state.Store,
	runner harness.Runner,
	logger io.Writer,
) *Engine {
	if logger == nil {
		logger = io.Discard
	}

	var modTime time.Time
	if info, err := os.Stat(config.Path(configDir)); err == nil {
		modTime = info.ModTime()
	}

	return &Engine{
		ConfigDir:     configDir,
		Config:        cfg,
		Poller:        poller,
		Store:         store,
		Runner:        runner,
		Logger:        logger,
		Notify:        notify.Send,
		lastRepoPoll:  map[string]time.Time{},
		configModTime: modTime,
	}
}

// WatchedRepos returns the deduplicated sorted list of repos referenced by enabled rules.
func (e *Engine) WatchedRepos() []string {
	set := map[string]bool{}

	for _, rule := range e.Config.Rules {
		if !rule.IsEnabled() {
			continue
		}

		for _, r := range rule.Repos {
			if r == "*" {
				for configuredRepo := range e.Config.Repos {
					set[configuredRepo] = true
				}

				continue
			}

			set[r] = true
		}
	}

	repos := make([]string, 0, len(set))
	for r := range set {
		repos = append(repos, r)
	}

	sort.Strings(repos)

	return repos
}

// Watch runs the polling loop until ctx is canceled.
func (e *Engine) Watch(ctx context.Context, dryRun bool) error {
	if !dryRun {
		e.reconcileStaleRuns()
	}

	tickInterval := max(e.minPollInterval(), minTickInterval)

	e.logf(
		"gh-dispatch watching %d repo(s) (tick=%s, dry_run=%v)\n",
		len(e.WatchedRepos()),
		tickInterval,
		dryRun,
	)

	if !dryRun {
		e.runStartupGC(ctx)
	}

	if _, err := e.PollOnce(ctx, dryRun, false); err != nil {
		e.logf("poll error: %v\n", err)
	}

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			e.reloadConfigIfChanged()

			if _, err := e.PollOnce(ctx, dryRun, false); err != nil {
				e.logf("poll error: %v\n", err)
			}
		}
	}
}

func (e *Engine) reconcileStaleRuns() {
	if e.Store == nil {
		return
	}

	n := e.Store.ReconcileStaleRunning("interrupted: previous process exited before completion")
	if n == 0 {
		return
	}

	e.logf("reconciled %d stale running record(s) from previous session\n", n)

	if saveErr := e.Store.Save(); saveErr != nil {
		e.logf("warning: save reconciled state failed: %v\n", saveErr)
	}
}

func (e *Engine) reloadConfigIfChanged() {
	info, err := os.Stat(config.Path(e.ConfigDir))
	if err != nil || !info.ModTime().After(e.configModTime) {
		return
	}

	next, loadErr := config.Load(e.ConfigDir)
	if loadErr != nil {
		e.logf("[config] reload failed: %v\n", loadErr)

		return
	}

	if valErr := next.Validate(e.ConfigDir); valErr != nil {
		e.logf("[config] reload skipped (invalid config): %v\n", valErr)

		return
	}

	e.Config = next
	e.configModTime = info.ModTime()
	e.logf(
		"[config] reloaded (%d watched repo(s), %d rule(s))\n",
		len(e.WatchedRepos()),
		len(next.Rules),
	)
}

// PollOnce polls due repositories once, dispatches matching events, and persists state.
func (e *Engine) PollOnce(
	ctx context.Context,
	dryRun bool,
	forceAll bool,
) ([]state.RunRecord, error) {
	now := time.Now()
	pending := e.collectPendingEvents(ctx, now, forceAll)

	e.Store.SetLastPoll(now)

	if err := e.Store.Save(); err != nil {
		e.logf("warning: save state failed: %v\n", err)
	}

	var allRecords []state.RunRecord

	for _, ev := range pending {
		recs := e.DispatchEvent(ctx, ev, dryRun)
		allRecords = append(allRecords, recs...)
	}

	if err := e.Store.Save(); err != nil {
		return allRecords, fmt.Errorf("save state: %w", err)
	}

	return allRecords, nil
}

// DispatchEvent matches ev against all enabled rules and executes matching harnesses.
func (e *Engine) DispatchEvent(
	ctx context.Context,
	ev github.Event,
	dryRun bool,
) []state.RunRecord {
	var matched []config.RuleConfig

	now := time.Now()

	for _, rule := range e.Config.Rules {
		if !MatchRule(rule, ev) {
			continue
		}

		if reason := e.skipReason(rule, ev, now); reason != "" {
			e.logf("[%s/%s] skipped %s: %s\n", ev.Repo, rule.Name, ev.Type, reason)

			continue
		}

		matched = append(matched, rule)
	}

	if len(matched) == 0 {
		return nil
	}

	sem := make(chan struct{}, max(1, e.Config.Runtime.MaxConcurrency))

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		records = make([]state.RunRecord, 0, len(matched))
	)

	for _, rule := range matched {
		wg.Add(1)

		sem <- struct{}{}

		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			rec := e.runRule(ctx, rule, ev, dryRun)

			mu.Lock()

			records = append(records, rec)
			e.Store.RecordRun(rec)
			mu.Unlock()
		}()
	}

	wg.Wait()

	return records
}

func (e *Engine) skipReason(rule config.RuleConfig, ev github.Event, now time.Time) string {
	if e.Store == nil {
		return ""
	}

	if rule.DedupeBySHA && ev.HeadSHA != "" && ev.Number > 0 {
		if e.Store.HasRunForSHA(rule.Name, ev.Repo, ev.Number, ev.HeadSHA) {
			return fmt.Sprintf("already ran for %s#%d@%s", ev.Repo, ev.Number, ev.HeadSHA)
		}
	}

	if rule.Cooldown.Duration > 0 && ev.Number > 0 {
		if last, ok := e.Store.LastRunForTarget(rule.Name, ev.Repo, ev.Number); ok {
			elapsed := now.Sub(last.StartedAt)
			if elapsed < rule.Cooldown.Duration {
				remaining := (rule.Cooldown.Duration - elapsed).Round(time.Second)

				return fmt.Sprintf("cooldown active (%s remaining)", remaining)
			}
		}
	}

	return ""
}

// DispatchRule executes a single named rule for ev directly, bypassing event filters.
func (e *Engine) DispatchRule(
	ctx context.Context,
	ev github.Event,
	ruleName string,
	dryRun bool,
) (state.RunRecord, error) {
	for _, rule := range e.Config.Rules {
		if rule.Name == ruleName {
			rec := e.runRule(ctx, rule, ev, dryRun)
			e.Store.RecordRun(rec)

			return rec, nil
		}
	}

	return state.RunRecord{}, fmt.Errorf("%w: %q", ErrRuleNotFound, ruleName)
}

func (e *Engine) collectPendingEvents(
	ctx context.Context,
	now time.Time,
	forceAll bool,
) []github.Event {
	var pending []github.Event

	for _, repo := range e.WatchedRepos() {
		if !forceAll && !e.repoDue(repo, now) {
			continue
		}

		e.lastRepoPoll[repo] = now

		events, err := e.fetchRepoEvents(ctx, repo)
		if err != nil {
			e.logf("[%s] poll failed: %v\n", repo, err)

			continue
		}

		pending = append(pending, e.filterNewEvents(repo, events, now)...)
	}

	return pending
}

func (e *Engine) filterNewEvents(
	repo string,
	events []github.Event,
	now time.Time,
) []github.Event {
	sort.Slice(events, func(i, j int) bool {
		return events[i].CreatedAt.Before(events[j].CreatedAt)
	})

	firstSeenRepo := !e.Store.IsInitialized(repo)
	pending := make([]github.Event, 0, len(events))

	for _, ev := range events {
		if e.Store.HasSeen(repo, ev.ID) {
			continue
		}

		e.Store.MarkSeen(repo, ev.ID)

		if firstSeenRepo && e.Config.Runtime.OnStartup == "skip_existing" {
			continue
		}

		maxAge := e.Config.Runtime.MaxAge.Duration
		if maxAge > 0 && !ev.CreatedAt.IsZero() && now.Sub(ev.CreatedAt) > maxAge {
			continue
		}

		pending = append(pending, ev)
	}

	if firstSeenRepo {
		e.Store.MarkInitialized(repo)

		if e.Config.Runtime.OnStartup == "skip_existing" {
			e.logf("[%s] initialized baseline (%d existing events skipped)\n", repo, len(events))
		}
	}

	return pending
}

func (e *Engine) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(e.Logger, format, args...)
}

func newRunRecord(started time.Time, rule config.RuleConfig, ev github.Event) state.RunRecord {
	return state.RunRecord{
		ID:             fmt.Sprintf("run-%d", started.UnixNano()),
		Rule:           rule.Name,
		Repo:           ev.Repo,
		EventID:        ev.ID,
		EventType:      ev.Type,
		EventNumber:    ev.Number,
		EventURL:       ev.URL,
		HeadSHA:        ev.HeadSHA,
		Harness:        rule.Harness,
		SessionID:      "",
		ResumeCmd:      "",
		WorkDir:        "",
		LogPath:        "",
		Status:         "",
		Error:          "",
		InputTokens:    0,
		OutputTokens:   0,
		CachedTokens:   0,
		TotalTokens:    0,
		CostUSD:        0,
		Verdict:        "",
		Blockers:       0,
		Warnings:       0,
		VerdictSummary: "",
		StartedAt:      started,
		DurationMs:     0,
	}
}

func (e *Engine) runRule(
	ctx context.Context,
	rule config.RuleConfig,
	ev github.Event,
	dryRun bool,
) state.RunRecord {
	started := time.Now()
	rec := newRunRecord(started, rule, ev)

	hCfg, ok := e.Config.Harnesses[rule.Harness]
	if !ok {
		rec.Status = statusError
		rec.Error = fmt.Sprintf("unknown harness %q", rule.Harness)

		return rec
	}

	prompt, err := e.renderPrompt(rule, ev)
	if err != nil {
		rec.Status = statusError
		rec.Error = err.Error()

		return rec
	}

	workDir, cleanup := e.prepareWorkDir(ctx, rule, hCfg, ev, dryRun)
	defer cleanup()

	rec.WorkDir = workDir
	repoCfg := e.Config.Repos[ev.Repo]

	if !dryRun {
		e.markRunStarted(&rec)
		e.logf("[%s/%s] dispatching %s to %s...\n", ev.Repo, rule.Name, ev.Type, rule.Harness)
	}

	res, err := e.Runner.Run(ctx, harness.Request{
		RuleName:    rule.Name,
		HarnessName: rule.Harness,
		Harness:     hCfg,
		Event:       ev,
		Prompt:      prompt,
		WorkDir:     workDir,
		BaseBranch:  repoCfg.BaseBranch,
		DryRun:      dryRun,
	})
	rec.DurationMs = time.Since(started).Milliseconds()
	rec.SessionID = res.SessionID
	rec.ResumeCmd = res.ResumeCmd
	applyTelemetry(&rec, res)

	if !dryRun && strings.TrimSpace(res.Output) != "" && e.Store != nil {
		if logPath, logErr := e.Store.WriteRunLog(rec.ID, res.Output); logErr != nil {
			e.logf("[%s/%s] warning: write run log failed: %v\n", ev.Repo, rule.Name, logErr)
		} else {
			rec.LogPath = logPath
		}
	}

	return e.finalizeRunRecord(ctx, rec, rule, ev, res, err, dryRun)
}

func applyTelemetry(rec *state.RunRecord, res harness.Result) {
	rec.InputTokens = res.Usage.InputTokens
	rec.OutputTokens = res.Usage.OutputTokens
	rec.CachedTokens = res.Usage.CachedTokens
	rec.TotalTokens = res.Usage.TotalTokens
	rec.CostUSD = res.Usage.CostUSD
	rec.Verdict = res.Verdict.Decision
	rec.Blockers = res.Verdict.Blockers
	rec.Warnings = res.Verdict.Warnings
	rec.VerdictSummary = res.Verdict.Summary
}

func (e *Engine) markRunStarted(rec *state.RunRecord) {
	if e.Store == nil {
		return
	}

	rec.Status = statusRunning
	e.Store.UpsertRun(*rec)

	if saveErr := e.Store.Save(); saveErr != nil {
		e.logf("[%s/%s] warning: save running state failed: %v\n", rec.Repo, rec.Rule, saveErr)
	}
}

func (e *Engine) prepareWorkDir(
	ctx context.Context,
	rule config.RuleConfig,
	hCfg config.HarnessConfig,
	ev github.Event,
	dryRun bool,
) (string, func()) {
	noop := func() {}
	repoCfg := e.Config.Repos[ev.Repo]

	workDir := config.ExpandPath(repoCfg.Path)
	if workDir == "" && e.Config.Runtime.FallbackDir != "" {
		workDir = config.ExpandPath(e.Config.Runtime.FallbackDir)
	}

	if dryRun || hCfg.Type == "t3code" || !hCfg.WorktreeEnabled() || workDir == "" {
		return workDir, noop
	}

	ref := e.resolveWorktreeRef(ctx, rule, repoCfg, workDir, ev)
	slug := fmt.Sprintf("%s-%s-%d", rule.Name, ev.Category, ev.Number)

	handle, wtErr := worktree.Create(
		ctx,
		workDir,
		e.Config.EffectiveStateDir(),
		slug,
		ref,
	)
	if wtErr != nil {
		e.logf("[%s/%s] worktree skipped (%v); using %s\n", ev.Repo, rule.Name, wtErr, workDir)

		return workDir, noop
	}

	if e.Config.Runtime.KeepWorktrees {
		return handle.Path, noop
	}

	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			worktreeCleanupTimeout,
		)
		defer cancel()

		if rmErr := handle.Remove(cleanCtx); rmErr != nil {
			e.logf("[%s/%s] warning: worktree cleanup failed: %v\n", ev.Repo, rule.Name, rmErr)
		}
	}

	return handle.Path, cleanup
}

func (e *Engine) resolveWorktreeRef(
	ctx context.Context,
	rule config.RuleConfig,
	repoCfg config.RepoConfig,
	workDir string,
	ev github.Event,
) string {
	ref := repoCfg.BaseBranch
	if ev.Category == categoryPullRequest && ev.Number > 0 && repoCfg.FetchPREnabled() {
		prSHA, fetchErr := worktree.FetchPRHead(ctx, workDir, ev.Number)
		if fetchErr == nil {
			return prSHA
		}

		e.logf(
			"[%s/%s] PR #%d head fetch skipped (%v); using %s\n",
			ev.Repo,
			rule.Name,
			ev.Number,
			fetchErr,
			ref,
		)
	}

	return ref
}

func (e *Engine) finalizeRunRecord(
	ctx context.Context,
	rec state.RunRecord,
	rule config.RuleConfig,
	ev github.Event,
	res harness.Result,
	runErr error,
	dryRun bool,
) state.RunRecord {
	if runErr != nil {
		rec.Status = statusError
		rec.Error = runErr.Error()
		e.logf("[%s/%s] %s ERROR: %v\n", ev.Repo, rule.Name, rule.Harness, runErr)

		if !dryRun && e.Config.Runtime.NotifyEnabled() && e.Notify != nil {
			e.Notify(
				ctx,
				"gh-dispatch failed: "+rule.Name,
				fmt.Sprintf("%s (%s): %v", ev.Repo, ev.Type, runErr),
			)
		}

		return rec
	}

	if dryRun {
		rec.Status = "dry_run"

		e.logf(
			"[DRY-RUN] rule=%s harness=%s event=%s cmd=%s\n",
			rule.Name,
			rule.Harness,
			ev.Type,
			strings.Join(res.Command, " "),
		)

		return rec
	}

	rec.Status = "ok"
	e.logf(
		"[%s/%s] dispatched to %s (%s) resume=%q\n",
		ev.Repo,
		rule.Name,
		rule.Harness,
		ev.Type,
		rec.ResumeCmd,
	)

	if e.Config.Runtime.NotifyEnabled() && e.Notify != nil {
		body := ev.Repo + " " + ev.Type
		if rec.ResumeCmd != "" {
			body += " — " + rec.ResumeCmd
		}

		e.Notify(ctx, "gh-dispatch: "+rule.Name, body)
	}

	return rec
}

func (e *Engine) renderPrompt(rule config.RuleConfig, ev github.Event) (string, error) {
	raw, err := e.Config.ResolvePrompt(e.ConfigDir, rule)
	if err != nil {
		return "", fmt.Errorf("resolve prompt for %q: %w", rule.Name, err)
	}

	tmpl, err := template.New(rule.Name).Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse prompt template for %q: %w", rule.Name, err)
	}

	var buf bytes.Buffer
	if execErr := tmpl.Execute(&buf, ev); execErr != nil {
		return "", fmt.Errorf("render prompt template for %q: %w", rule.Name, execErr)
	}

	return buf.String(), nil
}

func (e *Engine) runStartupGC(ctx context.Context) {
	report, err := RunGC(ctx, e.ConfigDir, e.Config, e.Store, DefaultGCOptions())
	if err != nil {
		e.logf("[gc] startup cleanup warning: %v\n", err)

		return
	}

	cleaned := report.WorktreesRemoved +
		report.LogsRemoved +
		report.TempFilesRemoved +
		report.ServiceLogsTruncated +
		report.StaleRunsReconciled +
		report.StaleStatePruned
	if cleaned > 0 {
		e.logf(
			"[gc] startup cleaned %d worktree(s), %d log(s), %d temp file(s), %d stale run(s)\n",
			report.WorktreesRemoved,
			report.LogsRemoved,
			report.TempFilesRemoved,
			report.StaleRunsReconciled,
		)
	}
}

func (e *Engine) fetchRepoEvents(ctx context.Context, repo string) ([]github.Event, error) {
	var all []github.Event

	evKey := "events:" + repo

	res, err := e.Poller.PollRepoEvents(ctx, repo, e.Store.ETag(evKey))
	e.Store.RecordPollResult(repo, res.NotModified, err != nil, time.Now())

	if err != nil {
		return nil, fmt.Errorf("poll repo events for %s: %w", repo, err)
	}

	e.Store.SetETag(evKey, res.ETag)
	all = append(all, res.Events...)

	if NeedsWorkflowRuns(e.Config, repo) {
		wfKey := "workflow_runs:" + repo

		wfRes, wfErr := e.Poller.PollWorkflowRuns(ctx, repo, e.Store.ETag(wfKey))
		e.Store.RecordPollResult(repo, wfRes.NotModified, wfErr != nil, time.Now())

		if wfErr != nil {
			e.logf("[%s] workflow_runs poll failed: %v\n", repo, wfErr)
		} else {
			e.Store.SetETag(wfKey, wfRes.ETag)
			all = append(all, wfRes.Events...)
		}
	}

	return all, nil
}

func (e *Engine) repoDue(repo string, now time.Time) bool {
	last, ok := e.lastRepoPoll[repo]
	if !ok {
		return true
	}

	interval := e.Config.GitHub.PollInterval.Duration
	if rc, exists := e.Config.Repos[repo]; exists && rc.PollInterval.Duration > 0 {
		interval = rc.PollInterval.Duration
	}

	return now.Sub(last)+pollJitterTolerance >= interval
}

func (e *Engine) minPollInterval() time.Duration {
	minInterval := e.Config.GitHub.PollInterval.Duration
	for _, rc := range e.Config.Repos {
		if rc.PollInterval.Duration > 0 && rc.PollInterval.Duration < minInterval {
			minInterval = rc.PollInterval.Duration
		}
	}

	return minInterval
}
