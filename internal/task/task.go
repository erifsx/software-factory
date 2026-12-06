// Package task runs one GitHub issue through the factory: writer gate,
// worktree, plan and implement phases by a coding agent in a sandbox, verify,
// frame tripwire, host-side push and a draft pull request. Every string that
// leaves the run (logs, run.json, errors, the PR) passes through the redactor.
package task

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/erifsx/software-factory/internal/agent"
	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/creds"
	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/gitdiff"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/redact"
	"github.com/erifsx/software-factory/internal/sandbox"
	"github.com/erifsx/software-factory/internal/userconfig"
	"github.com/erifsx/software-factory/internal/worktree"
)

// Options select the issue and how to run it.
type Options struct {
	Repo    string // owner/name
	RepoDir string // local clone with an "origin" remote
	Issue   int
	Agent   string // empty: agents.implementer.default
	Actor   string // who triggered the run; defaults to the issue author
	// Sandbox is "container" (the default when empty) or "host". The host
	// sandbox has no filesystem isolation and must be chosen explicitly.
	Sandbox  string
	StateDir string // absolute; worktrees and runs live under <StateDir>/factory
	Now      func() time.Time
}

// Deps are the collaborators of a run.
type Deps struct {
	GH github.Client
	// Runner runs agents and verify. It must be built with
	// AllowedRoots = [<StateDir>/factory]. Nil builds the default for
	// Options.Sandbox: a DockerRunner, or a HostRunner for "host".
	Runner sandbox.Runner
	Creds  *creds.Resolver // must register values with Red; nil: creds.NewResolver(Red)
	Red    *redact.Redactor
	Agents func(name string) (agent.Agent, error) // nil: agent.Get
	// Push pushes branch to origin from repoDir, on the host, with the
	// user's GitHub credentials (`git push -u origin <branch>`).
	Push func(repoDir, branch string) error
}

// Outcome is the result of a run. Blocked holds the redacted blocker when an
// agent stopped with .factory-run/blocked.md.
type Outcome struct {
	RunID, Branch, Worktree string
	PR                      int
	Blocked                 string
	Phases                  []PhaseRecord
	// Warnings lists things the caller should show: a host sandbox, frame
	// changes and violations, a scratch dir that could not be removed.
	Warnings []string `json:",omitempty"`
}

// PhaseRecord is one row of the run record. Subtype is the agent's result
// subtype (claude), when it reports one.
type PhaseRecord struct {
	Name, Agent string
	Duration    time.Duration
	CostUSD     float64
	Turns       int
	ExitCode    int
	Subtype     string `json:",omitempty"`
}

const (
	envTplPath  = ".factory/env.tpl"
	promptsDir  = ".factory/prompts"
	verifyTail  = 50
	maxSummary  = 4000
	hostWarning = "host sandbox: no filesystem isolation"
)

