package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPIBaseURL  = "https://api.github.com"
	defaultHTTPTimeout = 20 * time.Second
	maxResponseBytes   = 4 << 20
)

var (
	// ErrEmptyToken is returned when an auth provider resolves an empty GitHub token.
	ErrEmptyToken = errors.New("empty GitHub auth token")
	// ErrUnexpectedStatus is returned when GitHub returns a non-2xx/304 HTTP status.
	ErrUnexpectedStatus = errors.New("unexpected GitHub HTTP status")
)

// TokenProvider supplies a GitHub API bearer token.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
}

// StaticTokenProvider returns a fixed token value (primarily for tests).
type StaticTokenProvider struct {
	Value string
}

// Token returns the configured static token.
func (p StaticTokenProvider) Token(context.Context) (string, error) {
	return p.Value, nil
}

// EnvTokenProvider reads a GitHub token from a named environment variable.
type EnvTokenProvider struct {
	EnvVar string
}

// Token reads and returns the token from EnvVar.
func (p EnvTokenProvider) Token(context.Context) (string, error) {
	val := strings.TrimSpace(os.Getenv(p.EnvVar))
	if val == "" {
		return "", fmt.Errorf("%w: environment variable %s is empty", ErrEmptyToken, p.EnvVar)
	}

	return val, nil
}

// GHCLITokenProvider retrieves and caches a token from `gh auth token`.
type GHCLITokenProvider struct {
	mu    sync.Mutex
	token string
}

// Token runs `gh auth token` once and caches the resulting token.
func (p *GHCLITokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.token != "" {
		return p.token, nil
	}

	cmd := exec.CommandContext(ctx, "gh", "auth", "token")

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("run gh auth token: %w", err)
	}

	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", fmt.Errorf("%w: gh auth token returned empty output", ErrEmptyToken)
	}

	p.token = tok

	return tok, nil
}

// PollResult holds normalized events and ETag metadata from a single GitHub poll.
type PollResult struct {
	Events      []Event
	ETag        string
	NotModified bool
}

// Client polls GitHub REST endpoints using conditional ETag requests.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	Tokens     TokenProvider
}

// NewClient constructs a GitHub API client with an explicit timeout.
func NewClient(baseURL string, tokens TokenProvider) *Client {
	if baseURL == "" {
		baseURL = defaultAPIBaseURL
	}

	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTPClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
		Tokens: tokens,
	}
}

// PollRepoEvents fetches recent repository events with conditional ETag caching.
func (c *Client) PollRepoEvents(ctx context.Context, repo, etag string) (PollResult, error) {
	url := fmt.Sprintf("%s/repos/%s/events?per_page=30", c.BaseURL, repo)

	body, newETag, notMod, err := c.get(ctx, url, etag)
	if err != nil || notMod {
		return PollResult{Events: nil, ETag: newETag, NotModified: notMod}, err
	}

	var raw []RawRepoEvent
	if unmarshalErr := json.Unmarshal(body, &raw); unmarshalErr != nil {
		return PollResult{}, fmt.Errorf("decode events for %s: %w", repo, unmarshalErr)
	}

	events := make([]Event, 0, len(raw))
	for _, r := range raw {
		events = append(events, NormalizeRepoEvent(repo, r))
	}

	return PollResult{Events: events, ETag: newETag, NotModified: false}, nil
}

// PollWorkflowRuns fetches recent GitHub Actions workflow runs with conditional ETag caching.
func (c *Client) PollWorkflowRuns(ctx context.Context, repo, etag string) (PollResult, error) {
	url := fmt.Sprintf("%s/repos/%s/actions/runs?per_page=15", c.BaseURL, repo)

	body, newETag, notMod, err := c.get(ctx, url, etag)
	if err != nil || notMod {
		return PollResult{Events: nil, ETag: newETag, NotModified: notMod}, err
	}

	var resp struct {
		WorkflowRuns []RawWorkflowRun `json:"workflow_runs"`
	}
	if unmarshalErr := json.Unmarshal(body, &resp); unmarshalErr != nil {
		return PollResult{}, fmt.Errorf("decode workflow runs for %s: %w", repo, unmarshalErr)
	}

	events := make([]Event, 0, len(resp.WorkflowRuns))
	for _, run := range resp.WorkflowRuns {
		events = append(events, NormalizeWorkflowRun(repo, run))
	}

	return PollResult{Events: events, ETag: newETag, NotModified: false}, nil
}

// RateLimitStatus captures core GitHub REST API rate-limit quota.
type RateLimitStatus struct {
	Limit     int       `json:"limit"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"reset_at"`
}

// CheckRateLimit queries GET /rate_limit (zero quota cost) to verify auth and remaining quota.
func (c *Client) CheckRateLimit(ctx context.Context) (RateLimitStatus, error) {
	url := c.BaseURL + "/rate_limit"

	body, _, _, err := c.get(ctx, url, "")
	if err != nil {
		return RateLimitStatus{}, err
	}

	var resp struct {
		Resources struct {
			Core struct {
				Limit     int   `json:"limit"`
				Remaining int   `json:"remaining"`
				Reset     int64 `json:"reset"`
			} `json:"core"`
		} `json:"resources"`
	}

	if unmarshalErr := json.Unmarshal(body, &resp); unmarshalErr != nil {
		return RateLimitStatus{}, fmt.Errorf("decode rate limit: %w", unmarshalErr)
	}

	var resetAt time.Time
	if resp.Resources.Core.Reset > 0 {
		resetAt = time.Unix(resp.Resources.Core.Reset, 0)
	}

	return RateLimitStatus{
		Limit:     resp.Resources.Core.Limit,
		Remaining: resp.Resources.Core.Remaining,
		ResetAt:   resetAt,
	}, nil
}

