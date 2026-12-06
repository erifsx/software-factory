# Factory 1b: Agent Runtime Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `factory task <issue>` takes one GitHub issue and turns it into a draft PR, with no human input in between:
- An enabled coding agent plans and implements the work inside a Docker container that sees only a git worktree.
- Secrets come from 1Password.
- The host does all GitHub writes.

**Architecture:**
- `internal/creds` resolves `op://` references through the 1Password CLI and registers every value with `internal/redact`.
- `internal/sandbox` runs commands in Docker, or on the host for development.
- `internal/agent` holds one adapter per agent CLI (claude, codex, opencode, bob). Each builds the command line and parses that CLI's JSON output.
- `internal/worktree` creates and removes per-issue worktrees.
- `internal/task` ties these together into phases: plan, then implement, then verify, then push, then draft PR.
- Labels, leases, fix loops and the daemon are **1c**. The review panel is **1d**.

**Tech Stack:**
- Go (module `github.com/erifsx/software-factory`)
- Docker CLI (Rancher Desktop locally)
- 1Password CLI `op`
- Agent CLIs: Claude Code, Codex CLI, opencode, IBM Bob Shell

**Spec:** `docs/superpowers/specs/2026-12-06-software-factory-core-design.md`. This plan covers:
- §5.1 `factory task`
- §5.3 Input, writer gate, phases, run record (single run, no labels)
- §5.6 adapters and containers
- §5.7 secrets and redaction
- §5.8 the headless-run rules
- §9, which says credentials resolve through one resolver

## Global Constraints

- **GitHub access stays on the host.** Agents never get GitHub credentials, the user's `SSH_AUTH_SOCK`, `$HOME`, or the Docker socket. Only the host process pushes, opens PRs and comments.
- **Container mounts:** exactly two. The task worktree, read-write at `/work`, and a per-run scratch dir, read-write at `/scratch`. The container runs with:
  - `--cap-drop ALL`
  - `--security-opt no-new-privileges`
  - `--user <host uid>:<host gid>`
  - `--rm`
  - outbound network allowed. This is a config hook only; there is no allowlist in 1b.
- **Secrets never appear on any command line,** including the `docker run` command line. Pass them to the container with `--env-file` pointing at a 0600 file inside a 0700 temp dir. Delete that file right after `docker run` has started, or when it fails. Every resolved secret value is registered with the redactor before anything is logged.
- **Writers only.** `factory task` refuses unless the issue author has `write`, `maintain` or `admin` permission on the repo (`GET /repos/{o}/{r}/collaborators/{user}/permission`). If the run was started from a label or comment event, the person who did that must pass the same check. This applies in 1b too.
- **Acceptance criteria are mandatory.** The issue body must contain a `## Acceptance criteria` heading followed by at least one `- [ ]` item. Otherwise the command refuses with: `issue #N has no acceptance criteria; add a "## Acceptance criteria" checklist`.
- **Headless runs:**
  - Agent processes get `FACTORY_RUN=1`.
  - Prompts tell the agent never to ask questions. If blocked, it writes the reason to `.factory-run/blocked.md` and stops. A run that ends with that file present counts as blocked.
- **Branch name:** `factory/<issue>-<slug>`. The slug is the lowercase issue title with every run of characters other than `[a-z0-9]` replaced by `-`, trimmed, cut to at most 40 characters, and `task` if empty.
- **Worktree path:** `$XDG_STATE_HOME/factory/worktrees/<owner>-<repo>/<issue>`, defaulting to `~/.local/state/factory/...`.
- **Run logs:** `~/.local/state/factory/runs/<run-id>/`, created 0700. All files are redacted.
- **Run id:** `<UTC yyyymmddThhmmssZ>-<issue>-<6 hex>`.
- **Per-person agent credentials** live in the user config `~/.config/factory/factory.yaml`, never in the repo:

  ```yaml
  agents:
    claude:   { env: { CLAUDE_CODE_OAUTH_TOKEN: op://<vault>/<item>/<field> } }
    codex:    { env: { OPENAI_API_KEY: op://... } }
    opencode: { env: { ANTHROPIC_API_KEY: op://... }, model: provider/model }
    bob:      { env: { BOBSHELL_API_KEY: op://... } }
  ```

  Every value must be an `op://vault/item/field` reference. Plain values are a load error, so secrets never sit in plain text.
