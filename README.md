# gh-dispatch

`gh-dispatch` is a lightweight, cross-platform (macOS + Linux) CLI that polls GitHub events locally—without GitHub webhooks or T3 Connect—and spawns native agent sessions in **T3 Code**, **Codex**, **GitHub Copilot CLI**, **Claude Code**, a local **webhook**, or any **custom command**.

- **Zero GitHub webhook setup:** Watch any repository you can read (including repos you don't own) using `ETag` / `If-None-Match` conditional polling.
- **Zero idle token burn:** `304 Not Modified` responses cost zero GitHub API rate limit and wake zero agents.
- **Native harness sessions:** Every run persists in its native harness (T3 Code sidebar, `codex resume`, `copilot --resume`, `claude --resume`) so you can inspect reasoning, tool calls, and diffs.
- **Worktrees by default:** Isolated git worktrees are enabled by default and can be toggled per harness (`worktree: false`).
- **Config + prompts in one folder:** `config.yaml` and `prompts/*.md` live together under `~/.config/gh-dispatch/`.
- **AI-agent ready:** Every management command is non-interactive and supports `--json`. See [docs/AGENT_SETUP.md](docs/AGENT_SETUP.md).

## Build & Install

```bash
go install github.com/brian-nunez/gh-dispatch@latest
# Or from a local clone:
go install .
# Or build a local binary:
go build -o gh-dispatch .
```

## Quickstart

```bash
# 1. Generate ~/.config/gh-dispatch/config.yaml and starter prompts/
gh-dispatch init

# 2. Register a repository with its local checkout path
gh-dispatch repo add acme/backend --path ~/code/backend

# 3. Add a rule connecting GitHub events to a harness and prompt file
gh-dispatch rule add pr-review \
  --repo acme/backend \
  --event pull_request.opened \
  --event pull_request.ready_for_review \
  --harness t3-default \
  --prompt-file prompts/pr-review.md \
  --ignore-drafts \
  --ignore-bots

# 4. Validate and dry-run against a simulated event
gh-dispatch validate
gh-dispatch test --repo acme/backend --event pull_request.opened --number 42

# 5. Run in the foreground (or install as a user-level background service)
gh-dispatch watch
# Optional (no sudo required; launchd on macOS, systemd --user on Linux):
gh-dispatch service install
```

## Directory Layout

```text
~/.config/gh-dispatch/
├── config.yaml
└── prompts/
    ├── pr-review.md
    ├── issue-triage.md
    └── ci-failure.md
```

State (ETags, seen event IDs, run history, and temporary worktrees) is stored separately in `~/.local/state/gh-dispatch/` (Linux) or `~/Library/Application Support/gh-dispatch/` (macOS).

## Supported Harnesses

| Type | Command | Worktree Behavior | Native Session / Inspect |
| :--- | :--- | :--- | :--- |
| `t3code` | `t3 thread start` | Passes `--worktree` when enabled | Appears live in T3 Code sidebar |
| `codex` | `codex exec` | Managed detached git worktree when enabled | `codex resume <id>` / `codex resume --include-non-interactive` |
| `copilot` | `copilot -p` | Managed detached git worktree when enabled | `copilot --resume` |
| `claude` | `claude -p` | Managed detached git worktree when enabled | `claude --resume <id>` |
| `webhook` | HTTP `POST` JSON | Not applicable | Target service |
| `command` | Custom `argv` | Managed detached git worktree when enabled | Custom |

To disable worktrees for a specific harness:

```bash
gh-dispatch harness add codex-direct --type codex --worktree=false
```

## Supported Events

All GitHub Events API types are supported automatically by normalizing `<Name>Event` to `snake_case`, plus GitHub Actions `workflow_run.*` polling when a rule subscribes to it:

- Exact: `pull_request.opened`, `pull_request.ready_for_review`, `pull_request.synchronize`, `issues.opened`, `issue_comment.created`, `pull_request_review.submitted`, `pull_request_review_comment.created`, `push`, `release.published`, `create`, `delete`, `fork`, `watch.started`, `workflow_run.completed`, etc.
- Wildcards: `pull_request.*`, `issues.*`, `workflow_run.*`, or `*` (all events).

## Prompt Template Variables

Prompts (`prompt` or `prompt_file`) are rendered with Go's `text/template` against the normalized GitHub event:

| Variable | Description |
| :--- | :--- |
| `{{.Repo}}` | Repository slug (`owner/repo`) |
| `{{.Number}}` | PR number, issue number, or workflow run number |
| `{{.URL}}` | Web URL for the PR, issue, comment, commit, or workflow run |
| `{{.Type}}` | Normalized event type (`pull_request.opened`, `issues.opened`, `push`, `workflow_run.completed`, etc.) |
| `{{.Category}}` | Event category (`pull_request`, `issues`, `workflow_run`, etc.) |
| `{{.Action}}` | Event action (`opened`, `ready_for_review`, `completed`, etc.) |
| `{{.Author}}` | GitHub username of the actor |
| `{{.HeadRef}}` | Head branch or tag name |
| `{{.BaseRef}}` | Target/base branch name (for PRs) |
| `{{.HeadSHA}}` | Commit SHA |
| `{{.Conclusion}}` | Workflow conclusion (`failure`, `success`, etc.) or review state |
| `{{.Labels}}` | Slice of label names |
| `{{.IsDraft}}` | Boolean draft flag |
| `{{.IsBot}}` | Boolean bot actor flag |
| `{{.ID}}` | Normalized event ID (`evt:...`, `wfr:...`, `trigger:...`) |
| `{{.RawType}}` | Raw GitHub event type (`PullRequestEvent`, etc.) |
| `{{.Title}}` | PR, issue, release, or workflow title *(treat as untrusted data)* |
| `{{.CreatedAt}}` | Event timestamp (`time.Time`) |

## CLI Commands

- `gh-dispatch init [--force]`
- `gh-dispatch validate`
- `gh-dispatch config show`
- `gh-dispatch repo add | list | remove`
- `gh-dispatch harness add | list | remove`
- `gh-dispatch prompt list | show | set | remove`
- `gh-dispatch rule add | list | enable | disable | remove`
- `gh-dispatch trigger --repo <owner/repo> (--pr <N> | --issue <N>) [--rule <name>] [--dry-run]`
- `gh-dispatch test --repo <owner/repo> --event <type> [--live]`
- `gh-dispatch poll [--dry-run]`
- `gh-dispatch watch [--dry-run]`
- `gh-dispatch status`
- `gh-dispatch top [--interval 2s] [--once] [--limit 10]`
- `gh-dispatch stats [--since 168h] [--repo owner/repo] [--harness name] [--rule name]`
- `gh-dispatch doctor`
- `gh-dispatch gc [--dry-run] [--force] [--max-log-age 168h] [--stale-running 2h]`
- `gh-dispatch reviews [--all] [--peek]`
- `gh-dispatch history [--limit 20]`
- `gh-dispatch logs [run-id] [--service] [--tail N]`
- `gh-dispatch service install | uninstall | status`

Pass `--json` before any subcommand for structured JSON output, and `--config-dir <dir>` to target a custom config directory.

## Examples

See [examples/README.md](examples/README.md) for complete, copy-pasteable setups covering T3 Code (multi-provider), GitHub Copilot only, Codex (`gpt-6.2-sol` + `gpt-6.3-astra`), Claude Code (`claude-opus-5-5`), and Antigravity (`gemini-4-helium`).

## Editor Autocomplete (JSON Schema)

`gh-dispatch init` automatically adds a `yaml-language-server` header to `config.yaml` pointing to [schema/config.schema.json](schema/config.schema.json):

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/brian-nunez/gh-dispatch/main/schema/config.schema.json
```

VS Code (Red Hat YAML extension), Neovim (`yamlls`), Zed, and JetBrains IDEs use this comment to provide key autocomplete, enum dropdowns, hover docs, and inline validation. *(While the repo is private, you can also point `$schema=` to a local file path to `schema/config.schema.json`.)*
