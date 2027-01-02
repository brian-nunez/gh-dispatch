package harness

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	regexMatchPairs = 2
	jsonTypeResult  = "result"
)

// Usage captures token consumption and USD cost extracted from harness output.
type Usage struct {
	InputTokens  int64   `json:"input_tokens,omitempty"`
	OutputTokens int64   `json:"output_tokens,omitempty"`
	CachedTokens int64   `json:"cached_tokens,omitempty"`
	TotalTokens  int64   `json:"total_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

// Verdict captures a parsed standard "## Review Verdict" block from harness output.
type Verdict struct {
	Decision string `json:"decision,omitempty"`
	Blockers int    `json:"blockers,omitempty"`
	Warnings int    `json:"warnings,omitempty"`
	Summary  string `json:"summary,omitempty"`
}

var (
	verdictDecisionRe = regexp.MustCompile(
		`(?im)^\s*-\s*\*{0,2}Verdict:?\*{0,2}:?\s*` + "`?" + `(APPROVE|REQUEST_CHANGES|NEEDS_HUMAN)` + "`?",
	)
	verdictBlockersRe = regexp.MustCompile(
		`(?im)^\s*-\s*\*{0,2}Blockers:?\*{0,2}:?\s*` + "`?" + `([0-9]+)` + "`?",
	)
	verdictWarningsRe = regexp.MustCompile(
		`(?im)^\s*-\s*\*{0,2}Warnings:?\*{0,2}:?\s*` + "`?" + `([0-9]+)` + "`?",
	)
	verdictSummaryRe = regexp.MustCompile(
		`(?im)^\s*-\s*\*{0,2}Summary:?\*{0,2}:?\s*(.+)$`,
	)
	plainTokensRe = regexp.MustCompile(`(?i)tokens\s+used[\s:]+([0-9,]+)`)
	plainCostRe   = regexp.MustCompile(
		`(?i)(?:total[_\s]+)?cost(?:[_\s]+usd)?[\s:]+\$?([0-9]+(?:\.[0-9]+)?)`,
	)
)

// ParseUsage extracts token counts and USD cost from JSON, NDJSON, or plain-text harness output.
// Cumulative "result" JSON objects take precedence; otherwise per-turn JSON usage objects are summed.
func ParseUsage(raw string) Usage {
	var u Usage
	if strings.TrimSpace(raw) == "" {
		return u
	}

	objs := extractJSONObjects(raw)
	if len(objs) == 0 {
		parsePlainTextUsage(raw, &u)

		return u
	}

	u = parseJSONUsage(objs)
	if u.TotalTokens == 0 && (u.InputTokens > 0 || u.OutputTokens > 0) {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}

	return u
}

func parseJSONUsage(objs []map[string]any) Usage {
	var (
		summed     Usage
		cumulative Usage
		hasResult  bool
	)

	for _, obj := range objs {
		evUsage := extractUsageFromJSON(obj)
		if !hasAnyUsage(evUsage) {
			continue
		}

		if t, ok := obj["type"].(string); ok && t == jsonTypeResult {
			cumulative = evUsage
			hasResult = true

			continue
		}

		addUsage(&summed, evUsage)
	}

	if hasResult {
		return cumulative
	}

	return summed
}

func hasAnyUsage(u Usage) bool {
	return u.InputTokens > 0 ||
		u.OutputTokens > 0 ||
		u.CachedTokens > 0 ||
		u.TotalTokens > 0 ||
		u.CostUSD > 0
}

func addUsage(dst *Usage, add Usage) {
	dst.InputTokens += add.InputTokens
	dst.OutputTokens += add.OutputTokens
	dst.CachedTokens += add.CachedTokens
	dst.TotalTokens += add.TotalTokens
	dst.CostUSD += add.CostUSD
}

func parsePlainTextUsage(raw string, u *Usage) {
	if u.TotalTokens == 0 {
		if m := plainTokensRe.FindStringSubmatch(raw); len(m) == regexMatchPairs {
			cleaned := strings.ReplaceAll(m[1], ",", "")
			if n, err := strconv.ParseInt(cleaned, 10, 64); err == nil && n > 0 {
				u.TotalTokens = n
			}
		}
	}

	if u.CostUSD == 0 {
		if m := plainCostRe.FindStringSubmatch(raw); len(m) == regexMatchPairs {
			if c, err := strconv.ParseFloat(m[1], 64); err == nil && c > 0 {
				u.CostUSD = c
			}
		}
	}
}

// ParseVerdict extracts the standard Review Verdict section from harness output,
// scanning JSON/NDJSON assistant message candidates (including nested item.text) in reverse order.
func ParseVerdict(raw string) Verdict {
	var zero Verdict
	if strings.TrimSpace(raw) == "" {
		return zero
	}

	for _, candidate := range extractTextCandidates(raw) {
		if v, ok := parseVerdictFromText(candidate); ok {
			return v
		}
	}

	return zero
}

func parseVerdictFromText(text string) (Verdict, bool) {
	var v Verdict

	loc := verdictDecisionRe.FindStringSubmatchIndex(text)
	if len(loc) < regexMatchPairs*2 {
		return v, false
	}

	v.Decision = strings.ToUpper(strings.TrimSpace(text[loc[2]:loc[3]]))
	section := text[loc[0]:]

	if bm := verdictBlockersRe.FindStringSubmatch(section); len(bm) == regexMatchPairs {
		if n, err := strconv.Atoi(bm[1]); err == nil && n >= 0 {
			v.Blockers = n
		}
	}

	if wm := verdictWarningsRe.FindStringSubmatch(section); len(wm) == regexMatchPairs {
		if n, err := strconv.Atoi(wm[1]); err == nil && n >= 0 {
			v.Warnings = n
		}
	}

	if sm := verdictSummaryRe.FindStringSubmatch(section); len(sm) == regexMatchPairs {
		v.Summary = strings.TrimSpace(sm[1])
	}

	return v, true
}

func extractTextCandidates(raw string) []string {
	objs := extractJSONObjects(raw)
	candidates := make([]string, 0, len(objs)+1)

	for _, obj := range slices.Backward(objs) {
		if item, ok := obj["item"].(map[string]any); ok {
			if s, isStr := item["text"].(string); isStr && strings.TrimSpace(s) != "" {
				candidates = append(candidates, s)
			}
		}

		for _, key := range []string{"result", "output", "message", "text"} {
			if s, ok := obj[key].(string); ok && strings.TrimSpace(s) != "" {
				candidates = append(candidates, s)
			}
		}
	}

	candidates = append(candidates, raw)

	return candidates
}

func extractJSONObjects(raw string) []map[string]any {
	var single map[string]any
	if err := json.Unmarshal([]byte(raw), &single); err == nil && single != nil {
		return []map[string]any{single}
	}

	var objs []map[string]any

	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}

		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err == nil && m != nil {
			objs = append(objs, m)
		}
	}

	return objs
}

func extractUsageFromJSON(obj map[string]any) Usage {
	var dst Usage
	if cost := floatFromAny(obj, "total_cost_usd", "cost_usd", "costUSD"); cost > 0 {
		dst.CostUSD = cost
	}

	applyUsageMap(&dst, obj)

	if nested, ok := obj["usage"].(map[string]any); ok {
		applyUsageMap(&dst, nested)
	}

	return dst
}

func applyUsageMap(dst *Usage, m map[string]any) {
	if in := int64FromAny(m, "input_tokens", "inputTokens", "prompt_tokens"); in > 0 {
		dst.InputTokens = in
	}

	if out := int64FromAny(m, "output_tokens", "outputTokens", "completion_tokens"); out > 0 {
		dst.OutputTokens = out
	}

	cached := int64FromAny(m, "cached_input_tokens", "cached_tokens", "cachedTokens")
	cached += int64FromAny(m, "cache_read_input_tokens")
	cached += int64FromAny(m, "cache_creation_input_tokens")

	if cached > 0 {
		dst.CachedTokens = cached
	}

	if total := int64FromAny(m, "total_tokens", "totalTokens"); total > 0 {
		dst.TotalTokens = total
	}
}

func int64FromAny(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			if v > 0 {
				return int64(v)
			}
		case int64:
			if v > 0 {
				return v
			}
		case int:
			if v > 0 {
				return int64(v)
			}
		}
	}

	return 0
}

func floatFromAny(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			if v > 0 {
				return v
			}
		case int64:
			if v > 0 {
				return float64(v)
			}
		case int:
			if v > 0 {
				return float64(v)
			}
		}
	}

	return 0
}