// Run executes the task. Refusals (writer gate, acceptance criteria, an
// existing branch) return an error before anything is created. After the
// worktree exists, errors keep it and name its path. The scratch dir is
// always removed. A blocked run returns a nil error with Outcome.Blocked set.
func Run(ctx context.Context, o Options, d Deps) (Outcome, error) {
	var out Outcome
	if err := normalise(&o, &d); err != nil {
		return out, err
	}

	// 1. Issue.
	iss, err := d.GH.Issue(o.Repo, o.Issue)
	if err != nil {
		return out, fmt.Errorf("load issue #%d: %w", o.Issue, err)
	}
	if iss.State != "open" {
		return out, fmt.Errorf("refusing: issue #%d is not open (state %q)", o.Issue, iss.State)
	}
	// 2. Writer gate, before any credential or worktree.
	if err := writerGate(d.GH, o.Repo, iss.Author, o.Actor); err != nil {
		return out, err
	}
	// 3. Acceptance criteria.
	if !hasAcceptanceCriteria(iss.Body) {
		return out, fmt.Errorf(`issue #%d has no acceptance criteria; add a "## Acceptance criteria" checklist`, o.Issue)
	}

	// 4. Names, and refusals that must come before anything is created.
	branch := worktree.Branch(o.Issue, iss.Title)
	wt, err := worktree.Path(o.StateDir, o.Repo, o.Issue)
	if err != nil {
		return out, err
	}
	if exists, err := branchExists(ctx, o.RepoDir, branch); err != nil {
		return out, err
	} else if exists {
		return out, fmt.Errorf("branch %s already exists (an earlier run?); delete it or wait for resume support", branch)
	}
	if _, err := os.Lstat(wt); err == nil {
		return out, fmt.Errorf("worktree %s already exists (an earlier run?); remove it or wait for resume support", wt)
	}
	factoryRoot := filepath.Join(o.StateDir, "factory")
	kind, runner, err := pickRunner(o.Sandbox, d.Runner, factoryRoot)
	if err != nil {
		return out, err
	}
	base, err := d.GH.DefaultBranch(o.Repo)
	if err != nil {
		return out, fmt.Errorf("default branch: %w", err)
	}
	if err := validBranchName(ctx, o.RepoDir, base); err != nil {
		return out, fmt.Errorf("default branch: %w", err)
	}

	runID, err := newRunID(o.Now(), o.Issue)
	if err != nil {
		return out, err
	}
	out.RunID, out.Branch = runID, branch
	runDir := filepath.Join(factoryRoot, "runs", runID)
	if err := mkdirPrivate(runDir); err != nil {
		return out, fmt.Errorf("run dir: %w", err)
	}

	r := &run{o: o, d: d, out: &out, iss: iss, runDir: runDir, branch: branch, base: base,
		kind: kind, runner: runner, rec: &record{Repo: o.Repo, Issue: o.Issue, Base: base, Sandbox: string(kind)}}
	if err := r.openLog(); err != nil {
		return out, err
	}
	defer r.closeLog()
	if kind == agent.SandboxHost {
		r.warn(hostWarning)
	}
	scratch := filepath.Join(runDir, "scratch")
	defer func() { _ = removeTree(scratch) }() // safety net; normally already gone
	r.scratch = scratch

	err = r.execute(ctx, wt)
	// The scratch dir is always removed, before run.json is written, so a
	// failure to remove it is recorded.
	if cerr := removeTree(scratch); cerr != nil {
		msg := fmt.Sprintf("scratch dir %s was not removed: %v", scratch, cerr)
		r.warn(msg)
		if err != nil {
			err = fmt.Errorf("%w\nwarning: %s", err, msg)
		}
	}
	if err != nil {
		err = r.fail(err)
	}
	r.writeRecord(err)
	return out, err
}

// run carries the state of one execution.
type run struct {
	o        Options
	d        Deps
	out      *Outcome
	iss      github.Issue
	runDir   string
	scratch  string
	branch   string
	base     string
	kind     agent.SandboxKind
	runner   sandbox.Runner
	log      *os.File
	rec      *record
	imported bool // refs/heads/<branch> was created in RepoDir by this run
}

// record is run.json: the Outcome plus context. Everything is redacted
// before it is written.
type record struct {
	Outcome
	Repo         string
	Issue        int
	Base         string
	Agent        string
	Sandbox      string
	Status       string // "pr", "blocked" or "error"
	Error        string `json:",omitempty"`
	FrameChanges []string
	Violations   []frame.Violation
	FrameError   string `json:",omitempty"`
}