- **Make the CLIs verify their own flags.** Each adapter's flags are pinned below and were checked against the installed CLIs (Claude Code 2.1.330, codex-cli 0.137.0, opencode 1.1.53). Bob is not installed, so its adapter runs `bob --help` and picks `bob run` (v2) if present, otherwise `bob -p`. `factory doctor` prints which adapter flags it detected.
- **No skipped tests:** never call any of the `t.Skip` family. A missing tool is a `t.Fatalf`.
- **Before every commit:** `make verify` and `make e2e` pass.
- **Signed changes:** `internal/` and `cmd/` are frame paths in this repo, so the finished branch needs an owner signature (`factory frame ratify`).

## Review Focus

1. **Secret leakage** through `docker run` argv, `ps`, error messages, or a transcript where the agent echoes its env. Every log write goes through the redactor (Task 1, Task 6).
2. **Issue title as path or branch injection,** for example `../../x`, a title made only of punctuation, or a 500-character title. The slug and the worktree path must stay confined (Task 4).
3. **A non-writer's issue, or an issue edited by a non-writer, must never start an agent run** (Task 6).
4. **Cleanup on failure.** If the agent crashes, Docker is down or `op` is denied, no env-file, scratch dir or container is left behind (Tasks 2, 3 and 6). The worktree is kept for inspection, and the run log says so.
5. **An agent that changes frame files or adds banned text** must not result in a PR that hides it. Run `factory frame check --range` on the branch before pushing, and include its warnings and violations in the PR body (Task 6).

---

## File Structure

```
internal/redact/redact.go         # Redactor: Add, String, Writer
internal/creds/creds.go           # Resolver over `op read`; registers values with redactor
internal/userconfig/userconfig.go # (modify) agents.<name>.{env,model} section
internal/sandbox/sandbox.go       # Runner interface, Spec, Result; HostRunner
internal/sandbox/docker.go        # DockerRunner (argv builder + env-file lifecycle)
internal/sandbox/image/Dockerfile # factory-agent base image (embedded)
internal/sandbox/image.go         # EnsureImage(tag) via `docker build -`
internal/worktree/worktree.go     # Create/Remove per-issue worktree, Slug
internal/agent/agent.go           # Agent interface, Request/Result, registry
internal/agent/claude.go codex.go opencode.go bob.go
internal/agent/prompts/*.md       # embedded default plan/implement prompts
internal/github/client.go         # (modify) Issue, Permission, CreatePR
internal/task/task.go             # phases + run record
internal/cli/task.go              # `factory task`
internal/doctor/doctor.go         # (modify) docker image + adapter detection
```

---

### Task 1: Redactor and credentials resolver

**Files:**
- Create: `internal/redact/redact.go`, `internal/creds/creds.go`
- Modify: `internal/userconfig/userconfig.go`
- Test: `internal/redact/redact_test.go`, `internal/creds/creds_test.go`, `internal/userconfig/userconfig_test.go`

**Interfaces:**
- Produces:
  ```go
  package redact
  type Redactor struct{ /* mutex, values */ }
  func New() *Redactor
  func (r *Redactor) Add(secret string)            // ignores len<4
  func (r *Redactor) String(s string) string       // replaces each value with "[REDACTED]"
  func (r *Redactor) Writer(w io.Writer) io.Writer // line-buffered redacting writer

  package creds
  type Resolver struct{ Run func(ctx context.Context, args ...string) ([]byte, error); Red *redact.Redactor }
  func NewResolver(red *redact.Redactor) *Resolver          // Run = exec "op" with scrubbed env (no SSH_AUTH_SOCK)
  func (r *Resolver) Resolve(ctx context.Context, ref string) (string, error) // `op read <ref>`; trims one trailing \n; Add()s value
  func (r *Resolver) ResolveEnv(ctx context.Context, m map[string]string) (map[string]string, error)

  package userconfig // additions
  type AgentConfig struct{ Env map[string]string `yaml:"env"`; Model string `yaml:"model"` }
  // Config gains: Agents map[string]AgentConfig `yaml:"agents"`
  func ValidOPFieldRef(s string) bool // op://<vault>/<item>/<field>, no '?'
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestRedactString`: after `Add("s3cr3t-token")`, `String("x s3cr3t-token y")` returns `"x [REDACTED] y"`. A 3-character secret is ignored.
  - `TestRedactWriterSplitWrites`: a secret written in two `Write` calls, split mid-token, is still redacted by the time a newline flushes it.
  - `TestResolveRegisters`: with a fake `Run` returning `"tok\n"`, `Resolve` returns `"tok"` and `Red.String("tok")` returns `"[REDACTED]"`.
  - `TestResolveErrorNoValue`: if `Run` fails with stderr, the error contains the ref and `op` stderr but never a value.
  - `TestUserConfigAgents`: YAML with `agents.claude.env.CLAUDE_CODE_OAUTH_TOKEN: op://V/I/token` loads. A plain value `sk-abc` is a load error mentioning `op://`. An unknown agent name is a load error.
