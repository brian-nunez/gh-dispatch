package harness_test

import (
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/harness"
)

func TestParseUsageFromClaudeAndCodex(t *testing.T) {
	t.Parallel()

	claudeOut := `{"type":"result","session_id":"sess-1","total_cost_usd":0.0425,` +
		`"usage":{"input_tokens":1200,"output_tokens":350,"cache_read_input_tokens":8000}}`

	cu := harness.ParseUsage(claudeOut)
	if cu.InputTokens != 1200 || cu.OutputTokens != 350 || cu.CachedTokens != 8000 {
		t.Fatalf("unexpected claude token usage: %+v", cu)
	}

	if cu.TotalTokens != 1550 || cu.CostUSD != 0.0425 {
		t.Fatalf("unexpected claude totals/cost: %+v", cu)
	}

	// Multi-turn Codex NDJSON should sum usage across turns and ignore prose cost strings.
	codexNDJSON := `{"type":"thread.started","thread_id":"th-1"}` + "\n" +
		`{"type":"item.completed","item":{"type":"agent_message","text":"Estimated total cost: $9.99"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":200,"output_tokens":100}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":3000,"cached_input_tokens":800,"output_tokens":400}}`

	xu := harness.ParseUsage(codexNDJSON)
	if xu.InputTokens != 4000 || xu.OutputTokens != 500 || xu.CachedTokens != 1000 ||
		xu.TotalTokens != 4500 || xu.CostUSD != 0 {
		t.Fatalf("unexpected multi-turn codex usage: %+v", xu)
	}

	plain := "Review complete.\ntokens used\n12,345\ntotal cost: $0.12\n"

	pu := harness.ParseUsage(plain)
	if pu.TotalTokens != 12345 || pu.CostUSD != 0.12 {
		t.Fatalf("unexpected plain text usage: %+v", pu)
	}
}

func TestParseVerdictJSONCodexAndScopedSummary(t *testing.T) {
	t.Parallel()

	claudeJSON := `{"type":"result","result":"- **Summary:** earlier body summary\n\n## Review Verdict\n- **Verdict:** ` +
		"`APPROVE`" + `\n- **Blockers:** 0\n- **Warnings:** 1\n- **Summary:** Clean PR with one minor nit.\n"}`

	cv := harness.ParseVerdict(claudeJSON)
	if cv.Decision != "APPROVE" || cv.Blockers != 0 || cv.Warnings != 1 ||
		cv.Summary != "Clean PR with one minor nit." {
		t.Fatalf("unexpected claude verdict: %+v", cv)
	}

	// Codex NDJSON nests agent_message under item.text and may have trailing non-verdict events.
	codexNDJSON := `{"type":"item.completed","item":{"type":"agent_message","text":"## Review Verdict\n- **Verdict:** ` +
		"`REQUEST_CHANGES`" + `\n- **Blockers:** 2\n- **Warnings:** 1\n- **Summary:** Fix race.\n"}}` + "\n" +
		`{"type":"status","message":"completed"}`

	xv := harness.ParseVerdict(codexNDJSON)
	if xv.Decision != "REQUEST_CHANGES" || xv.Blockers != 2 || xv.Warnings != 1 ||
		xv.Summary != "Fix race." {
		t.Fatalf("unexpected codex NDJSON verdict: %+v", xv)
	}

	if empty := harness.ParseVerdict("No verdict section here"); empty.Decision != "" {
		t.Fatalf("expected empty verdict, got %+v", empty)
	}
}

func TestParseT3ThreadShow(t *testing.T) {
	t.Parallel()

	raw := `{"thread":{"status":"completed","createdAt":"2027-01-02T04:34:31Z","updatedAt":"2027-01-02T04:37:53Z"},` +
		`"messages":[{"role":"user","text":"review"},{"role":"assistant","text":"Done.\n\n## Review Verdict\n- **Verdict:** ` +
		"`APPROVE`" + `\n- **Blockers:** 0\n- **Warnings:** 1\n- **Summary:** Looks good.\n"}]}`

	tel, err := harness.ParseT3ThreadShow(raw)
	if err != nil {
		t.Fatalf("ParseT3ThreadShow failed: %v", err)
	}

	if tel.Status != "completed" || tel.DurationMs != 202000 {
		t.Fatalf("unexpected thread status/duration: %+v", tel)
	}

	if tel.Verdict.Decision != "APPROVE" || tel.Verdict.Warnings != 1 ||
		tel.Verdict.Summary != "Looks good." {
		t.Fatalf("unexpected thread verdict: %+v", tel.Verdict)
	}
}

func TestParseT3Usage(t *testing.T) {
	t.Parallel()

	raw := `{"sinceDay":"2027-01-01","untilDay":"2027-01-02","buckets":[` +
		`{"day":"2027-01-01","provider":"antigravity","model":"gemini-4-neon",` +
		`"totals":{"uncachedInputTokens":1000,"cachedInputTokens":5000,"cacheCreationTokens":0,"outputTokens":200,"reasoningTokens":50},` +
		`"costUsd":1.25,"cacheSavingsUsd":4.50,"sessions":3},` +
		`{"day":"2027-01-02","provider":"claude","model":"claude-opus-5-5",` +
		`"totals":{"uncachedInputTokens":500,"cachedInputTokens":1000,"cacheCreationTokens":250,"outputTokens":100,"reasoningTokens":25},` +
		`"costUsd":0.75,"cacheSavingsUsd":1.50,"sessions":2}]}`

	u, err := harness.ParseT3Usage(raw)
	if err != nil {
		t.Fatalf("ParseT3Usage failed: %v", err)
	}

	if u.SinceDay != "2027-01-01" || u.UntilDay != "2027-01-02" || len(u.Buckets) != 2 {
		t.Fatalf("unexpected T3 usage window/buckets: %+v", u)
	}

	if u.TotalTokens != 8125 || u.CachedTokens != 6250 || u.OutputTokens != 300 ||
		u.ReasoningTokens != 75 || u.CostUSD != 2.0 || u.CacheSavingsUSD != 6.0 {
		t.Fatalf("unexpected T3 usage totals: %+v", u)
	}
}
