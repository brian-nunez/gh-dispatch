// Package config defines, loads, saves, and validates gh-dispatch YAML configuration and prompt files.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// CurrentVersion is the supported config.yaml schema version.
	CurrentVersion = 1
	// ConfigFileName is the configuration filename inside the config directory.
	ConfigFileName = "config.yaml"
	// PromptsDirName is the prompts subdirectory inside the config directory.
	PromptsDirName = "prompts"
	// SchemaURL is the canonical JSON Schema URL for editor autocomplete (yaml-language-server).
	SchemaURL = "https://raw.githubusercontent.com/brian-nunez/gh-dispatch/main/schema/config.schema.json"

	defaultPollInterval   = 60 * time.Second
	minPollInterval       = 5 * time.Second
	defaultMaxAge         = 2 * time.Hour
	defaultMaxConcurrency = 2
	repoSlugParts         = 2
	dirPerm               = 0o750
	filePerm              = 0o600
	harnessTypeWebhook    = "webhook"
	harnessTypeCommand    = "command"
	onStartupSkipExisting = "skip_existing"
)

var (
	// ErrInvalidConfig is returned when config.yaml fails schema or semantic validation.
	ErrInvalidConfig = errors.New("invalid configuration")
	// ErrConfigExists is returned by InitDir when config.yaml already exists without --force.
	ErrConfigExists = errors.New("configuration already exists")
)

// Duration wraps time.Duration for readable YAML serialization (e.g. "60s", "2m").
type Duration struct {
	time.Duration
}

// MarshalYAML serializes Duration as a Go duration string.
func (d Duration) MarshalYAML() (any, error) {
	if d.Duration == 0 {
		return "", nil
	}

	return d.String(), nil
}

// UnmarshalYAML parses a non-negative Go duration string from YAML.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var raw string
	if err := value.Decode(&raw); err != nil {
		return fmt.Errorf("decode duration: %w", err)
	}

	raw = strings.TrimSpace(raw)
	if raw == "" {
		d.Duration = 0

		return nil
	}

	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}

	if parsed < 0 {
		return fmt.Errorf("%w: duration %q must be non-negative", ErrInvalidConfig, raw)
	}

	d.Duration = parsed

	return nil
}

// Config is the root gh-dispatch configuration document.
type Config struct {
	Version   int                      `json:"version"         yaml:"version"`
	GitHub    GitHubConfig             `json:"github"          yaml:"github"`
	Runtime   RuntimeConfig            `json:"runtime"         yaml:"runtime"`
	Repos     map[string]RepoConfig    `json:"repos,omitempty" yaml:"repos,omitempty"`
	Harnesses map[string]HarnessConfig `json:"harnesses"       yaml:"harnesses"`
	Rules     []RuleConfig             `json:"rules"           yaml:"rules"`
}

// GitHubConfig configures GitHub authentication and polling defaults.
type GitHubConfig struct {
	Auth         string   `json:"auth,omitempty"         yaml:"auth,omitempty"`
	TokenEnv     string   `json:"token_env,omitempty"    yaml:"token_env,omitempty"`
	APIBaseURL   string   `json:"api_base_url,omitempty" yaml:"api_base_url,omitempty"`
	PollInterval Duration `json:"poll_interval,omitzero" yaml:"poll_interval,omitempty"`
}

// RuntimeConfig configures concurrency, startup behavior, notifications, and paths.
type RuntimeConfig struct {
	MaxConcurrency int      `json:"max_concurrency,omitempty" yaml:"max_concurrency,omitempty"`
	OnStartup      string   `json:"on_startup,omitempty"      yaml:"on_startup,omitempty"`
	MaxAge         Duration `json:"max_age,omitzero"          yaml:"max_age,omitempty"`
	Notify         *bool    `json:"notify,omitempty"          yaml:"notify,omitempty"`
	StateDir       string   `json:"state_dir,omitempty"       yaml:"state_dir,omitempty"`
	FallbackDir    string   `json:"fallback_dir,omitempty"    yaml:"fallback_dir,omitempty"`
	KeepWorktrees  bool     `json:"keep_worktrees,omitempty"  yaml:"keep_worktrees,omitempty"`
}

