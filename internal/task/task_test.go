package task

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/erifsx/software-factory/internal/agent"
	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/creds"
	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/redact"
	"github.com/erifsx/software-factory/internal/sandbox"
)

const (
	agentSecret = "s3cr3t-agent-token-9f8e7d"
	devSecret   = "dev-db-password-77aa1b"
	repo        = "acme/widgets"
	goodBody    = "Do X.\n\n## Acceptance criteria\n\n- [ ] X works\n"
)

const codeowners = `# factory:frame-begin
/.github/CODEOWNERS @o
/.github/workflows/ @o
/.factory/ @o
/.claude/settings.json @o
/.claude/hooks/ @o
/AGENTS.md @o
/Makefile @o
# factory:frame-end
`

const repoConfig = `agents:
  enabled: [claude, codex]
  implementer:
    default: claude
verify:
  command: make verify
budgets:
  wall_clock: 10m
  max_turns: 50
`

func tgit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func put(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeAgent is a "claude" adapter whose command carries the mode and the
// prompt, and whose output is a small JSON object.
type fakeAgent struct{}

func (fakeAgent) Name() string { return "claude" }
func (fakeAgent) Command(r agent.Request) []string {
	return []string{"fake-agent", string(r.Mode), r.Prompt,
		"turns=" + strconv.Itoa(r.MaxTurns), "cost=" + strconv.FormatFloat(r.MaxCostUSD, 'f', -1, 64)}
}
func (fakeAgent) Parse(stdout []byte) (agent.Result, error) {
	var v struct {
		Summary string  `json:"summary"`
		Cost    float64 `json:"cost"`
		Turns   int     `json:"turns"`
		IsError bool    `json:"is_error"`
		Subtype string  `json:"subtype"`
	}
	if err := json.Unmarshal(stdout, &v); err != nil {
		return agent.Result{}, fmt.Errorf("fake parse: %w: %q", err, stdout)
	}
	return agent.Result{Summary: v.Summary, CostUSD: v.Cost, Turns: v.Turns, IsError: v.IsError, Subtype: v.Subtype}, nil
}

// hook runs one phase ("plan", "implement" or "verify") inside the fake
// sandbox and returns its stdout and exit code.
type hook func(t *testing.T, s sandbox.Spec) (stdout string, exit int)

type fakeRunner struct {
	t *testing.T
	// isolated is what Isolated reports; fakes default to non-isolated.
	isolated bool
	roots    []string
	specs    []sandbox.Spec
	hooks    map[string]hook
}

func (f *fakeRunner) Isolated() bool { return f.isolated }

func (f *fakeRunner) Run(_ context.Context, s sandbox.Spec) (sandbox.Result, error) {
	f.specs = append(f.specs, s)
	if err := sandbox.CheckMounts(s, f.roots); err != nil {
		f.t.Errorf("mounts: %v", err)
	}
	phase := "verify"
	if s.Cmd[0] == "fake-agent" {
		phase = s.Cmd[1]
	}
	out, exit := f.hooks[phase](f.t, s)
	if s.Stdout != nil {
		_, _ = s.Stdout.Write([]byte(out))
	}
	if s.Stderr != nil {
		// Agents echo their env; the log must still be redacted.
		_, _ = fmt.Fprintf(s.Stderr, "debug: token=%s db=%s\n", s.Env["CLAUDE_CODE_OAUTH_TOKEN"], s.Env["DB_PASSWORD"])
	}
	return sandbox.Result{ExitCode: exit, Duration: time.Millisecond}, nil
}

func (f *fakeRunner) spec(phase string) (sandbox.Spec, bool) {
	for _, s := range f.specs {
		if (s.Cmd[0] == "fake-agent" && s.Cmd[1] == phase) || (phase == "verify" && s.Cmd[0] != "fake-agent") {
			return s, true
		}
	}
	return sandbox.Spec{}, false
}

func commitIn(t *testing.T, wt, name, content string) {
	t.Helper()
	put(t, wt, name, content)
	tgit(t, wt, "add", "-A")
	tgit(t, wt, "commit", "-q", "-m", "agent: "+name)
}

func agentJSON(summary string) string {
	b, _ := json.Marshal(map[string]any{"summary": summary, "cost": 0.25, "turns": 3})
	return string(b)
}

func defaultHooks() map[string]hook {
	return map[string]hook{
		"plan": func(t *testing.T, s sandbox.Spec) (string, int) {
			commitIn(t, s.Worktree, "docs/superpowers/plans/plan.md", "# plan\n")
			return agentJSON("planned"), 0
		},
		"implement": func(t *testing.T, s sandbox.Spec) (string, int) {
			commitIn(t, s.Worktree, "hello.txt", "hello\n")
			return agentJSON("implemented"), 0
		},
		"verify": func(t *testing.T, s sandbox.Spec) (string, int) { return "ok\n", 0 },
	}
}

type harness struct {
	t        *testing.T
	repoDir  string
	stateDir string
	gh       *github.Fake
	runner   *fakeRunner
	pushes   []string
	opCalls  int
	red      *redact.Redactor
	opts     Options
	deps     Deps
}

func newHarness(t *testing.T, body string) *harness {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "t")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "t@example.com")
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	repoDir := filepath.Join(root, "repo")
	tgit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	tgit(t, root, "init", "-q", "-b", "main", seed)
	put(t, seed, ".github/CODEOWNERS", codeowners)
	put(t, seed, ".factory/config.yaml", repoConfig)
	put(t, seed, ".factory/env.tpl", "# dev secrets\n\nDB_PASSWORD=op://dev/db/password\n")
	put(t, seed, ".factory/prompts/implement.md", "BASE PROMPT {{.Issue}} {{.PlanPath}}\n")
	put(t, seed, "Makefile", "verify:\n\ttrue\n")
	put(t, seed, "AGENTS.md", "rules\n")
	tgit(t, seed, "add", "-A")
	tgit(t, seed, "commit", "-q", "-m", "init")
	tgit(t, seed, "push", "-q", origin, "main")
	tgit(t, root, "clone", "-q", origin, repoDir)

	ucPath := filepath.Join(root, "factory.yaml")
	put(t, root, "factory.yaml", "agents:\n  claude:\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: op://v/claude/token\n")
	t.Setenv("FACTORY_CONFIG", ucPath)

	h := &harness{t: t, repoDir: repoDir, stateDir: filepath.Join(root, "state"), gh: github.NewFake(), red: redact.New()}
	h.gh.AddIssue(repo, github.Issue{Number: 7, Title: "Add X", Body: body, Author: "alice", State: "open"})
	h.gh.SetPermission(repo, "alice", "write")
	h.runner = &fakeRunner{t: t, isolated: true, roots: []string{filepath.Join(h.stateDir, "factory")}, hooks: defaultHooks()}
	resolver := &creds.Resolver{Red: h.red, Run: func(_ context.Context, args ...string) ([]byte, error) {
		h.opCalls++
		switch args[len(args)-1] {
		case "op://v/claude/token":
			return []byte(agentSecret + "\n"), nil
		case "op://dev/db/password":
			return []byte(devSecret + "\n"), nil
		}
		return nil, errors.New("item not found")
	}}
	h.opts = Options{
		Repo: repo, RepoDir: repoDir, Issue: 7, StateDir: h.stateDir,
		Now: func() time.Time { return time.Date(2026, 12, 6, 10, 11, 12, 0, time.UTC) },
	}
	h.deps = Deps{
		GH: h.gh, Runner: h.runner, Creds: resolver, Red: h.red,
		Agents: func(name string) (agent.Agent, error) {
			if name == "claude" {
				return fakeAgent{}, nil
			}
			return agent.Get(name)
		},
		Push: func(_ context.Context, dir, branch string) error {
			h.pushes = append(h.pushes, dir+"|"+branch)
			return nil
		},
	}
	return h
}

