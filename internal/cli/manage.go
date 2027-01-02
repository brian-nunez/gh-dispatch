package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/brian-nunez/gh-dispatch/internal/config"
)

const (
	subCmdAdd     = "add"
	subCmdList    = "list"
	subCmdRemove  = "remove"
	subCmdRm      = "rm"
	subCmdShow    = "show"
	subCmdSet     = "set"
	subCmdEnable  = "enable"
	subCmdDisable = "disable"
)

func (a *App) cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	force := fs.Bool("force", false, "Overwrite existing config.yaml and starter prompts")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse init flags: %w", err)
	}

	created, err := config.InitDir(a.ConfigDir, *force)
	if err != nil {
		return fmt.Errorf("init config dir: %w", err)
	}

	sort.Strings(created)

	if a.JSON {
		return a.emitJSON(map[string]any{
			"ok":             true,
			jsonKeyConfigDir: a.ConfigDir,
			"created":        created,
		})
	}

	a.printf("Initialized gh-dispatch in %s:\n", a.ConfigDir)

	for _, p := range created {
		a.printf("  - %s\n", p)
	}

	return nil
}

func (a *App) cmdValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(a.Err)

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse validate flags: %w", err)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if valErr := cfg.Validate(a.ConfigDir); valErr != nil {
		return fmt.Errorf("validate config: %w", valErr)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{
			"ok":             true,
			jsonKeyConfigDir: a.ConfigDir,
			"repos":          len(cfg.Repos),
			"harnesses":      len(cfg.Harnesses),
			"rules":          len(cfg.Rules),
		})
	}

	a.printf(
		"OK: %s is valid (%d repos, %d harnesses, %d rules)\n",
		config.Path(a.ConfigDir),
		len(cfg.Repos),
		len(cfg.Harnesses),
		len(cfg.Rules),
	)

	return nil
}

func (a *App) cmdConfig(args []string) error {
	if len(args) > 0 && args[0] != subCmdShow {
		return fmt.Errorf("%w: unknown config subcommand %q (expected: show)", ErrUsage, args[0])
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if a.JSON {
		return a.emitJSON(cfg)
	}

	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config yaml: %w", err)
	}

	if _, wrErr := a.Out.Write(raw); wrErr != nil {
		return fmt.Errorf("write config output: %w", wrErr)
	}

	return nil
}

func (a *App) cmdRepo(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: gh-dispatch repo <add|list|remove>", ErrUsage)
	}

	switch args[0] {
	case subCmdAdd:
		return a.cmdRepoAdd(args[1:])
	case subCmdList:
		return a.cmdRepoList()
	case subCmdRemove, subCmdRm:
		return a.cmdRepoRemove(args[1:])
	default:
		return fmt.Errorf(
			"%w: unknown repo subcommand %q (expected: add, list, remove)",
			ErrUsage,
			args[0],
		)
	}
}

func (a *App) cmdRepoAdd(args []string) error {
	fs := flag.NewFlagSet("repo add", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	localPath := fs.String("path", "", "Local checkout path for this repository")
	pollInterval := fs.String("poll-interval", "", "Per-repo poll interval override (e.g. 2m)")
	baseBranch := fs.String("base-branch", "", "Default base ref for worktrees (e.g. main)")
	fetchPR := fs.Bool("fetch-pr", true, "Fetch and check out PR head in managed worktrees")

	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return fmt.Errorf(
			"%w: usage: gh-dispatch repo add <owner/repo> [--path <dir>] [--poll-interval 60s] [--base-branch main] [--fetch-pr=true]",
			ErrUsage,
		)
	}

	dur, err := parseDurationFlag(*pollInterval)
	if err != nil {
		return err
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	slug := pos[0]
	cfg.Repos[slug] = config.RepoConfig{
		Path:         *localPath,
		PollInterval: dur,
		BaseBranch:   *baseBranch,
		FetchPR:      config.BoolPtr(*fetchPR),
	}

	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, "repo": slug, jsonKeyConfig: cfg.Repos[slug]})
	}

	a.printf("Saved repo %s\n", slug)

	return nil
}

