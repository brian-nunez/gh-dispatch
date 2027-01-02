// Package harness dispatches rendered prompts to native coding agent CLIs, webhooks, or custom commands.
package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
	"github.com/brian-nunez/gh-dispatch/internal/github"
)

const (
	defaultHTTPTimeout    = 30 * time.Second
	defaultRunTimeout     = 30 * time.Minute
	maxWebhookRespBytes   = 1 << 20
	maxErrorOutputSnippet = 400
	codexMatchGroups      = 2
	harnessTypeCodex      = "codex"
	harnessTypeCopilot    = "copilot"
	harnessTypeClaude     = "claude"
)

var (
	// ErrUnsupportedHarness is returned when a harness config specifies an unknown type.
	ErrUnsupportedHarness = errors.New("unsupported harness type")
	// ErrWebhookStatus is returned when a webhook endpoint responds with a non-2xx status.
	ErrWebhookStatus = errors.New("webhook returned non-2xx status")
)

// Request describes a single harness dispatch invocation.
type Request struct {
	RuleName    string
	HarnessName string
	Harness     config.HarnessConfig
	Event       github.Event
	Prompt      string
	WorkDir     string
	BaseBranch  string
	DryRun      bool
}

// Result captures the session metadata, command, and output from a harness run.
type Result struct {
	SessionID string        `json:"session_id,omitempty"`
	ResumeCmd string        `json:"resume_cmd,omitempty"`
	Command   []string      `json:"command,omitempty"`
	Output    string        `json:"output,omitempty"`
	Duration  time.Duration `json:"duration"`
}

// Runner executes a harness dispatch request.
type Runner interface {
	Run(ctx context.Context, req Request) (Result, error)
}

// Dispatcher implements Runner for all built-in harness types.
type Dispatcher struct {
	HTTPClient *http.Client
}

// NewDispatcher returns a Dispatcher configured with a default HTTP timeout.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		HTTPClient: &http.Client{Timeout: defaultHTTPTimeout},
	}
}

// BinaryName returns the executable binary required by harness h, or "" for non-CLI harnesses.
func BinaryName(h config.HarnessConfig) string {
	switch h.Type {
	case "t3code":
		return "t3"
	case harnessTypeCodex:
		return harnessTypeCodex
	case harnessTypeCopilot:
		return harnessTypeCopilot
	case harnessTypeClaude:
		return harnessTypeClaude
	case "command":
		if len(h.Argv) > 0 {
			return h.Argv[0]
		}

		return ""
	default:
		return ""
	}
}

// LookPath resolves a harness executable on PATH.
func LookPath(bin string) (string, error) {
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("lookup binary %q: %w", bin, err)
	}

	return p, nil
}

