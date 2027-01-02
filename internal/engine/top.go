package engine

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

const (
	defaultTopRecentLimit = 10
	percentScale          = 100.0
	hoursPerDay           = 24
	msPerSecond           = 1000
	topDividerWidth       = 92
)

// TopRepoRow summarizes polling health and 304 cache hit rate for one watched repository.
type TopRepoRow struct {
	Repo        string    `json:"repo"`
	Path        string    `json:"path,omitempty"`
	LastPollAt  time.Time `json:"last_poll_at,omitzero"`
	TotalPolls  int64     `json:"total_polls"`
	NotModified int64     `json:"not_modified"`
	HitRatePct  float64   `json:"hit_rate_pct"`
	Errors      int64     `json:"errors"`
}

// TopRunRow represents an active or recently completed harness dispatch run.
type TopRunRow struct {
	ID         string    `json:"id"`
	Rule       string    `json:"rule"`
	Repo       string    `json:"repo"`
	EventType  string    `json:"event_type"`
	Harness    string    `json:"harness"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	ElapsedMs  int64     `json:"elapsed_ms,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	ResumeCmd  string    `json:"resume_cmd,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// TopSnapshot captures a point-in-time view of gh-dispatch polling and harness activity.
type TopSnapshot struct {
	GeneratedAt      time.Time    `json:"generated_at"`
	LastPollAt       time.Time    `json:"last_poll_at,omitzero"`
	TotalPolls       int64        `json:"total_polls"`
	TotalNotModified int64        `json:"total_not_modified"`
	TotalErrors      int64        `json:"total_errors"`
	HitRatePct       float64      `json:"hit_rate_pct"`
	Repos            []TopRepoRow `json:"repos"`
	ActiveRuns       []TopRunRow  `json:"active_runs"`
	RecentRuns       []TopRunRow  `json:"recent_runs"`
}

// BuildTopSnapshot constructs a TopSnapshot from config and persisted state.
func BuildTopSnapshot(
	cfg *config.Config,
	store *state.Store,
	now time.Time,
	recentLimit int,
) TopSnapshot {
	if now.IsZero() {
		now = time.Now()
	}

	if recentLimit <= 0 {
		recentLimit = defaultTopRecentLimit
	}

	snap := TopSnapshot{
		GeneratedAt:      now,
		LastPollAt:       store.LastPoll(),
		TotalPolls:       0,
		TotalNotModified: 0,
		TotalErrors:      0,
		HitRatePct:       0,
		Repos:            nil,
		ActiveRuns:       []TopRunRow{},
		RecentRuns:       []TopRunRow{},
	}

	stats := store.PollStatsSnapshot()
	repoSet := collectTopRepos(cfg, stats)

	snap.Repos = make([]TopRepoRow, 0, len(repoSet))
	for _, repo := range repoSet {
		st := stats[repo]
		snap.TotalPolls += st.TotalPolls
		snap.TotalNotModified += st.NotModified
		snap.TotalErrors += st.Errors

		snap.Repos = append(snap.Repos, TopRepoRow{
			Repo:        repo,
			Path:        cfg.Repos[repo].Path,
			LastPollAt:  st.LastPollAt,
			TotalPolls:  st.TotalPolls,
			NotModified: st.NotModified,
			HitRatePct:  hitRatePct(st.NotModified, st.TotalPolls),
			Errors:      st.Errors,
		})
	}

	snap.HitRatePct = hitRatePct(snap.TotalNotModified, snap.TotalPolls)
	populateTopRuns(store, now, recentLimit, &snap)

	return snap
}

func collectTopRepos(cfg *config.Config, stats map[string]state.RepoPollStat) []string {
	set := collectActiveRepos(cfg)
	for repo := range stats {
		set[repo] = true
	}

	repos := make([]string, 0, len(set))
	for r := range set {
		repos = append(repos, r)
	}

	sort.Strings(repos)

	return repos
}

func populateTopRuns(
	store *state.Store,
	now time.Time,
	recentLimit int,
	snap *TopSnapshot,
) {
	allRuns := store.RecentRuns(0)

	for _, r := range allRuns {
		row := TopRunRow{
			ID:         r.ID,
			Rule:       r.Rule,
			Repo:       r.Repo,
			EventType:  r.EventType,
			Harness:    r.Harness,
			Status:     r.Status,
			StartedAt:  r.StartedAt,
			ElapsedMs:  0,
			DurationMs: r.DurationMs,
			ResumeCmd:  r.ResumeCmd,
			Error:      r.Error,
		}

		if r.Status == statusRunning {
			if !r.StartedAt.IsZero() {
				row.ElapsedMs = max(0, now.Sub(r.StartedAt).Milliseconds())
			}

			snap.ActiveRuns = append(snap.ActiveRuns, row)

			continue
		}

		if len(snap.RecentRuns) < recentLimit {
			snap.RecentRuns = append(snap.RecentRuns, row)
		}
	}
}

func hitRatePct(hits, total int64) float64 {
	if total <= 0 {
		return 0
	}

	return (float64(hits) / float64(total)) * percentScale
}

// RenderTop writes a formatted terminal dashboard view of snap to w.
func RenderTop(w io.Writer, snap TopSnapshot) {
	lastPoll := "never"
	if !snap.LastPollAt.IsZero() {
		lastPoll = formatRelativeAge(snap.GeneratedAt.Sub(snap.LastPollAt)) + " ago"
	}

	_, _ = fmt.Fprintf(
		w,
		"gh-dispatch top  |  Last poll: %s  |  304 hit rate: %.1f%% (%d/%d)  |  Active: %d\n",
		lastPoll,
		snap.HitRatePct,
		snap.TotalNotModified,
		snap.TotalPolls,
		len(snap.ActiveRuns),
	)
	_, _ = fmt.Fprintln(w, strings.Repeat("-", topDividerWidth))

	renderTopRepos(w, snap)
	renderTopActive(w, snap)
	renderTopRecent(w, snap)
}

func renderTopRepos(w io.Writer, snap TopSnapshot) {
	_, _ = fmt.Fprintf(w, "\nWatched Repos (%d):\n", len(snap.Repos))
	if len(snap.Repos) == 0 {
		_, _ = fmt.Fprintln(w, "  (none configured)")

		return
	}

	_, _ = fmt.Fprintf(
		w,
		"  %-32s  %-12s  %6s  %9s  %6s\n",
		"REPO",
		"LAST POLL",
		"POLLS",
		"304 HIT%",
		"ERRORS",
	)

	for _, r := range snap.Repos {
		pollAge := "never"
		if !r.LastPollAt.IsZero() {
			pollAge = formatRelativeAge(snap.GeneratedAt.Sub(r.LastPollAt)) + " ago"
		}

		_, _ = fmt.Fprintf(
			w,
			"  %-32s  %-12s  %6d  %8.1f%%  %6d\n",
			r.Repo,
			pollAge,
			r.TotalPolls,
			r.HitRatePct,
			r.Errors,
		)
	}
}

func renderTopActive(w io.Writer, snap TopSnapshot) {
	_, _ = fmt.Fprintf(w, "\nActive Runs (%d):\n", len(snap.ActiveRuns))
	if len(snap.ActiveRuns) == 0 {
		_, _ = fmt.Fprintln(w, "  (idle)")

		return
	}

	for _, r := range snap.ActiveRuns {
		elapsed := formatDurationMs(r.ElapsedMs)
		_, _ = fmt.Fprintf(
			w,
			"  [RUNNING %s]  id=%s  rule=%s  repo=%s  event=%s  harness=%s\n",
			elapsed,
			r.ID,
			r.Rule,
			r.Repo,
			r.EventType,
			r.Harness,
		)
	}
}

func renderTopRecent(w io.Writer, snap TopSnapshot) {
	_, _ = fmt.Fprintf(w, "\nRecent Runs (%d):\n", len(snap.RecentRuns))
	if len(snap.RecentRuns) == 0 {
		_, _ = fmt.Fprintln(w, "  (no completed runs yet)")

		return
	}

	for _, r := range snap.RecentRuns {
		age := unknownValue
		if !r.StartedAt.IsZero() {
			age = formatRelativeAge(snap.GeneratedAt.Sub(r.StartedAt)) + " ago"
		}

		dur := formatDurationMs(r.DurationMs)
		_, _ = fmt.Fprintf(
			w,
			"  %-10s  [%-11s]  %-6s  rule=%-16s  repo=%-24s  harness=%s\n",
			age,
			r.Status,
			dur,
			r.Rule,
			r.Repo,
			r.Harness,
		)
	}
}

func formatRelativeAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}

	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}

	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}

	hours := int(d.Hours())
	if hours < hoursPerDay {
		return fmt.Sprintf("%dh", hours)
	}

	return fmt.Sprintf("%dd", hours/hoursPerDay)
}

func formatDurationMs(ms int64) string {
	if ms < msPerSecond {
		return fmt.Sprintf("%dms", ms)
	}

	return (time.Duration(ms) * time.Millisecond).Round(time.Second).String()
}
