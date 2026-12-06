# Factory 1a: Foundation and Frame Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Ship the `factory` Go CLI's foundation. It covers:
- config loading
- `doctor`
- `init` (writes the repo kit)
- the frame tripwire (`frame check`)
- signed ratification with 1Password, Mac-hardware or key-file signers (`keys add`, `frame ratify`, `frame verify`)
- the post-merge audit

When this plan is done, a GitHub repo is guarded by a signed frame. That holds even before any agent automation exists.

**Architecture:**
- One Go binary built with cobra. Domain logic lives in `internal/` packages: `config`, `frame`, `gitdiff`, `ratify`, `github`, `kit`, `doctor`.
- Signing shells out to OpenSSH `ssh-keygen -Y sign|verify`, using either an SSH agent socket (1Password, Secretive) or a key file (`sk-ecdsa`, tests). That way every signer produces the same standard signature format.
- GitHub access goes through a small interface with a fake for tests.

**Tech Stack:**
- Go (latest stable, at least 1.24)
- `github.com/spf13/cobra`
- `gopkg.in/yaml.v3`
- `github.com/cli/go-gh/v2` (REST client)
- `github.com/bmatcuk/doublestar/v4` (globs)
- OpenSSH 8.2 or later, for `-Y` signing and `sk` keys

**Spec:** `docs/superpowers/specs/2026-12-06-software-factory-core-design.md`. This plan covers §5.1 (the CLI commands listed above), §5.2 and §5.5. Agent hooks get only the frame tripwire here.

**Follow-on plans (not this plan):**
- 1b: agent runtime, credentials resolver, Docker runner, adapters
- 1c: daemon, lifecycle, leases, PAT expiry, `factory upgrade`, release publishing
- 1d: review panel and guide
- 1e: spec evolution, `ts-web` profile, PostHog-like dogfood

## Global Constraints

- **Binary and module:**
  - The binary is called `factory`.
  - The Go module path is `software-factory`. Rename it to the GitHub path once the repo exists; that is a single `go mod edit`.
- **Frame markers** in `.github/CODEOWNERS` are exactly `# factory:frame-begin` and `# factory:frame-end`.
- **Required frame entries.** `ParseFrame` reports any that are missing:
  - `/.github/CODEOWNERS`
  - `/.github/workflows/`
  - `/.factory/`
  - `/.claude/settings.json`
  - `/.claude/hooks/`
  - `/AGENTS.md`
  - `/Makefile`
- **Signature namespace** is exactly `factory-ratify`.
- **allowed_signers** lives at `.factory/allowed_signers` in OpenSSH allowed_signers format. Each principal is a GitHub login.
- **Base branch only.** `allowed_signers` and CODEOWNERS are always read from the **base ref**, never from the PR head.
- **Status context** name is exactly `factory/frame`.
- **Ratify comment markers** are exactly `<!-- factory:ratify v1 -->` … `<!-- /factory:ratify -->`.
- **Default banned text.** Matching is case-insensitive, and only lines added outside the frame are scanned. The entries:
  - `eslint-disable`
  - `@ts-expect-error`
  - `@ts-ignore`
  - `# type: ignore`
  - `//nolint`
  - `--no-verify`
  - `t.Skip(`
  - `t.Skipf(`
  - `t.SkipNow(`
  - `pytest.mark.skip`
  - `it.skip(`
  - `describe.skip(`
- **Error messages** for every violation state three things: the rule, the reason, and "fix the code, not the rule". They never suggest editing the frame.
- **Labels** used in this plan: `factory:frame-unsigned`, `factory:frame-audit`.
- **No secrets** in output. Signer commands never print private material.
- **The factory repo itself** must pass `make verify` (`gofmt -l` empty, `go vet ./...`, `go test ./...`) at the end of every task.

## Review Focus

1. **Renaming or deleting a frame file to slip out of the frame.** Example: `git mv eslint.config.js tmp.js`. Both the old and new paths must count as frame changes. Pinned in Task 3 and Task 7.
2. **Diff paths with spaces, unicode or quotes.** These must parse correctly, using `-z` output. Pinned in Task 3.
3. **A PR that edits `.factory/allowed_signers` to add its own key.** The edit must not help that same PR ratify itself, because verification reads the base ref. Pinned in Task 8.
4. **A signature from an earlier push being reused** after the frame file changed again, or after the base moved. It must stop counting. Pinned in Task 7.
5. **CRLF line endings** in CODEOWNERS, banned-text JSON or source files. They must not break matching. Pinned in Task 2 and Task 4.

---

## File Structure