// Run dispatches req to the configured harness with timeout enforcement.
func (d *Dispatcher) Run(ctx context.Context, req Request) (Result, error) {
	timeout := req.Harness.Timeout.Duration
	if timeout <= 0 {
		timeout = defaultRunTimeout
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch req.Harness.Type {
	case "t3code":
		return d.runT3Code(runCtx, req)
	case harnessTypeCodex:
		return d.runCodex(runCtx, req)
	case harnessTypeCopilot:
		return d.runCopilot(runCtx, req)
	case harnessTypeClaude:
		return d.runClaude(runCtx, req)
	case "webhook":
		return d.runWebhook(runCtx, req)
	case "command":
		return d.runCommand(runCtx, req)
	default:
		return Result{}, fmt.Errorf("%w: %q", ErrUnsupportedHarness, req.Harness.Type)
	}
}

func buildT3CodeArgs(req Request) ([]string, string) {
	args := []string{"thread", "start", "--json", "--generate-title"}
	if req.Harness.Provider != "" {
		args = append(args, "--provider", req.Harness.Provider)
	}

	if req.Harness.Model != "" {
		args = append(args, "--model", req.Harness.Model)
	}

	if req.Harness.WorktreeEnabled() {
		baseRef := req.BaseBranch
		if baseRef == "" {
			baseRef = req.Event.BaseRef
		}

		if baseRef == "" {
			baseRef = "HEAD"
		}

		args = append(args, "--worktree", baseRef)
	}

	args = append(args, req.Harness.Args...)

	projectPath := req.WorkDir
	if projectPath == "" {
		projectPath = "."
	}

	args = append(args, projectPath, "-")

	return args, projectPath
}

func (d *Dispatcher) runT3Code(ctx context.Context, req Request) (Result, error) {
	args, projectPath := buildT3CodeArgs(req)
	fullCmd := append([]string{"t3"}, args...)

	if req.DryRun {
		return Result{
			SessionID: "",
			ResumeCmd: "Open in T3 Code sidebar",
			Command:   fullCmd,
			Output:    "",
			Duration:  0,
		}, nil
	}

	out, dur, err := execWithStdin(ctx, req.WorkDir, nil, req.Prompt, "t3", args...)
	if err != nil && strings.Contains(out, "No T3 Code project matches") {
		if addErr := ensureT3Project(ctx, req.WorkDir, projectPath); addErr == nil {
			out, dur, err = execWithStdin(ctx, req.WorkDir, nil, req.Prompt, "t3", args...)
		}
	}

	res := Result{
		SessionID: "",
		ResumeCmd: "Open in T3 Code sidebar",
		Command:   fullCmd,
		Output:    out,
		Duration:  dur,
	}

	if id := extractJSONField(out, "threadId", "thread_id", "id"); id != "" {
		res.SessionID = id
		res.ResumeCmd = "t3 thread show " + id
	}

	return res, err
}

func ensureT3Project(ctx context.Context, workDir, projectPath string) error {
	_, _, err := execWithStdin(ctx, workDir, nil, "", "t3", "project", "add", projectPath)

	return err
}

func (d *Dispatcher) runCodex(ctx context.Context, req Request) (Result, error) {
	args := []string{"exec"}
	if req.Harness.Model != "" {
		args = append(args, "--model", req.Harness.Model)
	}

	args = append(args, req.Harness.Args...)
	args = append(args, req.Prompt)
	fullCmd := append([]string{harnessTypeCodex}, args...)

	if req.DryRun {
		return Result{
			SessionID: "",
			ResumeCmd: "codex resume --include-non-interactive",
			Command:   fullCmd,
			Output:    "",
			Duration:  0,
		}, nil
	}

	out, dur, err := execWithStdin(ctx, req.WorkDir, nil, "", harnessTypeCodex, args...)
	res := Result{
		SessionID: "",
		ResumeCmd: "codex resume --include-non-interactive",
		Command:   fullCmd,
		Output:    out,
		Duration:  dur,
	}

	if id := extractCodexSessionID(out); id != "" {
		res.SessionID = id
		res.ResumeCmd = "codex resume " + id
	}

	return res, err
}

func (d *Dispatcher) runCopilot(ctx context.Context, req Request) (Result, error) {
	args := []string{"-p", req.Prompt}
	if req.Harness.Model != "" {
		args = append(args, "--model", req.Harness.Model)
	}

	if req.Harness.Agent != "" {
		args = append(args, "--agent", req.Harness.Agent)
	}

	for _, tool := range req.Harness.AllowTools {
		args = append(args, "--allow-tool", tool)
	}

	args = append(args, req.Harness.Args...)
	fullCmd := append([]string{harnessTypeCopilot}, args...)

	if req.DryRun {
		return Result{
			SessionID: "",
			ResumeCmd: "copilot --resume",
			Command:   fullCmd,
			Output:    "",
			Duration:  0,
		}, nil
	}

	out, dur, err := execWithStdin(ctx, req.WorkDir, nil, "", harnessTypeCopilot, args...)

	return Result{
		SessionID: "",
		ResumeCmd: "copilot --resume",
		Command:   fullCmd,
		Output:    out,
		Duration:  dur,
	}, err
}

func (d *Dispatcher) runClaude(ctx context.Context, req Request) (Result, error) {
	args := []string{"-p", req.Prompt, "--output-format", "json"}
	if req.Harness.Model != "" {
		args = append(args, "--model", req.Harness.Model)
	}

	if len(req.Harness.AllowTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(req.Harness.AllowTools, ","))
	}

	args = append(args, req.Harness.Args...)
	fullCmd := append([]string{harnessTypeClaude}, args...)

	if req.DryRun {
		return Result{
			SessionID: "",
			ResumeCmd: "claude --resume",
			Command:   fullCmd,
			Output:    "",
			Duration:  0,
		}, nil
	}

	out, dur, err := execWithStdin(ctx, req.WorkDir, nil, "", harnessTypeClaude, args...)
	res := Result{
		SessionID: "",
		ResumeCmd: "claude --resume",
		Command:   fullCmd,
		Output:    out,
		Duration:  dur,
	}

	if id := extractJSONField(out, "session_id", "sessionId"); id != "" {
		res.SessionID = id
		res.ResumeCmd = "claude --resume " + id
	}

	return res, err
}

