package engine

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/harness"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

const (
	statsDividerWidth   = 104
	p50Percentile       = 0.50
	p95Percentile       = 0.95
	verdictApproveKey   = "APPROVE"
	verdictReqChangeKey = "REQUEST_CHANGES"
	verdictNeedsHumKey  = "NEEDS_HUMAN"
	verdictNonStdKey    = "NON_STANDARD"
	statusOKValue       = "ok"
	statusInterruptedV  = "interrupted"
	statusDryRunValue   = "dry_run"
	thousandScale       = 1000
	millionScale        = 1_000_000
)

// StatsOptions filters which recorded runs are included in a telemetry stats report.
type StatsOptions struct {
	Since         time.Duration
	Repo          string
	Harness       string
	Rule          string
	IncludeDryRun bool
	Now           time.Time
}

// StatsGroup aggregates reliability, latency, token usage, cost, and review verdicts.
type StatsGroup struct {
	Name           string         `json:"name"`
	TotalRuns      int            `json:"total_runs"`
	Succeeded      int            `json:"succeeded"`
	Failed         int            `json:"failed"`
	Interrupted    int            `json:"interrupted"`
	Running        int            `json:"running"`
	SuccessRatePct float64        `json:"success_rate_pct"`
	ErrorRatePct   float64        `json:"error_rate_pct"`
	AvgDurationMs  int64          `json:"avg_duration_ms"`
	P50DurationMs  int64          `json:"p50_duration_ms"`
	P95DurationMs  int64          `json:"p95_duration_ms"`
	InputTokens    int64          `json:"input_tokens"`
	OutputTokens   int64          `json:"output_tokens"`
	CachedTokens   int64          `json:"cached_tokens"`
	TotalTokens    int64          `json:"total_tokens"`
	TotalCostUSD   float64        `json:"total_cost_usd"`
	AvgCostUSD     float64        `json:"avg_cost_usd"`
	CostRuns       int            `json:"cost_runs"`
	Verdicts       map[string]int `json:"verdicts"`
	TotalBlockers  int            `json:"total_blockers"`
	TotalWarnings  int            `json:"total_warnings"`
}

// StatsReport summarizes overall performance/cost telemetry plus per-harness and per-rule breakdowns.
type StatsReport struct {
	GeneratedAt time.Time               `json:"generated_at"`
	Window      string                  `json:"window"`
	Overall     StatsGroup              `json:"overall"`
	ByHarness   []StatsGroup            `json:"by_harness"`
	ByRule      []StatsGroup            `json:"by_rule"`
	T3Usage     *harness.T3UsageSummary `json:"t3_usage,omitempty"`
}

type statsAccumulator struct {
	group     StatsGroup
	durations []int64
}

func newStatsAccumulator(name string) *statsAccumulator {
	return &statsAccumulator{
		group: StatsGroup{
			Name:           name,
			TotalRuns:      0,
			Succeeded:      0,
			Failed:         0,
			Interrupted:    0,
			Running:        0,
			SuccessRatePct: 0,
			ErrorRatePct:   0,
			AvgDurationMs:  0,
			P50DurationMs:  0,
			P95DurationMs:  0,
			InputTokens:    0,
			OutputTokens:   0,
			CachedTokens:   0,
			TotalTokens:    0,
			TotalCostUSD:   0,
			AvgCostUSD:     0,
			CostRuns:       0,
			Verdicts:       map[string]int{},
			TotalBlockers:  0,
			TotalWarnings:  0,
		},
		durations: nil,
	}
}

