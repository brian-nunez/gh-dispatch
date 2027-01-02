package engine

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/github"
	"github.com/brian-nunez/gh-dispatch/internal/state"
)

const (
	prStateOpen   = "open"
	prStateMerged = "merged"
	prStateClosed = "closed"
	unknownValue  = "unknown"
	prURLMatches  = 2
)

// PRStatusFetcher queries live GitHub status for a pull request.
type PRStatusFetcher interface {
	FetchPullRequestStatus(
		ctx context.Context,
		repo string,
		number int,
	) (github.PullRequestStatus, error)
}

// ReviewOptions controls filtering and acknowledgment behavior for CollectReviews.
type ReviewOptions struct {
	IncludeAll bool
	Peek       bool
}

// ReviewItem summarizes the live PR state and most recent dispatch review for a PR.
type ReviewItem struct {
	Repo           string    `json:"repo"`
	Number         int       `json:"number"`
	Title          string    `json:"title,omitempty"`
	URL            string    `json:"url"`
	PRState        string    `json:"pr_state"` // "open" | "merged" | "closed" | "unknown"
	IsDraft        bool      `json:"is_draft"`
	Author         string    `json:"author,omitempty"`
	HeadRef        string    `json:"head_ref,omitempty"`
	BaseRef        string    `json:"base_ref,omitempty"`
	HeadSHA        string    `json:"head_sha,omitempty"`
	ReviewedSHA    string    `json:"reviewed_sha,omitempty"`
	Stale          bool      `json:"stale"`
	ReviewCount    int       `json:"review_count"`
	LastReviewAt   time.Time `json:"last_review_at"`
	Rule           string    `json:"rule"`
	Harness        string    `json:"harness"`
	RunStatus      string    `json:"run_status"`
	Verdict        string    `json:"verdict,omitempty"`
	Blockers       int       `json:"blockers,omitempty"`
	Warnings       int       `json:"warnings,omitempty"`
	VerdictSummary string    `json:"verdict_summary,omitempty"`
	SessionID      string    `json:"session_id,omitempty"`
	ResumeCmd      string    `json:"resume_cmd,omitempty"`
	Error          string    `json:"error,omitempty"`
	Acknowledged   bool      `json:"acknowledged"`
	StatusFetchOK  bool      `json:"status_fetch_ok"`
}

// ReviewSummary groups active open PRs and newly merged/closed PRs reported once.
type ReviewSummary struct {
	Open      []ReviewItem `json:"open"`
	Completed []ReviewItem `json:"completed"`
}

type prRunGroup struct {
	key    string
	repo   string
	number int
	latest state.RunRecord
	count  int
}

// CollectReviews resolves live GitHub PR status for reviewed PRs in store.
// Merged or closed PRs are returned once in Completed and then acknowledged so they
// are omitted on future calls (unless opts.Peek or opts.IncludeAll is set).
func CollectReviews(
	ctx context.Context,
	store *state.Store,
	fetcher PRStatusFetcher,
	opts ReviewOptions,
) (ReviewSummary, error) {
	groups := groupPRRuns(store.RecentRuns(0))
	summary := ReviewSummary{
		Open:      []ReviewItem{},
		Completed: []ReviewItem{},
	}

	acknowledgedAny := false

	for _, g := range groups {
		alreadyAcked := store.IsPRAcknowledged(g.key)
		if alreadyAcked && !opts.IncludeAll {
			continue
		}

		item := buildReviewItem(ctx, g, fetcher, alreadyAcked)

		if item.PRState == prStateMerged || item.PRState == prStateClosed {
			if !alreadyAcked && !opts.Peek {
				store.AcknowledgePR(g.key, item.PRState)

				acknowledgedAny = true
			}

			summary.Completed = append(summary.Completed, item)

			continue
		}

		summary.Open = append(summary.Open, item)
	}

	if acknowledgedAny {
		if err := store.Save(); err != nil {
			return summary, fmt.Errorf("save acknowledged PR state: %w", err)
		}
	}

	return summary, nil
}

func buildReviewItem(
	ctx context.Context,
	g prRunGroup,
	fetcher PRStatusFetcher,
	alreadyAcked bool,
) ReviewItem {
	item := ReviewItem{
		Repo:           g.repo,
		Number:         g.number,
		Title:          "",
		URL:            g.latest.EventURL,
		PRState:        unknownValue,
		IsDraft:        false,
		Author:         "",
		HeadRef:        "",
		BaseRef:        "",
		HeadSHA:        "",
		ReviewedSHA:    g.latest.HeadSHA,
		Stale:          false,
		ReviewCount:    g.count,
		LastReviewAt:   g.latest.StartedAt,
		Rule:           g.latest.Rule,
		Harness:        g.latest.Harness,
		RunStatus:      g.latest.Status,
		Verdict:        g.latest.Verdict,
		Blockers:       g.latest.Blockers,
		Warnings:       g.latest.Warnings,
		VerdictSummary: g.latest.VerdictSummary,
		SessionID:      g.latest.SessionID,
		ResumeCmd:      g.latest.ResumeCmd,
		Error:          g.latest.Error,
		Acknowledged:   alreadyAcked,
		StatusFetchOK:  false,
	}

	live, err := fetcher.FetchPullRequestStatus(ctx, g.repo, g.number)
	if err != nil {
		if item.Error == "" {
			item.Error = err.Error()
		}

		return item
	}

	applyLivePRStatus(&item, live)

	return item
}

func applyLivePRStatus(item *ReviewItem, live github.PullRequestStatus) {
	item.StatusFetchOK = true
	item.Title = live.Title
	item.PRState = live.State
	item.IsDraft = live.IsDraft
	item.Author = live.Author
	item.HeadRef = live.HeadRef
	item.BaseRef = live.BaseRef
	item.HeadSHA = live.HeadSHA

	if live.URL != "" {
		item.URL = live.URL
	}

	if item.PRState == prStateOpen && live.HeadSHA != "" && item.ReviewedSHA != "" {
		item.Stale = live.HeadSHA != item.ReviewedSHA
	}
}

func groupPRRuns(runs []state.RunRecord) []prRunGroup {
	byKey := map[string]int{}
	groups := make([]prRunGroup, 0, len(runs))

	for _, rec := range runs {
		if rec.Status == "dry_run" || rec.Repo == "" {
			continue
		}

		num := extractPRNumber(rec)
		if num <= 0 {
			continue
		}

		key := state.PRKey(rec.Repo, num)
		if idx, exists := byKey[key]; exists {
			groups[idx].count++

			continue
		}

		byKey[key] = len(groups)
		groups = append(groups, prRunGroup{
			key:    key,
			repo:   rec.Repo,
			number: num,
			latest: rec,
			count:  1,
		})
	}

	return groups
}

var prURLRe = regexp.MustCompile(`/pull/([0-9]+)(?:$|[/?#])`)

func extractPRNumber(rec state.RunRecord) int {
	if strings.HasPrefix(rec.EventType, "pull_request") && rec.EventNumber > 0 {
		return rec.EventNumber
	}

	if m := prURLRe.FindStringSubmatch(rec.EventURL); len(m) == prURLMatches {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}

	return 0
}