// NotifyEnabled reports whether desktop notifications are enabled (default true).
func (r RuntimeConfig) NotifyEnabled() bool {
	return r.Notify == nil || *r.Notify
}

// RepoConfig maps a watched repository to its local checkout path and polling overrides.
type RepoConfig struct {
	Path         string   `json:"path,omitempty"         yaml:"path,omitempty"`
	PollInterval Duration `json:"poll_interval,omitzero" yaml:"poll_interval,omitempty"`
	BaseBranch   string   `json:"base_branch,omitempty"  yaml:"base_branch,omitempty"`
	FetchPR      *bool    `json:"fetch_pr,omitempty"     yaml:"fetch_pr,omitempty"`
}

// FetchPREnabled reports whether PR worktrees should fetch and check out the PR head (default true).
func (r RepoConfig) FetchPREnabled() bool {
	return r.FetchPR == nil || *r.FetchPR
}

// HarnessConfig defines a reusable target harness profile.
type HarnessConfig struct {
	Type       string            `json:"type"                  yaml:"type"`
	Worktree   *bool             `json:"worktree,omitempty"    yaml:"worktree,omitempty"`
	Provider   string            `json:"provider,omitempty"    yaml:"provider,omitempty"`
	Model      string            `json:"model,omitempty"       yaml:"model,omitempty"`
	Agent      string            `json:"agent,omitempty"       yaml:"agent,omitempty"`
	AllowTools []string          `json:"allow_tools,omitempty" yaml:"allow_tools,omitempty"`
	Args       []string          `json:"args,omitempty"        yaml:"args,omitempty"`
	URL        string            `json:"url,omitempty"         yaml:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"     yaml:"headers,omitempty"`
	Argv       []string          `json:"argv,omitempty"        yaml:"argv,omitempty"`
	Timeout    Duration          `json:"timeout,omitzero"      yaml:"timeout,omitempty"`
}

// WorktreeEnabled reports whether git worktree isolation is enabled for this harness (default true).
func (h HarnessConfig) WorktreeEnabled() bool {
	if h.Type == harnessTypeWebhook {
		return false
	}

	return h.Worktree == nil || *h.Worktree
}

// RuleConfig connects GitHub events and filters to a harness and prompt.
type RuleConfig struct {
	Name        string       `json:"name"                    yaml:"name"`
	Enabled     *bool        `json:"enabled,omitempty"       yaml:"enabled,omitempty"`
	Repos       []string     `json:"repos"                   yaml:"repos"`
	Events      []string     `json:"events"                  yaml:"events"`
	Filters     FilterConfig `json:"filters,omitzero"        yaml:"filters,omitempty"`
	Harness     string       `json:"harness"                 yaml:"harness"`
	Prompt      string       `json:"prompt,omitempty"        yaml:"prompt,omitempty"`
	PromptFile  string       `json:"prompt_file,omitempty"   yaml:"prompt_file,omitempty"`
	DedupeBySHA bool         `json:"dedupe_by_sha,omitempty" yaml:"dedupe_by_sha,omitempty"`
	Cooldown    Duration     `json:"cooldown,omitzero"       yaml:"cooldown,omitempty"`
}

// IsEnabled reports whether the rule is active (default true).
func (r RuleConfig) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// FilterConfig narrows which normalized GitHub events match a rule.
type FilterConfig struct {
	IgnoreDrafts   bool     `json:"ignore_drafts,omitempty"   yaml:"ignore_drafts,omitempty"`
	IgnoreBots     bool     `json:"ignore_bots,omitempty"     yaml:"ignore_bots,omitempty"`
	AuthorsInclude []string `json:"authors_include,omitempty" yaml:"authors_include,omitempty"`
	AuthorsExclude []string `json:"authors_exclude,omitempty" yaml:"authors_exclude,omitempty"`
	LabelsInclude  []string `json:"labels_include,omitempty"  yaml:"labels_include,omitempty"`
	LabelsExclude  []string `json:"labels_exclude,omitempty"  yaml:"labels_exclude,omitempty"`
	BaseBranches   []string `json:"base_branches,omitempty"   yaml:"base_branches,omitempty"`
	Branches       []string `json:"branches,omitempty"        yaml:"branches,omitempty"`
	Conclusions    []string `json:"conclusions,omitempty"     yaml:"conclusions,omitempty"`
}