- [ ] **Step 2: Run** `go test ./internal/redact/ ./internal/creds/ ./internal/userconfig/`

  Expected: FAIL (undefined).
- [ ] **Step 3: Implement** as specified.
  - The redacting writer holds a partial line until `\n` or `Close`/`Flush`, and has a `Flush() error` method.
  - Child env for `op`: `HOME`, `PATH`, `USER`, `TMPDIR` and every `OP_*` variable except `OP_SESSION_*`.
- [ ] **Step 4: Run** the tests.

  Expected: PASS.
- [ ] **Step 5: Commit** with `feat: redactor and 1Password credentials resolver`.

---

### Task 2: Sandbox runners (host and Docker)

**Files:**
- Create: `internal/sandbox/sandbox.go`, `internal/sandbox/docker.go`
- Test: `internal/sandbox/sandbox_test.go`

**Interfaces:**
- Consumes: `redact.Redactor`
- Produces:
  ```go
  type Spec struct {
      Image      string            // docker only
      Worktree   string            // host path → /work
      Scratch    string            // host path → /scratch
      Env        map[string]string // secrets + FACTORY_RUN etc.
      Cmd        []string
      Timeout    time.Duration
      Stdout, Stderr io.Writer      // callers pass redacting writers
  }
  type Result struct{ ExitCode int; Duration time.Duration; TimedOut bool }
  type Runner interface{ Run(ctx context.Context, s Spec) (Result, error) }
  type HostRunner struct{}                 // runs Cmd with Dir=Worktree, Env=minimal PATH/HOME=Scratch + s.Env
  type DockerRunner struct{ Docker string; UID, GID int; TmpRoot string }
  func (d DockerRunner) Args(s Spec, envFile string) []string // pure: the full `docker run ...` argv
  func CheckMounts(s Spec) error // rejects Worktree/Scratch equal to or containing $HOME root, "/", or any path containing ".ssh" / "Group Containers/2BUA8C4S2C.com.1password" / docker.sock
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestDockerArgsExact`: for a fixed Spec, `Args` equals this, with nothing secret on it:
    ```
    run --rm --init --cap-drop ALL --security-opt no-new-privileges --user 501:20
      --env-file <envFile> -v <wt>:/work -v <scratch>:/scratch -w /work
      -e HOME=/scratch <image> <cmd...>
    ```
  - `TestDockerArgsNoSecrets`: no element of `Args` contains any `Env` value.
  - `TestCheckMounts` (table): `$HOME`, `/`, `~/.ssh/x` and a path containing `docker.sock` are rejected. `t.TempDir()` subdirs are accepted.
  - `TestDockerEnvFileRemoved`: using a fake `docker` script on PATH that sleeps briefly and records whether the env file exists, the file is 0600 inside a 0700 dir while running, and gone after `Run` returns. This must hold on success, on non-zero exit and on timeout.
  - `TestHostRunnerEnvMinimal`: the child sees `FACTORY_RUN=1` from Spec, `HOME=<scratch>`, and no `SSH_AUTH_SOCK` or `GH_TOKEN` even when the parent has them.
  - `TestTimeoutKills`: a sleeping command with a 200ms timeout gives `TimedOut=true`, and the process is gone.
