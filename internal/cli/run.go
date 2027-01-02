package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/engine"
	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
	"github.com/brian-nunez/gh-dispatch/internal/service"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

const (
	defaultSimNumber      = 42
	defaultHistoryLimit   = 20
	maxStatusRunSample    = 200
	defaultTopInterval    = 2 * time.Second
	minTopInterval        = 500 * time.Millisecond
	defaultTopRecentLimit = 10
	t3SyncTimeout         = 10 * time.Second
	kibibyte              = 1024
	mebibyte              = 1024 * 1024
)

func newGitHubClient(cfg *config.Config) *github.Client {
	var tokens github.TokenProvider
	if cfg.GitHub.Auth == "env" {
		tokens = github.EnvTokenProvider{EnvVar: cfg.GitHub.TokenEnv}
	} else {
		tokens = &github.GHCLITokenProvider{}
	}

	return github.NewClient(cfg.GitHub.APIBaseURL, tokens)
}

func (a *App) buildEngine() (*engine.Engine, *state.Store, *github.Client, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, nil, nil, err
	}

	if valErr := cfg.Validate(a.ConfigDir); valErr != nil {
		return nil, nil, nil, fmt.Errorf("validate config: %w", valErr)
	}

	store, err := state.Open(cfg.EffectiveStateDir())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open state store: %w", err)
	}

	client := newGitHubClient(cfg)

	logOut := a.Err
	if !a.JSON {
		logOut = a.Out
	}

	eng := engine.New(a.ConfigDir, cfg, client, store, harness.NewDispatcher(), logOut)

	return eng, store, client, nil
}

func (a *App) cmdWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	dryRun := fs.Bool("dry-run", false, "Log matched commands without spawning harnesses")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse watch flags: %w", err)
	}

	eng, _, _, err := a.buildEngine()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if watchErr := eng.Watch(ctx, *dryRun); watchErr != nil {
		return fmt.Errorf("watch loop: %w", watchErr)
	}

	return nil
}

func (a *App) cmdPoll(args []string) error {
	fs := flag.NewFlagSet("poll", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	dryRun := fs.Bool("dry-run", false, "Log matched commands without spawning harnesses")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse poll flags: %w", err)
	}

	eng, _, _, err := a.buildEngine()
	if err != nil {
		return err
	}

	recs, err := eng.PollOnce(context.Background(), *dryRun, true)
	if err != nil {
		return fmt.Errorf("poll once: %w", err)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, "dispatched": recs})
	}

	if len(recs) == 0 {
		a.println("Poll complete: 0 new matching events.")
	}

	return nil
}

func (a *App) cmdTest(args []string) error {
	ev, live, err := parseTestEventFlags(a.Err, args)
	if err != nil {
		return err
	}

	eng, store, _, err := a.buildEngine()
	if err != nil {
		return err
	}

	recs := eng.DispatchEvent(context.Background(), ev, !live)

	if saveErr := store.Save(); saveErr != nil {
		return fmt.Errorf("save state after test: %w", saveErr)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{
			"ok":      true,
			"live":    live,
			"event":   ev,
			"matched": len(recs),
			"runs":    recs,
		})
	}

	if len(recs) == 0 {
		a.printf("No rules matched %s on %s.\n", ev.Type, ev.Repo)
	}

	return nil
}

type triggerOptions struct {
	repo      string
	pr        int
	issue     int
	eventType string
	ruleName  string
	dryRun    bool
}

func (a *App) cmdTrigger(args []string) error {
	opts, err := parseTriggerFlags(a.Err, args)
	if err != nil {
		return err
	}

	eng, store, client, err := a.buildEngine()
	if err != nil {
		return err
	}

	ctx := context.Background()

	ev, err := fetchTriggerEvent(ctx, client, opts)
	if err != nil {
		return err
	}

	recs, err := dispatchTrigger(ctx, eng, ev, opts.ruleName, opts.dryRun)
	if err != nil {
		return err
	}

	if saveErr := store.Save(); saveErr != nil {
		return fmt.Errorf("save state after trigger: %w", saveErr)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{
			"ok":      true,
			"dry_run": opts.dryRun,
			"event":   ev,
			"matched": len(recs),
			"runs":    recs,
		})
	}

	if len(recs) == 0 {
		a.printf("No rules matched %s on %s.\n", ev.Type, ev.Repo)
	}

	return nil
}