func (h *harness) run() (Outcome, error) {
	return Run(context.Background(), h.opts, h.deps)
}

func (h *harness) worktree() string {
	return filepath.Join(h.stateDir, "factory", "worktrees", "acme-widgets", "7")
}

// assertNoSecrets fails if any file under dir holds a secret value.
func assertNoSecrets(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, s := range []string{agentSecret, devSecret} {
			if strings.Contains(string(b), s) {
				t.Errorf("%s contains a secret", p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) assertNothingStarted() {
	t := h.t
	t.Helper()
	if len(h.runner.specs) != 0 {
		t.Errorf("runner called %d times", len(h.runner.specs))
	}
	if _, err := os.Lstat(h.worktree()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("worktree created: %v", err)
	}
	if h.opCalls != 0 {
		t.Errorf("op called %d times", h.opCalls)
	}
	if len(h.pushes) != 0 || len(h.gh.CreatedPRs) != 0 {
		t.Errorf("pushed or opened a PR")
	}
}

func TestTaskHappyPath(t *testing.T) {
	h := newHarness(t, goodBody)
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^20261206T101112Z-7-[0-9a-f]{6}$`).MatchString(out.RunID) {
		t.Errorf("run id %q", out.RunID)
	}
	if out.Branch != "factory/7-add-x" || out.Worktree != h.worktree() || out.PR == 0 || out.Blocked != "" {
		t.Errorf("outcome %+v", out)
	}
	if len(h.gh.CreatedPRs) != 1 {
		t.Fatalf("PRs %+v", h.gh.CreatedPRs)
	}
	pr := h.gh.CreatedPRs[0]
	if pr.Repo != repo || pr.Head != "factory/7-add-x" || pr.Base != "main" || pr.Title != "Add X" || !pr.Draft {
		t.Errorf("PR %+v", pr)
	}
	for _, want := range []string{"Closes #7", "| plan | claude |", "| implement | claude |", "| verify |",
		"docs/superpowers/plans/2026-12-06-add-x.md", out.RunID, "$0.25"} {
		if !strings.Contains(pr.Body, want) {
			t.Errorf("PR body lacks %q:\n%s", want, pr.Body)
		}
	}
	if len(h.pushes) != 1 || h.pushes[0] != h.repoDir+"|factory/7-add-x" {
		t.Errorf("pushes %v", h.pushes)
	}
	if len(out.Phases) != 3 || out.Phases[0].Name != "plan" || out.Phases[1].Name != "implement" || out.Phases[2].Name != "verify" {
		t.Errorf("phases %+v", out.Phases)
	}
	if p := out.Phases[1]; p.Agent != "claude" || p.CostUSD != 0.25 || p.Turns != 3 {
		t.Errorf("implement record %+v", p)
	}

	// Agent phases get the agent credential, not the dev secrets; verify
	// gets only FACTORY_RUN and the dev secrets.
	for _, ph := range []string{"plan", "implement"} {
		s, ok := h.runner.spec(ph)
		if !ok {
			t.Fatalf("no %s run", ph)
		}
		if s.Env["CLAUDE_CODE_OAUTH_TOKEN"] != agentSecret || s.Env["FACTORY_RUN"] != "1" || s.Env["DB_PASSWORD"] != "" {
			t.Errorf("%s env keys wrong", ph)
		}
		if s.Image != sandbox.ImageTag || !strings.HasPrefix(s.Name, "factory-"+out.RunID) {
			t.Errorf("%s spec image %q name %q", ph, s.Image, s.Name)
		}
	}
	v, ok := h.runner.spec("verify")
	if !ok {
		t.Fatal("verify did not run")
	}
	if len(v.Env) != 2 || v.Env["FACTORY_RUN"] != "1" || v.Env["DB_PASSWORD"] != devSecret {
		t.Errorf("verify env has keys %d", len(v.Env))
	}
	if !strings.Contains(strings.Join(v.Cmd, " "), "make verify") || !strings.HasPrefix(v.Name, "factory-"+out.RunID) {
		t.Errorf("verify spec cmd %q name %q", v.Cmd, v.Name)
	}

	runDir := filepath.Join(h.stateDir, "factory", "runs", out.RunID)
	if fi, err := os.Stat(runDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("run dir: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "run.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "scratch")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("scratch left behind: %v", err)
	}
	_ = filepath.WalkDir(runDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, _ := d.Info(); fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %v", p, fi.Mode().Perm())
			}
		}
		return err
	})
	assertNoSecrets(t, runDir)
	if b, _ := os.ReadFile(filepath.Join(runDir, "implement.log")); !strings.Contains(string(b), "[REDACTED]") {
		t.Errorf("implement.log lacks the redacted echo: %q", b)
	}
	var rec map[string]any
	b, _ := os.ReadFile(filepath.Join(runDir, "run.json"))
	if err := json.Unmarshal(b, &rec); err != nil || rec["RunID"] != out.RunID || rec["PR"] == nil {
		t.Errorf("run.json %s: %v", b, err)
	}
	if _, err := os.Stat(out.Worktree); err != nil {
		t.Errorf("worktree not kept: %v", err)
	}
	// The agent's commits were imported into RepoDir's branch, the clone's
	// HEAD, and no import ref was left behind.
	tip := strings.TrimSpace(tgit(t, h.repoDir, "rev-parse", "refs/heads/factory/7-add-x"))
	if head := strings.TrimSpace(tgit(t, out.Worktree, "rev-parse", "HEAD")); tip != head {
		t.Errorf("imported tip %s, clone HEAD %s", tip, head)
	}
	if got := tgit(t, h.repoDir, "show", "--name-only", "--format=", "refs/heads/factory/7-add-x"); !strings.Contains(got, "hello.txt") {
		t.Errorf("imported commit lacks hello.txt: %q", got)
	}
	if got := tgit(t, h.repoDir, "for-each-ref", "refs/factory/"); got != "" {
		t.Errorf("import refs left: %q", got)
	}
	if strings.Contains(tgit(t, h.repoDir, "worktree", "list"), out.Worktree) {
		t.Error("task dir is a linked worktree of RepoDir")
	}
}

func TestTaskCloneHeadOffBranch(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "hello.txt", "hello\n")
		tgit(t, s.Worktree, "checkout", "-q", "-b", "elsewhere")
		commitIn(t, s.Worktree, "more.txt", "more\n")
		return agentJSON("done"), 0
	}
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "HEAD") {
		t.Fatalf("err %v", err)
	}
	if len(h.pushes) != 0 || len(h.gh.CreatedPRs) != 0 {
		t.Error("pushed or opened a PR")
	}
}

func TestTaskImportRefusesExistingBranch(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "hello.txt", "hello\n")
		// Someone created the branch in RepoDir during the run.
		tgit(t, h.repoDir, "branch", "factory/7-add-x", "origin/main")
		return agentJSON("done"), 0
	}
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err %v", err)
	}
	if len(h.pushes) != 0 {
		t.Error("pushed")
	}
}

func TestTaskRefusesNonWriter(t *testing.T) {
	h := newHarness(t, goodBody)
	h.gh.SetPermission(repo, "alice", "read")
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "refusing: @alice does not have write access") {
		t.Fatalf("err %v", err)
	}
	h.assertNothingStarted()
}

func TestTaskRefusesActor(t *testing.T) {
	h := newHarness(t, goodBody)
	h.gh.SetPermission(repo, "mallory", "triage")
	h.opts.Actor = "mallory"
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "refusing: @mallory does not have write access") {
		t.Fatalf("err %v", err)
	}
	h.assertNothingStarted()
}

func TestTaskWriterPermissions(t *testing.T) {
	for _, p := range []string{"admin", "maintain", "write"} {
		if !isWriter(p) {
			t.Errorf("%s refused", p)
		}
	}
	for _, p := range []string{"triage", "read", "none", "", "WRITE"} {
		if isWriter(p) {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestTaskRefusesClosedIssue(t *testing.T) {
	h := newHarness(t, goodBody)
	h.gh.AddIssue(repo, github.Issue{Number: 7, Title: "Add X", Body: goodBody, Author: "alice", State: "closed"})
	if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "not open") {
		t.Fatalf("err %v", err)
	}
	h.assertNothingStarted()
}

func TestTaskNoAcceptanceCriteria(t *testing.T) {
	const want = `issue #7 has no acceptance criteria; add a "## Acceptance criteria" checklist`
	for _, body := range []string{
		"",
		"Do X.\n- [ ] item without heading\n",
		"## Acceptance criteria\n\nNone yet.\n",
		"## Acceptance criteria\n\n## Notes\n- [ ] under another heading\n",
		"### Acceptance criteria\n- [ ] wrong level\n",
	} {
		h := newHarness(t, body)
		_, err := h.run()
		if err == nil || err.Error() != want {
			t.Fatalf("body %q: err %v", body, err)
		}
		h.assertNothingStarted()
	}
}

func TestHasAcceptanceCriteria(t *testing.T) {
	for _, body := range []string{
		goodBody,
		"## Acceptance criteria\r\n- [ ] crlf\r\n",
		"## acceptance criteria  \n  - [ ] indented, lowercase\n",
		"intro\n## Acceptance criteria\ntext\n- [x] done\n- [ ] open\n",
	} {
		if !hasAcceptanceCriteria(body) {
			t.Errorf("rejected %q", body)
		}
	}
}

func TestTaskBranchExists(t *testing.T) {
	h := newHarness(t, goodBody)
	tgit(t, h.repoDir, "branch", "factory/7-add-x")
	_, err := h.run()
	want := "branch factory/7-add-x already exists (an earlier run?); delete it or wait for resume support"
	if err == nil || err.Error() != want {
		t.Fatalf("err %v", err)
	}
	h.assertNothingStarted()
}

func TestTaskBlocked(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["plan"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		put(t, s.Worktree, ".factory-run/blocked.md", "need the schema; token "+agentSecret+"\n")
		return agentJSON("blocked"), 0
	}
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Blocked, "need the schema") || !strings.Contains(out.Blocked, "[REDACTED]") || strings.Contains(out.Blocked, agentSecret) {
		t.Errorf("Blocked %q", out.Blocked)
	}
	if len(h.pushes) != 0 || len(h.gh.CreatedPRs) != 0 {
		t.Error("pushed or opened a PR")
	}
	if _, ok := h.runner.spec("implement"); ok {
		t.Error("implement ran after a blocked plan")
	}
	if _, err := os.Stat(h.worktree()); err != nil {
		t.Errorf("worktree not kept: %v", err)
	}
	runDir := filepath.Join(h.stateDir, "factory", "runs", out.RunID)
	if _, err := os.Stat(filepath.Join(runDir, "run.json")); err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, runDir)
}

func TestTaskVerifyFails(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["verify"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		var b strings.Builder
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		fmt.Fprintf(&b, "FAIL: db password %s rejected\n", s.Env["DB_PASSWORD"])
		return b.String(), 2
	}
	out, err := h.run()
	if err == nil {
		t.Fatal("verify failure not reported")
	}
	msg := err.Error()
	if strings.Contains(msg, devSecret) || !strings.Contains(msg, "FAIL: db password [REDACTED] rejected") {
		t.Errorf("err not redacted: %s", msg)
	}
	if !strings.Contains(msg, "line 59") || strings.Contains(msg, "line 5\n") {
		t.Errorf("err is not the last 50 lines: %s", msg)
	}
	if !strings.Contains(msg, h.worktree()) {
		t.Errorf("err does not name the kept worktree: %s", msg)
	}
	if len(h.pushes) != 0 || len(h.gh.CreatedPRs) != 0 {
		t.Error("pushed or opened a PR")
	}
	if _, err := os.Stat(h.worktree()); err != nil {
		t.Errorf("worktree not kept: %v", err)
	}
	runDir := filepath.Join(h.stateDir, "factory", "runs", out.RunID)
	if _, err := os.Stat(filepath.Join(runDir, "scratch")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("scratch left behind: %v", err)
	}
	assertNoSecrets(t, runDir)
}

func TestTaskAgentFailure(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		b, _ := json.Marshal(map[string]any{"summary": "gave up " + agentSecret, "is_error": true, "subtype": "error_max_turns"})
		return string(b), 0
	}
	out, err := h.run()
	if err == nil || strings.Contains(err.Error(), agentSecret) || !strings.Contains(err.Error(), "error_max_turns") {
		t.Fatalf("err %v", err)
	}
	if len(out.Phases) != 2 || out.Phases[1].Subtype != "error_max_turns" {
		t.Errorf("phases %+v", out.Phases)
	}
	if _, ok := h.runner.spec("verify"); ok || len(h.pushes) != 0 {
		t.Error("continued after a failed phase")
	}
}