func (r *run) execute(ctx context.Context, wt string) error {
	o, d := r.o, r.d
	if err := mkdirPrivate(r.scratch); err != nil {
		return fmt.Errorf("scratch dir: %w", err)
	}

	// 5. Worktree from origin/<base>, after a fetch.
	if _, err := git(ctx, o.RepoDir, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/heads/"+r.base+":refs/remotes/origin/"+r.base); err != nil {
		return fmt.Errorf("fetch origin %s: %w", r.base, err)
	}
	// A standalone clone (no linked worktree), so the container sees a
	// self-contained repo; it starts at the freshly fetched origin/<base>.
	if err := worktree.Create(o.RepoDir, wt, r.branch, r.base); err != nil {
		return err
	}
	r.out.Worktree = wt

	// Settings come from the fresh worktree (the base commit), read once,
	// before any agent runs.
	cfg, err := config.Load(wt)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf(".factory/config.yaml: %w", err)
	}
	envTpl, err := readConfined(wt, envTplPath)
	if err != nil {
		return err
	}
	promptsBase := filepath.Join(r.runDir, "prompts-base")
	if err := copyPrompts(wt, promptsBase); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Verify.Command) == "" {
		return errors.New(".factory/config.yaml: verify.command is empty")
	}

	// Agent and credentials.
	name := o.Agent
	if name == "" {
		name = cfg.Agents.Implementer.Default
	}
	r.rec.Agent = name
	if !slices.Contains(cfg.Agents.Enabled, name) {
		return fmt.Errorf("agent %q is not enabled in .factory/config.yaml (agents.enabled: %s)", name, strings.Join(cfg.Agents.Enabled, ", "))
	}
	ag, err := d.Agents(name)
	if err != nil {
		return err
	}
	uc, err := userconfig.Load()
	if err != nil {
		return err
	}
	// The factory does not know each CLI's required variables, so it only
	// requires at least one configured credential; every configured one must
	// resolve.
	ac, ok := uc.Agents[name]
	if !ok || len(ac.Env) == 0 {
		return fmt.Errorf("agent %s has no credentials: add agents.%s.env (op:// references) to the user config ~/.config/factory/factory.yaml", name, name)
	}
	agentEnv, err := d.Creds.ResolveEnv(ctx, ac.Env)
	if err != nil {
		return fmt.Errorf("agent %s credentials: %w", name, err)
	}
	verifyRefs, err := parseEnvTemplate(string(envTpl))
	if err != nil {
		return err
	}
	verifyEnv, err := d.Creds.ResolveEnv(ctx, verifyRefs)
	if err != nil {
		return fmt.Errorf("verify secrets (%s): %w", envTplPath, err)
	}

	runCtx := ctx
	var deadline time.Time
	if wc := wallClock(cfg); wc > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, wc)
		defer cancel()
		deadline, _ = runCtx.Deadline()
	}
	remaining := func() time.Duration {
		if deadline.IsZero() {
			return 0
		}
		if left := time.Until(deadline); left > 0 {
			return left
		}
		return time.Nanosecond
	}
	image := ""
	if r.kind == agent.SandboxContainer {
		image = sandbox.ImageTag
	}

	// 6. Plan, then implement.
	planPath := "docs/superpowers/plans/" + o.Now().UTC().Format("2006-01-02") + "-" + worktree.Slug(r.iss.Title) + ".md"
	data := agent.PromptData{Repo: o.Repo, Issue: o.Issue, Title: r.iss.Title, Body: r.iss.Body,
		Branch: r.branch, PlanPath: planPath, VerifyCommand: cfg.Verify.Command}
	var summary string
	for _, mode := range []agent.Mode{agent.ModePlan, agent.ModeImplement} {
		prompt, err := agent.Prompt(mode, promptsBase, data)
		if err != nil {
			return err
		}
		res, err := r.agentPhase(runCtx, ag, agent.Request{
			Mode: mode, Prompt: prompt, Worktree: wt, Scratch: r.scratch, Env: agentEnv,
			Model: ac.Model, MaxTurns: cfg.Budgets.MaxTurns, MaxCostUSD: cfg.Budgets.MaxCostUSD,
			Timeout: remaining(), Image: image, Name: containerName(r.out.RunID, string(mode)), Sandbox: r.kind,
		})
		if res.Blocked != "" {
			r.out.Blocked = strings.TrimSpace(d.Red.String(res.Blocked))
			r.logf("%s phase blocked; worktree kept at %s", mode, wt)
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s phase: %w", mode, err)
		}
		if res.IsError || res.ExitCode != 0 {
			return fmt.Errorf("%s phase: agent %s failed (exit %d, subtype %q): %s",
				mode, name, res.ExitCode, res.Subtype, truncate(d.Red.String(res.Summary), 500))
		}
		summary = res.Summary
	}

	// Record the branch tip the agents produced, read through a fetch into
	// RepoDir (never by running git in the clone).
	defer r.dropImportRefs()
	tipSHA, err := r.snapshot(ctx, wt, "implement", true)
	if err != nil {
		return err
	}

	// 7. Verify, with only FACTORY_RUN and the dev/test secrets.
	if err := r.verify(runCtx, wt, image, cfg.Verify.Command, verifyEnv, remaining()); err != nil {
		return err
	}

	// 8. Import the agent's commits into RepoDir, then run the frame
	// tripwire on the branch range. Host git only ever runs in RepoDir,
	// never with the agent-controlled clone as its repository.
	after, err := r.snapshot(ctx, wt, "verify", false)
	if err != nil {
		return err
	}
	if after != tipSHA {
		return errors.New("verify changed the branch; refusing to push")
	}
	if err := r.importBranch(ctx, tipSHA); err != nil {
		return err
	}
	if err := r.scanSecrets(ctx); err != nil {
		r.dropBranch()
		return err
	}
	n, err := git(ctx, o.RepoDir, "rev-list", "--count", "origin/"+r.base+".."+r.branch)
	if err != nil {
		return fmt.Errorf("count commits: %w", err)
	}
	if strings.TrimSpace(n) == "0" {
		return fmt.Errorf("no commits on %s beyond origin/%s; nothing to push", r.branch, r.base)
	}
	rep, ferr := frame.Check(o.RepoDir, gitdiff.Range, "origin/"+r.base+"..."+r.branch)
	r.rec.FrameChanges, r.rec.Violations = rep.FrameChanges, rep.Violations
	if ferr != nil {
		r.rec.FrameError = ferr.Error()
		r.warn("frame check failed: " + ferr.Error())
	}
	for _, p := range rep.FrameChanges {
		r.warn("frame change: " + display(d.Red.String(p)))
	}
	for _, v := range rep.Violations {
		r.warn(fmt.Sprintf("frame violation: %s:%d %s: %s", display(d.Red.String(v.Path)), v.Line, d.Red.String(v.Rule), display(d.Red.String(v.Message))))
	}

	// 9. Push from the host, then a draft PR.
	if err := d.Push(o.RepoDir, r.branch); err != nil {
		return fmt.Errorf("push %s: %w", r.branch, err)
	}
	body := prBody(o.Issue, planPath, r.out.Phases, rep, ferr, d.Red.String(summary), r.out.RunID, d.Red.String)
	pr, err := d.GH.CreatePR(o.Repo, r.branch, r.base, d.Red.String(r.iss.Title), d.Red.String(body), true)
	if err != nil {
		return fmt.Errorf("create PR (branch %s is pushed): %w", r.branch, err)
	}
	r.out.PR = pr
	r.logf("opened draft PR #%d; worktree kept at %s", pr, wt)
	return nil
}