func parseTriggerFlags(
	errOut interface{ Write([]byte) (int, error) },
	args []string,
) (triggerOptions, error) {
	fs := flag.NewFlagSet("trigger", flag.ContinueOnError)
	fs.SetOutput(errOut)

	repo := fs.String("repo", "", "Repository slug (owner/repo)")
	pr := fs.Int("pr", 0, "Pull request number to fetch and trigger")
	issue := fs.Int("issue", 0, "Issue number to fetch and trigger")
	eventType := fs.String(
		"event",
		"",
		"Override event type (defaults to pull_request.opened or issues.opened)",
	)
	ruleName := fs.String("rule", "", "Optional specific rule name to run directly")
	dryRun := fs.Bool("dry-run", false, "Log matched commands without spawning harnesses")

	if _, err := parseFlagsInterspersed(fs, args); err != nil {
		return triggerOptions{}, err
	}

	if *repo == "" || (*pr <= 0 && *issue <= 0) || (*pr > 0 && *issue > 0) {
		return triggerOptions{}, fmt.Errorf(
			"%w: usage: gh-dispatch trigger --repo <owner/repo> (--pr <N> | --issue <N>) [--rule <name>] [--event <type>] [--dry-run]",
			ErrUsage,
		)
	}

	return triggerOptions{
		repo:      *repo,
		pr:        *pr,
		issue:     *issue,
		eventType: *eventType,
		ruleName:  *ruleName,
		dryRun:    *dryRun,
	}, nil
}

func fetchTriggerEvent(
	ctx context.Context,
	client *github.Client,
	opts triggerOptions,
) (github.Event, error) {
	if opts.pr > 0 {
		ev, err := client.FetchPullRequest(ctx, opts.repo, opts.pr, opts.eventType)
		if err != nil {
			return github.Event{}, fmt.Errorf("fetch PR %s#%d: %w", opts.repo, opts.pr, err)
		}

		return ev, nil
	}

	ev, err := client.FetchIssue(ctx, opts.repo, opts.issue, opts.eventType)
	if err != nil {
		return github.Event{}, fmt.Errorf("fetch issue %s#%d: %w", opts.repo, opts.issue, err)
	}

	return ev, nil
}

func dispatchTrigger(
	ctx context.Context,
	eng *engine.Engine,
	ev github.Event,
	ruleName string,
	dryRun bool,
) ([]state.RunRecord, error) {
	if ruleName != "" {
		rec, err := eng.DispatchRule(ctx, ev, ruleName, dryRun)
		if err != nil {
			return nil, fmt.Errorf("dispatch rule %q: %w", ruleName, err)
		}

		return []state.RunRecord{rec}, nil
	}

	return eng.DispatchEvent(ctx, ev, dryRun), nil
}

func parseTestEventFlags(
	errOut interface{ Write([]byte) (int, error) },
	args []string,
) (github.Event, bool, error) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(errOut)

	repo := fs.String("repo", "", "Simulated repo slug (owner/repo)")
	eventType := fs.String("event", "pull_request.opened", "Simulated event type")
	number := fs.Int("number", defaultSimNumber, "Simulated PR/issue/run number")
	author := fs.String("author", "octocat", "Simulated actor login")
	headRef := fs.String("head-ref", "feat/example", "Simulated head branch")
	baseRef := fs.String("base-branch", "main", "Simulated base branch")
	conclusion := fs.String("conclusion", "", "Simulated conclusion (e.g. failure)")
	draft := fs.Bool("draft", false, "Mark simulated event as draft")
	bot := fs.Bool("bot", false, "Mark simulated event as authored by a bot")
	live := fs.Bool("live", false, "Actually spawn matching harnesses (default is dry-run)")

	var labels stringSlice
	fs.Var(&labels, "label", "Repeatable label")

	if err := fs.Parse(args); err != nil {
		return github.Event{}, false, fmt.Errorf("parse test flags: %w", err)
	}

	if *repo == "" {
		return github.Event{}, false, fmt.Errorf("%w: --repo <owner/repo> is required", ErrUsage)
	}

	cat, action, _ := strings.Cut(*eventType, ".")

	return github.Event{
		ID:         fmt.Sprintf("sim:%d", time.Now().UnixNano()),
		Repo:       *repo,
		RawType:    "",
		Category:   cat,
		Action:     action,
		Type:       *eventType,
		CreatedAt:  time.Now(),
		Author:     *author,
		IsBot:      *bot,
		IsDraft:    *draft,
		Number:     *number,
		Title:      fmt.Sprintf("Simulated %s #%d", *eventType, *number),
		URL:        fmt.Sprintf("https://github.com/%s/pull/%d", *repo, *number),
		HeadRef:    *headRef,
		BaseRef:    *baseRef,
		HeadSHA:    "0000000",
		Labels:     labels,
		Conclusion: *conclusion,
		Payload:    nil,
	}, *live, nil
}