func (a *statsAccumulator) add(rec state.RunRecord) {
	a.group.TotalRuns++

	switch rec.Status {
	case statusOKValue:
		a.group.Succeeded++
	case statusError:
		a.group.Failed++
	case statusInterruptedV:
		a.group.Interrupted++
	case statusRunning:
		a.group.Running++
	}

	if rec.DurationMs > 0 {
		a.durations = append(a.durations, rec.DurationMs)
	}

	a.group.InputTokens += rec.InputTokens
	a.group.OutputTokens += rec.OutputTokens
	a.group.CachedTokens += rec.CachedTokens
	a.group.TotalTokens += rec.TotalTokens

	if rec.CostUSD > 0 {
		a.group.TotalCostUSD += rec.CostUSD
		a.group.CostRuns++
	}

	if rec.Verdict != "" {
		a.group.Verdicts[rec.Verdict]++
	} else if rec.Status == statusOKValue && strings.HasPrefix(rec.EventType, "pull_request") {
		a.group.Verdicts[verdictNonStdKey]++
	}

	a.group.TotalBlockers += rec.Blockers
	a.group.TotalWarnings += rec.Warnings
}

func (a *statsAccumulator) finalize() StatsGroup {
	g := a.group
	completed := g.Succeeded + g.Failed + g.Interrupted

	if completed > 0 {
		g.SuccessRatePct = (float64(g.Succeeded) / float64(completed)) * percentScale
		g.ErrorRatePct = (float64(g.Failed) / float64(completed)) * percentScale
	}

	if len(a.durations) > 0 {
		slices.Sort(a.durations)

		var sum int64
		for _, d := range a.durations {
			sum += d
		}

		g.AvgDurationMs = sum / int64(len(a.durations))
		g.P50DurationMs = percentileInt64(a.durations, p50Percentile)
		g.P95DurationMs = percentileInt64(a.durations, p95Percentile)
	}

	if g.CostRuns > 0 {
		g.AvgCostUSD = g.TotalCostUSD / float64(g.CostRuns)
	}

	return g
}

func percentileInt64(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}

	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	idx = max(0, min(idx, len(sorted)-1))

	return sorted[idx]
}

// BuildStats aggregates run history from store into performance, cost, and verdict telemetry.
func BuildStats(store *state.Store, opts StatsOptions) StatsReport {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	window := "all"
	if opts.Since > 0 {
		window = opts.Since.String()
	}

	overall := newStatsAccumulator("overall")
	byHarness := map[string]*statsAccumulator{}
	byRule := map[string]*statsAccumulator{}

	for _, rec := range store.RecentRuns(0) {
		if !matchesStatsFilter(rec, opts, now) {
			continue
		}

		overall.add(rec)

		hName := rec.Harness
		if hName == "" {
			hName = unknownValue
		}

		if byHarness[hName] == nil {
			byHarness[hName] = newStatsAccumulator(hName)
		}

		byHarness[hName].add(rec)

		rName := rec.Rule
		if rName == "" {
			rName = unknownValue
		}

		if byRule[rName] == nil {
			byRule[rName] = newStatsAccumulator(rName)
		}

		byRule[rName].add(rec)
	}

	return StatsReport{
		GeneratedAt: now,
		Window:      window,
		Overall:     overall.finalize(),
		ByHarness:   finalizeGroups(byHarness),
		ByRule:      finalizeGroups(byRule),
		T3Usage:     nil,
	}
}

func matchesStatsFilter(rec state.RunRecord, opts StatsOptions, now time.Time) bool {
	if !opts.IncludeDryRun && rec.Status == statusDryRunValue {
		return false
	}

	if opts.Since > 0 && (rec.StartedAt.IsZero() || now.Sub(rec.StartedAt) > opts.Since) {
		return false
	}

	if opts.Repo != "" && !strings.EqualFold(rec.Repo, opts.Repo) {
		return false
	}

	if opts.Harness != "" && !strings.EqualFold(rec.Harness, opts.Harness) {
		return false
	}

	if opts.Rule != "" && !strings.EqualFold(rec.Rule, opts.Rule) {
		return false
	}

	return true
}

func finalizeGroups(accs map[string]*statsAccumulator) []StatsGroup {
	out := make([]StatsGroup, 0, len(accs))
	for _, acc := range accs {
		out = append(out, acc.finalize())
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalRuns != out[j].TotalRuns {
			return out[i].TotalRuns > out[j].TotalRuns
		}

		return out[i].Name < out[j].Name
	})

	return out
}