func (r *run) importRef(name string) string {
	return "refs/factory/import/" + r.out.RunID + "/" + name
}

// checkClone refuses a clone whose .git is not a real directory or that
// borrows objects through alternates.
func checkClone(clone string) error {
	fi, err := os.Lstat(filepath.Join(clone, ".git"))
	if err != nil || !fi.IsDir() {
		return errors.New("import: the task clone's .git is not a directory; refusing to import")
	}
	for _, alt := range []string{"objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(clone, ".git", filepath.FromSlash(alt))); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("import: the task clone has .git/%s; refusing to import", alt)
		}
	}
	return nil
}

// snapshot fetches the clone's branch (and, with checkHead, its HEAD) into
// temporary refs in RepoDir and returns the branch tip. With checkHead the
// clone's HEAD must be the branch tip. Git runs only in RepoDir, with hooks
// and fsmonitor off and object checking on; the clone is only a fetch source.
func (r *run) snapshot(ctx context.Context, clone, label string, checkHead bool) (string, error) {
	if err := checkClone(clone); err != nil {
		return "", err
	}
	branchRef, tmp := "refs/heads/"+r.branch, r.importRef(label)
	refspecs := []string{"+" + branchRef + ":" + tmp}
	if checkHead {
		refspecs = append(refspecs, "+HEAD:"+r.importRef(label+"-head"))
	}
	args := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "protocol.file.allow=always", "-c", "transfer.fsckObjects=true",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--", "file://" + clone}, refspecs...)
	if _, err := git(ctx, r.o.RepoDir, args...); err != nil {
		return "", fmt.Errorf("import %s from the task clone: %w", r.branch, err)
	}
	tip, err := revParse(ctx, r.o.RepoDir, tmp)
	if err != nil {
		return "", err
	}
	if checkHead {
		head, err := revParse(ctx, r.o.RepoDir, r.importRef(label+"-head"))
		if err != nil {
			return "", err
		}
		if head != tip {
			return "", fmt.Errorf("import: the clone's HEAD (%s) is not the tip of %s (%s); the agent left HEAD elsewhere", head, r.branch, tip)
		}
	}
	return tip, nil
}