func (a *App) cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(a.Err)

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse status flags: %w", err)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	store, err := state.Open(cfg.EffectiveStateDir())
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}

	svcStatus, inspectErr := service.Inspect(context.Background())
	if inspectErr != nil {
		svcStatus.Detail = inspectErr.Error()
	}

	if a.JSON {
		return a.emitJSON(map[string]any{
			jsonKeyConfigDir: a.ConfigDir,
			"config_path":    config.Path(a.ConfigDir),
			"state_dir":      cfg.EffectiveStateDir(),
			"repos":          len(cfg.Repos),
			"harnesses":      len(cfg.Harnesses),
			"rules":          len(cfg.Rules),
			"last_poll_at":   store.LastPoll(),
			"recent_runs":    len(store.RecentRuns(maxStatusRunSample)),
			"service":        svcStatus,
		})
	}

	a.printf("Config:    %s\n", config.Path(a.ConfigDir))
	a.printf("State:     %s\n", cfg.EffectiveStateDir())
	a.printf(
		"Summary:   %d repos, %d harnesses, %d rules\n",
		len(cfg.Repos),
		len(cfg.Harnesses),
		len(cfg.Rules),
	)

	if !store.LastPoll().IsZero() {
		a.printf("Last poll: %s\n", store.LastPoll().Format(time.RFC3339))
	} else {
		a.println("Last poll: never")
	}

	a.printf("Service:   installed=%v (%s)\n", svcStatus.Installed, svcStatus.ServicePath)

	return nil
}

func (a *App) cmdStats(args []string) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	since := fs.Duration("since", 0, "Only include runs within this duration (e.g. 24h, 168h)")
	repo := fs.String("repo", "", "Filter stats to a specific repo (owner/repo)")
	harnessName := fs.String("harness", "", "Filter stats to a specific harness")
	ruleName := fs.String("rule", "", "Filter stats to a specific rule")
	includeDryRun := fs.Bool("include-dry-run", false, "Include dry-run records in totals")
	noSync := fs.Bool("no-sync", false, "Skip backfilling completed T3 Code thread telemetry")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse stats flags: %w", err)
	}

	if *since < 0 {
		return fmt.Errorf("%w: --since must be non-negative", ErrUsage)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	store, err := state.Open(cfg.EffectiveStateDir())
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}

	now := time.Now()

	if !*noSync {
		syncT3Stats(cfg, store)
	}

	report := engine.BuildStats(store, engine.StatsOptions{
		Since:         *since,
		Repo:          *repo,
		Harness:       *harnessName,
		Rule:          *ruleName,
		IncludeDryRun: *includeDryRun,
		Now:           now,
	})

	if !*noSync {
		report.T3Usage = fetchT3UsageForStats(now, *since)
	}

	if a.JSON {
		return a.emitJSON(report)
	}

	engine.RenderStats(a.Out, report)

	return nil
}

func syncT3Stats(cfg *config.Config, store *state.Store) {
	syncCtx, cancel := context.WithTimeout(context.Background(), t3SyncTimeout)
	defer cancel()

	engine.SyncT3Telemetry(syncCtx, cfg, store, nil)
}

func fetchT3UsageForStats(now time.Time, since time.Duration) *harness.T3UsageSummary {
	sinceDay, untilDay := t3UsageWindow(now, since)

	usageCtx, cancel := context.WithTimeout(context.Background(), t3SyncTimeout)
	defer cancel()

	t3u, err := harness.FetchT3Usage(usageCtx, sinceDay, untilDay)
	if err != nil || len(t3u.Buckets) == 0 {
		return nil
	}

	return &t3u
}

