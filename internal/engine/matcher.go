// Package engine polls GitHub repositories, matches rules, manages worktrees, and dispatches harnesses.
package engine

import (
	"strings"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/github"
)

// MatchRule reports whether ev satisfies rule's enabled flag, repo, event, and filter criteria.
func MatchRule(rule config.RuleConfig, ev github.Event) bool {
	if !rule.IsEnabled() {
		return false
	}

	if !matchRepo(rule.Repos, ev.Repo) {
		return false
	}

	if !matchEvent(rule.Events, ev) {
		return false
	}

	return matchFilters(rule.Filters, ev)
}

func matchRepo(repos []string, repo string) bool {
	for _, r := range repos {
		if r == "*" || strings.EqualFold(r, repo) {
			return true
		}
	}

	return false
}

func matchEvent(patterns []string, ev github.Event) bool {
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}

		if pat == "*" {
			return true
		}

		if strings.EqualFold(pat, ev.Type) ||
			strings.EqualFold(pat, ev.RawType) ||
			strings.EqualFold(pat, ev.Category) {
			return true
		}

		if prefix, ok := strings.CutSuffix(pat, ".*"); ok {
			if strings.EqualFold(prefix, ev.Category) {
				return true
			}
		}
	}

	return false
}

func matchFilters(f config.FilterConfig, ev github.Event) bool {
	if (f.IgnoreDrafts && ev.IsDraft) || (f.IgnoreBots && ev.IsBot) {
		return false
	}

	if !matchAllowExclude(f.AuthorsInclude, f.AuthorsExclude, ev.Author) {
		return false
	}

	if !matchLabelFilters(f.LabelsInclude, f.LabelsExclude, ev.Labels) {
		return false
	}

	return matchBranchAndConclusion(f, ev)
}

func matchAllowExclude(include, exclude []string, val string) bool {
	if len(include) > 0 && !containsFold(include, val) {
		return false
	}

	if len(exclude) > 0 && containsFold(exclude, val) {
		return false
	}

	return true
}

func matchLabelFilters(include, exclude, labels []string) bool {
	if len(include) > 0 && !intersectsFold(include, labels) {
		return false
	}

	if len(exclude) > 0 && intersectsFold(exclude, labels) {
		return false
	}

	return true
}

func matchBranchAndConclusion(f config.FilterConfig, ev github.Event) bool {
	if len(f.BaseBranches) > 0 && !containsFold(f.BaseBranches, ev.BaseRef) {
		return false
	}

	if len(f.Branches) > 0 && !containsFold(f.Branches, ev.HeadRef) {
		return false
	}

	if len(f.Conclusions) > 0 && !containsFold(f.Conclusions, ev.Conclusion) {
		return false
	}

	return true
}

// NeedsWorkflowRuns reports whether any enabled rule for repo subscribes to workflow_run events.
func NeedsWorkflowRuns(cfg *config.Config, repo string) bool {
	for _, rule := range cfg.Rules {
		if !rule.IsEnabled() || !matchRepo(rule.Repos, repo) {
			continue
		}

		for _, pat := range rule.Events {
			p := strings.ToLower(strings.TrimSpace(pat))
			if p == "*" || p == "workflow_run" || strings.HasPrefix(p, "workflow_run.") {
				return true
			}
		}
	}

	return false
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}

	return false
}

func intersectsFold(want, have []string) bool {
	for _, w := range want {
		if containsFold(have, w) {
			return true
		}
	}

	return false
}