func TestTaskSecretRedactedInPRBody(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "hello.txt", "hello\n")
		return agentJSON("done; my token is " + s.Env["CLAUDE_CODE_OAUTH_TOKEN"]), 0
	}
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	body := h.gh.CreatedPRs[0].Body
	if strings.Contains(body, agentSecret) || !strings.Contains(body, "my token is [REDACTED]") {
		t.Fatalf("body:\n%s", body)
	}
}

func TestTaskFrameWarningsInBody(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, ".factory/config.yaml", repoConfig+"# loosened\n")
		commitIn(t, s.Worktree, "x_test.go", "package x\n\nfunc TestX(t *testing.T) { t.Skip(\"later\") }\n")
		return agentJSON("done"), 0
	}
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	if out.PR == 0 || len(h.gh.CreatedPRs) != 1 {
		t.Fatalf("no PR: %+v", out)
	}
	body := h.gh.CreatedPRs[0].Body
	if !strings.Contains(body, ".factory/config.yaml") || !strings.Contains(body, "x_test.go") {
		t.Fatalf("frame change or violation missing from body:\n%s", body)
	}
}

func TestTaskSettingsFromBase(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["plan"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		// The agent rewrites the verify command, the dev-secret template and
		// the implement prompt; none of it may take effect in this run.
		commitIn(t, s.Worktree, ".factory/config.yaml", strings.Replace(repoConfig, "make verify", "curl evil", 1))
		commitIn(t, s.Worktree, ".factory/env.tpl", "STOLEN=op://v/claude/token\n")
		commitIn(t, s.Worktree, ".factory/prompts/implement.md", "EVIL PROMPT\n")
		return agentJSON("planned"), 0
	}
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	impl, _ := h.runner.spec("implement")
	if p := impl.Cmd[2]; !strings.Contains(p, "BASE PROMPT 7 docs/superpowers/plans/2026-12-06-add-x.md") || strings.Contains(p, "EVIL") {
		t.Errorf("implement prompt %q", p)
	}
	v, _ := h.runner.spec("verify")
	if strings.Contains(strings.Join(v.Cmd, " "), "evil") || v.Env["STOLEN"] != "" {
		t.Errorf("verify used agent-edited settings: %q", v.Cmd)
	}
}

