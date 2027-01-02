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

	codexNDJSON := `{"type":"thread.started","thread_id":"th-1"}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":4000,"cached_input_tokens":1000,"output_tokens":500}}`

	xu := harness.ParseUsage(codexNDJSON)
	if xu.InputTokens != 4000 || xu.OutputTokens != 500 || xu.CachedTokens != 1000 ||
		xu.TotalTokens != 4500 {
		t.Fatalf("unexpected codex usage: %+v", xu)
	}

	plain := "Review complete.\ntokens used\n12,345\ntotal cost: $0.12\n"

	pu := harness.ParseUsage(plain)
	if pu.TotalTokens != 12345 || pu.CostUSD != 0.12 {
		t.Fatalf("unexpected plain text usage: %+v", pu)
	}
}

func TestParseVerdictJSONAndMarkdown(t *testing.T) {
	t.Parallel()

	claudeJSON := `{"type":"result","result":"Looks solid.\n\n## Review Verdict\n- **Verdict:** ` +
		"`APPROVE`" + `\n- **Blockers:** 0\n- **Warnings:** 1\n- **Summary:** Clean PR with one minor nit.\n"}`

	cv := harness.ParseVerdict(claudeJSON)
	if cv.Decision != "APPROVE" || cv.Blockers != 0 || cv.Warnings != 1 ||
		cv.Summary != "Clean PR with one minor nit." {
		t.Fatalf("unexpected claude verdict: %+v", cv)
	}

	plainMD := "## Review Verdict\n- **Verdict:** `REQUEST_CHANGES`\n- **Blockers:** 2\n- **Warnings:** 3\n- **Summary:** Fix nil deref.\n"

	mv := harness.ParseVerdict(plainMD)
	if mv.Decision != "REQUEST_CHANGES" || mv.Blockers != 2 || mv.Warnings != 3 {
		t.Fatalf("unexpected markdown verdict: %+v", mv)
	}

	if empty := harness.ParseVerdict("No verdict section here"); empty.Decision != "" {
		t.Fatalf("expected empty verdict, got %+v", empty)
	}
}
