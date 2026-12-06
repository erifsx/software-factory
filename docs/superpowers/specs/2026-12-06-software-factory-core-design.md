# Software Factory — Core Design (sub-project #1)

Date: 2026-12-06 · Status: approved by owner (2026-12-06)
Research basis: [docs/research/2026-12-06-research-notes.md](../../research/2026-12-06-research-notes.md)

## 1. Why this exists

The owner spends too much time **babysitting coding agents and reviewing their PRs**.

The factory runs agents unattended, from an approved spec all the way to a PR that is proven to work. It also shrinks human review to the parts that matter.

It serves two settings.

- **Team:** many engineers build *one* product whose specs keep changing.
  - Goal: hand routine implementation to the factory so engineers can move up to bigger problems.
  - Implies: specs that keep changing are a first-class input. Guardrails belong to the team, not to one person.
- **Solo:** one person who can't be at the keyboard all day still wants ambitious projects shipping. Work has to move forward unattended.

Inspiration:

- **Grove's software factory** (Rob Yates): spec → parallel agents → self-testing → layered review.
- **Trellis:** a human-owned "frame" of guardrail files, with signed approval for changes to it.
- **Wider consensus** from Anthropic, OpenAI, HumanLayer, Huntley, Willison and StrongDM:
  - review the spec and plan, not every line of code
  - verification is the product
  - the agent that writes the code is not the one that judges it
  - state lives outside the context window
  - mechanical checks whose error messages say how to fix the problem
  - sandboxed autonomy

## 2. Decisions already made with the owner