func revParse(ctx context.Context, repoDir, ref string) (string, error) {
	out, err := git(ctx, repoDir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("import: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// importBranch creates RepoDir's refs/heads/<branch> at sha; the branch
// must not exist yet.
func (r *run) importBranch(ctx context.Context, sha string) error {
	if exists, err := branchExists(ctx, r.o.RepoDir, r.branch); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("import: branch %s already exists in %s; refusing to overwrite it", r.branch, r.o.RepoDir)
	}
	// An empty old value makes update-ref fail if the ref appeared meanwhile.
	if _, err := git(ctx, r.o.RepoDir, "update-ref", "refs/heads/"+r.branch, sha, ""); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	r.imported = true
	r.logf("imported %s at %s from the task clone", r.branch, sha)
	return nil
}

// dropBranch deletes the branch importBranch created.
func (r *run) dropBranch() {
	if r.imported {
		_, _ = git(context.Background(), r.o.RepoDir, "update-ref", "-d", "refs/heads/"+r.branch)
		r.imported = false
		r.logf("deleted the imported branch %s from %s", r.branch, r.o.RepoDir)
	}
}

func (r *run) dropImportRefs() {
	out, err := git(context.Background(), r.o.RepoDir, "for-each-ref", "--format=%(refname)", "refs/factory/import/"+r.out.RunID+"/")
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(out) {
		_, _ = git(context.Background(), r.o.RepoDir, "update-ref", "-d", ref)
	}
}

// scanSecrets refuses a branch whose diff, file names, commit messages or
// identities hold a registered secret value.
func (r *run) scanSecrets(ctx context.Context) error {
	rng := "origin/" + r.base + ".." + r.branch
	for _, args := range [][]string{
		{"-c", "core.quotepath=false", "diff", "-U0", "--text", "--no-ext-diff", "--no-textconv", "--no-color", rng},
		{"log", "--no-color", "--format=%an%n%ae%n%cn%n%ce%n%B", rng},
		{"diff", "--name-only", "-z", "--no-color", rng},
	} {
		out, err := git(ctx, r.o.RepoDir, args...)
		if err != nil {
			return fmt.Errorf("secret scan: %w", err)
		}
		if r.d.Red.Contains(out) {
			return errors.New("a registered secret appears in the branch; refusing to push")
		}
	}
	return nil
}

// agentPhase runs one agent phase with its own redacted log file.
func (r *run) agentPhase(ctx context.Context, ag agent.Agent, req agent.Request) (agent.Result, error) {
	f, err := createPrivate(filepath.Join(r.runDir, string(req.Mode)+".log"))
	if err != nil {
		return agent.Result{}, err
	}
	w := r.d.Red.Writer(f)
	req.Log = w
	start := r.o.Now()
	res, runErr := agent.Run(ctx, ag, r.runner, req)
	_ = w.Close()
	_ = f.Close()
	r.out.Phases = append(r.out.Phases, PhaseRecord{Name: string(req.Mode), Agent: ag.Name(),
		Duration: r.o.Now().Sub(start), CostUSD: res.CostUSD, Turns: res.Turns, ExitCode: res.ExitCode, Subtype: res.Subtype})
	return res, runErr
}

// verify runs the verify command through the same runner and image, in a
// fresh scratch dir, and returns the last lines of its output on failure.
func (r *run) verify(ctx context.Context, wt, image, command string, secrets map[string]string, timeout time.Duration) error {
	// A fresh scratch (HOME) so nothing an agent left there runs with the
	// dev secrets.
	if err := removeTree(r.scratch); err != nil {
		return fmt.Errorf("reset scratch: %w", err)
	}
	if err := mkdirPrivate(r.scratch); err != nil {
		return fmt.Errorf("reset scratch: %w", err)
	}
	env := map[string]string{"FACTORY_RUN": "1"}
	for k, v := range secrets {
		env[k] = v
	}
	f, err := createPrivate(filepath.Join(r.runDir, "verify.log"))
	if err != nil {
		return err
	}
	tail := &lineTail{n: verifyTail}
	w := r.d.Red.Writer(io.MultiWriter(f, tail))
	start := r.o.Now()
	res, runErr := r.runner.Run(ctx, sandbox.Spec{
		Name: containerName(r.out.RunID, "verify"), Image: image, Worktree: wt, Scratch: r.scratch,
		Env: env, Cmd: []string{"sh", "-c", command}, Timeout: timeout, Stdout: w, Stderr: w,
	})
	_ = w.Close()
	_ = f.Close()
	r.out.Phases = append(r.out.Phases, PhaseRecord{Name: "verify", Duration: r.o.Now().Sub(start), ExitCode: res.ExitCode})
	switch {
	case runErr != nil:
		return fmt.Errorf("verify: %w", runErr)
	case res.TimedOut:
		return fmt.Errorf("verify timed out; last %d lines:\n%s", verifyTail, tail.String())
	case res.ExitCode != 0:
		return fmt.Errorf("verify failed (exit %d); last %d lines:\n%s", res.ExitCode, verifyTail, tail.String())
	}
	return nil
}

// redactedError keeps the cause for errors.Is/As but shows only redacted text.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// fail redacts err and, when the worktree exists, says it was kept.
func (r *run) fail(err error) error {
	msg := r.d.Red.String(err.Error())
	if r.out.Worktree != "" {
		msg += "\n(worktree kept at " + r.out.Worktree + ")"
		r.logf("failed; worktree kept at %s", r.out.Worktree)
	}
	r.logf("error: %s", msg)
	return &redactedError{msg: msg, err: err}
}

func (r *run) openLog() error {
	f, err := createPrivate(filepath.Join(r.runDir, "run.log"))
	if err != nil {
		return err
	}
	r.log = f
	return nil
}

func (r *run) closeLog() {
	if r.log != nil {
		_ = r.log.Close()
	}
}

func (r *run) logf(format string, a ...any) {
	if r.log != nil {
		_, _ = io.WriteString(r.log, r.d.Red.String(fmt.Sprintf(format, a...))+"\n")
	}
}

func (r *run) warn(msg string) {
	msg = r.d.Red.String(msg)
	r.out.Warnings = append(r.out.Warnings, msg)
	r.logf("warning: %s", msg)
}

// writeRecord writes run.json, redacted, mode 0600.
func (r *run) writeRecord(runErr error) {
	r.rec.Outcome = *r.out
	switch {
	case runErr != nil:
		r.rec.Status, r.rec.Error = "error", runErr.Error()
	case r.out.Blocked != "":
		r.rec.Status = "blocked"
	default:
		r.rec.Status = "pr"
	}
	b, err := json.MarshalIndent(r.rec, "", "  ")
	if err != nil {
		r.logf("run.json: %v", err)
		return
	}
	f, err := createPrivate(filepath.Join(r.runDir, "run.json"))
	if err != nil {
		r.logf("run.json: %v", err)
		return
	}
	defer f.Close()
	_, _ = io.WriteString(f, r.d.Red.String(string(b))+"\n")
}

// normalise checks the options and fills defaults.
func normalise(o *Options, d *Deps) error {
	if o.Issue <= 0 {
		return fmt.Errorf("invalid issue number %d", o.Issue)
	}
	if o.StateDir == "" || !filepath.IsAbs(o.StateDir) {
		return fmt.Errorf("state dir %q is not absolute", o.StateDir)
	}
	o.StateDir = filepath.Clean(o.StateDir)
	if o.RepoDir == "" {
		return errors.New("empty repo dir")
	}
	abs, err := filepath.Abs(o.RepoDir)
	if err != nil {
		return err
	}
	o.RepoDir = abs
	if o.Now == nil {
		o.Now = time.Now
	}
	if d.GH == nil || d.Red == nil || d.Push == nil {
		return errors.New("task: GH, Red and Push are required")
	}
	if d.Creds == nil {
		d.Creds = creds.NewResolver(d.Red)
	}
	if d.Creds.Red != d.Red {
		return errors.New("task: Creds must register secrets with Deps.Red")
	}
	if d.Agents == nil {
		d.Agents = agent.Get
	}
	return nil
}

// pickRunner applies the sandbox choice: container unless "host" is asked
// for explicitly, and the runner must match it.
func pickRunner(choice string, given sandbox.Runner, root string) (agent.SandboxKind, sandbox.Runner, error) {
	var kind agent.SandboxKind
	switch choice {
	case "", "container":
		kind = agent.SandboxContainer
	case "host":
		kind = agent.SandboxHost
	default:
		return "", nil, fmt.Errorf("unknown sandbox %q (want container or host)", choice)
	}
	runner := given
	if runner == nil {
		if kind == agent.SandboxHost {
			runner = sandbox.HostRunner{AllowedRoots: []string{root}}
		} else {
			runner = sandbox.NewDockerRunner(root)
		}
	}
	if kind == agent.SandboxContainer && !runner.Isolated() {
		return "", nil, errors.New("container sandbox requested but the runner is not isolated")
	}
	if kind == agent.SandboxHost && runner.Isolated() {
		return "", nil, errors.New("host sandbox requested but the runner is isolated")
	}
	return kind, runner, nil
}

// isWriter reports whether a GitHub permission allows writing.
func isWriter(perm string) bool {
	return perm == "admin" || perm == "maintain" || perm == "write"
}

// writerGate checks the issue author, and the actor when it is someone else.
// Gating the author covers the body too: GitHub lets only the author and
// users with write (triage) access edit an issue body, so a non-writer
// cannot rewrite a writer's issue.
func writerGate(gh github.Client, repo, author, actor string) error {
	if author == "" {
		return errors.New("refusing: the issue has no author")
	}
	users := []string{author}
	if actor != "" && !strings.EqualFold(actor, author) {
		users = append(users, actor)
	}
	for _, u := range users {
		p, err := gh.Permission(repo, u)
		if err != nil {
			return fmt.Errorf("permission of @%s: %w", u, err)
		}
		if !isWriter(p) {
			return fmt.Errorf("refusing: @%s does not have write access", u)
		}
	}
	return nil
}

var (
	acHeadingRE = regexp.MustCompile(`(?i)^##[ \t]+acceptance criteria[ \t]*$`)
	headingRE   = regexp.MustCompile(`^#{1,2}[ \t]`)
	openItemRE  = regexp.MustCompile(`^[ \t]*- \[ \][ \t]+\S`)
	fenceRE     = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
)

// hasAcceptanceCriteria reports whether body has a "## Acceptance criteria"
// heading followed, before the next heading of level 1 or 2, by at least one
// "- [ ]" item. Lines inside fenced code blocks count as neither.
func hasAcceptanceCriteria(body string) bool {
	in := false
	fence := "" // the open fence, or "" outside one
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := fenceRE.FindStringSubmatch(line); m != nil {
			switch {
			case fence == "":
				fence = m[1]
			case m[1][0] == fence[0] && len(m[1]) >= len(fence) && strings.TrimSpace(line[strings.Index(line, m[1])+len(m[1]):]) == "":
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		switch {
		case acHeadingRE.MatchString(line):
			in = true
		case headingRE.MatchString(line):
			in = false
		case in && openItemRE.MatchString(line):
			return true
		}
	}
	return false
}

// wallClock is the run's wall-clock budget; an unset or non-positive value
// falls back to the built-in default.
func wallClock(c *config.Config) time.Duration {
	if d := c.Budgets.WallClock.Duration; d > 0 {
		return d
	}
	return config.Default().Budgets.WallClock.Duration
}

// removeTree removes dir even when an agent left directories without write
// or search permission in it: every directory is made u+rwx first.
// A variable so tests can make it fail.
var removeTree = func(dir string) error {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			if fi, ierr := d.Info(); ierr == nil {
				_ = os.Chmod(p, fi.Mode().Perm()|0o700)
			}
		}
		return nil
	})
	return os.RemoveAll(dir)
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// parseEnvTemplate reads NAME=op://... lines; blank lines and # comments are
// ignored. Errors name the line, never its value.
func parseEnvTemplate(s string) (map[string]string, error) {
	out := map[string]string{}
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case !ok || !envNameRE.MatchString(k):
			return nil, fmt.Errorf("%s line %d: want NAME=op://<vault>/<item>/<field>", envTplPath, i+1)
		case k == "FACTORY_RUN" || k == "HOME" || k == "PATH":
			return nil, fmt.Errorf("%s line %d: %s is reserved", envTplPath, i+1, k)
		case !userconfig.ValidOPFieldRef(v):
			return nil, fmt.Errorf("%s line %d: %s must be an op://<vault>/<item>/<field> reference; plain values are not allowed", envTplPath, i+1, k)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%s line %d: %s is set twice", envTplPath, i+1, k)
		}
		out[k] = v
	}
	return out, nil
}