func (a *App) cmdRepoList() error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if a.JSON {
		return a.emitJSON(cfg.Repos)
	}

	names := make([]string, 0, len(cfg.Repos))
	for k := range cfg.Repos {
		names = append(names, k)
	}

	sort.Strings(names)

	if len(names) == 0 {
		a.println("No repos configured.")

		return nil
	}

	for _, name := range names {
		rc := cfg.Repos[name]
		a.printf("%s\tpath=%s\tpoll=%s\n", name, rc.Path, rc.PollInterval.Duration)
	}

	return nil
}

func (a *App) cmdRepoRemove(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: usage: gh-dispatch repo remove <owner/repo>", ErrUsage)
	}

	slug := args[0]

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if _, ok := cfg.Repos[slug]; !ok {
		return fmt.Errorf("%w: repo %q", ErrNotFound, slug)
	}

	delete(cfg.Repos, slug)

	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRemoved: slug})
	}

	a.printf("Removed repo %s\n", slug)

	return nil
}

func (a *App) cmdHarness(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: gh-dispatch harness <add|list|remove>", ErrUsage)
	}

	switch args[0] {
	case subCmdAdd:
		return a.cmdHarnessAdd(args[1:])
	case subCmdList:
		return a.cmdHarnessList()
	case subCmdRemove, subCmdRm:
		return a.cmdHarnessRemove(args[1:])
	default:
		return fmt.Errorf(
			"%w: unknown harness subcommand %q (expected: add, list, remove)",
			ErrUsage,
			args[0],
		)
	}
}

func (a *App) cmdHarnessAdd(args []string) error {
	name, hc, err := parseHarnessAddFlags(a.Err, args)
	if err != nil {
		return err
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	cfg.Harnesses[name] = hc
	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, "harness": name, jsonKeyConfig: hc})
	}

	a.printf("Saved harness %s (type=%s, worktree=%v)\n", name, hc.Type, hc.WorktreeEnabled())

	return nil
}

func parseHarnessAddFlags(
	errOut interface{ Write([]byte) (int, error) },
	args []string,
) (string, config.HarnessConfig, error) {
	fs := flag.NewFlagSet("harness add", flag.ContinueOnError)
	fs.SetOutput(errOut)
	hType := fs.String(
		"type",
		"",
		"Harness type: t3code | codex | copilot | claude | webhook | command",
	)
	wtEnabled := fs.Bool("worktree", true, "Enable isolated git worktree for this harness")
	provider := fs.String("provider", "", "t3code --provider (e.g. codex, claudeAgent)")
	model := fs.String("model", "", "Model name for the harness")
	agent := fs.String("agent", "", "Copilot --agent profile")
	url := fs.String("url", "", "Webhook URL (for type=webhook)")
	timeout := fs.String("timeout", "", "Run timeout (e.g. 30m)")

	var allowTools, extraArgs, headers, argv rawStringSlice
	fs.Var(&allowTools, "allow-tool", "Repeatable allowed tool spec (copilot/claude)")
	fs.Var(&extraArgs, "arg", "Repeatable extra CLI flag")
	fs.Var(&headers, "header", "Repeatable HTTP header Key=Value (webhook)")
	fs.Var(&argv, "argv", "Repeatable command argv element (for type=command)")

	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return "", config.HarnessConfig{}, err
	}

	if len(pos) != 1 || *hType == "" {
		return "", config.HarnessConfig{}, fmt.Errorf(
			"%w: usage: gh-dispatch harness add <name> --type <t3code|codex|copilot|claude|webhook|command> [flags]",
			ErrUsage,
		)
	}

	dur, err := parseDurationFlag(*timeout)
	if err != nil {
		return "", config.HarnessConfig{}, err
	}

	hdrMap, err := parseHeaderPairs(headers)
	if err != nil {
		return "", config.HarnessConfig{}, err
	}

	return pos[0], config.HarnessConfig{
		Type:       *hType,
		Worktree:   config.BoolPtr(*wtEnabled),
		Provider:   *provider,
		Model:      *model,
		Agent:      *agent,
		AllowTools: allowTools,
		Args:       extraArgs,
		URL:        *url,
		Headers:    hdrMap,
		Argv:       argv,
		Timeout:    dur,
	}, nil
}