```
cmd/factory/main.go                 # cobra root wiring only
internal/cli/                       # one file per command: version.go, frame.go, keys.go, init.go, doctor.go
internal/config/config.go           # .factory/config.yaml schema, defaults, validation
internal/frame/codeowners.go        # frame block parsing + path ownership
internal/frame/rules.go             # banned text + JSON pins
internal/frame/check.go             # tripwire: combines diff + frame + rules → Report
internal/gitdiff/gitdiff.go         # changed files + added lines via git -z
internal/ratify/payload.go          # canonical payload + challenge code
internal/ratify/signer.go           # Signer interface, AgentSigner, FileSigner; Verify
internal/ratify/comment.go          # ratify comment format/parse
internal/ratify/evaluate.go         # coverage evaluation (owners, teams, staleness)
internal/github/client.go           # Client interface + go-gh implementation
internal/github/fake.go             # in-memory fake for tests
internal/kit/kit.go                 # init: render + write repo kit, CODEOWNERS merge
internal/kit/templates/...          # embedded kit files
internal/doctor/doctor.go           # checks
Makefile, .github/workflows/ci.yml  # the factory repo's own verify
test/e2e/e2e_test.go                # binary-level end-to-end
```

---

### Task 0: Toolchain and repo bootstrap

**Files:**
- Create: `go.mod`, `cmd/factory/main.go`, `internal/cli/root.go`, `internal/cli/version.go`, `Makefile`, `.github/workflows/ci.yml`, `.gitignore`
- Test: `internal/cli/version_test.go`

**Interfaces:**
- Produces:
  - `cli.NewRoot(out io.Writer) *cobra.Command`
  - `cli.Version` (a string, set by `-ldflags`, default `"dev"`)