| Topic | Decision |
|---|---|
| Overall approach | **A: repo kit plus a small factory daemon.** GitHub is the only source of truth. |
| External orchestration tools | **None.** No Gas City or Town, Beads, OpenSpec, Spec Kit, or a dependency on upstream Trellis. Trellis *ideas* are re-implemented here. |
| Interaction medium | **GitHub** for everything: issues, specs, PRs, review. Jira and Monday are ticket *sources* only (sub-project #5). |
| Coding agents | **Claude Code, Codex, IBM Bob and opencode.** Any of them can implement a task. **Several** are consulted on every PR review. opencode lets a repo run on organization-provided model keys or gateways instead of personal subscriptions. |
| Superpowers | `factory init` output must work with the superpowers plugin. |
| Human review | **Manual review on every PR.** No auto-merge. Every PR gets a **review guide comment** that puts the critical changes first. |
| Signed approval | Needed **only when a PR changes a file in the frame**. The signature is made with a **1Password SSH key** or a **key held in Mac hardware** (Touch ID / Secure Enclave / FIDO2). |
| Credentials | **All project credentials live in 1Password.** |
| Where it runs | **Locally on the owner's Mac** for now. Later: self-hosted runner machines. |
| Deploy targets | Local, Vercel, IBM Cloud Code Engine and Kubernetes. These come in sub-project #4. |
| Languages | Go, Python and TypeScript, plus agent projects on watsonx Orchestrate and open-source frameworks. These come in sub-projects #2 and #3. |
| First real test | A new, throwaway **PostHog-like product-analytics app**, built by the factory. |
| Agent isolation | When running locally on the Mac, **agents run inside Docker containers**. Each container mounts only the task's worktree. It never gets signer sockets, the owner's `gh` login or GitHub tokens. Only the daemon, on the host, talks to GitHub. |
| GitHub identity | **Support both a PAT and a GitHub App.** Work blocks GitHub App access for now, and work PATs expire every 7 days. The PAT path is first-class: expiry is detected, warned about ahead of time, and fails cleanly. |
| Enforcement | On paid plans and public repos, required checks block merges. **Private repos on the free plan** can't block, so **there the owner is the enforcer**, and the factory makes unsigned frame changes impossible to miss (§5.5). |
| Scope of #1 | **Team-ready now.** This covers several engineers or daemons on one repo, CODEOWNERS teams mapped to signers, and specs that change while a task is in flight. Remote runners still come in #6, but nothing in #1 assumes a single user. |

### Sub-project order (agreed)

1. **Core** (this doc)
   - the CLI and repo kit
   - the frame and signing
   - the review panel and review guide
   - the local daemon running the issue → PR loop
2. Language profiles: Go, Python, TypeScript
3. Agent-project profiles and evals: watsonx Orchestrate first, then open-source frameworks
4. Deploy targets: local and Vercel, then Code Engine and Kubernetes; per-PR preview environments
5. Ticket intake from Jira and Monday
6. Remote runners on self-hosted machines, with several daemons sharing one repo

## 3. Approaches considered

- **A — repo kit + stateless daemon, GitHub as state (chosen).** The orchestration is small because GitHub (labels, comments, PRs, checks) does the bookkeeping. The same binary runs on a laptop or any VM.
- **B — glue existing tools** (Gas City, Beads, OpenSpec or Spec Kit, upstream Trellis). Rejected: these tools aren't available in every environment the factory must run in. It would also add a second task tracker next to GitHub.
- **C — full platform** (server, database, dashboard). Rejected: the most work and the most to operate, and it competes with GitHub as the place you interact.

## 4. Goals, non-goals, anti-goals

**Goals for sub-project #1**

- `factory` CLI: one Go binary. Commands: `doctor`, `init`, `run`, `task`, `review`, `frame …`, `keys …`.
- An issue labelled `factory:ready` becomes a draft PR → CI green → reviewed by several agents → marked ready with a review guide. **No human input in between.**
- Frame enforcement and signed ratification, with a 1Password signer and a Mac-hardware signer.
- Secrets from 1Password only.
- Repo kit layout that follows the superpowers conventions.
- Enough TypeScript support (one minimal profile, local verification only) to build the PostHog-like test app.
- Team-ready:
  - several daemons can safely share a repo
  - team signers come from CODEOWNERS
  - spec changes are detected and turned into delta tasks (§5.10)
  - agents run in Docker containers
  - GitHub auth works with either a PAT or a GitHub App

**Non-goals for #1**

- auto-merge
- remote runner provisioning. Running the same binary plus Docker on a VM by hand should still work.
- Jira or Monday
- Orchestrate or other agent frameworks
- Go and Python profiles beyond stubs
- cloud deploys
- per-PR preview environments
- a web dashboard
- notifications beyond what GitHub already does

**Anti-goals.** Any of these means failure, even if the code works:

- An agent stops mid-run to ask permission or a question, and the run just sits there. Runs either finish or fail cleanly into `factory:blocked` with a written reason.
- The review guide is noise that the owner learns to skip.
- Any path lets an agent ratify a frame change, or get a frame change merged unsigned.
- Secrets show up in the repo, in logs, in PR comments or in agent transcripts.
- Fix or review loops run without limit (Rob's warning).
- The factory needs the owner to tend it more than the agents did.

## 5. Architecture

```
GitHub (issues, labels, PRs, checks, comments)  ← the only source of truth
        ▲   poll / act via gh API
        │
  factory run (daemon, Go) ── reads .factory/config.yaml in each enrolled repo
        │
        ├─ per task: git worktree ─► Implementer adapter (claude | codex | bob)
        │                             phases: plan → implement → verify → PR → fix CI
        ├─ per PR: Review panel ─► N reviewer adapters (in parallel) → aggregator
        │                             → fix round(s) → Review Guide comment
        └─ secrets: 1Password (service account) → op run, injected only where needed

Repo kit (written by factory init): AGENTS.md, skills, frame, CI workflows,
hooks, spec/plan folders, verify contract.
CI (GitHub Actions): verify, factory/frame check, signature verification.
```

### 5.1 The `factory` CLI

| Command | Purpose |
|---|---|
| `factory doctor` | Checks the tools it needs (git, gh, op, docker, claude, codex, bob, and the toolchain for the profile), GitHub auth, 1Password auth and signer setup. For each failure it prints the exact fix. It never installs anything without asking. |
| `factory init [--profile ts-web] [--owner <login>] [--bootstrap]` | Writes the repo kit into the current repo. It is idempotent. With `--bootstrap` it enrolls signing keys and creates the first commit locally; the human pushes it. |
| `factory run` | The daemon. It polls each enrolled repo and runs tasks and reviews. |
| `factory task <issue>` | Runs one task in the foreground, for debugging. |
| `factory review <pr>` | Runs the review panel on any PR, including ones written by humans. |
| `factory frame check [--staged\|--worktree\|--range A...B]` | The tripwire. It checks frame edits, banned text and JSON pins. Hooks and CI both use it. |
| `factory frame ratify <pr> [--sign <code>]` | Lists the frame changes in a PR, then signs them. |
| `factory keys add --signer 1password\|mac` | Enrolls a signing key. This is itself a frame change, so an existing key must ratify it. |
| `factory upgrade` | Pulls a newer repo kit into the repo as a signed PR. |

Repos are enrolled in `~/.config/factory/factory.yaml`: a list of repos, the daemon's poll interval, and its concurrency limit.

### 5.2 Repo kit (what `init` writes)

```
AGENTS.md                      # ~100-line table of contents: build/verify commands, layout, rules, frame warning
CLAUDE.md                      # one line: @AGENTS.md (+ Claude-specific notes if any)
.factory/
  config.yaml                  # agents, roles, budgets, profile, verify commands, critical-path rules, 1Password refs
  allowed_signers              # OpenSSH allowed_signers, namespace "factory-ratify"
  banned-text.json             # Trellis format: {text, why, allow:[{files, with, why}]}
  json-pins.json               # Trellis format: {files, key, value, why}
  env.tpl                      # op:// references for dev/test secrets (no values)
  prompts/                     # phase prompts used by adapters (plan, implement, fix, review, guide)
.agents/skills/                # shared skills (factory-task, verify, review-checklist, …)
.claude/skills -> ../.agents/skills
.claude/settings.json          # hooks: PostToolUse(Edit/Write) + Stop → factory frame check / lint
.github/
  CODEOWNERS                   # frame block between "# factory:frame-begin" / "# factory:frame-end"
  workflows/ci.yml             # runs the verify contract
  workflows/frame.yml          # required check "factory/frame"
  workflows/frame-verify.yml   # verifies ratify signatures posted as PR comments
  pull_request_template.md
docs/superpowers/specs/        # approved specs (superpowers convention)
docs/superpowers/plans/        # implementation plans (superpowers convention)
Makefile (or Taskfile)         # `verify` target = the verify contract
```

**What is always in the frame:**

- CODEOWNERS
- `.github/workflows/`
- `.factory/`
- `.claude/settings.json`, `.claude/hooks/`
- `AGENTS.md`
- the profile's lint, typecheck and test configs
- the verify target

**Verify contract.** Every profile exposes one command, `make verify`. Agents and CI both run exactly this command. It covers lint, typecheck, unit tests and end-to-end tests. If it passes locally it passes in CI, apart from environment differences, which get logged.

### 5.3 Task lifecycle (labels are the state machine)

```
(human) spec PR merged ─┐
                        ▼
issue + label factory:ready ──► factory:planning ──► factory:building ──► factory:verifying
                                     │                                         │
                          (large tasks, optional)                         draft PR open
                          factory:plan-review ◄─ human approves plan          │
                                                                    CI fix loop (≤ N)
                                                                               ▼
                                                    factory:reviewing (agent panel, fix rounds ≤ M)
                                                                               ▼
                                     factory:in-review (PR ready + Review Guide; human reviews/merges)
any phase ──► factory:blocked (comment explains why + what's needed)
```

- **Only people with write access can trigger paid work** (owner requirement, 2026-12-06). Agent runs cost money (model APIs and subscriptions), and public repos receive issues, PRs and comments from strangers.
  - Before claiming an issue, reviewing a PR, or acting on any `/factory` command, label or review event, the daemon checks the actor's permission (`GET /repos/{o}/{r}/collaborators/{user}/permission`). It proceeds only for `write`, `maintain` or `admin`.
    - "Actor" means the issue or PR author, and also whoever applied the triggering label or wrote the comment.
    - Anything else is ignored without a reply, so strangers can't use the bot to spam.
  - Repo settings that `init` prints and `doctor` checks:
    - Actions approval for fork PRs is set to "all outside collaborators".
    - The `restrict-prs` workflow auto-closes PRs from non-collaborators.
    - Kit workflows never call paid services on events from non-writers.
- **Input.** An issue labelled `factory:ready`. Its body links to an approved spec in `docs/superpowers/specs/`. For small tasks the issue body itself is the spec.
  - Specs are approved by merging a spec PR. That is where the "what" gets reviewed, which is the highest-leverage review.
  - A spec can be written interactively. For example, with Claude Code plus superpowers brainstorming, the owner works with the agent at the keyboard.
- **Acceptance criteria are required.**
  - The issue template and the spec format both have an "Acceptance criteria" checklist.
  - When a task has none, it goes straight to `factory:blocked` with a comment saying so. An agent never makes criteria up.
  - The plan maps each criterion to the tests that prove it. This mapping feeds the review guide's spec-conformance section.
- **Claiming a task (safe with several daemons).**
  1. The daemon posts a claim comment holding `run_id`, the daemon ID, `lease_until` and the spec commit SHA.
  2. It re-reads the issue's comments. **The earliest unexpired claim wins**; the losers delete their own claims and back off.
  3. The winner sets `factory:planning` and renews the lease every few minutes by editing its claim comment.
  4. Any daemon may take over a claim whose lease has expired. It posts a takeover note and resumes from the branch's last commit and plan file.
  - Daemons only pick up issues in repos and with labels they are configured for, so several engineers' daemons and a VM daemon can share a repo.
- **Phases.** Each phase runs in a *fresh* agent session in a fresh worktree on branch `factory/<issue>-<slug>`. Phases hand off through files, not chat history:
  - **Plan:** writes `docs/superpowers/plans/<date>-<slug>.md`.
    - If the plan exceeds `plan_review_threshold` (tasks or files), the daemon stops at `factory:plan-review`.
    - The plan is posted as a draft PR for a human to approve with `/factory approve-plan`.
  - **Implement:** works through the plan with TDD and commits after each task.
  - **Verify:** runs `make verify` and opens a draft PR. It waits for CI and gives the CI log back to the implementer, for at most `ci_fix_rounds` rounds (default 3).
- **Review.** Covered in section 5.4.
- **Hand-off.**
  - The PR is marked ready, labelled `factory:in-review`, and the issue author is assigned as reviewer.
  - Human review comments go back into a fix session. The daemon watches for "changes requested" reviews and for `/factory fix` comments.
  - **A human merges.**
- **Budgets per run:**
  - wall-clock time
  - agent turns
  - cost, where the agent reports it
  - fix rounds

  Going over any budget sends the issue to `factory:blocked` with a summary. It never loops silently.
- **Run record.** One PR comment, updated as the run goes. It holds:
  - which agent did which phase
  - durations, iteration counts and cost
  - links to the logs

### 5.4 Multi-agent review panel and review guide

- **Panel.** `review.panel` in config, default `[claude, codex, bob, opencode]`, filtered to the repo's enabled agents.
  - The implementer is excluded when at least two other agents are available. Otherwise it reviews in a fresh session with a skeptical-reviewer prompt.
  - Reviewers run in parallel, each in its own clean worktree at the PR head.
- **What each reviewer sees:**
  - the diff
  - the spec and plan
  - the frame list
  - the critical-path rules
  - a JSON schema for the answer
- **What each reviewer returns** for every finding:
  - `file`, `line`
  - `severity` (blocker / major / minor / nit)
  - `category`
  - `summary`
  - `failure_scenario`
  - `critical_change` (boolean)
- **Aggregator.** Deterministic code, plus one agent call to merge findings with the same meaning.
  - **Dedup:** findings that point at the same lines and say the same thing are merged.
  - **Confidence:** the more reviewers agree, the higher it goes.
  - **Blockers and majors**, raised by at least 2 reviewers or confirmed by a verify pass, go back to the implementer for at most `review_fix_rounds` rounds (default 2).
  - **Verify pass.** For a blocker or major raised by only one reviewer, a fresh agent call tries to reproduce the failure scenario by writing a failing test in a scratch worktree.
    - If it reproduces, the finding counts as confirmed and the test goes to the implementer.
    - If not, the finding appears in the guide marked unconfirmed.
    - This pass has its own budget.
  - **Nits** are never sent back to be fixed. They appear in the guide, collapsed. This is how the review loop stays bounded.
- **Critical-change detection** combines two sources:
  - **Deterministic path rules** in config:
    - frame files
    - auth
    - data access
    - migrations
    - public API and schemas
    - dependency manifests
    - prompts and tool definitions in agent projects
  - **Reviewer flags.**
- **Review guide comment.** One comment, updated in place. Order:
  1. **Frame changes.** Signature status, plus the exact `factory frame ratify <pr>` command to run.
  2. **Critical changes.** For each: file and line link, one sentence on *why it matters*, and any open reviewer concern.
  3. **Spec conformance.** Which acceptance criteria are met, how each is proven, and anything that deviates from the spec.
  4. **Evidence.** `make verify` result, test counts, end-to-end results and screenshots, and the CI link.
  5. **Unresolved reviewer findings**, with confidence.
  6. **Routine changes**, collapsed.
  7. The run record link.
- **Comment-based PR review** (owner direction, 2026-12-06: the factory will eventually be driven by review comments).
  - **Review comments are first-class.** Human and agent reviewers both leave inline comments on lines (`pull_request_review_comment`) and top-level review comments. The factory treats each unresolved thread as a unit of work.
  - **The loop:**
    1. A writer leaves comments and submits a review, either "changes requested" or a `/factory fix` comment.
    2. A fix session gets every unresolved thread, with its file, line and conversation, and pushes fixes.
    3. The factory replies **in each thread** with what changed (commit link) or why it didn't change anything, and resolves threads it fully addressed.
    4. Threads it disagrees with stay open, with a short explanation, for the human to decide.
  - **Agent reviewers post inline too.** Panel findings at major severity or above become inline review comments on the exact lines, alongside the review guide. Nits stay in the guide only, to keep threads quiet.
  - **Bounded:**
    - Each review round counts against `review_fix_rounds`.
    - A thread the factory has already answered twice without the human replying is left alone.
    - The factory never re-opens a thread a human resolved.
  - **Writers only:** the "only people with write access can trigger paid work" rule (§5.3) applies to every comment, review and command. A comment from a non-writer never starts an agent run.
  - **Event volume:** comment-heavy PRs produce many GitHub events. Workflows triggered by comments must use per-run concurrency groups for non-matching comments, so chatter can't cancel or starve real work (see `frame-verify.yml`).

### 5.5 Frame and signed ratification (Trellis re-implemented in Go)

- **The frame** is the block in CODEOWNERS between `# factory:frame-begin` and `# factory:frame-end`. Each line maps a path pattern to an owner who may ratify it.
- **Tripwire (`factory frame check`).** It runs at four places:
  - in Claude Code hooks
  - in git pre-commit and pre-push hooks, which `init` installs
  - in CI
  - in the daemon, before it opens a PR

  It checks three things:
  1. **Frame edits:** these warn locally, and block in CI unless ratified.
  2. **Banned text:** only lines added outside the frame are scanned. Defaults: `eslint-disable`, `@ts-expect-error`, `# type: ignore`, `//nolint`, `--no-verify`, `t.Skip(`, `pytest.mark.skip`, `it.skip(`.
  3. **JSON pins.**

  Its error messages state the rule, the reason, and the right fix. They tell the agent to fix the code, not the rule.
- **Ratify.**
  1. `factory frame ratify <pr>` lists each frame file with before and after content hashes and prints a challenge code.
  2. `--sign <code>` signs `{repo, pr, base_sha, [(path, before_hash, after_hash)…]}` with `ssh-keygen -Y sign -n factory-ratify`, using the selected signer, and posts the signature as a PR comment.
  3. The signature stays valid when later pushes don't touch the frame. It can't be replayed on another PR or base.
- **Signers.**
  - **1Password:** an Ed25519 SSH key stored in 1Password, used through the 1Password SSH agent socket. 1Password must be set to ask for approval on *every* use; `doctor` checks this as far as it can, and the docs describe it. Approval is biometric or by password.
  - **Finding from the first live test (2026-12-06): a 1Password signature does not prove a human was present.**
    - 1Password's default ("Ask approval for each new: application", "Remember key approval: until 1Password locks") reuses an earlier approval for the same app. In the first live test, an agent session on the owner's Mac posted a valid owner signature with no prompt at all.
    - 1Password has no per-key "approve every use" option. The closest is the account-wide "Ask approval for each new: request" setting, which CI cannot check.
    - **Direction:**
      - Support FIDO2 `sk-` keys (for example a YubiKey) as the presence-proving signer. Enroll them in `allowed_signers` without `no-touch-required` (and optionally with `verify-required`), so `ssh-keygen -Y verify` in CI rejects signatures made without a physical touch.
      - Treat 1Password as a convenience signer, and say so in `doctor`.
      - Never give a Claude/agent session on the host access to a signer socket; `doctor` and `ratify` warn when run inside an agent session.
  - **Mac hardware:** a Secure Enclave key, for example created with Secretive, or an `sk-ecdsa` key on a FIDO2 security key or passkey. Each signature needs Touch ID or a physical touch.
  - Both produce standard SSH signatures, which are checked against `.factory/allowed_signers` read from the **base branch**.
  - Signing requires being at a Mac (1Password's SSH agent is desktop-only). That's acceptable because frame changes are rare. The review guide says so clearly.
- **Verification in CI.** `frame-verify.yml` is triggered by comments. It verifies the signature and sets `factory/frame` to green. A ratification counts only for the files CODEOWNERS assigns to the signer.
- **Branch ruleset** (`init` prints the steps, or applies them if it has admin rights):
  - required checks: `factory/frame` and `ci`
  - 1 approving review
  - no force-push
  - empty bypass list

  This sits on top of normal human review. A signature never replaces the human approval.
- **`factory/frame` is a check run, not a commit status** (decided during implementation, 2026-12-06).
  - Anyone holding a PAT can post a commit status, so the gate is a check run created through the Checks API, which only GitHub Apps (such as the Actions `GITHUB_TOKEN`) can call.
  - The ruleset pins both required checks to the GitHub Actions app.
  - **Remaining risk:** a workflow file added on the PR branch could create a check with the same name. Mitigations:
    - automation tokens, including the daemon's PAT, get **no Workflows permission**
    - on Team or Enterprise, a push ruleset restricts `.github/workflows/**`
    - the post-merge audit catches anything that lands
- **What agents can never do:**
  - write to `allowed_signers` without ratification
  - reach a signer: the daemon never holds signer access, and agents run in containers that have no signer sockets and no GitHub credentials (§5.6)
- **Bootstrapping trust.** `factory init` on a repo without `.factory/allowed_signers`:
  1. It asks the human running it to enroll **two keys by default**: their 1Password key and their Mac-hardware key. That way losing one doesn't lock the repo.
  2. It commits `allowed_signers` and the CODEOWNERS frame as the **first commit, pushed directly** by that human, before the ruleset exists. This is trust on first use, done by a person at a keyboard. The daemon never does it.
  3. Later kit changes (upgrades) arrive as normal ratified PRs.
- **Recovery (break-glass).**
  1. A repo admin temporarily removes `factory/frame` from the required checks.
  2. The admin merges a PR that rewrites `allowed_signers`.
  3. The admin restores the check.

  The steps are in `docs/factory/break-glass.md`. The frame workflow also posts a loud audit comment and issue whenever `allowed_signers` changes without a valid signature from a key that was already enrolled.
- **Team signers.**
  - Each principal in `allowed_signers` is a GitHub login.
  - CODEOWNERS frame entries may name users or `@org/team`. CI resolves team membership through the GitHub API, which needs `read:org`.
  - A signature from any enrolled member of the owning team ratifies that path. A signature covers only the paths its signer owns, so a PR touching two owners' paths needs both.
- **Where checks can't block** (private repos on the free plan): the factory still makes unsigned frame changes impossible to miss.
  - The PR gets a `factory:frame-unsigned` label and a red check.
  - The review guide's first line is a do-not-merge banner.
  - The daemon never marks such a PR ready.
  - A **post-merge audit**, run on every push to the default branch, opens a high-priority issue if a frame change ever lands unsigned.
  - `doctor` reports which mode each repo is in: enforced or advisory.

### 5.6 Agent adapters

One Go interface:

```go
type Agent interface {
    Name() string
    Run(ctx context.Context, req RunRequest) (RunResult, error) // worktree, prompt, budget, mode (implement|review), output schema
}
```

| Agent | Headless invocation (to verify against installed versions) |
|---|---|
| Claude Code | `claude -p --output-format stream-json`, with the permission mode and allowed tools taken from config. The project hooks stay active. |
| Codex | `codex exec --json` with its sandbox and approval policy taken from config. |
| IBM Bob | Bob Shell: `bob -p … --format stream-json` (needs API-key auth; destructive tools need `--yolo`; `--max-cost` is supported). Newer docs describe `bob run`, so the adapter detects the version. |
| opencode | `opencode run` with JSON output. The provider and model come from config, and the provider keys come from 1Password, so work runs can use work-approved providers. |

- **Per-repo agent roster.** `agents.enabled` in `.factory/config.yaml` lists the agents a repo may use. A team repo can list only `[opencode, bob]` so that personal subscriptions are never used there, and `doctor` checks the roster against the credentials available.

- **Agent selection:**
  - `agents.implementer.default` plus `fallback` in config.
  - An issue label `agent:<name>` overrides the default.
  - If an agent is unavailable, for example because it is rate-limited, the daemon falls back to the next one.
- **Containers (the default, including on the Mac).** Every agent session runs in a Docker container (Rancher Desktop locally):
  - **Image:** one per profile. It holds the agent CLIs and the toolchain, so that `make verify` works inside the container. The images are built by `factory doctor --build-images`.
  - **Mounts:** only the task's worktree, read-write, plus a per-run scratch directory. Never `$HOME`, never `~/.ssh`, never the 1Password or Secretive sockets, never the Docker socket.
  - **Environment:** only what the agent needs to authenticate, plus the dev/test secrets from `op run`, all injected by the daemon:
    - Claude Code: a long-lived OAuth token (`claude setup-token`) or an API key
    - Codex: an API key, or an auth file mounted read-only
    - Bob: an API key, which headless mode requires
    - These credentials live in 1Password.
  - **No git push and no GitHub API access from inside the container.** Agents commit locally in the worktree. **The daemon on the host pushes, opens PRs, comments and labels** with the factory's GitHub identity.
  - **Network:** outbound access is allowed in #1, because package installs and model APIs need it. A per-profile egress allowlist is a config hook for later.
  - **Inside the container**, each agent runs in its most autonomous mode. The container is the sandbox.
  - **Logins that don't work in containers:** if `doctor` finds an agent whose login can't be carried into a container, that agent is marked unavailable for implementation rather than run on the host.

### 5.7 Secrets (1Password)

- **One 1Password vault per project.**
  - The vault name is set in `.factory/config.yaml`.
  - `.factory/env.tpl` holds only `op://` references.
- **The daemon's credentials:**
  - It authenticates with a **1Password service account** that can read only those vaults. The token is stored in the macOS Keychain and later in the runner's secret store.
  - Its GitHub identity is set per repo in config: `github.auth: pat | app`. The credentials live in 1Password.
    - **PAT** (first-class, because work allows only PATs for now):
      - Use a fine-grained PAT scoped to the enrolled repos, ideally belonging to a **dedicated bot account**.
      - The daemon reads the token's expiry from GitHub's response headers.
      - From 48 hours before expiry, it comments on its own status issue and logs a warning.
      - Once the token has expired, it stops claiming work, finishes nothing half-way, and posts a clear "rotate the PAT in 1Password item X" message.
      - It re-reads the token from 1Password at the start of each cycle, so updating the 1Password item is the whole rotation.
    - **Caveat when the PAT belongs to a person.** If the PAT belongs to an engineer rather than a bot, PRs are authored by that engineer, and GitHub won't let them approve their own PRs. Approval must then come from someone else. That's normal on a team; a solo owner needs a bot account. `doctor` warns about this.
    - **GitHub App:** an installation token minted from the App's private key, which is kept in 1Password. These tokens are short-lived and need no rotation.
- **Agents get secrets only through `op run --env-file .factory/env.tpl -- make verify`.** That gives them dev and test secrets only. Production credentials never reach an agent. Deploy credentials live only in GitHub environment secrets, used in sub-project #4.
- **`factory secrets sync`** pushes the CI secrets listed in config from 1Password to GitHub Actions secrets.
- **Log redaction.** Transcripts and logs pass through a redactor that masks every secret value the daemon loaded, before anything is written or posted.
- **Lethal trifecta mitigation.** Issue and ticket text is untrusted input.
  - Agents that read it get only dev and test secrets, and never deploy or signing access.
  - Network access is left open in v1 on the Mac. Restricting it is planned for the container mode.

### 5.8 Superpowers compatibility

- Specs and plans live in superpowers' default folders: `docs/superpowers/specs/` and `docs/superpowers/plans/`. The spec format follows superpowers' design-doc shape.
- **Interactive authoring.** An owner using superpowers brainstorming in Claude Code produces a spec the factory can pick up. Labelling the issue `factory:ready` hands it over.
- **Headless runs.** `AGENTS.md` has a "Running under the factory" section. When `FACTORY_RUN=1`:
  - skip brainstorming, since the spec is already approved on GitHub
  - never ask questions; write blockers to `.factory/run/blocked.md` and stop
  - use writing-plans, then executing-plans or subagent-driven-development, with TDD and verification-before-completion

  Superpowers defers to AGENTS.md and CLAUDE.md, so this override is honoured.
- **Superpowers is optional.**
  - The factory's own phase prompts in `.factory/prompts/` and skills in `.agents/skills/` cover plan, implement and verify without it.
  - Codex can load superpowers too. Bob gets the factory prompts.

### 5.9 Minimal TypeScript profile for dogfooding (`ts-web`)

- **Stack:**
  - Next.js and TypeScript, managed with pnpm
  - ESLint, including an import-fence rule ported from Trellis's `confineImport`
  - Vitest and Playwright
  - `make verify` = lint, typecheck, unit tests, then Playwright against a dev server started per worktree on a free port
- **First test project:** a new repo with a PostHog-like app. Scope: event ingest API, event explorer and a basic funnel/insight view, on SQLite or Postgres in Docker. It is greenfield and throwaway.
- The owner writes the initial spec interactively. Everything after that runs through the factory.

### 5.10 Spec evolution (team setting: specs that keep changing)

- **Specs are living files** in `docs/superpowers/specs/`. They change only through merged PRs, so every spec version is a commit.
- **Turning a spec change into tasks.** When a merge to the default branch changes a spec, the daemon runs a delta job. The job is given the old spec, the new spec, and the current code map, and it:
  1. **Opens one proposed issue per resulting change**, labelled `factory:proposed`. Each issue links to the spec diff and carries its own acceptance criteria.
  2. **Lists which tests and evals no longer hold**, in each issue.
  3. **Posts a summary comment** on the spec PR.

  A human triages proposed issues to `factory:ready`. A config option, `spec_delta.auto_ready`, can skip triage for small deltas, but it is off by default.
- **In-flight tasks.** Every claim records the spec commit SHA. If a spec changes under a running task:
  - **Before `factory:in-review`:** the task pauses with the label `factory:spec-changed`. It then re-plans against the delta, keeping commits that still apply, and continues. If the change makes the task obsolete, it closes with an explanation.
  - **In review:** the PR is left alone. The daemon comments with the spec delta and opens a follow-up proposed issue. Merging is still a human decision.

## 6. Success criteria for sub-project #1

1. `factory doctor` and `factory init` turn a new GitHub repo into a factory-enabled one, and the init PR is signed with the owner's 1Password key.
2. Ten or more issues on the PostHog-like repo go from `factory:ready` to `factory:in-review` with **zero human interaction mid-run**. Any that fail end at `factory:blocked` with a usable reason.
3. Each of those PRs has a review guide. The owner can review a typical PR in **10 minutes or less** by reading the guide and the critical lines.
4. All four agents (Claude Code, Codex, Bob, opencode) each implement at least one of those issues. Every PR is reviewed by at least two agents.
5. A deliberate agent attempt to change a frame file (for example, loosening a lint rule) is caught, and both signer types work.
   - On an enforced repo (paid GitHub), the merge is blocked until the change is signed.
   - On an advisory repo (private, free plan), the PR is labelled and bannered, is never marked ready, and the post-merge audit catches a forced merge.
5a. **Team readiness**, shown on a test repo:
   - Two daemons run against one repo without ever both claiming the same issue.
   - An expired lease is taken over and the task resumes.
   - A spec change produces proposed delta issues.
   - An in-flight task re-plans after its spec changes.
   - A CODEOWNERS team member's signature ratifies only that team's paths.
5b. A PAT that is about to expire produces a warning 48 hours ahead. An expired one stops new claims cleanly, and the daemon recovers once the token is updated in 1Password.
5c. No agent container can reach a signer socket, a GitHub credential or `$HOME`. This is checked by a test task that tries each.
6. No secret value appears in any log, comment or transcript. A canary secret is used to check this.
7. Measured and reported per PR: cycle time from ready to in-review, fix rounds, cost, and the number of human review comments.

## 7. Left to the builder

- Go module layout and libraries, for example `go-gh` and `cobra`.
- The polling interval, and the backoff when GitHub rate-limits.
- Exact prompt wording.
- Whether stream-json is parsed live or only at the end.
- Exact CLI flags for each agent version. Verify them against installed versions with `--help`; Bob's `-p` vs `run` especially.
- Where each agent reads project instructions and skills: Codex `AGENTS.md` and `.agents/skills`, Claude `CLAUDE.md` and `.claude/skills`, Bob TBD. Add per-agent shims as needed.
- Log storage layout: `~/.local/state/factory/runs/<run-id>/`.
- How each agent's login works inside a container: Claude `setup-token`, Codex auth file or API key, Bob API key. Verify each against current docs.

## 8. Calls made by the designer (owner: please check)

1. **Acceptance criteria are mandatory.** A task without them is blocked rather than guessed at.
2. **The verify pass** for a blocker only one reviewer raised is an agent that tries to reproduce it with a failing test. Only blockers it reproduces trigger automatic fixes.
3. **Two signing keys by default** (1Password plus Mac hardware). Bootstrap is trust on first use by a human. Recovery is a documented break-glass procedure for an admin.
4. **Advisory mode** on free private repos: a label, a banner, never marked ready, and a post-merge audit issue.
5. **Delta tasks are proposed, not auto-ready.** A human triages them. In-flight tasks re-plan; PRs already in review get a follow-up issue instead.
6. **No agent ever pushes or talks to GitHub.** Only the daemon on the host does, so tokens stay out of containers.
7. **Outbound network is open in #1.** An egress allowlist is left as a config hook.
8. **The CLI and daemon are written in Go.** Trellis ideas are re-implemented, not depended on.

## 9. Deferred decisions (recorded, not designed)

- **Multi-user, bring-your-own keys and logins.** In a shared factory, for example on a shared runner serving many engineers, each engineer may need their own agent logins or model keys. Their tasks would then run on their credentials, with their own cost attribution and their own GitHub identity.
  - #1 assumes **one set of agent credentials per daemon**, selected through the repo's agent roster.
  - Nothing in #1 should make per-user credentials impossible later. In particular, credentials are looked up through one place, the `credentials` resolver, and never read directly by adapters.
  - To be designed later; probably alongside #6, remote runners.