// BoolPtr returns a pointer to v.
func BoolPtr(v bool) *bool { return new(v) }

// DefaultConfigDir returns the default directory holding config.yaml and prompts/.
func DefaultConfigDir() string {
	if env := strings.TrimSpace(os.Getenv("GH_DISPATCH_CONFIG_DIR")); env != "" {
		return ExpandPath(env)
	}

	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(ExpandPath(xdg), "gh-dispatch")
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ".gh-dispatch"
	}

	return filepath.Join(home, ".config", "gh-dispatch")
}

// DefaultStateDir returns the default directory holding runtime state and worktrees.
func DefaultStateDir() string {
	if env := strings.TrimSpace(os.Getenv("GH_DISPATCH_STATE_DIR")); env != "" {
		return ExpandPath(env)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ".gh-dispatch-state"
	}

	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "gh-dispatch")
	}

	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(ExpandPath(xdg), "gh-dispatch")
	}

	return filepath.Join(home, ".local", "state", "gh-dispatch")
}

// ExpandPath expands a leading ~/ prefix against the user's home directory.
func ExpandPath(p string) string {
	if p == "" {
		return ""
	}

	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}

			return filepath.Join(home, p[2:])
		}
	}

	return p
}

// Path returns the config.yaml path inside configDir.
func Path(configDir string) string {
	return filepath.Join(configDir, ConfigFileName)
}

// PromptsDir returns the prompts/ subdirectory inside configDir.
func PromptsDir(configDir string) string {
	return filepath.Join(configDir, PromptsDirName)
}

// ResolvePromptPath resolves promptFile relative to configDir unless it is absolute.
func ResolvePromptPath(configDir, promptFile string) string {
	expanded := ExpandPath(promptFile)
	if filepath.IsAbs(expanded) {
		return expanded
	}

	return filepath.Join(configDir, expanded)
}

// Load reads and parses config.yaml from configDir, applying defaults.
func Load(configDir string) (*Config, error) {
	path := Path(configDir)

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var cfg Config
	if unmarshalErr := yaml.Unmarshal(data, &cfg); unmarshalErr != nil {
		return nil, fmt.Errorf("parse %s: %w", path, unmarshalErr)
	}

	cfg.ApplyDefaults()

	return &cfg, nil
}

// Save atomically writes cfg to config.yaml inside configDir.
func Save(configDir string, cfg *Config) error {
	if err := os.MkdirAll(configDir, dirPerm); err != nil {
		return fmt.Errorf("create config dir %s: %w", configDir, err)
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	header := "# yaml-language-server: $schema=" + SchemaURL + "\n"
	content := append([]byte(header), data...)

	path := Path(configDir)
	tmp := path + ".tmp"

	if wrErr := os.WriteFile(tmp, content, filePerm); wrErr != nil {
		return fmt.Errorf("write temp config: %w", wrErr)
	}

	if rnErr := os.Rename(tmp, path); rnErr != nil {
		rmErr := os.Remove(tmp)

		return errors.Join(fmt.Errorf("replace config %s: %w", path, rnErr), rmErr)
	}

	return nil
}

// ApplyDefaults fills unset configuration fields with documented defaults.
func (c *Config) ApplyDefaults() {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}

	if c.GitHub.Auth == "" {
		if c.GitHub.TokenEnv != "" {
			c.GitHub.Auth = "env"
		} else {
			c.GitHub.Auth = "gh"
		}
	}

	if c.GitHub.APIBaseURL == "" {
		c.GitHub.APIBaseURL = "https://api.github.com"
	}

	if c.GitHub.PollInterval.Duration == 0 {
		c.GitHub.PollInterval = Duration{Duration: defaultPollInterval}
	}

	if c.Runtime.MaxConcurrency <= 0 {
		c.Runtime.MaxConcurrency = defaultMaxConcurrency
	}

	if c.Runtime.OnStartup == "" {
		c.Runtime.OnStartup = onStartupSkipExisting
	}

	if c.Runtime.MaxAge.Duration == 0 {
		c.Runtime.MaxAge = Duration{Duration: defaultMaxAge}
	}

	if c.Repos == nil {
		c.Repos = map[string]RepoConfig{}
	}

	if c.Harnesses == nil {
		c.Harnesses = map[string]HarnessConfig{}
	}
}

