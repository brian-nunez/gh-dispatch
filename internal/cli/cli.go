// Package cli implements the gh-dispatch command-line interface and subcommand handlers.
package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/brian-nunez/gh-dispatch/internal/config"
)

// Version is set at build time via -ldflags or inferred from Go build info.
var Version = "dev"

const (
	exitOK           = 0
	exitError        = 1
	exitUsage        = 2
	dirPerm          = 0o750
	filePerm         = 0o600
	subArgMin        = 2
	jsonKeyConfigDir = "config_dir"
	jsonKeyConfig    = "config"
	jsonKeyRemoved   = "removed"
	jsonKeyRule      = "rule"
)

var (
	// ErrUsage is returned when CLI arguments or subcommands are malformed.
	ErrUsage = errors.New("usage error")
	// ErrNotFound is returned when a referenced repo, harness, or rule does not exist.
	ErrNotFound = errors.New("not found")
	// errSilentExit indicates the command already printed its structured output and wants exit code 1.
	errSilentExit = errors.New("command failed")
)

// App holds shared CLI configuration and output streams.
type App struct {
	ConfigDir string
	JSON      bool
	Out       io.Writer
	Err       io.Writer
}

type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }

func (s *stringSlice) Set(v string) error {
	for part := range strings.SplitSeq(v, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*s = append(*s, part)
		}
	}

	return nil
}

type rawStringSlice []string

func (s *rawStringSlice) String() string { return strings.Join(*s, " ") }

func (s *rawStringSlice) Set(v string) error {
	*s = append(*s, v)

	return nil
}

// Run parses global flags, dispatches the requested subcommand, and returns a process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	app := &App{
		ConfigDir: config.DefaultConfigDir(),
		JSON:      false,
		Out:       stdout,
		Err:       stderr,
	}

	fs := flag.NewFlagSet("gh-dispatch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(
		&app.ConfigDir,
		"config-dir",
		app.ConfigDir,
		"Directory holding config.yaml and prompts/",
	)
	fs.BoolVar(&app.JSON, "json", false, "Emit machine-readable JSON output")
	fs.Usage = func() { printRootUsage(stderr) }

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}

		return exitUsage
	}

	rest := fs.Args()
	if len(rest) == 0 {
		printRootUsage(stderr)

		return exitUsage
	}

	if handled := handleMetaCommand(app, stdout, rest[0]); handled {
		return exitOK
	}

	err := app.dispatch(rest[0], rest[1:])
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return exitOK
	}

	if !errors.Is(err, errSilentExit) {
		app.writeError(stdout, stderr, err)
	}

	return exitError
}

func handleMetaCommand(app *App, stdout io.Writer, cmd string) bool {
	switch cmd {
	case "help", "-h", "--help":
		printRootUsage(stdout)

		return true
	case "version", "-v", "--version":
		app.println(resolvedVersion())

		return true
	default:
		return false
	}
}

func (a *App) dispatch(sub string, subArgs []string) error {
	handlers := map[string]func([]string) error{
		"init":        a.cmdInit,
		"validate":    a.cmdValidate,
		jsonKeyConfig: a.cmdConfig,
		"repo":        a.cmdRepo,
		"harness":     a.cmdHarness,
		"prompt":      a.cmdPrompt,
		jsonKeyRule:   a.cmdRule,
		"test":        a.cmdTest,
		"trigger":     a.cmdTrigger,
		"poll":        a.cmdPoll,
		"watch":       a.cmdWatch,
		"status":      a.cmdStatus,
		"top":         a.cmdTop,
		"stats":       a.cmdStats,
		"doctor":      a.cmdDoctor,
		"gc":          a.cmdGC,
		"reviews":     a.cmdReviews,
		"history":     a.cmdHistory,
		"logs":        a.cmdLogs,
		"service":     a.cmdService,
	}

	handler, ok := handlers[sub]
	if !ok {
		return fmt.Errorf("%w: unknown command %q (run `gh-dispatch help`)", ErrUsage, sub)
	}

	return handler(subArgs)
}

func (a *App) writeError(stdout, stderr io.Writer, err error) {
	if a.JSON {
		if encErr := json.NewEncoder(stdout).Encode(map[string]any{
			"ok":    false,
			"error": err.Error(),
		}); encErr != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		}

		return
	}

	_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
}

func (a *App) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.Out, format, args...)
}

func (a *App) println(args ...any) {
	_, _ = fmt.Fprintln(a.Out, args...)
}

func (a *App) emitJSON(v any) error {
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")

	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode json: %w", err)
	}

	return nil
}

func (a *App) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(a.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	return cfg, nil
}

func (a *App) saveAndValidate(cfg *config.Config) error {
	cfg.ApplyDefaults()

	if err := cfg.Validate(a.ConfigDir); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}

	if err := config.Save(a.ConfigDir, cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	return nil
}

func parseDurationFlag(raw string) (config.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return config.Duration{Duration: 0}, nil
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		return config.Duration{Duration: 0}, fmt.Errorf("parse duration %q: %w", raw, err)
	}

	return config.Duration{Duration: d}, nil
}

func parseFlagsInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string

	cur := args
	for len(cur) > 0 {
		if err := fs.Parse(cur); err != nil {
			return nil, fmt.Errorf("parse flags: %w", err)
		}

		rem := fs.Args()
		if len(rem) == 0 {
			break
		}

		if rem[0] == "--" {
			positional = append(positional, rem[1:]...)

			break
		}

		positional = append(positional, rem[0])
		cur = rem[1:]
	}

	return positional, nil
}

func printRootUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `gh-dispatch — Local GitHub event watcher & multi-harness agent dispatcher

Usage:
  gh-dispatch [--config-dir <dir>] [--json] <command> [args...]

Setup & Management Commands:
  init       Generate config.yaml and starter prompts/ in the config directory
  validate   Validate config.yaml, prompt files, and templates
  config     Show current config (config show)
  repo       Manage watched repositories (add | list | remove)
  harness    Manage agent harnesses (add | list | remove)
  prompt     Manage prompt files in <config-dir>/prompts/ (list | show | set | remove)
  rule       Manage event-to-harness rules (add | list | enable | disable | remove)

Execution & Operations:
  trigger    Fetch a real PR or issue from GitHub and dispatch matching rules immediately
  test       Simulate a GitHub event against your rules (dry-run by default; --live to spawn)
  poll       Run a single poll pass across all watched repos
  watch      Run the foreground polling loop (SIGINT/SIGTERM to stop)
  status     Show config summary, last poll time, and user service status
  top        Live terminal dashboard of watched repos, 304 hit rate, active runs, and recent runs
  stats      Show per-harness and per-rule latency, error rate, token usage, cost, and verdicts
  doctor     Verify config, GitHub auth/rate-limit, harness binaries, repos, and service
  gc         Clean orphaned worktrees, git metadata, stale logs, temp files, and zombie runs
  reviews    Show open reviewed PRs and report newly merged/closed PRs once
  history    Show recent dispatched agent runs and their resume commands
  logs       Show saved output for a dispatched run (or --service for daemon logs)
  service    Install, uninstall, or inspect user background service (macOS launchd / Linux systemd --user)

Environment:
  GH_DISPATCH_CONFIG_DIR   Override default config directory (%s)
  GH_DISPATCH_STATE_DIR    Override default state directory (%s)
`, config.DefaultConfigDir(), config.DefaultStateDir())
}

func resolvedVersion() string {
	if Version != "" && Version != "dev" {
		return Version
	}

	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" &&
		info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	return "dev"
}

func readStdinAll() (string, error) {
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}

	return string(b), nil
}