func parseHeaderPairs(headers []string) (map[string]string, error) {
	if len(headers) == 0 {
		return nil, nil
	}

	hdrMap := make(map[string]string, len(headers))
	for _, h := range headers {
		k, v, ok := strings.Cut(h, "=")
		if !ok {
			return nil, fmt.Errorf("%w: invalid --header %q (expected Key=Value)", ErrUsage, h)
		}

		hdrMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}

	return hdrMap, nil
}

func (a *App) cmdHarnessList() error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if a.JSON {
		return a.emitJSON(cfg.Harnesses)
	}

	names := make([]string, 0, len(cfg.Harnesses))
	for k := range cfg.Harnesses {
		names = append(names, k)
	}

	sort.Strings(names)

	for _, name := range names {
		h := cfg.Harnesses[name]
		a.printf("%s\ttype=%s\tworktree=%v\tmodel=%s\n", name, h.Type, h.WorktreeEnabled(), h.Model)
	}

	return nil
}

func (a *App) cmdHarnessRemove(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: usage: gh-dispatch harness remove <name>", ErrUsage)
	}

	name := args[0]

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if _, ok := cfg.Harnesses[name]; !ok {
		return fmt.Errorf("%w: harness %q", ErrNotFound, name)
	}

	delete(cfg.Harnesses, name)

	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRemoved: name})
	}

	a.printf("Removed harness %s\n", name)

	return nil
}

func (a *App) cmdPrompt(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: gh-dispatch prompt <list|show|set|remove>", ErrUsage)
	}

	dir := config.PromptsDir(a.ConfigDir)

	switch args[0] {
	case subCmdList:
		return a.cmdPromptList(dir)
	case subCmdShow:
		return a.cmdPromptShow(dir, args[1:])
	case subCmdSet:
		return a.cmdPromptSet(dir, args[1:])
	case subCmdRemove, subCmdRm:
		return a.cmdPromptRemove(dir, args[1:])
	default:
		return fmt.Errorf(
			"%w: unknown prompt subcommand %q (expected: list, show, set, remove)",
			ErrUsage,
			args[0],
		)
	}
}

func (a *App) cmdPromptList(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			if a.JSON {
				return a.emitJSON([]string{})
			}

			a.println("No prompts found.")

			return nil
		}

		return fmt.Errorf("read prompts dir %s: %w", dir, err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, filepath.Join(config.PromptsDirName, e.Name()))
		}
	}

	sort.Strings(names)

	if a.JSON {
		return a.emitJSON(names)
	}

	for _, n := range names {
		a.println(n)
	}

	return nil
}

func (a *App) cmdPromptShow(dir string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: usage: gh-dispatch prompt show <name>", ErrUsage)
	}

	p := promptFilePath(dir, args[0])

	b, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("read prompt %s: %w", p, err)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"path": p, "content": string(b)})
	}

	if _, wrErr := a.Out.Write(b); wrErr != nil {
		return fmt.Errorf("write prompt output: %w", wrErr)
	}

	return nil
}

func (a *App) cmdPromptSet(dir string, args []string) error {
	fs := flag.NewFlagSet("prompt set", flag.ContinueOnError)
	fs.SetOutput(a.Err)
	content := fs.String("content", "", "Prompt markdown content")
	fromFile := fs.String("from-file", "", "Copy prompt content from file")
	fromStdin := fs.Bool("stdin", false, "Read prompt content from stdin")

	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return fmt.Errorf(
			"%w: usage: gh-dispatch prompt set <name> (--content ... | --from-file ... | --stdin)",
			ErrUsage,
		)
	}

	text, err := loadPromptText(*content, *fromFile, *fromStdin)
	if err != nil {
		return err
	}

	if mkErr := os.MkdirAll(dir, dirPerm); mkErr != nil {
		return fmt.Errorf("create prompts dir: %w", mkErr)
	}

	p := promptFilePath(dir, pos[0])
	if wrErr := os.WriteFile(p, []byte(text), filePerm); wrErr != nil {
		return fmt.Errorf("write prompt %s: %w", p, wrErr)
	}

	rel := filepath.Join(config.PromptsDirName, filepath.Base(p))
	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, "path": p, "prompt_file": rel})
	}

	a.printf("Saved prompt %s (use --prompt-file %s)\n", p, rel)

	return nil
}