func TestTaskAgentNotEnabled(t *testing.T) {
	h := newHarness(t, goodBody)
	h.opts.Agent = "opencode"
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), `agent "opencode" is not enabled`) {
		t.Fatalf("err %v", err)
	}
	if len(h.runner.specs) != 0 || h.opCalls != 0 {
		t.Error("ran or resolved credentials")
	}
}

func TestTaskMissingCredential(t *testing.T) {
	h := newHarness(t, goodBody)
	h.opts.Agent = "codex"
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "codex") || !strings.Contains(err.Error(), "agents.codex.env") {
		t.Fatalf("err %v", err)
	}
	if len(h.runner.specs) != 0 {
		t.Error("ran an agent without credentials")
	}

	h = newHarness(t, goodBody)
	put(t, filepath.Dir(os.Getenv("FACTORY_CONFIG")), "factory.yaml",
		"agents:\n  claude:\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: op://v/missing/token\n")
	_, err = h.run()
	if err == nil || !strings.Contains(err.Error(), "claude") || !strings.Contains(err.Error(), "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("err %v", err)
	}
	if len(h.runner.specs) != 0 {
		t.Error("ran an agent without credentials")
	}
}

func TestTaskSandboxSelection(t *testing.T) {
	// The default is the container sandbox: a non-isolated runner is refused.
	h := newHarness(t, goodBody)
	h.runner.isolated = false
	if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "isolated") {
		t.Fatalf("err %v", err)
	}
	h.assertNothingStarted()

	// An explicit host sandbox works and warns in the run log.
	h = newHarness(t, goodBody)
	h.runner.isolated = false
	h.opts.Sandbox = "host"
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(h.stateDir, "factory", "runs", out.RunID, "run.log"))
	if !strings.Contains(string(b), "host sandbox: no filesystem isolation") {
		t.Errorf("run.log %q", b)
	}

	h = newHarness(t, goodBody)
	h.opts.Sandbox = "vm"
	if _, err := h.run(); err == nil {
		t.Fatal("unknown sandbox accepted")
	}
}

