// Package github polls GitHub repository events and Actions workflow runs with ETag caching.
package github

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Event is the normalized representation of any GitHub repository or workflow event.
type Event struct {
	ID         string         `json:"id"`
	Repo       string         `json:"repo"`
	RawType    string         `json:"raw_type"`
	Category   string         `json:"category"`
	Action     string         `json:"action"`
	Type       string         `json:"type"`
	CreatedAt  time.Time      `json:"created_at"`
	Author     string         `json:"author"`
	IsBot      bool           `json:"is_bot"`
	IsDraft    bool           `json:"is_draft"`
	Number     int            `json:"number"`
	Title      string         `json:"title"`
	URL        string         `json:"url"`
	HeadRef    string         `json:"head_ref"`
	BaseRef    string         `json:"base_ref"`
	HeadSHA    string         `json:"head_sha"`
	Labels     []string       `json:"labels,omitempty"`
	Conclusion string         `json:"conclusion,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
}

// RawRepoEvent matches GitHub's GET /repos/{owner}/{repo}/events item shape.
type RawRepoEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	Actor     struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"actor"`
	Repo struct {
		Name string `json:"name"`
	} `json:"repo"`
	Payload json.RawMessage `json:"payload"`
}

// RawWorkflowRun matches GitHub's GET /repos/{owner}/{repo}/actions/runs item shape.
type RawWorkflowRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HTMLURL    string    `json:"html_url"`
	HeadBranch string    `json:"head_branch"`
	HeadSHA    string    `json:"head_sha"`
	RunNumber  int       `json:"run_number"`
	UpdatedAt  time.Time `json:"updated_at"`
	CreatedAt  time.Time `json:"created_at"`
	Actor      struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"actor"`
}

// NormalizeRepoEvent converts a raw GitHub repository event into a normalized Event.
func NormalizeRepoEvent(repo string, raw RawRepoEvent) Event {
	category := normalizeEventCategory(raw.Type)
	ev := Event{
		ID:         "evt:" + raw.ID,
		Repo:       repo,
		RawType:    raw.Type,
		Category:   category,
		Action:     "",
		Type:       category,
		CreatedAt:  raw.CreatedAt,
		Author:     raw.Actor.Login,
		IsBot:      isBotUser(raw.Actor.Login, raw.Actor.Type),
		IsDraft:    false,
		Number:     0,
		Title:      "",
		URL:        "",
		HeadRef:    "",
		BaseRef:    "",
		HeadSHA:    "",
		Labels:     nil,
		Conclusion: "",
		Payload:    nil,
	}

	if raw.Repo.Name != "" && ev.Repo == "" {
		ev.Repo = raw.Repo.Name
	}

	var payload map[string]any
	if len(raw.Payload) > 0 {
		if err := json.Unmarshal(raw.Payload, &payload); err == nil {
			ev.Payload = payload
		}
	}

	if action := strField(payload, "action"); action != "" {
		ev.Action = action
		ev.Type = category + "." + action
	}

	extractPayloadFields(&ev, payload)

	return ev
}

// NormalizeWorkflowRun converts a GitHub Actions workflow run into a normalized Event.
func NormalizeWorkflowRun(repo string, run RawWorkflowRun) Event {
	action := run.Status
	if action == "" {
		action = "updated"
	}

	ts := run.UpdatedAt
	if ts.IsZero() {
		ts = run.CreatedAt
	}

	return Event{
		ID:         "wfr:" + strconv.FormatInt(run.ID, 10) + ":" + action,
		Repo:       repo,
		RawType:    "WorkflowRunEvent",
		Category:   "workflow_run",
		Action:     action,
		Type:       "workflow_run." + action,
		CreatedAt:  ts,
		Author:     run.Actor.Login,
		IsBot:      isBotUser(run.Actor.Login, run.Actor.Type),
		IsDraft:    false,
		Number:     run.RunNumber,
		Title:      run.Name,
		URL:        run.HTMLURL,
		HeadRef:    run.HeadBranch,
		BaseRef:    "",
		HeadSHA:    run.HeadSHA,
		Labels:     nil,
		Conclusion: run.Conclusion,
		Payload:    nil,
	}
}

func extractPayloadFields(ev *Event, payload map[string]any) {
	if payload == nil {
		return
	}

	extractPRFields(ev, mapField(payload, "pull_request"))
	extractIssueFields(ev, mapField(payload, "issue"))
	extractCommentAndReviewFields(ev, payload)
	extractReleaseFields(ev, mapField(payload, "release"))
	extractRefAndFallbackURL(ev, payload)
}

func extractPRFields(ev *Event, pr map[string]any) {
	if pr == nil {
		return
	}

	ev.Number = intFromAny(pr["number"])
	ev.Title = strField(pr, "title")
	ev.URL = strField(pr, "html_url")
	ev.IsDraft = boolField(pr, "draft")

	if head := mapField(pr, "head"); head != nil {
		ev.HeadRef = strField(head, "ref")
		ev.HeadSHA = strField(head, "sha")
	}

	if base := mapField(pr, "base"); base != nil {
		ev.BaseRef = strField(base, "ref")
	}

	ev.Labels = extractLabels(pr["labels"])

	if user := mapField(pr, "user"); user != nil && ev.Author == "" {
		ev.Author = strField(user, "login")
		ev.IsBot = isBotUser(ev.Author, strField(user, "type"))
	}
}

func extractIssueFields(ev *Event, issue map[string]any) {
	if issue == nil {
		return
	}

	if ev.Number == 0 {
		ev.Number = intFromAny(issue["number"])
	}

	if ev.Title == "" {
		ev.Title = strField(issue, "title")
	}

	if ev.URL == "" {
		ev.URL = strField(issue, "html_url")
	}

	if len(ev.Labels) == 0 {
		ev.Labels = extractLabels(issue["labels"])
	}
}

func extractCommentAndReviewFields(ev *Event, payload map[string]any) {
	if comment := mapField(payload, "comment"); comment != nil {
		if u := strField(comment, "html_url"); u != "" {
			ev.URL = u
		}
	}

	if review := mapField(payload, "review"); review != nil {
		if u := strField(review, "html_url"); u != "" {
			ev.URL = u
		}

		if state := strField(review, "state"); state != "" && ev.Conclusion == "" {
			ev.Conclusion = strings.ToLower(state)
		}
	}
}

func extractReleaseFields(ev *Event, release map[string]any) {
	if release == nil {
		return
	}

	if ev.Title == "" {
		ev.Title = strField(release, "name")
	}

	if ev.URL == "" {
		ev.URL = strField(release, "html_url")
	}

	if ev.HeadRef == "" {
		ev.HeadRef = strField(release, "tag_name")
	}

	ev.IsDraft = boolField(release, "draft")
}

func extractRefAndFallbackURL(ev *Event, payload map[string]any) {
	if ref := strField(payload, "ref"); ref != "" && ev.HeadRef == "" {
		ev.HeadRef = strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
	}

	if head := strField(payload, "head"); head != "" && ev.HeadSHA == "" {
		ev.HeadSHA = head
	}

	if ev.URL == "" && ev.Repo != "" {
		if ev.HeadSHA != "" {
			ev.URL = "https://github.com/" + ev.Repo + "/commit/" + ev.HeadSHA
		} else {
			ev.URL = "https://github.com/" + ev.Repo
		}
	}
}

func normalizeEventCategory(rawType string) string {
	trimmed := strings.TrimSuffix(rawType, "Event")
	if trimmed == "" {
		return "unknown"
	}

	var out strings.Builder

	for i, r := range trimmed {
		if unicode.IsUpper(r) {
			if i > 0 {
				out.WriteByte('_')
			}

			out.WriteRune(unicode.ToLower(r))
		} else {
			out.WriteRune(r)
		}
	}

	return out.String()
}

func isBotUser(login, userType string) bool {
	if strings.EqualFold(userType, "Bot") {
		return true
	}

	return strings.HasSuffix(strings.ToLower(login), "[bot]")
}

func mapField(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}

	sub, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}

	return sub
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}

	val, ok := m[key].(string)
	if !ok {
		return ""
	}

	return val
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}

	val, ok := m[key].(bool)
	if !ok {
		return false
	}

	return val
}

func extractLabels(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}

	labels := make([]string, 0, len(items))
	for _, item := range items {
		if m, isMap := item.(map[string]any); isMap {
			if name := strField(m, "name"); name != "" {
				labels = append(labels, name)
			}
		}
	}

	return labels
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}