- [ ] **Step 2: Run** `go test ./internal/sandbox/`

  Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `DockerRunner.Run` writes the env file, starts `docker`, deletes the env file once the container reports started (for example after `docker run` emits its first byte, or after 2s), and always deletes it in a defer.
  - On timeout it runs `docker kill` on the container (use `--name factory-<runid>`, and add `--name` to `Args` when `s.Name` is set; add `Name string` to Spec).
- [ ] **Step 4: Run** the tests.

  Expected: PASS.
- [ ] **Step 5: Commit** with `feat: sandbox runners with env-file secret handling`.

---

### Task 3: Agent image

**Files:**
- Create: `internal/sandbox/image/Dockerfile`, `internal/sandbox/image.go`
- Modify: `internal/doctor/doctor.go`, `internal/cli/doctor.go`
- Test: `internal/sandbox/image_test.go`, `internal/doctor/doctor_test.go`

**Interfaces:**
- Produces:
  - `const ImageTag = "factory-agent:1b"`
  - `func EnsureImage(ctx context.Context, docker string, rebuild bool) error`. It builds from the embedded Dockerfile through `docker build -t <tag> -` with the Dockerfile on stdin, and skips the build if `docker image inspect` succeeds and `rebuild` is false.
  - `factory doctor --build-images` calls `EnsureImage(..., true)`.

**Dockerfile contents:**
- Base: `node:22-bookworm-slim`.
- Packages: `git`, `make`, `ca-certificates`, `curl`.
- `npm i -g @anthropic-ai/claude-code @openai/codex opencode-ai`.
- Bob is not baked in: its install is not scriptable without the user's licence. The adapter marks bob unavailable in containers unless the image has `bob`.
- Go toolchain from the official tarball (`go1.27.4`), placed on PATH.
- No user secrets, and no `ENTRYPOINT` beyond `tini`/`--init`.

- [ ] **Step 1: Write the failing tests**
  - `TestDockerfileEmbedded`: the embedded file contains `FROM node:22-bookworm-slim` and the three npm packages, and contains no `ARG` or `ENV` whose name ends in `TOKEN` or `KEY`.
  - `TestEnsureImageSkips`: a fake docker where `image inspect` exits 0 means no `build` call. With `rebuild=true`, `build` is called with stdin equal to the Dockerfile.
  - Doctor: `docker image` check is OK when inspect succeeds. Otherwise it is a Warn with fix `factory doctor --build-images`.
- [ ] **Step 2: Run** the tests.

  Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the tests.

  Expected: PASS. Then, once, on the owner's Mac with Docker running: `factory doctor --build-images` succeeds, and `docker run --rm factory-agent:1b claude --version` prints a version. Record both in the commit message body.
- [ ] **Step 5: Commit** with `feat: factory-agent container image`.

---

### Task 4: Worktrees

**Files:**
- Create: `internal/worktree/worktree.go`
- Test: `internal/worktree/worktree_test.go`

**Interfaces:**
- Produces:
  ```go
  func Slug(title string) string
  func Branch(issue int, title string) string                 // "factory/<n>-<slug>"
  func Path(stateDir, repo string, issue int) (string, error) // repo "owner/name" → <state>/factory/worktrees/owner-name/<n>; rejects repo not matching ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$
  func Create(repoDir, path, branch, base string) error       // git worktree add -b branch path base; error if path exists
  func Remove(repoDir, path string) error                     // git worktree remove --force path; prune
  ```

- [ ] **Step 1: Write the failing tests** (table plus temp repos)
  - `Slug("Add Funnel view!")` returns `"add-funnel-view"`.
  - `Slug("../../etc")` returns `"etc"`.
  - `Slug("!!!")` returns `"task"`.
  - A 200-character title gives a slug of at most 40 characters with no trailing `-`.
  - `Branch(12,"X")` returns `"factory/12-x"`.
  - `Path` rejects `"../x/y"`, and returns a path under the state dir.
  - `Create` then `Remove` round-trips. Creating twice errors.
- [ ] **Step 2: Run** the tests.

  Expected: FAIL.
- [ ] **Step 3: Implement.** All git calls use an args slice, `-C repoDir` and `--`.
- [ ] **Step 4: Run** the tests.

  Expected: PASS.