// SyncT3Telemetry backfills verdict, real thread duration, and usage for completed t3code runs
// whose thread started asynchronously and hasn't had its verdict recorded yet.
func SyncT3Telemetry(
	ctx context.Context,
	cfg *config.Config,
	store *state.Store,
	inspect func(ctx context.Context, threadID string) (harness.T3ThreadTelemetry, error),
) int {
	if store == nil || cfg == nil {
		return 0
	}

	if inspect == nil {
		inspect = harness.InspectT3Thread
	}

	updated := 0

	for _, rec := range store.RecentRuns(0) {
		if !needsT3Sync(cfg, rec) {
			continue
		}

		tel, err := inspect(ctx, rec.SessionID)
		if err != nil {
			continue
		}

		if !applyT3Telemetry(&rec, tel) {
			continue
		}

		store.UpsertRun(rec)

		updated++
	}

	if updated > 0 {
		if err := store.Save(); err != nil {
			return updated
		}
	}

	return updated
}

func needsT3Sync(cfg *config.Config, rec state.RunRecord) bool {
	if rec.Status != statusOKValue || rec.SessionID == "" || rec.Verdict != "" {
		return false
	}

	h, ok := cfg.Harnesses[rec.Harness]
	if ok {
		return h.Type == "t3code"
	}

	return strings.HasPrefix(rec.ResumeCmd, "t3 thread show ")
}

func applyT3Telemetry(rec *state.RunRecord, tel harness.T3ThreadTelemetry) bool {
	changed := false

	if tel.Verdict.Decision != "" {
		rec.Verdict = tel.Verdict.Decision
		rec.Blockers = tel.Verdict.Blockers
		rec.Warnings = tel.Verdict.Warnings
		rec.VerdictSummary = tel.Verdict.Summary
		changed = true
	}

	if tel.Status == "completed" && tel.DurationMs > rec.DurationMs {
		rec.DurationMs = tel.DurationMs
		changed = true
	}

	if tel.Usage.TotalTokens > 0 && rec.TotalTokens == 0 {
		rec.InputTokens = tel.Usage.InputTokens
		rec.OutputTokens = tel.Usage.OutputTokens
		rec.CachedTokens = tel.Usage.CachedTokens
		rec.TotalTokens = tel.Usage.TotalTokens
		changed = true
	}

	if tel.Usage.CostUSD > 0 && rec.CostUSD == 0 {
		rec.CostUSD = tel.Usage.CostUSD
		changed = true
	}

	return changed
}

// RenderStats writes a human-readable performance and cost telemetry report to w.
func RenderStats(w io.Writer, report StatsReport) {
	o := report.Overall
	_, _ = fmt.Fprintf(
		w,
		"gh-dispatch stats (window=%s)  |  Runs: %d  |  OK: %.1f%%  |  Err: %.1f%%  |  Tokens: %s  |  Cost: %s\n",
		report.Window,
		o.TotalRuns,
		o.SuccessRatePct,
		o.ErrorRatePct,
		formatTokenMetric(o.TotalTokens),
		formatCostMetric(o.TotalCostUSD, o.CostRuns),
	)
	_, _ = fmt.Fprintln(w, strings.Repeat("-", statsDividerWidth))

	if o.TotalRuns == 0 {
		_, _ = fmt.Fprintln(w, "No matching runs recorded.")
		renderT3UsageSection(w, report.T3Usage)

		return
	}

	_, _ = fmt.Fprintf(
		w,
		"Latency:  avg=%s  p50=%s  p95=%s\n",
		formatDurationMs(o.AvgDurationMs),
		formatDurationMs(o.P50DurationMs),
		formatDurationMs(o.P95DurationMs),
	)
	_, _ = fmt.Fprintf(
		w,
		"Verdicts: APPROVE=%d  REQUEST_CHANGES=%d  NEEDS_HUMAN=%d  NON_STANDARD=%d  (blockers=%d, warnings=%d)\n",
		o.Verdicts[verdictApproveKey],
		o.Verdicts[verdictReqChangeKey],
		o.Verdicts[verdictNeedsHumKey],
		o.Verdicts[verdictNonStdKey],
		o.TotalBlockers,
		o.TotalWarnings,
	)

	renderStatsTable(w, "By Harness", "HARNESS", report.ByHarness)
	renderStatsTable(w, "By Rule", "RULE", report.ByRule)
	renderT3UsageSection(w, report.T3Usage)
}