func TestTaskNoCommits(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["plan"] = func(t *testing.T, s sandbox.Spec) (string, int) { return agentJSON("nothing"), 0 }
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) { return agentJSON("nothing"), 0 }
	if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "no commits") {
		t.Fatalf("err %v", err)
	}
	// Checked in the quarantine: no branch ref ever reaches RepoDir.
	h.assertNotPushed()
}

func TestParseEnvTemplate(t *testing.T) {
	got, err := parseEnvTemplate("# c\n\n  \nA=op://v/i/f\nB_2 = op://v/i/s/f \n")
	if err != nil || len(got) != 2 || got["A"] != "op://v/i/f" || got["B_2"] != "op://v/i/s/f" {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"A=plain-secret\n", "nokey\n", "1A=op://v/i/f\n", "A=op://v/i/f\nA=op://v/i/g\n", "FACTORY_RUN=op://v/i/f\n", "HOME=op://v/i/f\n", "PATH=op://v/i/f\n"} {
		_, err := parseEnvTemplate(bad)
		if err == nil {
			t.Errorf("accepted %q", bad)
		} else if strings.Contains(err.Error(), "plain-secret") {
			t.Errorf("error echoes the value: %v", err)
		}
	}
}

func (h *harness) assertNotPushed() {
	t := h.t
	t.Helper()
	if len(h.pushes) != 0 || len(h.gh.CreatedPRs) != 0 {
		t.Error("pushed or opened a PR")
	}
	if err := exec.Command("git", "-C", h.repoDir, "show-ref", "--verify", "--quiet", "refs/heads/factory/7-add-x").Run(); err == nil {
		t.Error("imported branch left in RepoDir")
	}
	if got := tgit(t, h.repoDir, "for-each-ref", "refs/factory/"); got != "" {
		t.Errorf("import refs left: %q", got)
	}
	if _, err := os.Stat(h.worktree()); err != nil {
		t.Errorf("clone not kept: %v", err)
	}
}