func t3UsageWindow(now time.Time, since time.Duration) (string, string) {
	utcNow := now.UTC()
	untilDay := utcNow.Format("2006-01-02")

	if since > 0 {
		return utcNow.Add(-since).Format("2006-01-02"), untilDay
	}

	return untilDay, untilDay
}

func (a *App) cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(a.Err)

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse doctor flags: %w", err)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	client := newGitHubClient(cfg)
	report := engine.RunDoctor(context.Background(), a.ConfigDir, cfg, engine.DoctorDeps{
		GitHub:       client,
		LookPath:     nil,
		CheckGitRepo: nil,
		InspectService: func(ctx context.Context) (engine.ServiceProbe, error) {
			st, inspErr := service.Inspect(ctx)
			if inspErr != nil {
				return engine.ServiceProbe{}, fmt.Errorf("inspect service: %w", inspErr)
			}

			return engine.ServiceProbe{
				Installed: st.Installed,
				Path:      st.ServicePath,
				Detail:    st.Detail,
			}, nil
		},
	})

	if a.JSON {
		if emitErr := a.emitJSON(report); emitErr != nil {
			return emitErr
		}
	} else {
		for _, c := range report.Checks {
			a.printf("[%s]  %-24s  %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		}
	}

	if !report.OK {
		return errSilentExit
	}

	return nil
}

func (a *App) cmdTop(args []string) error {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	interval := fs.Duration("interval", defaultTopInterval, "Refresh interval (e.g. 2s)")
	once := fs.Bool("once", false, "Render a single snapshot and exit")
	limit := fs.Int("limit", defaultTopRecentLimit, "Maximum recent completed runs to display")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse top flags: %w", err)
	}

	if *interval < minTopInterval {
		*interval = minTopInterval
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if a.JSON || *once {
		return a.renderTopOnce(cfg, *limit, false)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if renderErr := a.renderTopOnce(cfg, *limit, true); renderErr != nil {
		return renderErr
	}

	ticker := time.NewTicker(*interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if renderErr := a.renderTopOnce(cfg, *limit, true); renderErr != nil {
				return renderErr
			}
		}
	}
}

func (a *App) renderTopOnce(cfg *config.Config, limit int, clearScreen bool) error {
	store, err := state.Open(cfg.EffectiveStateDir())
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}

	snap := engine.BuildTopSnapshot(cfg, store, time.Now(), limit)
	if a.JSON {
		return a.emitJSON(snap)
	}

	if clearScreen {
		_, _ = fmt.Fprint(a.Out, "\033[H\033[2J")
	}

	engine.RenderTop(a.Out, snap)

	if clearScreen {
		a.println("\nPress Ctrl+C to exit.")
	}

	return nil
}

func (a *App) cmdGC(args []string) error {
	defaults := engine.DefaultGCOptions()

	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	dryRun := fs.Bool("dry-run", false, "Preview cleanup without removing files or editing state")
	force := fs.Bool("force", false, "Also remove worktrees referenced by running records")
	maxLogAge := fs.Duration(
		"max-log-age",
		defaults.MaxLogAge,
		"Remove run logs older than this duration (0 disables age pruning)",
	)
	staleRunning := fs.Duration(
		"stale-running",
		defaults.StaleRunningAge,
		"Mark running records older than this duration as interrupted",
	)

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse gc flags: %w", err)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	store, err := state.Open(cfg.EffectiveStateDir())
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}

	opts := defaults
	opts.DryRun = *dryRun
	opts.Force = *force
	opts.MaxLogAge = *maxLogAge
	opts.StaleRunningAge = *staleRunning

	report, err := engine.RunGC(context.Background(), a.ConfigDir, cfg, store, opts)
	if err != nil {
		return fmt.Errorf("run gc: %w", err)
	}

	if a.JSON {
		return a.emitJSON(report)
	}

	a.printGCReport(report)

	return nil
}