func loadPromptText(content, fromFile string, fromStdin bool) (string, error) {
	var text string

	switch {
	case fromStdin:
		var err error

		text, err = readStdinAll()
		if err != nil {
			return "", err
		}
	case fromFile != "":
		b, err := os.ReadFile(config.ExpandPath(fromFile))
		if err != nil {
			return "", fmt.Errorf("read prompt source %s: %w", fromFile, err)
		}

		text = string(b)
	default:
		text = content
	}

	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%w: prompt content cannot be empty", ErrUsage)
	}

	return text, nil
}

func (a *App) cmdPromptRemove(dir string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: usage: gh-dispatch prompt remove <name>", ErrUsage)
	}

	p := promptFilePath(dir, args[0])
	if err := os.Remove(p); err != nil {
		return fmt.Errorf("remove prompt %s: %w", p, err)
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRemoved: p})
	}

	a.printf("Removed prompt %s\n", p)

	return nil
}

func promptFilePath(promptsDir, name string) string {
	base := filepath.Base(strings.TrimPrefix(name, config.PromptsDirName+"/"))
	if !strings.HasSuffix(base, ".md") && !strings.HasSuffix(base, ".txt") {
		base += ".md"
	}

	return filepath.Join(promptsDir, base)
}

func (a *App) cmdRule(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: gh-dispatch rule <add|list|enable|disable|remove>", ErrUsage)
	}

	switch args[0] {
	case subCmdAdd:
		return a.cmdRuleAdd(args[1:])
	case subCmdList:
		return a.cmdRuleList()
	case subCmdEnable, subCmdDisable:
		return a.cmdRuleToggle(args[0] == subCmdEnable, args[1:])
	case subCmdRemove, subCmdRm:
		return a.cmdRuleRemove(args[1:])
	default:
		return fmt.Errorf(
			"%w: unknown rule subcommand %q (expected: add, list, enable, disable, remove)",
			ErrUsage,
			args[0],
		)
	}
}

func (a *App) cmdRuleAdd(args []string) error {
	rule, err := parseRuleAddFlags(a.Err, args)
	if err != nil {
		return err
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	upsertRule(cfg, rule)

	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRule: rule})
	}

	a.printf(
		"Saved rule %s (harness=%s, events=%s)\n",
		rule.Name,
		rule.Harness,
		strings.Join(rule.Events, ","),
	)

	return nil
}

type ruleFilterFlags struct {
	ignoreDrafts *bool
	ignoreBots   *bool
	authorsInc   stringSlice
	authorsExc   stringSlice
	labelsInc    stringSlice
	labelsExc    stringSlice
	baseBranches stringSlice
	branches     stringSlice
	conclusions  stringSlice
}

func registerRuleFilterFlags(fs *flag.FlagSet) *ruleFilterFlags {
	f := &ruleFilterFlags{
		ignoreDrafts: fs.Bool("ignore-drafts", false, "Skip draft PRs and draft releases"),
		ignoreBots:   fs.Bool("ignore-bots", false, "Skip events authored by bots"),
		authorsInc:   nil,
		authorsExc:   nil,
		labelsInc:    nil,
		labelsExc:    nil,
		baseBranches: nil,
		branches:     nil,
		conclusions:  nil,
	}

	fs.Var(&f.authorsInc, "author-include", "Only match these authors")
	fs.Var(&f.authorsExc, "author-exclude", "Exclude these authors")
	fs.Var(&f.labelsInc, "label-include", "Only match items with any of these labels")
	fs.Var(&f.labelsExc, "label-exclude", "Exclude items with any of these labels")
	fs.Var(&f.baseBranches, "base-branch", "Only match PRs targeting these base branches")
	fs.Var(&f.branches, "branch", "Only match events on these head branches")
	fs.Var(&f.conclusions, "conclusion", "Only match workflow_run/review conclusions")

	return f
}

func (f *ruleFilterFlags) toFilterConfig() config.FilterConfig {
	return config.FilterConfig{
		IgnoreDrafts:   *f.ignoreDrafts,
		IgnoreBots:     *f.ignoreBots,
		AuthorsInclude: f.authorsInc,
		AuthorsExclude: f.authorsExc,
		LabelsInclude:  f.labelsInc,
		LabelsExclude:  f.labelsExc,
		BaseBranches:   f.baseBranches,
		Branches:       f.branches,
		Conclusions:    f.conclusions,
	}
}