func (d *Dispatcher) runWebhook(ctx context.Context, req Request) (Result, error) {
	cmdDesc := []string{"POST", req.Harness.URL}
	if req.DryRun {
		return Result{SessionID: "", ResumeCmd: "", Command: cmdDesc, Output: "", Duration: 0}, nil
	}

	body, err := json.Marshal(map[string]any{
		"rule":    req.RuleName,
		"harness": req.HarnessName,
		"event":   req.Event,
		"prompt":  req.Prompt,
	})
	if err != nil {
		return Result{}, fmt.Errorf("marshal webhook payload: %w", err)
	}

	return d.postWebhook(ctx, req.Harness, cmdDesc, body)
}

func (d *Dispatcher) postWebhook(
	ctx context.Context,
	h config.HarnessConfig,
	cmdDesc []string,
	body []byte,
) (Result, error) {
	start := time.Now()
	empty := Result{SessionID: "", ResumeCmd: "", Command: cmdDesc, Output: "", Duration: 0}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return empty, fmt.Errorf("build webhook request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "gh-dispatch")

	for k, v := range h.Headers {
		httpReq.Header.Set(k, os.ExpandEnv(v))
	}

	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		empty.Duration = time.Since(start)

		return empty, fmt.Errorf("post webhook %s: %w", h.URL, err)
	}

	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWebhookRespBytes))
	res := Result{
		SessionID: "",
		ResumeCmd: "",
		Command:   cmdDesc,
		Output:    strings.TrimSpace(string(respBody)),
		Duration:  time.Since(start),
	}

	if readErr != nil {
		return res, fmt.Errorf("read webhook response: %w", readErr)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return res, fmt.Errorf(
			"%w: %s returned %d: %s",
			ErrWebhookStatus,
			h.URL,
			resp.StatusCode,
			res.Output,
		)
	}

	return res, nil
}

func (d *Dispatcher) runCommand(ctx context.Context, req Request) (Result, error) {
	argv := make([]string, len(req.Harness.Argv))
	for i, part := range req.Harness.Argv {
		argv[i] = strings.ReplaceAll(part, "{{prompt}}", req.Prompt)
	}

	if req.DryRun {
		return Result{SessionID: "", ResumeCmd: "", Command: argv, Output: "", Duration: 0}, nil
	}

	extraEnv := []string{
		"GH_DISPATCH_RULE=" + req.RuleName,
		"GH_DISPATCH_REPO=" + req.Event.Repo,
		"GH_DISPATCH_EVENT_ID=" + req.Event.ID,
		"GH_DISPATCH_EVENT_TYPE=" + req.Event.Type,
		"GH_DISPATCH_EVENT_URL=" + req.Event.URL,
		"GH_DISPATCH_EVENT_NUMBER=" + strconv.Itoa(req.Event.Number),
		"GH_DISPATCH_PROMPT=" + req.Prompt,
	}

	out, dur, err := execWithStdin(ctx, req.WorkDir, extraEnv, req.Prompt, argv[0], argv[1:]...)

	return Result{SessionID: "", ResumeCmd: "", Command: argv, Output: out, Duration: dur}, err
}

func execWithStdin(
	ctx context.Context,
	dir string,
	extraEnv []string,
	stdin string,
	bin string,
	args ...string,
) (string, time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)

	if dir != "" {
		cmd.Dir = dir
	}

	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}

	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	out, err := cmd.CombinedOutput()
	dur := time.Since(start)
	trimmed := strings.TrimSpace(string(out))

	if err != nil {
		return trimmed, dur, fmt.Errorf(
			"%s failed: %w (%s)",
			bin,
			err,
			truncate(trimmed, maxErrorOutputSnippet),
		)
	}

	return trimmed, dur, nil
}

func extractJSONField(raw string, keys ...string) string {
	if val := parseJSONKeys(raw, keys...); val != "" {
		return val
	}

	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}

		if val := parseJSONKeys(line, keys...); val != "" {
			return val
		}
	}

	return ""
}

func parseJSONKeys(raw string, keys ...string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return ""
	}

	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}

	return ""
}

var codexSessionRe = regexp.MustCompile(`(?i)session[\s_-]*id[:=\s]+([a-zA-Z0-9_-]{8,})`)

func extractCodexSessionID(out string) string {
	if id := extractJSONField(out, "session_id", "sessionId", "thread_id"); id != "" {
		return id
	}

	if m := codexSessionRe.FindStringSubmatch(out); len(m) == codexMatchGroups {
		return m[1]
	}

	return ""
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}

	return s[:maxLen] + "..."
}