- [ ] **Step 5: Commit** with `feat: per-issue worktrees`.

---

### Task 5: Agent adapters

**Files:**
- Create: `internal/agent/agent.go`, `claude.go`, `codex.go`, `opencode.go`, `bob.go`, `internal/agent/prompts/plan.md`, `internal/agent/prompts/implement.md`
- Test: `internal/agent/agent_test.go` plus one test file per adapter, with golden JSON fixtures under `internal/agent/testdata/`

**Interfaces:**
- Consumes: `sandbox.Runner`, `sandbox.Spec`, `userconfig.AgentConfig`
- Produces:
  ```go
  type Mode string // "plan" | "implement"
  type Request struct {
      Mode     Mode
      Prompt   string
      Worktree, Scratch string
      Env      map[string]string // resolved credentials + FACTORY_RUN=1
      Model    string
      MaxTurns int
      MaxCostUSD float64
      Timeout  time.Duration
      Image    string
      Log      io.Writer // redacting
  }
  type Result struct {
      Agent   string
      ExitCode int
      Summary string  // final assistant message
      CostUSD float64 // 0 if unknown
      Turns   int     // 0 if unknown
      Blocked string  // contents of .factory-run/blocked.md if present
  }
  type Agent interface {
      Name() string
      Command(r Request) []string // pure; argv inside the container/host
      Parse(stdout []byte) (Result, error)
  }
  func Get(name string) (Agent, error)                    // "claude","codex","opencode","bob"
  func Run(ctx context.Context, a Agent, run sandbox.Runner, r Request) (Result, error) // runs Command, captures stdout (also tees redacted to Log), Parse, reads blocked.md
  func Prompt(mode Mode, repoDir string, data PromptData) (string, error) // repo .factory/prompts/<mode>.md overrides embedded default; text/template
  type PromptData struct{ Repo string; Issue int; Title, Body, Branch, PlanPath, VerifyCommand string }
  ```

**Pinned argv** (the prompt is passed as the final argument):

| Agent | Argv |
|---|---|
| claude | `claude -p --output-format json --dangerously-skip-permissions --no-session-persistence --max-turns <N> [--max-budget-usd <C>] [--model <M>] <prompt>` |
| codex | `codex exec --json --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check -C /work [-m <M>] <prompt>` |
| opencode | `opencode run --format json [-m <provider/model>] <prompt>` |
| bob | `bob run --format json --yolo <prompt>` (v2), or `bob -p <prompt> --format json --yolo` (v1), chosen by a `Detect(help string)` helper. Add `--max-cost` when the cost cap is greater than 0. |

- The "skip permissions" and "bypass" flags are safe **only** inside the container. `Command` takes the sandbox kind. When the runner is a `HostRunner`, claude uses `--permission-mode acceptEdits` and codex uses `--full-auto`.

**Prompts.** Embedded defaults; each is a short text/template.
- **plan.md** asks the agent to:
  - read `AGENTS.md`
  - write the plan to `{{.PlanPath}}` (`docs/superpowers/plans/<date>-<slug>.md`), following the superpowers writing-plans structure and mapping every acceptance criterion to a test
  - commit
  - never ask questions; if blocked, write `.factory-run/blocked.md` and stop
- **implement.md** asks the agent to:
  - execute the plan task by task with TDD
  - run `{{.VerifyCommand}}` until it passes
  - commit after each task
  - never edit frame files to make checks pass
  - use the same blocked rule

- [ ] **Step 1: Write the failing tests**
  - `TestCommands`: for each adapter, a table of Requests mapped to the exact expected argv above, in both container and host sandbox kinds.
  - `TestParse` with golden fixtures:
    - `testdata/claude.json` (`{"type":"result","result":"done","total_cost_usd":0.12,"num_turns":7,...}`) gives Summary `"done"`, Cost 0.12, Turns 7.
    - `testdata/codex.jsonl`: the last `agent_message` text becomes the Summary.
    - `testdata/opencode.jsonl`: the last text part.
    - `testdata/bob.json`.
    - Malformed input gives an error that does not include the raw input beyond 200 characters.
  - `TestBobDetect`: help text containing `run ` selects v2; otherwise v1.
  - `TestRunBlocked`: a fake runner that writes `.factory-run/blocked.md` gives Result.Blocked with that text.
  - `TestPromptOverride`: `.factory/prompts/plan.md` in the repo wins over the embedded default. The rendered text includes Title and PlanPath. A template error reports the file name.