// EffectiveStateDir returns runtime.state_dir if configured, otherwise DefaultStateDir.
func (c *Config) EffectiveStateDir() string {
	if strings.TrimSpace(c.Runtime.StateDir) != "" {
		return ExpandPath(c.Runtime.StateDir)
	}

	return DefaultStateDir()
}

// ResolvePrompt returns the raw Go template text for rule from prompt or prompt_file.
func (c *Config) ResolvePrompt(configDir string, rule RuleConfig) (string, error) {
	if strings.TrimSpace(rule.Prompt) != "" {
		return rule.Prompt, nil
	}

	if strings.TrimSpace(rule.PromptFile) == "" {
		return "", fmt.Errorf(
			"%w: rule %q has neither prompt nor prompt_file",
			ErrInvalidConfig,
			rule.Name,
		)
	}

	fullPath := ResolvePromptPath(configDir, rule.PromptFile)

	data, err := os.ReadFile(fullPath)
	if err != nil {
		return "", fmt.Errorf("rule %q prompt_file %s: %w", rule.Name, fullPath, err)
	}

	return string(data), nil
}

var validHarnessTypes = map[string]bool{
	"t3code":           true,
	"codex":            true,
	"copilot":          true,
	"claude":           true,
	harnessTypeWebhook: true,
	harnessTypeCommand: true,
}

// Validate checks schema invariants, harness references, prompt files, and template syntax.
func (c *Config) Validate(configDir string) error {
	errs := make([]error, 0, len(c.Rules))
	errs = append(errs, c.validateTopLevel()...)
	errs = append(errs, c.validateReposAndHarnesses()...)
	errs = append(errs, c.validateRules(configDir)...)

	return errors.Join(errs...)
}

func (c *Config) validateTopLevel() []error {
	var errs []error

	if c.Version != CurrentVersion {
		errs = append(errs, fmt.Errorf(
			"%w: unsupported version %d (expected %d)",
			ErrInvalidConfig, c.Version, CurrentVersion,
		))
	}

	if err := c.validateGitHubAuth(); err != nil {
		errs = append(errs, err)
	}

	if c.GitHub.PollInterval.Duration < minPollInterval {
		errs = append(errs, fmt.Errorf(
			"%w: github.poll_interval %s must be at least %s",
			ErrInvalidConfig, c.GitHub.PollInterval.Duration, minPollInterval,
		))
	}

	switch c.Runtime.OnStartup {
	case onStartupSkipExisting, "catch_up":
	default:
		errs = append(errs, fmt.Errorf(
			"%w: invalid runtime.on_startup %q (expected %q or %q)",
			ErrInvalidConfig, c.Runtime.OnStartup, onStartupSkipExisting, "catch_up",
		))
	}

	return errs
}

func (c *Config) validateGitHubAuth() error {
	switch c.GitHub.Auth {
	case "gh":
		return nil
	case "env":
		if strings.TrimSpace(c.GitHub.TokenEnv) == "" {
			return fmt.Errorf(
				"%w: github.token_env is required when github.auth is \"env\"",
				ErrInvalidConfig,
			)
		}

		return nil
	default:
		return fmt.Errorf(
			"%w: invalid github.auth %q (expected \"gh\" or \"env\")",
			ErrInvalidConfig, c.GitHub.Auth,
		)
	}
}