// readConfined reads name inside dir without following symlinks out of it;
// a missing file is empty.
func readConfined(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	b, err := root.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return b, nil
}

// copyPrompts copies the base commit's prompt overrides to
// <dst>/.factory/prompts, so later phases never read agent-edited prompts.
func copyPrompts(wt, dst string) error {
	target := filepath.Join(dst, filepath.FromSlash(promptsDir))
	if err := mkdirPrivate(target); err != nil {
		return fmt.Errorf("prompts copy: %w", err)
	}
	for _, mode := range []agent.Mode{agent.ModePlan, agent.ModeImplement} {
		name := promptsDir + "/" + string(mode) + ".md"
		b, err := readConfined(wt, name)
		if err != nil {
			return err
		}
		if b == nil {
			continue
		}
		f, err := createPrivate(filepath.Join(target, string(mode)+".md"))
		if err != nil {
			return err
		}
		_, werr := f.Write(b)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return fmt.Errorf("prompts copy: %w", werr)
		}
	}
	return nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// branchExists reports whether branch exists locally or as origin's
// remote-tracking ref.
func branchExists(ctx context.Context, repoDir, branch string) (bool, error) {
	if _, err := git(ctx, repoDir, "rev-parse", "--git-dir"); err != nil {
		return false, fmt.Errorf("repo dir %s: %w", repoDir, err)
	}
	for _, ref := range []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch} {
		cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "show-ref", "--verify", "--quiet", ref)
		err := cmd.Run()
		if err == nil {
			return true, nil
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return false, fmt.Errorf("git show-ref: %w", err)
		}
	}
	return false, nil
}