- [ ] **Step 2: Run** `go test ./internal/agent/`

  Expected: FAIL.
- [ ] **Step 3: Implement.** Before writing the fixtures, capture a real sample once per installed CLI (claude, codex, opencode) with a trivial prompt ("reply with the word ok") in a temp dir, and note the commands in the report. Bob's fixture follows its docs.
- [ ] **Step 4: Run** the tests.

  Expected: PASS.
- [ ] **Step 5: Commit** with `feat: agent adapters for claude, codex, opencode, bob`.

---

### Task 6: GitHub additions and the task runner

**Files:**
- Modify: `internal/github/client.go`, `internal/github/fake.go`
- Create: `internal/task/task.go`
- Test: `internal/github/client_test.go`, `internal/task/task_test.go`

**Interfaces:**
- Consumes: everything above, plus `frame.Check` (the existing local tripwire, used on the branch range before pushing).
- Produces:
  ```go
  // github.Client additions
  type Issue struct{ Number int; Title, Body, Author string; State string }
  Issue(repo string, n int) (Issue, error)
  Permission(repo, user string) (string, error) // "admin"|"maintain"|"write"|"triage"|"read"|"none"
  CreatePR(repo, head, base, title, body string, draft bool) (int, error)

  // task
  type Options struct {
      Repo, RepoDir string; Issue int; Agent string; Actor string // actor = who triggered (defaults to issue author)
      Sandbox string // "container"|"host"
      StateDir string
      Now func() time.Time
  }
  type Deps struct {
      GH github.Client; Runner sandbox.Runner; Creds *creds.Resolver; Red *redact.Redactor
      Agents func(name string) (agent.Agent, error)
      Push func(repoDir, branch string) error // host-side `git push -u origin <branch>` using gh credential helper
  }
  type Outcome struct{ RunID, Branch, Worktree string; PR int; Blocked string; Phases []PhaseRecord }
  type PhaseRecord struct{ Name, Agent string; Duration time.Duration; CostUSD float64; Turns int; ExitCode int }
  func Run(ctx context.Context, o Options, d Deps) (Outcome, error)
  ```

**Run sequence**, with a stop on the first failure:
1. **Load and check the issue.** Load the issue. It must be open.
2. **Writer gate.** `Permission` for the author, and for `Actor` if that is a different person. Refuse below `write` with `refusing: @<user> does not have write access`.
3. **Acceptance criteria** check (from Global Constraints).
4. **Resolve settings.** Load the repo config (`config.Load`). Pick the agent: `Options.Agent`, else `agents.implementer.default`. It must be in `agents.enabled`. Load the user config, then resolve that agent's env refs.
5. **Create the worktree** from `origin/<default branch>` after a fetch. Create the scratch dir under the run dir, mode 0700.
6. **Plan phase.** Then implement. After each phase, stop with an Outcome whose `Blocked` is set if `.factory-run/blocked.md` exists.
7. **Verify phase.** Run `config.Verify.Command` through the same runner and image, with only `FACTORY_RUN=1` in env. Agent credentials are not available to verify. Dev/test secrets from `.factory/env.tpl` are resolved through `creds`: parse `NAME=op://...` lines and ignore comments. Verify must pass, otherwise the run errors with the last 50 redacted log lines.
8. **Tripwire.** Run `frame.Check(worktree, Range, "origin/<base>...HEAD")`. Never abort on frame changes; record them.
9. **Push** the branch (host side, `Deps.Push`). Then create a **draft** PR:
   - title: the issue title
   - body: `Closes #N`, the plan path, the run record table (phase, agent, duration, cost, turns), frame warnings and violations (`display`-safe), and the run id
   - Every PR body string passes through `Red.String`.
10. **Write the run log.** `run.json`: Outcome without secrets, files 0600. Return.