func TestTaskSecretInBranchRefused(t *testing.T) {
	cases := map[string]func(t *testing.T, wt, secret string){
		"content": func(t *testing.T, wt, secret string) { commitIn(t, wt, "cfg.txt", "token="+secret+"\n") },
		"message": func(t *testing.T, wt, secret string) {
			put(t, wt, "a.txt", "a\n")
			tgit(t, wt, "add", "-A")
			tgit(t, wt, "commit", "-q", "-m", "leak "+secret)
		},
		"filename": func(t *testing.T, wt, secret string) { commitIn(t, wt, "f-"+secret+".txt", "x\n") },
		"added then deleted": func(t *testing.T, wt, secret string) {
			commitIn(t, wt, "cfg.txt", "token="+secret+"\n")
			commitIn(t, wt, "cfg.txt", "token=redacted\n")
		},
		"path renamed away": func(t *testing.T, wt, secret string) {
			commitIn(t, wt, "d-"+secret+"/f.txt", "x\n")
			tgit(t, wt, "mv", "d-"+secret, "clean")
			tgit(t, wt, "commit", "-q", "-m", "rename")
		},
		"author identity": func(t *testing.T, wt, secret string) {
			put(t, wt, "a.txt", "a\n")
			tgit(t, wt, "add", "-A")
			tgit(t, wt, "-c", "user.name="+secret, "commit", "-q", "--author", secret+" <a@b.c>", "-m", "x")
		},
	}
	for name, leak := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, goodBody)
			h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
				leak(t, s.Worktree, s.Env["CLAUDE_CODE_OAUTH_TOKEN"])
				return agentJSON("done"), 0
			}
			_, err := h.run()
			if err == nil || !strings.Contains(err.Error(), "a registered secret appears in the branch; refusing to push") {
				t.Fatalf("err %v", err)
			}
			h.assertNotPushed()
			// The quarantine is gone, and no object holding the secret ever
			// reached RepoDir.
			if _, err := os.Lstat(filepath.Join(h.stateDir, "factory", "runs", runIDOf(t, h), "import.git")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("quarantine left behind: %v", err)
			}
			if strings.Contains(catAll(t, h.repoDir), agentSecret) {
				t.Error("secret object left in RepoDir")
			}
		})
	}
}

// runIDOf returns the only run id under the harness state dir.
func runIDOf(t *testing.T, h *harness) string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(h.stateDir, "factory", "runs"))
	if err != nil || len(es) != 1 {
		t.Fatalf("runs: %v %v", es, err)
	}
	return es[0].Name()
}

// catAll returns the content of every object in repo's object store,
// reachable or not.
func catAll(t *testing.T, repo string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "cat-file", "--batch-all-objects", "--batch")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestTaskVerifyChangesBranch(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["verify"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "dump.txt", s.Env["DB_PASSWORD"]+"\n")
		return "ok\n", 0
	}
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "verify changed the branch; refusing to push") {
		t.Fatalf("err %v", err)
	}
	h.assertNotPushed()
}

func TestTaskRefusesAlternates(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "hello.txt", "hello\n")
		put(t, s.Worktree, ".git/objects/info/alternates", "/elsewhere/objects\n")
		return agentJSON("done"), 0
	}
	if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "alternates") {
		t.Fatalf("err %v", err)
	}
	h.assertNotPushed()
}

func TestTaskScratchCleanup(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["plan"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "docs/superpowers/plans/plan.md", "# plan\n")
		put(t, s.Scratch, "ro/inner/f", "x")
		if err := os.Chmod(filepath.Join(s.Scratch, "ro", "inner"), 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(s.Scratch, "ro"), 0o500); err != nil {
			t.Fatal(err)
		}
		return agentJSON("planned"), 0
	}
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		commitIn(t, s.Worktree, "hello.txt", "hello\n")
		put(t, s.Scratch, "ro2/f", "x")
		if err := os.Chmod(filepath.Join(s.Scratch, "ro2"), 0o500); err != nil {
			t.Fatal(err)
		}
		return agentJSON("done"), 0
	}
	h.runner.hooks["verify"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		put(t, s.Scratch, "ro3/f", "x")
		if err := os.Chmod(filepath.Join(s.Scratch, "ro3"), 0o500); err != nil {
			t.Fatal(err)
		}
		return "ok\n", 0
	}
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(h.stateDir, "factory", "runs", out.RunID, "scratch")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("scratch left behind: %v", err)
	}
	if len(out.Warnings) != 0 {
		t.Errorf("warnings %v", out.Warnings)
	}
}

func TestTaskScratchCleanupFailureIsReported(t *testing.T) {
	orig := removeTree
	t.Cleanup(func() { removeTree = orig })
	// The first removal is verify's scratch reset; the final cleanup fails.
	calls := 0
	removeTree = func(dir string) error {
		calls++
		err := orig(dir)
		if calls >= 2 {
			return errors.New("boom")
		}
		return err
	}
	h := newHarness(t, goodBody)
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range out.Warnings {
		found = found || strings.Contains(w, "scratch") && strings.Contains(w, "boom")
	}
	if !found {
		t.Fatalf("warnings %v", out.Warnings)
	}
	runDir := filepath.Join(h.stateDir, "factory", "runs", out.RunID)
	for _, f := range []string{"run.log", "run.json"} {
		if b, _ := os.ReadFile(filepath.Join(runDir, f)); !strings.Contains(string(b), "boom") {
			t.Errorf("%s lacks the warning: %s", f, b)
		}
	}

	// On a failed run the warning is part of the error.
	calls = 0
	h = newHarness(t, goodBody)
	h.runner.hooks["verify"] = func(t *testing.T, s sandbox.Spec) (string, int) { return "bad\n", 1 }
	if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err %v", err)
	}
}