func (a *App) printGCReport(r engine.GCReport) {
	prefix := "GC complete"
	if r.DryRun {
		prefix = "GC dry-run"
	}

	a.printf(
		"%s (reclaimed %s):\n"+
			"  Worktrees removed:     %d\n"+
			"  Git repos pruned:      %d\n"+
			"  Run logs removed:      %d\n"+
			"  Temp files removed:    %d\n"+
			"  Service logs trimmed:  %d\n"+
			"  Stale runs reconciled: %d\n"+
			"  Stale repo state:      %d\n",
		prefix,
		formatBytes(r.ReclaimedBytes),
		r.WorktreesRemoved,
		r.GitReposPruned,
		r.LogsRemoved,
		r.TempFilesRemoved,
		r.ServiceLogsTruncated,
		r.StaleRunsReconciled,
		r.StaleStatePruned,
	)

	for _, w := range r.Warnings {
		a.printf("  warning: %s\n", w)
	}
}

func formatBytes(b int64) string {
	switch {
	case b >= mebibyte:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mebibyte))
	case b >= kibibyte:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kibibyte))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func (a *App) cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	showService := fs.Bool("service", false, "Show background service stdout/stderr logs")
	tail := fs.Int("tail", 0, "Show only the last N lines (0 for all)")

	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if *showService {
		return a.cmdServiceLogs(cfg.EffectiveStateDir(), *tail)
	}

	var runID string

	if len(pos) > 1 {
		return fmt.Errorf(
			"%w: usage: gh-dispatch logs [run-id] [--service] [--tail N]",
			ErrUsage,
		)
	}

	if len(pos) == 1 {
		runID = pos[0]
	}

	return a.cmdRunLogs(cfg.EffectiveStateDir(), runID, *tail)
}

func (a *App) cmdRunLogs(stateDir, runID string, tail int) error {
	store, err := state.Open(stateDir)
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}

	rec, ok := store.FindRun(runID)
	if !ok {
		if runID == "" {
			return fmt.Errorf("%w: no runs recorded", ErrNotFound)
		}

		return fmt.Errorf("%w: run %q", ErrNotFound, runID)
	}

	if rec.LogPath == "" {
		return fmt.Errorf("%w: run %s has no saved output log", ErrNotFound, rec.ID)
	}

	raw, err := os.ReadFile(rec.LogPath)
	if err != nil {
		return fmt.Errorf("read run log %s: %w", rec.LogPath, err)
	}

	content := tailLines(string(raw), tail)
	if a.JSON {
		return a.emitJSON(map[string]any{
			"ok":       true,
			"run_id":   rec.ID,
			"log_path": rec.LogPath,
			"content":  content,
		})
	}

	if _, wrErr := a.Out.Write([]byte(content)); wrErr != nil {
		return fmt.Errorf("write log output: %w", wrErr)
	}

	return nil
}

func (a *App) cmdServiceLogs(stateDir string, tail int) error {
	outPath := filepath.Join(stateDir, "gh-dispatch.out.log")
	errPath := filepath.Join(stateDir, "gh-dispatch.err.log")

	outText, outExists, err := readOptionalFile(outPath)
	if err != nil {
		return err
	}

	errText, errExists, err := readOptionalFile(errPath)
	if err != nil {
		return err
	}

	if !outExists && !errExists {
		return fmt.Errorf("%w: no service log files found in %s", ErrNotFound, stateDir)
	}

	outText = tailLines(outText, tail)
	errText = tailLines(errText, tail)

	if a.JSON {
		return a.emitJSON(map[string]any{
			"ok":       true,
			"out_path": outPath,
			"err_path": errPath,
			"stdout":   outText,
			"stderr":   errText,
		})
	}

	if outText == "" && errText == "" {
		a.println("(service logs are empty)")

		return nil
	}

	if outText != "" {
		a.printf("=== %s ===\n%s", outPath, outText)
	}

	if errText != "" {
		a.printf("=== %s ===\n%s", errPath, errText)
	}

	return nil
}

func readOptionalFile(path string) (string, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("read %s: %w", path, err)
	}

	return string(b), true, nil
}

func tailLines(text string, n int) string {
	if n <= 0 || text == "" {
		return text
	}

	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) <= n {
		return text
	}

	return strings.Join(lines[len(lines)-n:], "\n") + "\n"
}

func (a *App) cmdReviews(args []string) error {
	fs := flag.NewFlagSet("reviews", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	includeAll := fs.Bool("all", false, "Include previously acknowledged merged/closed PRs")
	peek := fs.Bool("peek", false, "Inspect without acknowledging newly merged/closed PRs")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse reviews flags: %w", err)
	}

	_, store, client, err := a.buildEngine()
	if err != nil {
		return err
	}

	summary, err := engine.CollectReviews(
		context.Background(),
		store,
		client,
		engine.ReviewOptions{IncludeAll: *includeAll, Peek: *peek},
	)
	if err != nil {
		return fmt.Errorf("collect reviews: %w", err)
	}

	if a.JSON {
		return a.emitJSON(summary)
	}

	a.printReviewSummary(summary)

	return nil
}

