# Examples

Ready-to-copy `gh-dispatch` configurations for different harnesses and Go code review workflows. Each example is a self-contained config directory (`config.yaml` + `prompts/*.md`) that you can validate or copy directly to `~/.config/gh-dispatch/`.

| Example | Harness(es) | Model(s) | Go Review Focus |
| :--- | :--- | :--- | :--- |
| [01-t3code-multi-provider](01-t3code-multi-provider/config.yaml) | T3 Code only (`copilot`, `codex`, `claudeAgent`, `antigravity`) | `gemini-4-neon` (with `claude-opus-5-5` & `gpt-6.3-astra` commented out for Copilot), `gpt-6.3-astra`, `claude-opus-5-5`, `gemini-4-neon` | 4 repos: API security, worker concurrency, SDK API design, CLI UX |
| [02-copilot-only](02-copilot-only/config.yaml) | GitHub Copilot CLI only | `gemini-4-neon` (high thinking, 1M context window) | Monorepo performance, allocations, cross-package callers |
| [03-codex-desktop](03-codex-desktop/config.yaml) | Codex (`codex exec`) | `gpt-6.2-sol` (everyday PRs) + `gpt-6.3-astra` (architecture/breaking PRs) | Everyday Go correctness vs. deep architecture & invariants |
| [04-claude-code](04-claude-code/config.yaml) | Claude Code (`claude -p`) | `claude-opus-5-5` (high thinking) | Financial correctness, transaction atomicity, error contracts |
| [05-antigravity](05-antigravity/config.yaml) | Antigravity (`agy` via `type: command`) | `gemini-4-helium` (high thinking) | Test rigor, race safety, oracle independence |

## Using an Example

Copy any example folder into your config directory and update the `repos:` slugs and local `path:` entries:

```bash
cp -R examples/01-t3code-multi-provider ~/.config/gh-dispatch
gh-dispatch validate
```