func parseRuleAddFlags(
	errOut interface{ Write([]byte) (int, error) },
	args []string,
) (config.RuleConfig, error) {
	fs := flag.NewFlagSet("rule add", flag.ContinueOnError)
	fs.SetOutput(errOut)

	var repos, events stringSlice

	harnessName := fs.String("harness", "", "Harness profile name")
	prompt := fs.String("prompt", "", "Inline Go template prompt")
	promptFile := fs.String("prompt-file", "", "Prompt file path (relative to config-dir)")
	disabled := fs.Bool("disabled", false, "Create rule in disabled state")
	dedupeBySHA := fs.Bool("dedupe-by-sha", false, "Skip if rule already ran for repo#number@sha")
	cooldown := fs.String("cooldown", "", "Minimum duration between runs per repo#number (e.g. 5m)")

	fs.Var(&repos, "repo", "Repeatable repo slug (owner/repo or *)")
	fs.Var(&events, "event", "Repeatable event pattern")

	ff := registerRuleFilterFlags(fs)

	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return config.RuleConfig{}, err
	}

	if len(pos) != 1 {
		return config.RuleConfig{}, fmt.Errorf(
			"%w: usage: gh-dispatch rule add <name> --repo owner/repo --event pull_request.opened --harness <name> (--prompt ... | --prompt-file ...)",
			ErrUsage,
		)
	}

	cooldownDur, err := parseDurationFlag(*cooldown)
	if err != nil {
		return config.RuleConfig{}, err
	}

	return config.RuleConfig{
		Name:        pos[0],
		Enabled:     config.BoolPtr(!*disabled),
		Repos:       repos,
		Events:      events,
		Harness:     *harnessName,
		Prompt:      *prompt,
		PromptFile:  *promptFile,
		DedupeBySHA: *dedupeBySHA,
		Cooldown:    cooldownDur,
		Filters:     ff.toFilterConfig(),
	}, nil
}

func upsertRule(cfg *config.Config, rule config.RuleConfig) {
	for i := range cfg.Rules {
		if cfg.Rules[i].Name == rule.Name {
			cfg.Rules[i] = rule

			return
		}
	}

	cfg.Rules = append(cfg.Rules, rule)
}

func (a *App) cmdRuleList() error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	if a.JSON {
		return a.emitJSON(cfg.Rules)
	}

	if len(cfg.Rules) == 0 {
		a.println("No rules configured.")

		return nil
	}

	for _, r := range cfg.Rules {
		stateStr := "enabled"
		if !r.IsEnabled() {
			stateStr = "disabled"
		}

		a.printf(
			"%s\t[%s]\tharness=%s\trepos=%s\tevents=%s\n",
			r.Name,
			stateStr,
			r.Harness,
			strings.Join(r.Repos, ","),
			strings.Join(r.Events, ","),
		)
	}

	return nil
}

func (a *App) cmdRuleToggle(enable bool, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: usage: gh-dispatch rule <enable|disable> <name>", ErrUsage)
	}

	name := args[0]

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	found := false

	for i := range cfg.Rules {
		if cfg.Rules[i].Name == name {
			cfg.Rules[i].Enabled = config.BoolPtr(enable)
			found = true

			break
		}
	}

	if !found {
		return fmt.Errorf("%w: rule %q", ErrNotFound, name)
	}

	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRule: name, "enabled": enable})
	}

	a.printf("Rule %s enabled=%v\n", name, enable)

	return nil
}

func (a *App) cmdRuleRemove(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: usage: gh-dispatch rule remove <name>", ErrUsage)
	}

	name := args[0]

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}

	next := make([]config.RuleConfig, 0, len(cfg.Rules))
	found := false

	for _, r := range cfg.Rules {
		if r.Name == name {
			found = true

			continue
		}

		next = append(next, r)
	}

	if !found {
		return fmt.Errorf("%w: rule %q", ErrNotFound, name)
	}

	cfg.Rules = next
	if saveErr := a.saveAndValidate(cfg); saveErr != nil {
		return saveErr
	}

	if a.JSON {
		return a.emitJSON(map[string]any{"ok": true, jsonKeyRemoved: name})
	}

	a.printf("Removed rule %s\n", name)

	return nil
}