func validBranchName(ctx context.Context, repoDir, name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid branch name %q", name)
	}
	if _, err := git(ctx, repoDir, "check-ref-format", "--branch", name); err != nil {
		return fmt.Errorf("invalid branch name %q", name)
	}
	return nil
}

// newRunID returns <UTC yyyymmddThhmmssZ>-<issue>-<6 hex>.
func newRunID(now time.Time, issue int) (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("run id: %w", err)
	}
	return now.UTC().Format("20060102T150405Z") + "-" + strconv.Itoa(issue) + "-" + hex.EncodeToString(b), nil
}

var containerBadRE = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

// containerName returns factory-<runid>-<phase>, sanitised to Docker's name
// rule. Each phase gets its own name so a slow --rm cannot collide.
func containerName(runID, phase string) string {
	return containerBadRE.ReplaceAllString("factory-"+runID+"-"+phase, "-")
}

func mkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func createPrivate(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// lineTail keeps the last n lines written to it.
type lineTail struct {
	n     int
	lines []string
	part  []byte
}

const maxPartial = 64 << 10

func (t *lineTail) Write(p []byte) (int, error) {
	t.part = append(t.part, p...)
	for {
		i := bytes.IndexByte(t.part, '\n')
		if i < 0 {
			break
		}
		t.lines = append(t.lines, string(t.part[:i]))
		t.part = t.part[i+1:]
		if len(t.lines) > t.n {
			t.lines = t.lines[len(t.lines)-t.n:]
		}
	}
	if len(t.part) > maxPartial {
		t.part = t.part[len(t.part)-maxPartial:]
	}
	t.part = append([]byte(nil), t.part...)
	return len(p), nil
}

func (t *lineTail) String() string {
	lines := t.lines
	if len(t.part) > 0 {
		lines = append(slices.Clone(lines), string(t.part))
		if len(lines) > t.n {
			lines = lines[len(lines)-t.n:]
		}
	}
	return strings.Join(lines, "\n")
}

// display quotes text containing control or format characters so crafted
// file names cannot forge lines.
func display(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(s)
	}
	return s
}

