# software-factory

A factory-in-a-box for building software with AI coding agents.

`factory` is a single Go CLI. It turns a GitHub repo into one where agents can take work from an approved spec to a pull request that proves it works, while humans review only the parts that matter. Agents work freely inside a small set of guardrail files that only humans may change (the **frame**). A change to a frame file needs a cryptographic signature from its owner, made with a 1Password SSH key or a key held in Mac hardware.

> **Status:** early. Sub-project 1a (foundation and frame) is being built. See the [design](docs/superpowers/specs/2026-12-06-software-factory-core-design.md) and [plan](docs/superpowers/plans/2026-12-06-factory-1a-foundation-and-frame.md).

## What works today (1a)

| Command | What it does |
|---|---|
| `factory init --bootstrap --owner <login>` | Writes the repo kit: `AGENTS.md`, the frame block in CODEOWNERS, banned-text and JSON-pin rules, CI workflows, git hooks and Claude Code hooks. It enrolls your signing keys and creates the first commit. |
| `factory frame check` | The local tripwire. It flags frame changes and blocks banned shortcuts (`eslint-disable`, `--no-verify`, skipped tests…) and loosened config. |
| `factory frame ratify <pr>` | Lists a PR's frame changes, then signs them with `--sign` using `--signer op:op://<vault>/<item>` (the 1Password CLI fetches the key for each signature, so 1Password asks every time), `1password` (SSH agent), `mac` (Secretive, Secure Enclave) or `file:<key>`. |
| `factory frame verify --pr <n>` | Runs in CI. It verifies signatures against the base branch's `allowed_signers` and sets the `factory/frame` check run. When a frame change is unsigned it also posts one status comment on the PR that lists the unsigned paths, their owners, the current code and the `factory frame ratify` commands. Later runs edit that same comment (ratified, or no frame changes); PRs that never touch the frame get no comment. |
| `factory frame audit` | Runs after a merge. It opens an issue if an unsigned frame change ever lands, including through direct pushes and force-pushes. |
| `factory keys add` | Enrolls a signing key from any of the same signers (`op:` reads the item's public key with `op read`). |
| `factory doctor` | Checks your tools, signers, config, agent adapters and credentials, and whether GitHub can actually block merges on this repo. |
| `factory task <issue>` | Runs one issue through a coding agent (`--agent claude\|codex\|opencode`; bob is not in the agent image yet) in a Docker sandbox and opens a draft PR. The issue author must have write access, the issue needs a `## Acceptance criteria` checklist, and `--repo-dir` must be a clone of the target repo. In the container sandbox agents never get GitHub credentials; the host pushes and opens the PR. `--sandbox host` is for development only: it has no filesystem isolation, so the agent can reach whatever you can (including your GitHub credentials), and its tools are limited (claude may only edit files and run `git` and `make`; codex runs `--full-auto`). Exit 0 PR created, 2 blocked, 3 refused or error. |

Signing for a frame change should prove a person is present. The `1password` SSH-agent signer may reuse a cached approval, so an agent session on the same machine could sign without a prompt. Prefer `op`: it signs out of the 1Password CLI, reads the private key into memory only, loads it into a private, short-lived `ssh-agent`, signs and signs out again, so 1Password asks on every signature.

Your key reference is personal, so it lives in your user config, `~/.config/factory/factory.yaml` (or `$XDG_CONFIG_HOME/factory/factory.yaml`), never in the repo:

```yaml
signing:
  signer: op                      # default --signer: op | 1password | mac | file:<private key path>
  op_key_ref: op://<vault>/<item> # the 1Password item that holds your SSH key
```

`--signer op:op://<vault>/<item>` wins; a bare `--signer op` uses `$FACTORY_OP_KEY_REF`, then `signing.op_key_ref`. No vault is assumed. Without `--signer`, commands use `signing.signer`. `factory doctor` shows which signer and key reference apply.

Agent credentials are per person too, in the same file. Every value must be an `op://<vault>/<item>/<field>` reference; plain values are a load error:

```yaml
agents:
  claude:   { env: { CLAUDE_CODE_OAUTH_TOKEN: op://<vault>/<item>/<field> } }
  codex:    { env: { OPENAI_API_KEY: op://<vault>/<item>/<field> } }
  opencode: { env: { ANTHROPIC_API_KEY: op://<vault>/<item>/<field> }, model: provider/model }
  bob:      { env: { BOBSHELL_API_KEY: op://<vault>/<item>/<field> } }
```

Run `factory doctor --build-images` once to build the agent image; it includes a pinned `factory`, so the repo's Claude Code hooks work inside the container. Run logs and worktrees live under `$XDG_STATE_HOME/factory` (default `~/.local/state/factory`).

Supports github.com, GitHub Enterprise Cloud (`*.ghe.com`) and GitHub Enterprise Server.

## Roadmap

1. **Core.** Repo kit, frame and signing (1a); an agent runtime in Docker containers that supports Claude Code, Codex, IBM Bob and opencode (1b); a daemon that turns issues into PRs (1c); a multi-agent review panel with a "review guide" comment (1d); specs that change over time, and a dogfood app (1e).
2. Language profiles: Go, Python, TypeScript.
3. Agent-project profiles and evals: watsonx Orchestrate and open-source frameworks.
4. Deploy targets: local, Vercel, IBM Cloud Code Engine, Kubernetes.
5. Ticket intake from Jira and Monday.
6. Self-hosted runners.

## Influences and attribution

This project stands on other people's ideas.

- **Trellis**, by **Rob Yates** and Grove ([repo](https://github.com/grove-hq/trellis), Apache-2.0; [post](https://grovehq.com/blog/trellis-open-source)). It is the direct inspiration for the frame: guardrail files listed in CODEOWNERS, owner ratification signed with a hardware-backed SSH key, banned text, JSON pins, import fences, and checks at several stages with only CI binding.
- **[Grove's software factory](https://grovehq.com/blog/software-factory)**, by Rob Yates: agent-ready specs, isolated worktrees, agents testing their own work, and layered review.
- **Anthropic engineering:**
  - [Building effective agents](https://www.anthropic.com/engineering/building-effective-agents)
  - [Effective context engineering](https://www.anthropic.com/engineering/effective-context-engineering-for-ai-agents)
  - [Effective harnesses for long-running agents](https://anthropic.com/engineering/effective-harnesses-for-long-running-agents)
  - [Harness design for long-running apps](https://anthropic.com/engineering/harness-design-long-running-apps)
  - Agent Skills
- **OpenAI**: [Harness engineering](https://openai.com/index/harness-engineering/) and the [AGENTS.md](https://agents.md) convention.
- **HumanLayer / Dex Horthy**: [12-factor agents](https://github.com/humanlayer/12-factor-agents) and [Advanced context engineering](https://www.humanlayer.com/blog/advanced-context-engineering) (research → plan → implement).
- **Geoffrey Huntley**: the [Ralph loop](https://ghuntley.com/ralph/) and backpressure.
- **Simon Willison**: [Designing agentic loops](https://simonwillison.net/2025/Sep/30/designing-agentic-loops/) and [the lethal trifecta](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/).
- **Spec-driven development**: [GitHub Spec Kit](https://github.com/github/spec-kit), [Kiro](https://kiro.dev), [OpenSpec](https://www.thoughtworks.com/radar/tools/openspec), and Birgitta Böckeler's analysis on martinfowler.com.
- **StrongDM**: the [software factory](https://factory.strongdm.ai), with holdout scenarios and digital twins.
- **Steve Yegge**: [Beads](https://github.com/steveyegge/beads) and Gas Town, on keeping persistent work state outside the context window.
- **METR**, **Hamel Husain** and **Shreya Shankar**: measure, don't trust feelings, plus eval practice.
- **[superpowers](https://github.com/obra/superpowers)**, by Jesse Vincent: the brainstorm → spec → plan → subagent-driven workflow this repo was built with. `factory init` output is compatible with it.

More detail, with per-source notes: [docs/research/2026-12-06-research-notes.md](docs/research/2026-12-06-research-notes.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