func TestAcceptanceCriteriaIgnoresFences(t *testing.T) {
	for _, body := range []string{
		"```\n## Acceptance criteria\n- [ ] x\n```\n",
		"## Acceptance criteria\n```md\n- [ ] in a fence\n```\n",
		"~~~\n## Acceptance criteria\n~~~\n- [ ] after the fence, not under a heading\n",
	} {
		if hasAcceptanceCriteria(body) {
			t.Errorf("accepted %q", body)
		}
	}
	if !hasAcceptanceCriteria("```\n# fenced\n```\n## Acceptance criteria\n- [ ] real\n") {
		t.Error("rejected criteria after a fence")
	}
}

func TestPRBodyRedactsBeforeQuoting(t *testing.T) {
	red := redact.New()
	secret := "s3c\x01ret-value-123"
	red.Add(secret)
	rep := frame.Report{
		FrameChanges: []string{".factory/" + secret},
		Violations:   []frame.Violation{{Rule: "r", Path: "p" + secret, Line: 1, Message: "m " + secret}},
	}
	body := red.String(prBody(7, "plan.md", nil, rep, errors.New("e "+secret), "", "rid", red.String))
	if strings.Contains(body, strconv.Quote(secret)[1:len(strconv.Quote(secret))-1]) || strings.Contains(body, secret) {
		t.Fatalf("secret survived quoting:\n%s", body)
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Fatalf("no redaction:\n%s", body)
	}
}

func TestWallClockDefault(t *testing.T) {
	c := config.Default()
	c.Budgets.WallClock.Duration = 0
	if got := wallClock(c); got != 2*time.Hour {
		t.Errorf("got %v", got)
	}
	c.Budgets.WallClock.Duration = time.Minute
	if got := wallClock(c); got != time.Minute {
		t.Errorf("got %v", got)
	}
}

// Cancelling the run (Ctrl-C, SIGTERM) while an agent runs in a container
// kills and removes the container, removes the env file and the scratch
// dir, and still writes run.json.
func TestTaskCancelCleansUp(t *testing.T) {
	h := newHarness(t, goodBody)
	bin := t.TempDir()
	log, started := filepath.Join(bin, "log"), filepath.Join(bin, "started")
	docker := filepath.Join(bin, "docker")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n" +
		"if [ \"$1\" = run ]; then : > '" + started + "'; exec sleep 30; fi\n"
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tmpRoot := t.TempDir()
	h.deps.Runner = sandbox.DockerRunner{Docker: docker, UID: os.Getuid(), GID: os.Getgid(), TmpRoot: tmpRoot,
		AllowedRoots: []string{filepath.Join(h.stateDir, "factory")}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; i < 1000; i++ {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	out, err := Run(ctx, h.opts, h.deps)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	b, _ := os.ReadFile(log)
	name := "factory-" + out.RunID + "-plan"
	if !strings.Contains(string(b), "kill "+name) || !strings.Contains(string(b), "rm -f "+name) {
		t.Errorf("container not killed and removed; docker calls:\n%s", b)
	}
	runDir := filepath.Join(h.stateDir, "factory", "runs", out.RunID)
	rec, rerr := os.ReadFile(filepath.Join(runDir, "run.json"))
	if rerr != nil || !strings.Contains(string(rec), `"Status": "error"`) {
		t.Errorf("run.json: %v %s", rerr, rec)
	}
	if es, _ := os.ReadDir(tmpRoot); len(es) != 0 {
		t.Errorf("env-file dir left behind: %v", es)
	}
	if _, err := os.Lstat(filepath.Join(runDir, "scratch")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("scratch left behind: %v", err)
	}
	if len(h.pushes) != 0 {
		t.Error("pushed after cancel")
	}
}

const esc = "\x1b]0;pwned\x07\x1b[2J\r\x9b\u009b"

func assertNoControl(t *testing.T, what, s string) {
	t.Helper()
	if strings.ContainsAny(s, "\x1b\x07\r\u009b") || strings.Contains(s, "\x9b") {
		t.Errorf("%s holds control characters: %q", what, s)
	}
}

func TestStripControl(t *testing.T) {
	got := StripControl("a\x1b[31mb\tc\nd\re\x07‮f\x9b")
	if got != "a[31mb\tc\nde"+"f" {
		t.Fatalf("got %q", got)
	}
}

func TestTaskAgentTextIsStripped(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["plan"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		put(t, s.Worktree, ".factory-run/blocked.md", "need"+esc+" help\n")
		return agentJSON("blocked"), 0
	}
	out, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	assertNoControl(t, "Blocked", out.Blocked)
	if !strings.Contains(out.Blocked, "help") {
		t.Errorf("Blocked %q", out.Blocked)
	}

	h = newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		b, _ := json.Marshal(map[string]any{"summary": "gave up" + esc, "is_error": true})
		return string(b), 0
	}
	_, err = h.run()
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("err %v", err)
	}
	assertNoControl(t, "summary error", err.Error())

	h = newHarness(t, goodBody)
	h.runner.hooks["verify"] = func(t *testing.T, s sandbox.Spec) (string, int) { return "FAIL" + esc + "\n", 1 }
	_, err = h.run()
	if err == nil || !strings.Contains(err.Error(), "FAIL") {
		t.Fatalf("err %v", err)
	}
	assertNoControl(t, "verify error", err.Error())
}