// PullRequestStatus captures the live GitHub state of a pull request.
type PullRequestStatus struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	State   string `json:"state"` // "open" | "merged" | "closed"
	IsDraft bool   `json:"is_draft"`
	HeadRef string `json:"head_ref"`
	BaseRef string `json:"base_ref"`
	HeadSHA string `json:"head_sha"`
	Author  string `json:"author"`
}

// FetchPullRequestStatus queries GitHub for the live open/merged/closed status of a PR.
func (c *Client) FetchPullRequestStatus(
	ctx context.Context,
	repo string,
	number int,
) (PullRequestStatus, error) {
	url := fmt.Sprintf("%s/repos/%s/pulls/%d", c.BaseURL, repo, number)

	body, _, _, err := c.get(ctx, url, "")
	if err != nil {
		return PullRequestStatus{}, err
	}

	var pr map[string]any
	if unmarshalErr := json.Unmarshal(body, &pr); unmarshalErr != nil {
		return PullRequestStatus{}, fmt.Errorf(
			"decode pull request %s#%d: %w",
			repo,
			number,
			unmarshalErr,
		)
	}

	liveState := strings.ToLower(strField(pr, "state"))
	if boolField(pr, "merged") || strField(pr, "merged_at") != "" {
		liveState = "merged"
	}

	if liveState == "" {
		liveState = "unknown"
	}

	var headRef, headSHA, baseRef, author string
	if head := mapField(pr, "head"); head != nil {
		headRef = strField(head, "ref")
		headSHA = strField(head, "sha")
	}

	if base := mapField(pr, "base"); base != nil {
		baseRef = strField(base, "ref")
	}

	if user := mapField(pr, "user"); user != nil {
		author = strField(user, "login")
	}

	return PullRequestStatus{
		Repo:    repo,
		Number:  number,
		Title:   strField(pr, "title"),
		URL:     strField(pr, "html_url"),
		State:   liveState,
		IsDraft: boolField(pr, "draft"),
		HeadRef: headRef,
		BaseRef: baseRef,
		HeadSHA: headSHA,
		Author:  author,
	}, nil
}

// FetchPullRequest loads real PR metadata from GitHub and builds a trigger Event.
func (c *Client) FetchPullRequest(
	ctx context.Context,
	repo string,
	number int,
	eventType string,
) (Event, error) {
	url := fmt.Sprintf("%s/repos/%s/pulls/%d", c.BaseURL, repo, number)

	body, _, _, err := c.get(ctx, url, "")
	if err != nil {
		return Event{}, err
	}

	var pr map[string]any
	if unmarshalErr := json.Unmarshal(body, &pr); unmarshalErr != nil {
		return Event{}, fmt.Errorf("decode pull request %s#%d: %w", repo, number, unmarshalErr)
	}

	if eventType == "" {
		eventType = "pull_request.opened"
	}

	ev := newManualEvent(repo, number, eventType, "pr")
	extractPRFields(&ev, pr)

	return ev, nil
}

// FetchIssue loads real issue metadata from GitHub and builds a trigger Event.
func (c *Client) FetchIssue(
	ctx context.Context,
	repo string,
	number int,
	eventType string,
) (Event, error) {
	url := fmt.Sprintf("%s/repos/%s/issues/%d", c.BaseURL, repo, number)

	body, _, _, err := c.get(ctx, url, "")
	if err != nil {
		return Event{}, err
	}

	var issue map[string]any
	if unmarshalErr := json.Unmarshal(body, &issue); unmarshalErr != nil {
		return Event{}, fmt.Errorf("decode issue %s#%d: %w", repo, number, unmarshalErr)
	}

	if eventType == "" {
		eventType = "issues.opened"
	}

	ev := newManualEvent(repo, number, eventType, "issue")
	extractIssueFields(&ev, issue)

	if user := mapField(issue, "user"); user != nil && ev.Author == "" {
		ev.Author = strField(user, "login")
		ev.IsBot = isBotUser(ev.Author, strField(user, "type"))
	}

	return ev, nil
}

func newManualEvent(repo string, number int, eventType, kind string) Event {
	cat, action, _ := strings.Cut(eventType, ".")

	return Event{
		ID:         fmt.Sprintf("trigger:%s:%d:%d", kind, number, time.Now().UnixNano()),
		Repo:       repo,
		RawType:    "",
		Category:   cat,
		Action:     action,
		Type:       eventType,
		CreatedAt:  time.Now(),
		Author:     "",
		IsBot:      false,
		IsDraft:    false,
		Number:     number,
		Title:      "",
		URL:        "",
		HeadRef:    "",
		BaseRef:    "",
		HeadSHA:    "",
		Labels:     nil,
		Conclusion: "",
		Payload:    nil,
	}
}

func (c *Client) get(ctx context.Context, url, etag string) ([]byte, string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", false, fmt.Errorf("build request %s: %w", url, err)
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gh-dispatch")
	req.Header.Set("X-Github-Api-Version", "2022-11-28")

	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	if c.Tokens != nil {
		tok, tokErr := c.Tokens.Token(ctx)
		if tokErr != nil {
			return nil, "", false, fmt.Errorf("resolve GitHub token: %w", tokErr)
		}

		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("GET %s: %w", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	newETag := resp.Header.Get("ETag")
	if newETag == "" {
		newETag = etag
	}

	if resp.StatusCode == http.StatusNotModified {
		return nil, newETag, true, nil
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, "", false, fmt.Errorf("read response %s: %w", url, err)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, "", false, fmt.Errorf(
			"%w: GET %s returned %d: %s",
			ErrUnexpectedStatus,
			url,
			resp.StatusCode,
			strings.TrimSpace(string(data)),
		)
	}

	return data, newETag, false, nil
}
