# Software factory research notes (2026-12-06)

Gathered before design. These notes summarize the sources; they don't copy them. Dates marked "~" weren't checked.

## 1. Grove / Rob Yates

Rob Yates is Grove's CTO. He used to lead the IBM Watson Assistant engineering team. He has published two posts:

- [Grove's software factory](https://grovehq.com/blog/software-factory) (Nov 12 2026)
- [Open-sourcing Trellis](https://grovehq.com/blog/trellis-open-source) (Dec 2 2026)

### How Grove's factory works

1. **Spec (the "what").** PM and design write specs that agents can work from. Humans own *what* to build; agents and developers own *how*.
2. **Coding agents.** Many Claude Code sessions run in parallel, each in its own git worktree.
3. **Testing.** Every PR gets a Vercel preview deployment. The agent tests the feature with `playwright-cli`, fixes it and redeploys until it passes, and only then marks the PR ready.
4. **Review, in three layers:**
   - Trellis: deterministic checks that fail the build.
   - CodeRabbit: automated review. Every thread must be resolved.
   - A human: reviews architecture, not individual lines.
5. **Product review.** Shown in the diagram but not described.

**Orchestration.** Gas City runs a single "mayor" session. Scheduled shell scripts ("orders") poll for changes and send their output to the mayor. The mayor writes briefs to a "desk" for humans to work through. Beads tracks the work.

**Results.** Merged PRs went from 36 to 572 a month (Feb to Oct 2026).

**Bottlenecks** moved from writing code to:
- writing specs
- managing many agents at once
- PR review, which is still the biggest

### Trellis

- **Repo:** [grove-hq/trellis](https://github.com/grove-hq/trellis). Apache-2.0, Node.js only, npm package `@grovehq/trellis`.
- **What it is:** a guardrail layer. It doesn't handle specs or orchestration.
- **The frame.** Critical files are listed in CODEOWNERS between `trellis:frame-begin` and `trellis:frame-end`:
  - CI workflows, lint config, tsconfig
  - Claude hooks and settings
  - the auth gate and the tenant-scoped DB client
- **Signed changes.** Changing a frame file needs the owner's signature, made with Touch ID (an `sk-ecdsa` SSH key listed in `.trellis/allowed_signers`). Until then, a required CI check stays red.
- **`.trellis/banned-text.json`** blocks text such as `eslint-disable`, `@ts-expect-error` and `--no-verify`, but only in lines added outside the frame.
- **`.trellis/json-pins.json`** pins config values. For example, `scripts.lint` must stay `eslint`.
- **ESLint rules:**
  - `confineImport` ("import fences"): the DB driver can only be imported from one file.
  - `require-literal-dynamic-import`.
- **Checks at every stage.** Only the CI check actually blocks:
  1. agent instructions
  2. Claude PostToolUse hook
  3. Stop hook that runs the linter
  4. commit and push hooks
  5. CI check
  6. signature-verification workflow
- **Patterns:**
  - Authentication: refuse by default, and keep one list of public routes, backed by a check that every route is covered.
  - Tenant isolation: one tenant-scoped database client, and no other way to get a connection.
  - UI: design tokens only.
- **Rule of thumb:** if a machine can check it by reading the code, make it a pattern. If checking needs the code to run, write a test. If it needs judgment, send it to review.
- **Limits:**
  - JavaScript/TypeScript only. Signing works only on macOS.
  - It checks that a guard is present, not that it is correct.
  - It can't see entry points outside the gate, such as background jobs or a second server.
  - Claude hooks don't see edits made through the shell.
  - Someone determined to get around it can.

## 2. What prominent researchers and practitioners agree on

| Practice | Sources |
|---|---|
| Write the spec before the code, as versioned files in the repo | Spec Kit, Kiro, Harper Reed, Huntley, OpenAI harness engineering, Anthropic harness posts |
| Research → plan → implement, with a fresh context for each phase; humans review the spec and plan, not every line of code | HumanLayer (Horthy), Spec Kit, Böckeler |
| One task per session or loop iteration | Anthropic long-running harness, Huntley's Ralph loop, Beads |
| Verification is the core of the system: tests, types, linters, end-to-end browser checks | Anthropic, OpenAI, Willison, Karpathy |
| The agent that writes the code isn't the one that judges it: separate evaluator agent, test scenarios the coding agent can't see | Anthropic (Mar 2026), StrongDM, OpenAI |
| Manage context: AGENTS.md of about 100 lines as a table of contents, progressive disclosure, skills | OpenAI, Anthropic, Thoughtworks |
| Keep state outside the context window: git, progress files, feature JSON, issue graph | Anthropic, Yegge, 12-factor agents |
| Encode taste as mechanical lints whose error messages say how to fix the problem; turn every failure into a rule | OpenAI, Huntley, Hashimoto, Trellis |
| Run agents in a sandbox and avoid the "lethal trifecta" (private data, untrusted content and outbound access together) | Willison, Anthropic, Codex |
| Measure results instead of trusting how fast it feels | METR, Hamel Husain and Shreya Shankar |
| Make every harness piece removable, since better models need less of it | Anthropic harness design (Mar 2026) |

## 3. Open disagreements

- **Human code review.** StrongDM: none. OpenAI: optional. Horthy, Willison and Stanford CodeX: keep it.
- **How heavy specs should be.** Spec Kit and Kiro use several documents per spec. Thoughtworks warns of Markdown fatigue. OpenSpec's delta specs suit existing codebases.
- **Swarm of agents vs. a single strong agent.**
- **Context: compaction vs. resets.** Depends on the model.
- **Cost:** StrongDM spends about $1k per engineer per day; others spend about $200 a month.
- **Productivity:** METR measured a 19% slowdown in 2025; there's no clean number for 2026.

## 4. Key URLs

- https://www.anthropic.com/engineering/building-effective-agents
- https://www.anthropic.com/engineering/effective-context-engineering-for-ai-agents
- https://anthropic.com/engineering/effective-harnesses-for-long-running-agents
- https://anthropic.com/engineering/harness-design-long-running-apps
- https://openai.com/index/harness-engineering/ and https://agents.md
- https://ghuntley.com/ralph/
- https://www.humanlayer.com/blog/advanced-context-engineering
- https://github.com/humanlayer/12-factor-agents
- https://simonwillison.net/2025/Sep/30/designing-agentic-loops/
- https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/
- https://github.com/github/spec-kit, https://kiro.dev, https://www.thoughtworks.com/radar/tools/openspec
- https://factory.strongdm.ai
- https://addyosmani.com/blog/software-factories/
- https://github.com/steveyegge/beads
- https://metr.org/blog/2026-02-24-uplift-update/
- https://hamel.dev/blog/posts/evals-faq/