func (c *Config) validateReposAndHarnesses() []error {
	var errs []error

	for repoName := range c.Repos {
		if !isValidRepoSlug(repoName) {
			errs = append(
				errs,
				fmt.Errorf(
					"%w: invalid repo %q (expected \"owner/repo\")",
					ErrInvalidConfig,
					repoName,
				),
			)
		}
	}

	for name, h := range c.Harnesses {
		if strings.TrimSpace(name) == "" {
			errs = append(errs, fmt.Errorf("%w: harness name cannot be empty", ErrInvalidConfig))
		}

		if !validHarnessTypes[h.Type] {
			errs = append(
				errs,
				fmt.Errorf("%w: harness %q has invalid type %q", ErrInvalidConfig, name, h.Type),
			)
		}

		if h.Type == harnessTypeWebhook && strings.TrimSpace(h.URL) == "" {
			errs = append(
				errs,
				fmt.Errorf("%w: harness %q (webhook) requires url", ErrInvalidConfig, name),
			)
		}

		if h.Type == harnessTypeCommand && len(h.Argv) == 0 {
			errs = append(
				errs,
				fmt.Errorf(
					"%w: harness %q (command) requires non-empty argv",
					ErrInvalidConfig,
					name,
				),
			)
		}
	}

	return errs
}

func (c *Config) validateRules(configDir string) []error {
	var errs []error

	seenRules := make(map[string]bool, len(c.Rules))
	for i, rule := range c.Rules {
		if strings.TrimSpace(rule.Name) == "" {
			errs = append(
				errs,
				fmt.Errorf("%w: rule[%d] requires a non-empty name", ErrInvalidConfig, i),
			)

			continue
		}

		if seenRules[rule.Name] {
			errs = append(
				errs,
				fmt.Errorf("%w: duplicate rule name %q", ErrInvalidConfig, rule.Name),
			)
		}

		seenRules[rule.Name] = true
		errs = append(errs, c.validateRule(configDir, rule)...)
	}

	return errs
}

func (c *Config) validateRule(configDir string, rule RuleConfig) []error {
	var errs []error

	if len(rule.Repos) == 0 {
		errs = append(errs, fmt.Errorf(
			"%w: rule %q must specify at least one repo", ErrInvalidConfig, rule.Name,
		))
	}

	for _, r := range rule.Repos {
		if r != "*" && !isValidRepoSlug(r) {
			errs = append(errs, fmt.Errorf(
				"%w: rule %q has invalid repo %q (expected \"owner/repo\" or \"*\")",
				ErrInvalidConfig, rule.Name, r,
			))
		}
	}

	if len(rule.Events) == 0 {
		errs = append(errs, fmt.Errorf(
			"%w: rule %q must specify at least one event", ErrInvalidConfig, rule.Name,
		))
	}

	if _, ok := c.Harnesses[rule.Harness]; !ok {
		errs = append(errs, fmt.Errorf(
			"%w: rule %q references unknown harness %q", ErrInvalidConfig, rule.Name, rule.Harness,
		))
	}

	if err := c.validateRulePrompt(configDir, rule); err != nil {
		errs = append(errs, err)
	}

	return errs
}

func (c *Config) validateRulePrompt(configDir string, rule RuleConfig) error {
	hasInline := strings.TrimSpace(rule.Prompt) != ""
	hasFile := strings.TrimSpace(rule.PromptFile) != ""

	if hasInline == hasFile {
		return fmt.Errorf(
			"%w: rule %q must set exactly one of prompt or prompt_file",
			ErrInvalidConfig, rule.Name,
		)
	}

	promptText, err := c.ResolvePrompt(configDir, rule)
	if err != nil {
		return err
	}

	if _, parseErr := template.New(rule.Name).Parse(promptText); parseErr != nil {
		return fmt.Errorf("rule %q has invalid prompt template: %w", rule.Name, parseErr)
	}

	return nil
}

func isValidRepoSlug(s string) bool {
	parts := strings.Split(s, "/")

	return len(parts) == repoSlugParts &&
		parts[0] != "" &&
		parts[1] != "" &&
		!strings.ContainsAny(s, " \t\n\r")
}