// code renders s as a Markdown code span that s cannot break out of.
func code(s string) string {
	s = display(s)
	fence := strings.Repeat("`", longestRun(s, '`')+1)
	return fence + " " + s + " " + fence
}

func longestRun(s string, c rune) int {
	best, cur := 0, 0
	for _, r := range s {
		if r == c {
			cur++
			best = max(best, cur)
		} else {
			cur = 0
		}
	}
	return best
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// prBody renders the draft PR description. summary must already be redacted;
// the caller redacts the whole body again.
//
// red is applied to every element before display() quotes it, since quoting
// can turn a secret into a form the redactor does not know.
func prBody(issue int, planPath string, phases []PhaseRecord, rep frame.Report, frameErr error, summary, runID string, red func(string) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Closes #%d\n\n", issue)
	fmt.Fprintf(&b, "Draft opened by `factory task`. Plan: %s\n\n", code(red(planPath)))

	b.WriteString("## Run record\n\n| Phase | Agent | Duration | Cost | Turns |\n|---|---|---|---|---|\n")
	for _, p := range phases {
		ag, cost, turns := p.Agent, "-", "-"
		if ag == "" {
			ag = "-"
		}
		if p.CostUSD > 0 {
			cost = fmt.Sprintf("$%.2f", p.CostUSD)
		}
		if p.Turns > 0 {
			turns = strconv.Itoa(p.Turns)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", p.Name, ag, p.Duration.Round(time.Second), cost, turns)
	}

	b.WriteString("\n## Frame tripwire\n\n")
	switch {
	case frameErr != nil:
		fmt.Fprintf(&b, "**The frame check could not run:** %s\n\n", code(red(frameErr.Error())))
	case len(rep.FrameChanges) == 0 && len(rep.Violations) == 0:
		b.WriteString("No frame changes and no violations.\n\n")
	}
	if len(rep.FrameChanges) > 0 {
		b.WriteString("**Frame changes** (need an owner signature, `factory frame ratify`):\n\n")
		for _, p := range rep.FrameChanges {
			fmt.Fprintf(&b, "- %s\n", code(red(p)))
		}
		b.WriteString("\n")
	}
	if len(rep.Violations) > 0 {
		b.WriteString("**Violations:**\n\n")
		for _, v := range rep.Violations {
			loc := v.Path
			if v.Line > 0 {
				loc += ":" + strconv.Itoa(v.Line)
			}
			fmt.Fprintf(&b, "- %s %s: %s\n", code(red(loc)), code(red(v.Rule)), code(red(v.Message)))
		}
		b.WriteString("\n")
	}

	if s := strings.TrimSpace(summary); s != "" {
		s = truncate(s, maxSummary)
		fence := strings.Repeat("`", max(3, longestRun(s, '`')+1))
		fmt.Fprintf(&b, "## Agent summary\n\n%stext\n%s\n%s\n\n", fence, s, fence)
	}
	fmt.Fprintf(&b, "Run id: `%s`\n", runID)
	return b.String()
}