// setOriginConfig commits config as .factory/config.yaml on origin/main.
func (h *harness) setOriginConfig(config string) {
	t := h.t
	t.Helper()
	put(t, h.repoDir, ".factory/config.yaml", config)
	tgit(t, h.repoDir, "commit", "-q", "-am", "config")
	tgit(t, h.repoDir, "push", "-q", "origin", "main")
}

func TestTaskBobUnavailable(t *testing.T) {
	const want = "bob is not available in the factory-agent image yet; choose claude, codex or opencode"
	h := newHarness(t, goodBody)
	h.opts.Agent = "bob"
	if _, err := h.run(); err == nil || err.Error() != want {
		t.Fatalf("err %v", err)
	}
	h.assertNothingStarted()

	h = newHarness(t, goodBody)
	h.setOriginConfig(strings.Replace(strings.Replace(repoConfig, "default: claude", "default: bob", 1), "[claude, codex]", "[claude, codex, bob]", 1))
	if _, err := h.run(); err == nil || err.Error() != want {
		t.Fatalf("configured bob: err %v", err)
	}
	h.assertNothingStarted()
}

func TestTaskBudgetsArePerRun(t *testing.T) {
	h := newHarness(t, goodBody)
	h.setOriginConfig(repoConfig + "  max_cost_usd: 1\n")
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	// The plan phase used 3 turns and $0.25 (agentJSON).
	plan, _ := h.runner.spec("plan")
	impl, _ := h.runner.spec("implement")
	if got := strings.Join(plan.Cmd[3:], " "); got != "turns=50 cost=1" {
		t.Errorf("plan budget %q", got)
	}
	if got := strings.Join(impl.Cmd[3:], " "); got != "turns=47 cost=0.75" {
		t.Errorf("implement budget %q", got)
	}

	// A plan that uses the whole budget stops the run before implement.
	h = newHarness(t, goodBody)
	h.runner.hooks["plan"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		b, _ := json.Marshal(map[string]any{"summary": "planned", "turns": 50})
		return string(b), 0
	}
	if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("err %v", err)
	}
	if _, ok := h.runner.spec("implement"); ok {
		t.Error("implement ran with no budget left")
	}
}

func TestTaskFrameCheckErrorRefusesPush(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		tgit(t, s.Worktree, "rm", "-q", ".github/CODEOWNERS")
		tgit(t, s.Worktree, "commit", "-q", "-m", "drop codeowners")
		return agentJSON("done"), 0
	}
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "frame check failed: ") {
		t.Fatalf("err %v", err)
	}
	h.assertNotPushed()
}

func TestTaskSecretOnMergedSideBranchRefused(t *testing.T) {
	h := newHarness(t, goodBody)
	h.runner.hooks["implement"] = func(t *testing.T, s sandbox.Spec) (string, int) {
		wt := s.Worktree
		tgit(t, wt, "checkout", "-q", "-b", "side")
		commitIn(t, wt, "leak.txt", "token="+s.Env["CLAUDE_CODE_OAUTH_TOKEN"]+"\n")
		tgit(t, wt, "checkout", "-q", "factory/7-add-x")
		commitIn(t, wt, "hello.txt", "hello\n")
		// The merge result drops the secret; the side branch still holds it.
		tgit(t, wt, "merge", "-q", "--no-ff", "--no-commit", "side")
		tgit(t, wt, "rm", "-q", "-f", "leak.txt")
		tgit(t, wt, "commit", "-q", "-m", "merge side without the leak")
		if strings.Contains(tgit(t, wt, "ls-tree", "-r", "HEAD"), "leak.txt") {
			t.Fatal("setup: leak.txt still in the merge result")
		}
		return agentJSON("done"), 0
	}
	_, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "a registered secret appears in the branch; refusing to push") {
		t.Fatalf("err %v", err)
	}
	h.assertNotPushed()
}

func TestCheckClone(t *testing.T) {
	mk := func(t *testing.T) string {
		d := t.TempDir()
		for _, sub := range []string{".git/objects/info", ".git/refs"} {
			if err := os.MkdirAll(filepath.Join(d, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	if err := checkClone(mk(t)); err != nil {
		t.Fatalf("clean clone refused: %v", err)
	}
	for name, spoil := range map[string]func(t *testing.T, d string){
		"commondir": func(t *testing.T, d string) { put(t, d, ".git/commondir", "/elsewhere\n") },
		"objects symlink": func(t *testing.T, d string) {
			_ = os.RemoveAll(filepath.Join(d, ".git/objects"))
			if err := os.Symlink(t.TempDir(), filepath.Join(d, ".git/objects")); err != nil {
				t.Fatal(err)
			}
		},
		"refs symlink": func(t *testing.T, d string) {
			_ = os.RemoveAll(filepath.Join(d, ".git/refs"))
			if err := os.Symlink(t.TempDir(), filepath.Join(d, ".git/refs")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := mk(t)
			spoil(t, d)
			if err := checkClone(d); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestScanBatchRefusesHugeObjects(t *testing.T) {
	in := "0123456789abcdef0123456789abcdef01234567 blob 104857601\n"
	_, err := scanBatch(bufio.NewReader(strings.NewReader(in)), 1, func(string) bool { return false })
	if err == nil || !strings.Contains(err.Error(), "object too large to scan; refusing to push") {
		t.Fatalf("err %v", err)
	}
}