- [ ] **Step 1: Write the failing tests** (Fake GitHub, fake runner, fake agents, fake push)
  - `TestTaskHappyPath`:
    - The issue has acceptance criteria and the author has `write`.
    - The plan and implement fakes commit a file.
    - The verify fake exits 0.
    - Result: a draft PR is created with head `factory/7-add-x`. The body contains `Closes #7` and the run table.
    - Push is called once.
    - The run dir has `run.json` and no file contains the fake secret value.
  - `TestTaskRefusesNonWriter`:
    - An author with `read` gives an error matching `does not have write access`.
    - No runner call and no worktree.
  - `TestTaskRefusesActor`: the author is a writer but `Actor` has `triage`. The run is refused.
  - `TestTaskNoAcceptanceCriteria`: refused with the exact message.
  - `TestTaskBlocked`: the plan fake writes `blocked.md`. The Outcome has Blocked set, there is no push and no PR, and the worktree is kept.
  - `TestTaskVerifyFails`: there is an error, no push and no PR, and the error tail is redacted.
  - `TestTaskSecretRedactedInPRBody`: an agent Summary echoing the secret shows `[REDACTED]` in the PR body.
  - `TestTaskFrameWarningsInBody`: an implement fake that edits `.factory/config.yaml` still gets a PR, and the body lists the frame change.
  - Client tests (httptest): `Issue`, `Permission` (`/collaborators/{u}/permission` → `.permission`; 404 → `"none"`), and `CreatePR` (POST `/pulls` with `draft:true`).
- [ ] **Step 2: Run** `go test ./internal/task/ ./internal/github/`

  Expected: FAIL.
- [ ] **Step 3: Implement.** On error after the worktree exists, keep the worktree and print its path. The scratch dir is always removed.
- [ ] **Step 4: Run** the tests.

  Expected: PASS.
- [ ] **Step 5: Commit** with `feat: factory task runner`.

---

### Task 7: `factory task` command and docs

**Files:**
- Create: `internal/cli/task.go`
- Modify: `internal/cli/root.go`, `README.md`, `internal/kit/templates/AGENTS.md.tmpl` (only if a needed hint is missing), `internal/doctor/doctor.go` (adapter detection lines)
- Test: `internal/cli/task_test.go`

**Interfaces:**
- Consumes: `task.Run`, `newGitHubClient`, `resolveRepo`, `resolveHost`
- Produces: `factory task <issue> [--agent claude|codex|opencode|bob] [--sandbox container|host] [--repo o/r] [--repo-dir d]`.
  - Exit codes: 0 when a PR is created, 2 when blocked, 3 on refusal or error.
  - Output: the run id, the worktree path, and the PR URL (`https://<host>/<repo>/pull/<n>`), or the blocked reason.
- Doctor gains one line per enabled agent: `adapter <name>`. It is OK when the CLI is found, with detail giving the flag set used (and the bob v1/v2 choice). It is Warn when the agent's credentials are missing from the user config.

- [ ] **Step 1: Write the failing tests**
  - With `task.Run` injected as a package var:
    - flags are parsed and passed through to Options
    - Outcome PR → exit 0, and stdout has the PR URL
    - Blocked → exit 2 with the reason
    - a refusal → exit 3
  - Unknown `--agent` → exit 3 listing the valid names.
- [ ] **Step 2: Run** the tests.

  Expected: FAIL.
- [ ] **Step 3: Implement.** Production wiring:
  - `DockerRunner` when `runner.sandbox: container`, which first calls `EnsureImage(…, false)`.
  - Otherwise `HostRunner`.
  - `Push` runs `git -C <worktree> push -u origin <branch>` with `credential.helper='!gh auth git-credential'` for https remotes.
- [ ] **Step 4: Run** `make verify` and `make e2e`.

  Expected: PASS.
- [ ] **Step 5: Manual end-to-end on the owner's Mac.** Record the result in the PR description.
  1. Run `factory doctor --build-images`.
  2. Set `agents.claude.env` in the user config to the owner's 1Password reference.
  3. In a scratch public repo, file an issue "Add a hello command" with acceptance criteria.
  4. Run `factory task <n>`.

  Expected: a draft PR with a passing `make verify`, and no secret in the PR, the logs, or `docker inspect` output after the run.
- [ ] **Step 6: Commit** with `feat(cli): factory task`.