- [ ] **Step 1: Install the toolchain (one-time, on the owner's Mac)**

  Run: `brew install go gh`, then `go version` and `gh --version`.

  Expected: both print versions. (Go and gh were missing on 2026-12-06.)

- [ ] **Step 2: `git init` the project and `go mod init software-factory`**

- [ ] **Step 3: Write the failing test**

  `TestVersionCommand`: executing `NewRoot(buf)` with args `["version"]` writes `factory dev\n`.

- [ ] **Step 4: Run** `go test ./internal/cli/ -run TestVersionCommand`

  Expected: FAIL (undefined: NewRoot).

- [ ] **Step 5: Implement `NewRoot` and the `version` subcommand.** `main.go` calls `cli.NewRoot(os.Stdout).Execute()` and exits 1 on error.

- [ ] **Step 6: Add the `Makefile` target `verify`**

  It runs `test -z "$$(gofmt -l .)" && go vet ./... && go test ./...`. Add `ci.yml`, which runs `make verify` on pull requests and on pushes.

- [ ] **Step 7: Run `make verify`**

  Expected: PASS.

- [ ] **Step 8: Commit** with `git commit -m "chore: bootstrap factory CLI"`.

---

### Task 1: Config

**Files:**
- Create: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `config.Load(repoRoot string) (*Config, error)`, which reads `.factory/config.yaml`
  - `config.Default() *Config`
  - `(*Config).Validate() error`
  - Types:
    ```go
    type Config struct {
      Profile     string            `yaml:"profile"`        // e.g. "ts-web"
      Agents      Agents            `yaml:"agents"`
      Review      Review            `yaml:"review"`
      Budgets     Budgets           `yaml:"budgets"`
      GitHub      GitHub            `yaml:"github"`
      OnePassword OnePassword       `yaml:"onepassword"`
      Critical    []PathRule        `yaml:"critical_paths"`
      Verify      Verify            `yaml:"verify"`
      SpecDelta   SpecDelta         `yaml:"spec_delta"`
      Runner      Runner            `yaml:"runner"`
      PlanReviewThreshold int       `yaml:"plan_review_threshold"`
    }
    type Agents struct { Enabled []string; Implementer struct{ Default string; Fallback []string } }
    type Review struct { Panel []string; FixRounds int `yaml:"review_fix_rounds"`; CIFixRounds int `yaml:"ci_fix_rounds"` }
    type Budgets struct { WallClock time.Duration `yaml:"wall_clock"`; MaxTurns int `yaml:"max_turns"`; MaxCostUSD float64 `yaml:"max_cost_usd"` }
    type GitHub struct { Auth string /* "pat"|"app" */; Repo string; TokenRef string `yaml:"token_ref"` /* op:// */; AppIDRef, AppKeyRef string }
    type OnePassword struct { Account, Vault string }
    type PathRule struct { Name, Glob, Why string }
    type Verify struct { Command string } // default "make verify"
    type SpecDelta struct { AutoReady bool `yaml:"auto_ready"` }
    type Runner struct { Sandbox string } // default "container"
    ```
- Known agents: `claude`, `codex`, `bob`, `opencode`.

- [ ] **Step 1: Write the failing tests**
  - `TestDefaults`. `Default()` gives:
    - `Agents.Enabled == [claude codex bob opencode]`
    - `Review.Panel` equal to the same list
    - `Review.FixRounds == 2`
    - `Review.CIFixRounds == 3`
    - `Verify.Command == "make verify"`
    - `Runner.Sandbox == "container"`
    - `SpecDelta.AutoReady == false`
    - `GitHub.Auth == "pat"`
  - `TestLoadMergesOverDefaults`: a YAML file that sets only `agents.enabled: [opencode, bob]` loads with `Enabled == [opencode bob]`, and the other fields keep their defaults.
  - `TestValidate` is table-driven. Each case must fail:
    - an unknown agent `"gpt"`
    - a panel agent that isn't in `Enabled`
    - an implementer default that isn't in `Enabled`
    - `GitHub.Auth` set to anything other than `pat` or `app`
    - `Runner.Sandbox` set to anything other than `container` or `host`
  - `TestLoadMissingFile`: the error message contains `.factory/config.yaml not found; run "factory init"`.

- [ ] **Step 2: Run** `go test ./internal/config/`

  Expected: FAIL.

- [ ] **Step 3: Implement `Load`, `Default` and `Validate`.** `Load` unmarshals into a copy of `Default()`. When `Review.Panel` is unset, set it to the effective `Enabled` list.

- [ ] **Step 4: Run the tests**

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(config): factory config schema with defaults and validation`.

---

### Task 2: Frame parsing (CODEOWNERS)

**Files:**
- Create: `internal/frame/codeowners.go`
- Test: `internal/frame/codeowners_test.go`

**Interfaces:**
- Produces:
  ```go
  type Owner struct{ Login string; Team string /* "org/team" when team */ }
  type Frame struct{ /* ordered entries */ }
  func ParseFrame(codeowners []byte) (*Frame, error)
  func (f *Frame) Contains(path string) bool
  func (f *Frame) Owners(path string) []Owner  // last matching entry wins (CODEOWNERS semantics)
  func (f *Frame) MissingRequired() []string    // required entries from Global Constraints not present
  func (f *Frame) Patterns() []string
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestParseFrameMarkers`:
    - When either marker is missing, the error contains `factory:frame-begin`.
    - Lines outside the markers are ignored.
  - `TestOwnersLastMatchWins`: given entries `/.github/ @alice` then `/.github/workflows/ @org/platform`, `Owners(".github/workflows/ci.yml")` returns `[{Team:"org/platform"}]`.
  - `TestPatternSemantics`:
    - `/Makefile` matches `Makefile` but not `sub/Makefile`.
    - `eslint.config.*` matches `eslint.config.mjs` and `web/eslint.config.js`, because an unanchored pattern matches at any depth.
    - `/.factory/` matches `.factory/x/y.json`.
  - `TestCRLF`: the same file with `\r\n` line endings parses identically.
  - `TestMissingRequired`: a frame with only `/.factory/ @a` lists the other six required entries.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.** Convert gitignore-style CODEOWNERS patterns to doublestar patterns:
  - A leading `/` anchors the pattern to the repo root.
  - A trailing `/` becomes `/**`.
  - An unanchored pattern gets a `**/` prefix.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(frame): parse CODEOWNERS frame block`.

---

### Task 3: Git diff model

**Files:**
- Create: `internal/gitdiff/gitdiff.go`
- Test: `internal/gitdiff/gitdiff_test.go`, which builds temp git repos with an `initRepo(t)` helper

**Interfaces:**
- Produces:
  ```go
  type Line struct{ N int; Text string }
  type Change struct{ Path, OldPath string; Status byte /* 'A','M','D','R' */; Added []Line }
  type Mode int // Staged, Worktree (staged+unstaged vs HEAD), Range
  func Changes(repoDir string, mode Mode, rangeSpec string) ([]Change, error)
  func Touched(c Change) []string // Path plus OldPath when renamed/deleted
  func FileAt(repoDir, ref, path string) ([]byte, bool, error) // (content, exists, err)
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestRangeAddedLines`: a commit adding 2 lines to `a.go` yields `Added` with the correct line numbers and text.
  - `TestRenameReportsBoth`: after `git mv eslint.config.js tmp.js` plus a commit, `Touched` returns both paths.
  - `TestDeleteReported`: Status is `'D'` and `Touched` contains the path.
  - `TestWeirdPaths`: files named `dir with space/ü"q.txt` round-trip exactly.
  - `TestStagedVsWorktree`: an unstaged edit appears in `Worktree` mode but not in `Staged` mode.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.**
  - Get file statuses from `git diff --name-status -z -M` (add `--cached` for staged; use `HEAD` for worktree).
  - Get added lines per file from `git diff -U0 --no-color`, parsing the `@@ -a,b +c,d @@` hunk headers. Request diffs one path at a time, passing `-- <path>` as a literal pathspec.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(gitdiff): changed files and added lines via git -z`.

---

### Task 4: Banned text and JSON pins

**Files:**
- Create: `internal/frame/rules.go`
- Test: `internal/frame/rules_test.go`

**Interfaces:**
- Consumes:
  - `frame.Frame.Contains`
  - `gitdiff.Change`
- Produces:
  ```go
  type BannedRule struct{ Text, Why string; Allow []Allow }
  type Allow struct{ Files []string; With, Why string } // allowed when path matches any Files glob AND (With=="" OR line contains With)
  type Pin struct{ Files string; Key string; Value any; Why string } // Value nil ⇒ key must be absent; last matching pin wins per (file,key)
  type Violation struct{ Rule, Path string; Line int; Message string }
  func LoadBanned(b []byte) ([]BannedRule, error)
  func DefaultBanned() []BannedRule                 // the Global Constraints list
  func CheckBanned(ch []gitdiff.Change, f *Frame, rules []BannedRule) []Violation
  func LoadPins(b []byte) ([]Pin, error)
  func CheckPins(repo fs.FS, pins []Pin) []Violation // dotted Key path into JSON
  ```

- [ ] **Step 1: Write the failing tests**
  - `TestBannedCaseInsensitiveOutsideFrame`:
    - `// ESLint-Disable next-line` added in `src/a.ts` gives 1 violation.
    - The same text added in a frame file gives 0 violations.
  - `TestBannedAllowWith`: the rule `eslint-disable` with an allow entry `{files:["scripts/**"], with:"-- generated"}` permits `// eslint-disable -- generated` in `scripts/x.js`, but not a bare `// eslint-disable` there.
  - `TestBannedMessage`: `Message` contains the rule text, its `why`, and `fix the code, not the rule`.
  - `TestBannedCRLF`: an added line ending in `\r` still matches.
  - `TestPins`:
    - `{files:"package.json", key:"scripts.lint", value:"eslint ."}` fails when the value is `echo ok` and passes when it is `eslint .`.
    - `value:null` fails when the key exists.
    - Of two pins on the same file and key, the last one wins.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.** Also implement `DefaultBanned()` with the exact list from Global Constraints.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(frame): banned text and JSON pins`.

---

### Task 5: `factory frame check` (local tripwire)

**Files:**
- Create: `internal/frame/check.go`, `internal/cli/frame.go`
- Test: `internal/frame/check_test.go`, `internal/cli/frame_test.go`

**Interfaces:**
- Consumes: Tasks 2–4.
- Produces:
  ```go
  type Report struct{ FrameChanges []string; Violations []Violation }
  func (r Report) Failed() bool // len(Violations) > 0
  func Check(repoDir string, mode gitdiff.Mode, rangeSpec string) (Report, error)
  ```
  - `Check` loads CODEOWNERS, `.factory/banned-text.json` and `.factory/json-pins.json` from the working tree. When a file is absent it falls back to the defaults or to an empty list.
- CLI: `factory frame check [--staged | --worktree | --range A...B] [--json]`. Exit codes:
  - `0`: clean, or frame changes only. Frame changes print a warning: "frame change: <path> — needs `factory frame ratify` signature before merge".
  - `1`: violations.
  - `3`: config or frame errors, such as missing markers or missing required entries.

- [ ] **Step 1: Write the failing tests**
  - `TestCheckFrameChangeWarnsOnly`: editing `.factory/config.yaml` gives `FrameChanges == [".factory/config.yaml"]` and `Failed() == false`.
  - `TestCheckRenameOutOfFrame`: renaming `Makefile` to `build.mk` lists `Makefile` in `FrameChanges`.
  - `TestCLIExitCodes`: run against a temp repo, the exit codes are 0, 1 and 3 for the three cases, and `--json` produces valid JSON with keys `frame_changes` and `violations`.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement** `Check` and the cobra command.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(cli): frame check tripwire`.

---

### Task 6: Ratify payload, signers, verify

**Files:**
- Create: `internal/ratify/payload.go`, `internal/ratify/signer.go`
- Test: `internal/ratify/signer_test.go`

**Interfaces:**
- Produces:
  ```go
  type FileHash struct{ Path, Before, After string } // sha256 hex; "" when absent
  type Payload struct{ Repo string; PR int; BaseSHA string; Files []FileHash } // Files sorted by Path
  func (p Payload) Canonical() []byte  // stable JSON, sorted keys, no whitespace
  func (p Payload) Code() string       // first 8 hex chars of sha256(Canonical())
  type Signer interface{ Name() string; PublicKey() (string, error); Sign(data []byte) (sig []byte, err error) }
  type AgentSigner struct{ Socket, PubKeyPath string } // 1Password / Secretive: SSH_AUTH_SOCK=Socket ssh-keygen -Y sign -n factory-ratify -f PubKeyPath
  type FileSigner struct{ KeyPath string }            // sk-ecdsa handle or plain key (tests)
  func Verify(data, sig []byte, allowedSigners []byte, principal string) error // ssh-keygen -Y verify -n factory-ratify
  func OnePasswordSocket() string // "$HOME/Library/Group Containers/2BUA8C4S2C.com.1password/t/agent.sock"
  ```

- [ ] **Step 1: Write the failing tests.** Each test makes its own ed25519 key with `ssh-keygen -t ed25519 -N ""` in `t.TempDir()`.
  - `TestSignVerifyRoundTrip`: a `FileSigner` signs `p.Canonical()` and `Verify` succeeds for principal `alice`.
  - `TestVerifyTamperedPayload`: changing one `After` hash makes `Verify` fail.
  - `TestVerifyWrongPrincipal`: principal `mallory` fails.
  - `TestVerifyWrongNamespace`: a signature made with `-n other` fails.
  - `TestAgentSigner`: start `ssh-agent -a <tmp sock>`, `ssh-add` the key, then sign through `AgentSigner`; `Verify` succeeds. This test is skipped when `ssh-agent` is unavailable.
  - `TestCodeStable`: the same payload with `Files` in a different input order gives the same `Code()`.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.**
  - Data and signatures are passed through temp files with mode 0600, and the temp files are removed afterwards.
  - `Verify` writes `allowedSigners` to a temp file.
  - Errors include the stderr from `ssh-keygen`.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(ratify): canonical payload, ssh signers, verify`.

---

### Task 7: Ratify comments and coverage evaluation

**Files:**
- Create: `internal/ratify/comment.go`, `internal/ratify/evaluate.go`
- Test: `internal/ratify/evaluate_test.go`

**Interfaces:**
- Consumes:
  - `frame.Frame.Owners`
  - `Payload`
  - `Verify`
- Produces:
  ```go
  type Ratification struct{ Principal string; Payload Payload; Sig []byte }
  func FormatComment(r Ratification) string             // markers from Global Constraints; payload JSON + armored sig in fenced blocks
  func ParseComments(bodies []string) []Ratification    // ignores malformed; caps body at 64 KiB
  type TeamResolver interface{ Members(team string) ([]string, error) }
  type Status struct{ Ratified bool; Unsigned []string /* frame paths lacking a valid owner signature */ }
  func Evaluate(f *frame.Frame, current Payload, rs []Ratification, allowedSigners []byte, teams TeamResolver) (Status, error)
  ```
- **Rule.** A frame path counts as covered when there is some ratification `r` that meets all of these:
  - `r.Payload` equals `current` exactly: same Repo, PR and BaseSHA, and the same hashes for every file.
  - `Verify` succeeds for `r.Principal`.
  - `r.Principal` is one of `f.Owners(path)`, either directly or as a member of an owning team.

- [ ] **Step 1: Write the failing tests**
  - `TestEvaluateSingleOwner`: a valid signature from `alice` on `/.factory/` changes gives `Ratified`.
  - `TestEvaluateTwoOwnersNeedsBoth`:
    - The PR touches `/.factory/x` (owned by alice) and `/.github/workflows/y` (owned by `@org/platform`).
    - With only alice's signature, `Unsigned == [".github/workflows/y"]`.
    - After adding a signature from bob, a member of the fake team, it is `Ratified`.
  - `TestEvaluateStaleAfterFramePush`: when a file's `After` hash changes, the old signature no longer counts.
  - `TestEvaluateReplayOtherPR`: a signature for PR 7 doesn't count on PR 8.
  - `TestEvaluateBaseMoved`: a different BaseSHA means the signature doesn't count.
  - `TestEvaluateNonOwnerSigner`: carol is a valid enrolled signer but not an owner, so her signature doesn't count.
  - `TestParseIgnoresGarbage`: malformed blocks and an oversized body yield no ratifications and no panic.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.**

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(ratify): comment format and owner coverage evaluation`.

---

### Task 8: GitHub client, `frame ratify` and `frame verify`

**Files:**
- Create: `internal/github/client.go`, `internal/github/fake.go`
- Modify: `internal/cli/frame.go`
- Test: `internal/cli/ratify_test.go`

**Interfaces:**
- Produces:
  ```go
  type PR struct{ Number int; BaseRef, BaseSHA, HeadSHA string; Private bool }
  type Client interface {
    PR(repo string, n int) (PR, error)
    PRFiles(repo string, n int) ([]gitdiff.Change, error)      // path, old path, status (no lines needed)
    FileAt(repo, ref, path string) ([]byte, bool, error)
    Comments(repo string, n int) ([]string, error)
    Comment(repo string, n int, body string) error
    SetStatus(repo, sha, context, state, description string) error // state: success|failure|pending
    AddLabels(repo string, n int, labels ...string) error
    RemoveLabel(repo string, n int, label string) error
    OpenIssue(repo, title, body string, labels ...string) error
    TeamMembers(team string) ([]string, error)                       // satisfies ratify.TeamResolver
  }
  func NewClient() (Client, error) // token: $GITHUB_TOKEN, else `gh auth token`; 1b swaps in the 1Password resolver
  ```
- **CLI:**
  - `factory frame ratify <pr> [--repo o/r]`
    - Builds the current `Payload`. Hashes come from `FileAt` at the base SHA and at the head SHA. Only frame paths are included, using the frame from the **base** ref.
    - Prints each path with its owners and links, then prints `code: <Code()>`.
  - `factory frame ratify <pr> --sign <code> --signer 1password|mac|file:<path> --as <login>`
    - Rebuilds the payload. If the code doesn't match, it refuses with "frame changed since listing; re-run without --sign".
    - Otherwise it signs and posts the result of `FormatComment`.
    - The `mac` signer uses `AgentSigner` with the Secretive socket `$HOME/Library/Containers/com.maxgoedjen.Secretive.SecretAgent/Data/socket.ssh`.
  - `factory frame verify --pr <n> [--repo o/r]` (used in CI):
    1. Reads CODEOWNERS and `allowed_signers` from **BaseSHA**.
    2. Evaluates.
    3. Sets the `factory/frame` status on HeadSHA.
    4. Adds `factory:frame-unsigned` when unsigned, and removes it when ratified.

    It exits 0 in every case except an internal error. The status is the verdict.

- [ ] **Step 1: Write the failing tests** (all against `github.Fake`)
  - `TestRatifyListPrintsCode`: the output contains every frame path and a `code: ` followed by 8 hex characters.
  - `TestRatifySignCodeMismatch`: after the fake PR's head changes, `--sign <oldcode>` errors with the mismatch message and posts nothing.
  - `TestVerifySetsSuccess`: after a signed comment from an owner, the status is `success` and the label is removed.
  - `TestVerifyNoFrameChanges`: a PR touching only `src/` gets status `success` with the description `no frame changes`.
  - `TestVerifyUsesBaseAllowedSigners`:
    - The PR head adds mallory's key to `.factory/allowed_signers` and carries a ratify comment signed by mallory.
    - The status is `failure`, because the base `allowed_signers` doesn't contain mallory.
  - `TestVerifyUnsignedLabels`: the status is `failure` and the label `factory:frame-unsigned` is added.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement** the client (go-gh REST), the fake and the commands.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(cli): frame ratify and verify against GitHub`.

---

### Task 9: `factory keys add`

**Files:**
- Create: `internal/cli/keys.go`
- Test: `internal/cli/keys_test.go`

**Interfaces:**
- Consumes: `ratify.OnePasswordSocket`, and the Secretive socket path from Task 8.
- Produces:
  - `factory keys add --signer 1password|mac|file:<pubkey> --as <login> [--key-comment <substr>]`
  - `keys.listAgentKeys(socket string) ([]string, error)`, which runs `ssh-add -L` with `SSH_AUTH_SOCK` set to the given socket. It is a package variable so tests can replace it.
- **Behavior:**
  - The command appends `<login> namespaces="factory-ratify" <keytype> <base64>` to `.factory/allowed_signers`. It creates the file if it doesn't exist.
  - When the agent holds several keys, `--key-comment` selects one. Without it, the command errors and lists the keys by comment.
  - The command refuses to add a key that is already present.
  - It prints that this is a frame change which needs ratification, except during bootstrap.

- [ ] **Step 1: Write the failing tests**
  - `TestKeysAddFromAgent`: with a fake agent listing of 2 keys and `--key-comment work`, the right line is appended.
  - `TestKeysAddAmbiguous`: 2 keys and no selector gives an error that lists both comments.
  - `TestKeysAddDuplicate`: adding the same key twice errors.
  - `TestKeysAddedLineVerifies`: a key added with `file:` can verify a signature made by `FileSigner` (Task 6) for that login.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.**

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(cli): keys add for 1Password, Secretive and key files`.

---

### Task 10: Repo kit and `factory init`

**Files:**
- Create:
  - `internal/kit/kit.go`
  - `internal/kit/templates/` containing the files listed below
  - `internal/cli/init.go`
- Test: `internal/kit/kit_test.go`

**Interfaces:**
- Consumes: `config.Default`, `frame.ParseFrame`, keys add (Task 9).
- Produces:
  - `kit.Apply(repoRoot string, opts Options) (Result, error)`
    - `Options{Profile, Owner string; Force bool}`
    - `Result{Created, Updated, Skipped []string}`
  - `factory init [--profile ts-web] [--owner <login>] [--force] [--bootstrap] [--signer 1password|mac|file:<pubkey> ...]`. `--signer` can be repeated and defaults to `1password` and `mac`.

**Kit contents** (from spec §5.2; prompts and skills arrive with 1b and 1d):

| File | Contents |
|---|---|
| `AGENTS.md` | About 100 lines. Sections: Commands (`make verify`), Layout, Rules, "The frame" (what it is; fix the code, not the rule), "Running under the factory" (`FACTORY_RUN=1`: skip brainstorming, never ask questions, write blockers to `.factory/run/blocked.md` and stop; use writing-plans, then executing-plans or subagent-driven-development, with TDD and verification-before-completion). Plans and specs live in `docs/superpowers/plans` and `docs/superpowers/specs`. |
| `CLAUDE.md` | `@AGENTS.md` |
| `.factory/config.yaml` | `config.Default()` with `profile` set |
| `.factory/banned-text.json` | `DefaultBanned()` |
| `.factory/json-pins.json` | `[]` |
| `.factory/env.tpl` | A header comment only: `# op://vault/item/field references, no values` |
| `.github/CODEOWNERS` | The frame block with every required entry owned by `@<owner>`. **Merged:** replace only the content between the markers, or append the block if there are no markers. |
| `.github/workflows/ci.yml` | `make verify` |
| `.github/workflows/frame.yml` | On `pull_request`: `factory frame check --range base...head` and `factory frame verify --pr` |
| `.github/workflows/frame-verify.yml` | On `issue_comment` containing `factory:ratify`: `factory frame verify --pr` |
| `.github/workflows/frame-audit.yml` | On push to the default branch: `factory frame audit` (Task 11) |
| `.github/pull_request_template.md` | |
| `.github/ISSUE_TEMPLATE/factory-task.md` | Sections: Context, Spec link, **Acceptance criteria** (a checklist) |
| `.githooks/pre-commit` | `factory frame check --staged` |
| `.githooks/pre-push` | `factory frame check --range @{u}...HEAD` |
| `.claude/settings.json` | PostToolUse on `Edit\|Write` and Stop both run `factory frame check --worktree` |
| `docs/superpowers/specs/.gitkeep`, `docs/superpowers/plans/.gitkeep` | |
| `docs/factory/break-glass.md` | The recovery steps from spec §5.5 |
| `Makefile` | Only if absent. A `verify:` target that echoes "define verify for your profile" and exits 1. Profiles replace it (1e). |

Workflows install `factory` with `go install software-factory/cmd/factory@<version>`. For now that is a placeholder step that builds from the pinned module (1c publishes releases).

**`init` behavior:**
- It runs `git config core.hooksPath .githooks`.
- **Re-running is idempotent:** it makes no changes and reports everything as skipped.
- **`--bootstrap`** is required when `.factory/allowed_signers` doesn't exist. It:
  1. runs keys add once for each `--signer`, with `--as <owner>`. A signer that can't be found is a warning, but at least one key is required.
  2. creates a local commit `factory: bootstrap frame` containing the kit.
  3. prints: "push this commit yourself, then apply the branch ruleset (see output)", followed by the ruleset steps (required checks `factory/frame` and `ci`, 1 approval, no force-push, empty bypass list).

  The daemon never runs `--bootstrap`.

- [ ] **Step 1: Write the failing tests**
  - `TestApplyFreshRepo`: every listed file is created, and `ParseFrame` on the written CODEOWNERS has no `MissingRequired()`.
  - `TestApplyIdempotent`: a second `Apply` gives empty `Created` and `Updated` lists.
  - `TestCodeownersMerge`:
    - An existing CODEOWNERS with `* @team` keeps that line, and the frame block gets appended.
    - An existing frame block is replaced, not duplicated.
  - `TestNoOverwriteWithoutForce`: an existing `AGENTS.md` is skipped, and with `Force` it is updated.
  - `TestInitRequiresBootstrap`: running `factory init` without `allowed_signers` and without `--bootstrap` errors with a message that mentions `--bootstrap`.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement** with `embed.FS` and `text/template`, using the variables `Owner` and `Profile`.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(kit): factory init writes repo kit and frame`.

---

### Task 11: Post-merge audit and advisory mode

**Files:**
- Create: `internal/cli/audit.go`
- Test: `internal/cli/audit_test.go`

**Interfaces:**
- Consumes:
  - `github.Client`, plus the new methods `PRForCommit(repo, sha string) (int, bool, error)` and `BranchProtected(repo, branch string) (bool, error)`
  - `ratify.Evaluate`
- Produces: `factory frame audit --before <sha> --after <sha> [--repo o/r]`
- **Behavior:**
  1. Over the commit range, compute the frame changes, using the frame from `--before`.
  2. For each commit that touched the frame, find its PR and evaluate the ratifications against the PR's final head.
  3. **When unratified, or when there is no PR** (a direct push), open an issue:
     - title: `Unsigned frame change landed: <short sha>`
     - label: `factory:frame-audit`
     - body: the paths, the commit link and the break-glass doc link
  4. **When `allowed_signers` changed without a signature from a key already in `--before`'s `allowed_signers`**, the issue title is prefixed `[signers]`.

- [ ] **Step 1: Write the failing tests**
  - `TestAuditDirectPush`: a frame change with no PR opens 1 issue with the `factory:frame-audit` label.
  - `TestAuditRatifiedPR`: no issue is opened.
  - `TestAuditSignersChanged`: an unsigned change to `allowed_signers` opens an issue whose title starts with `[signers]`.
  - `TestAuditNonFrame`: no issue is opened.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.** Add the two client methods to the client and to the fake.

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(cli): post-merge frame audit`.

---

### Task 12: `factory doctor`

**Files:**
- Create: `internal/doctor/doctor.go`, `internal/cli/doctor.go`
- Test: `internal/doctor/doctor_test.go`

**Interfaces:**
- Produces:
  ```go
  type Status int // OK, Warn, Fail
  type Result struct{ Name string; Status Status; Detail, Fix string }
  type Env struct{ LookPath func(string) (string, error); Run func(name string, args ...string) (string, error); Stat func(string) (os.FileInfo, error); Repo string; GH github.Client }
  func Run(env Env, cfg *config.Config) []Result
  ```
- **Checks**, in this order. The fix text is given for each.

| Check | Result | Fix text |
|---|---|---|
| `git` | Fail when missing | `brew install git` |
| `gh` | Fail when missing | `brew install gh` |
| `op` | Fail when missing | `brew install 1password-cli` |
| `op` signed in (`op whoami`) | Warn when not signed in | `op signin` |
| `docker`, daemon reachable (`docker info`) | Fail | "start Rancher Desktop" |
| `ssh-keygen` supports `-Y` (OpenSSH ≥ 8.2, from `ssh -V`) | Fail | |
| Each enabled agent (`claude`, `codex`, `bob`, `opencode`) on PATH | Warn | Its install hint |
| 1Password agent socket exists | Warn | Enable the SSH agent in 1Password → Settings → Developer, and set approval to "every use" |
| Secretive socket exists | Warn, or OK when not used | |
| `.factory/config.yaml` valid | Fail | |
| CODEOWNERS frame has no missing required entries | Fail | |
| `allowed_signers` has at least 1 key | Fail | Below 2 keys: Warn, "enroll both 1Password and Mac keys" |
| **Enforcement mode**, when `GH` is set and the repo is known | `private && !BranchProtected` → Warn: `advisory mode: required checks can't block merges here; you are the enforcer` | |

- The output has one line per check (✓, ! or ✗), plus the fix text.
- Exit code: 1 if any check failed, otherwise 0.

- [ ] **Step 1: Write the failing tests** (table-driven, with a fake `Env`)
  - Each missing binary gives its documented status and its fix text.
  - Old OpenSSH output `OpenSSH_7.9p1` gives Fail.
  - An advisory repo gives a Warn whose detail contains `advisory mode`.
  - An all-healthy fake gives all OK and exit code 0.

- [ ] **Step 2: Run** the tests.

  Expected: FAIL.

- [ ] **Step 3: Implement.**

- [ ] **Step 4: Run** the tests.

  Expected: PASS.

- [ ] **Step 5: Commit** with `feat(cli): doctor`.

---

### Task 13: End-to-end, and a run on the real Mac

**Files:**
- Test: `test/e2e/e2e_test.go` (build tag `e2e`; Makefile target `make e2e`)

- [ ] **Step 1: Write the e2e test.** It builds `factory`, creates a temp git repo, and then:
  1. Runs `factory init --bootstrap --owner alice --signer file:<test pubkey>`, and asserts that the bootstrap commit exists and that `allowed_signers` has alice's key.
  2. Edits `.factory/banned-text.json` and commits, then asserts that `frame check --range HEAD~1...HEAD` lists it as a frame change.
  3. Adds `// eslint-disable` in `src/a.ts` and asserts that `frame check` exits 1 with the fix-the-code message.
  4. Using `github.Fake` through an in-process harness, runs ratify, then sign with the file signer, then verify, and asserts the status is `success`.

- [ ] **Step 2: Run** `make e2e`.

  Expected: PASS.

- [ ] **Step 3: Manual check on the owner's Mac.** Record the results in the PR description.
  1. Run `factory doctor` in a scratch repo. The results are as expected; advisory mode is reported for a private free repo.
  2. Run `factory keys add --signer 1password --as <login>` with a real 1Password SSH key. 1Password prompts for approval.
  3. Run `factory frame ratify <pr> --sign <code> --signer 1password`, using a real scratch PR on GitHub. Touch ID / 1Password approval prompts, the comment is posted, and the `frame-verify` workflow sets `factory/frame` to success.
  4. Repeat step 3 with `--signer mac` (Secretive).

- [ ] **Step 4: Run** `make verify`.

  Expected: PASS.

- [ ] **Step 5: Commit** with `test: e2e frame bootstrap, tripwire, ratify`.
