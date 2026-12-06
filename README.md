# software-factory

A factory-in-a-box for building software with AI coding agents.

`factory` is a single Go CLI. It turns a GitHub repo into one where agents can take work from an approved spec to a pull request that proves it works, while humans review only the parts that matter. Agents work freely inside a small set of guardrail files that only humans may change (the **frame**). A change to a frame file needs a cryptographic signature from its owner, made with a 1Password SSH key or a key held in Mac hardware.

> **Status:** early. Sub-project 1a (foundation and frame) is being built. See the [design](docs/superpowers/specs/2026-12-06-software-factory-core-design.md) and [plan](docs/superpowers/plans/2026-12-06-factory-1a-foundation-and-frame.md).

## What works today (1a)

| Command | What it does |
|---|---|
| `factory init --bootstrap --owner <login>` | Writes the repo kit: `AGENTS.md`, the frame block in CODEOWNERS, banned-text and JSON-pin rules, CI workflows, git hooks and Claude Code hooks. It enrolls your signing keys and creates the first commit. |
| `factory frame check` | The local tripwire. It flags frame changes and blocks banned shortcuts (`eslint-disable`, `--no-verify`, skipped tests…) and loosened config. |
| `factory frame ratify <pr>` | Lists a PR's frame changes, then signs them with `--sign` using 1Password, Secretive (Secure Enclave) or a key file. |
| `factory frame verify --pr <n>` | Runs in CI. It verifies signatures against the base branch's `allowed_signers` and sets the `factory/frame` check run. |
| `factory frame audit` | Runs after a merge. It opens an issue if an unsigned frame change ever lands, including through direct pushes and force-pushes. |
| `factory keys add` | Enrolls a signing key. |
| `factory doctor` | Checks your tools, signers, config and whether GitHub can actually block merges on this repo. |

Supports github.com, GitHub Enterprise Cloud (`*.ghe.com`) and GitHub Enterprise Server.

## Roadmap

1. **Core.** Repo kit, frame and signing (1a); an agent runtime in Docker containers that supports Claude Code, Codex, IBM Bob and opencode (1b); a daemon that turns issues into PRs (1c); a multi-agent review panel with a "review guide" comment (1d); specs that change over time, and a dogfood app (1e).
2. Language profiles: Go, Python, TypeScript.
3. Agent-project profiles and evals: watsonx Orchestrate and open-source frameworks.
4. Deploy targets: local, Vercel, IBM Cloud Code Engine, Kubernetes.
5. Ticket intake from Jira and Monday.
6. Self-hosted runners.

## Influences and attribution

This project stands on other people's ideas. Where we borrowed a design, we re-implemented it; no code was copied unless noted.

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