func (a *App) printReviewSummary(summary engine.ReviewSummary) {
	if len(summary.Open) == 0 && len(summary.Completed) == 0 {
		a.println("No open or newly completed PR reviews.")

		return
	}

	if len(summary.Open) > 0 {
		a.printf("Open PRs (%d):\n", len(summary.Open))

		for _, item := range summary.Open {
			staleTag := ""
			if item.Stale {
				staleTag = " [STALE]"
			}

			a.printf(
				"  %s#%d  [%s%s]  run=%s  reviews=%d  last=%s  resume=%q\n",
				item.Repo,
				item.Number,
				item.PRState,
				staleTag,
				item.RunStatus,
				item.ReviewCount,
				item.LastReviewAt.Format(time.RFC3339),
				item.ResumeCmd,
			)
		}
	}

	if len(summary.Completed) > 0 {
		a.printf("Completed since last check (%d):\n", len(summary.Completed))

		for _, item := range summary.Completed {
			a.printf(
				"  %s#%d  [%s]  %s\n",
				item.Repo,
				item.Number,
				strings.ToUpper(item.PRState),
				item.URL,
			)
		}
	}
}

func (a *App) cmdHistory(args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	limit := fs.Int("limit", defaultHistoryLimit, "Maximum number of recent runs to display")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse history flags: %w", err)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	store, err := state.Open(cfg.EffectiveStateDir())
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}

	runs := store.RecentRuns(*limit)
	if a.JSON {
		return a.emitJSON(runs)
	}

	if len(runs) == 0 {
		a.println("No runs recorded yet.")

		return nil
	}

	for _, r := range runs {
		a.printf(
			"%s  id=%s  [%s]  rule=%s  repo=%s  event=%s  harness=%s  resume=%q\n",
			r.StartedAt.Format(time.RFC3339),
			r.ID,
			r.Status,
			r.Rule,
			r.Repo,
			r.EventType,
			r.Harness,
			r.ResumeCmd,
		)

		if r.Error != "" {
			a.printf("    error: %s\n", r.Error)
		}
	}

	return nil
}

func (a *App) cmdService(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: gh-dispatch service <install|uninstall|status>", ErrUsage)
	}

	switch args[0] {
	case "install":
		return a.cmdServiceInstall()
	case "uninstall":
		return a.cmdServiceUninstall()
	case "status":
		return a.cmdServiceStatus()
	default:
		return fmt.Errorf(
			"%w: unknown service subcommand %q (expected: install, uninstall, status)",
			ErrUsage,
			args[0],
		)
	}
}

func (a *App) cmdServiceInstall() error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if valErr := cfg.Validate(a.ConfigDir); valErr != nil {
		return fmt.Errorf("validate config: %w", valErr)
	}

	binPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}

	svcPath, err := service.Install(
		context.Background(),
		binPath,
		a.ConfigDir,
		cfg.EffectiveStateDir(),
	)
	if err != nil {
		return fmt.Errorf("install service: %w", err)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, "service_path": svcPath})
	}

	a.printf("Installed and started user service: %s\n", svcPath)

	return nil
}

func (a *App) cmdServiceUninstall() error {
	svcPath, err := service.Uninstall(context.Background())
	if err != nil {
		return fmt.Errorf("uninstall service: %w", err)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRemoved: svcPath})
	}

	a.printf("Uninstalled user service: %s\n", svcPath)

	return nil
}

func (a *App) cmdServiceStatus() error {
	st, err := service.Inspect(context.Background())
	if err != nil {
		return fmt.Errorf("inspect service: %w", err)
	}

	if a.JSON {
		return a.emitJSON(st)
	}

	a.printf(
		"Platform:  %s\nInstalled: %v\nPath:      %s\n",
		st.Platform,
		st.Installed,
		st.ServicePath,
	)

	if st.Detail != "" {
		a.printf("Detail:    %s\n", st.Detail)
	}

	return nil
}
