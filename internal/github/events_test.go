package github_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/github"
)

func TestNormalizePullRequestEvent(t *testing.T) {
	t.Parallel()

	raw := github.RawRepoEvent{
		ID:   "12345",
		Type: "PullRequestEvent",
		Payload: []byte(`{
			"action": "opened",
			"pull_request": {
				"number": 42,
				"title": "Add watcher",
				"html_url": "https://github.com/acme/api/pull/42",
				"draft": true,
				"head": {"ref": "feat/watch", "sha": "abc123"},
				"base": {"ref": "main"},
				"labels": [{"name": "backend"}, {"name": "urgent"}]
			}
		}`),
	}
	raw.Actor.Login = "alice"

	ev := github.NormalizeRepoEvent("acme/api", raw)
	if ev.Type != "pull_request.opened" {
		t.Fatalf("expected pull_request.opened, got %q", ev.Type)
	}

	if ev.Number != 42 || ev.HeadRef != "feat/watch" || ev.BaseRef != "main" || !ev.IsDraft {
		t.Fatalf("unexpected fields: %+v", ev)
	}

	if len(ev.Labels) != 2 || ev.Labels[0] != "backend" {
		t.Fatalf("unexpected labels: %+v", ev.Labels)
	}
}

func TestNormalizeArbitraryEventName(t *testing.T) {
	t.Parallel()

	custom := github.RawRepoEvent{
		ID:      "99",
		Type:    "PullRequestReviewCommentEvent",
		Payload: []byte(`{"action":"created"}`),
	}

	ev := github.NormalizeRepoEvent("acme/api", custom)
	if ev.Type != "pull_request_review_comment.created" {
		t.Fatalf("expected pull_request_review_comment.created, got %q", ev.Type)
	}
}

func TestClientETagCaching(t *testing.T) {
	t.Parallel()

	calls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++

		if r.Header.Get("If-None-Match") == `"etag-1"` {
			w.WriteHeader(http.StatusNotModified)

			return
		}

		w.Header().Set("ETag", `"etag-1"`)

		if _, err := w.Write(
			[]byte(
				`[{"id":"1","type":"PushEvent","actor":{"login":"bob"},"payload":{"ref":"refs/heads/main","head":"deadbeef"}}]`,
			),
		); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer srv.Close()

	client := github.NewClient(srv.URL, github.StaticTokenProvider{Value: "test-token"})

	res1, err := client.PollRepoEvents(t.Context(), "acme/api", "")
	if err != nil {
		t.Fatalf("poll 1 failed: %v", err)
	}

	if res1.NotModified || len(res1.Events) != 1 || res1.ETag != `"etag-1"` {
		t.Fatalf("unexpected poll 1 result: %+v", res1)
	}

	res2, err := client.PollRepoEvents(t.Context(), "acme/api", res1.ETag)
	if err != nil {
		t.Fatalf("poll 2 failed: %v", err)
	}

	if !res2.NotModified || len(res2.Events) != 0 {
		t.Fatalf("expected 304 NotModified, got %+v", res2)
	}

	if calls != 2 {
		t.Fatalf("expected 2 HTTP calls, got %d", calls)
	}
}

func newFixtureServer(t *testing.T, wantPath, body string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wantPath {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
}

func TestClientFetchPullRequest(t *testing.T) {
	t.Parallel()

	srv := newFixtureServer(
		t,
		"/repos/acme/api/pulls/7",
		`{"number":7,"title":"Fix bug","html_url":"https://github.com/acme/api/pull/7","head":{"ref":"fix/x","sha":"abc"},"base":{"ref":"main"},"user":{"login":"alice"}}`,
	)
	defer srv.Close()

	client := github.NewClient(srv.URL, github.StaticTokenProvider{Value: "tok"})

	ev, err := client.FetchPullRequest(t.Context(), "acme/api", 7, "")
	if err != nil {
		t.Fatalf("FetchPullRequest failed: %v", err)
	}

	if ev.Type != "pull_request.opened" || ev.HeadRef != "fix/x" || ev.Author != "alice" {
		t.Fatalf("unexpected PR event: %+v", ev)
	}
}

func TestClientFetchIssue(t *testing.T) {
	t.Parallel()

	srv := newFixtureServer(
		t,
		"/repos/acme/api/issues/9",
		`{"number":9,"title":"Crash","html_url":"https://github.com/acme/api/issues/9","user":{"login":"bob"}}`,
	)
	defer srv.Close()

	client := github.NewClient(srv.URL, github.StaticTokenProvider{Value: "tok"})

	ev, err := client.FetchIssue(t.Context(), "acme/api", 9, "")
	if err != nil {
		t.Fatalf("FetchIssue failed: %v", err)
	}

	if ev.Type != "issues.opened" || ev.Number != 9 || ev.Author != "bob" {
		t.Fatalf("unexpected issue event: %+v", ev)
	}
}