func renderT3UsageSection(w io.Writer, u *harness.T3UsageSummary) {
	if u == nil || len(u.Buckets) == 0 {
		return
	}

	_, _ = fmt.Fprintf(
		w,
		"\nT3 Code Local Usage (%s..%s, all local sessions)  |  Total: %s (cached: %s, out: %s)  |  Est. Cost: $%.2f (saved $%.2f)\n",
		u.SinceDay,
		u.UntilDay,
		formatTokenCount(u.TotalTokens),
		formatTokenCount(u.CachedTokens),
		formatTokenCount(u.OutputTokens+u.ReasoningTokens),
		u.CostUSD,
		u.CacheSavingsUSD,
	)
	_, _ = fmt.Fprintf(
		w,
		"  %-10s  %-14s  %-20s  %9s  %9s  %9s  %9s  %8s\n",
		"DAY",
		"PROVIDER",
		"MODEL",
		"INPUT",
		"CACHED",
		"OUTPUT",
		"EST COST",
		"SESSIONS",
	)

	for _, b := range u.Buckets {
		_, _ = fmt.Fprintf(
			w,
			"  %-10s  %-14s  %-20s  %9s  %9s  %9s  $%8.2f  %8d\n",
			b.Day,
			b.Provider,
			b.Model,
			formatTokenCount(b.UncachedInputTokens),
			formatTokenCount(b.CachedInputTokens+b.CacheCreationTokens),
			formatTokenCount(b.OutputTokens+b.ReasoningTokens),
			b.CostUSD,
			b.Sessions,
		)
	}
}

func renderStatsTable(w io.Writer, title, nameCol string, groups []StatsGroup) {
	_, _ = fmt.Fprintf(w, "\n%s (%d):\n", title, len(groups))
	_, _ = fmt.Fprintf(
		w,
		"  %-22s  %5s  %6s  %6s  %8s  %8s  %9s  %9s  %s\n",
		nameCol,
		"RUNS",
		"OK%",
		"ERR%",
		"AVG",
		"P95",
		"TOKENS",
		"COST",
		"VERDICTS (A/RC/NH/NS)",
	)

	for _, g := range groups {
		verdicts := fmt.Sprintf(
			"%d/%d/%d/%d",
			g.Verdicts[verdictApproveKey],
			g.Verdicts[verdictReqChangeKey],
			g.Verdicts[verdictNeedsHumKey],
			g.Verdicts[verdictNonStdKey],
		)
		_, _ = fmt.Fprintf(
			w,
			"  %-22s  %5d  %5.1f%%  %5.1f%%  %8s  %8s  %9s  %9s  %s\n",
			g.Name,
			g.TotalRuns,
			g.SuccessRatePct,
			g.ErrorRatePct,
			formatDurationMs(g.AvgDurationMs),
			formatDurationMs(g.P95DurationMs),
			formatTokenMetric(g.TotalTokens),
			formatCostMetric(g.TotalCostUSD, g.CostRuns),
			verdicts,
		)
	}
}

func formatTokenMetric(n int64) string {
	if n <= 0 {
		return "n/a"
	}

	return formatTokenCount(n)
}

func formatCostMetric(cost float64, costRuns int) string {
	if costRuns <= 0 {
		return "n/a"
	}

	return fmt.Sprintf("$%.4f", cost)
}

func formatTokenCount(n int64) string {
	switch {
	case n >= millionScale:
		return fmt.Sprintf("%.2fM", float64(n)/float64(millionScale))
	case n >= thousandScale:
		return fmt.Sprintf("%.1fk", float64(n)/float64(thousandScale))
	default:
		return strconv.FormatInt(n, 10)
	}
}
