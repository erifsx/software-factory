// Package task runs one GitHub issue through the factory: writer gate,
// worktree, plan and implement phases by a coding agent in a sandbox, verify,
// frame tripwire, host-side push and a draft pull request. Every string that
// leaves the run (logs, run.json, errors, the PR) passes through the redactor.
package task

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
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
	// user's GitHub credentials (`git push -u origin <branch>`). It must
	// stop when ctx is cancelled.
	Push func(ctx context.Context, repoDir, branch string) error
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

// BobUnavailable is the refusal for bob, which the agent image lacks.
const BobUnavailable = "bob is not available in the factory-agent image yet; choose claude, codex or opencode"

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
	o          Options
	d          Deps
	out        *Outcome
	iss        github.Issue
	runDir     string
	scratch    string
	branch     string
	base       string
	kind       agent.SandboxKind
	runner     sandbox.Runner
	log        *os.File
	rec        *record
	quarantine string // bare repo in the run dir that stages imports; "" until made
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
	// Settings come from the base commit (origin/<base>, just fetched), read
	// once, before any agent runs. The agent and its credential settings are
	// checked before the clone exists.
	cfg, err := baseConfig(ctx, o.RepoDir, r.base)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf(".factory/config.yaml: %w", err)
	}
	if strings.TrimSpace(cfg.Verify.Command) == "" {
		return errors.New(".factory/config.yaml: verify.command is empty")
	}
	name := o.Agent
	if name == "" {
		name = cfg.Agents.Implementer.Default
	}
	r.rec.Agent = name
	if name == "bob" {
		return errors.New(BobUnavailable)
	}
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

	// A standalone clone (no linked worktree), so the container sees a
	// self-contained repo; it starts at the freshly fetched origin/<base>.
	if err := worktree.Create(o.RepoDir, wt, r.branch, r.base); err != nil {
		return err
	}
	r.out.Worktree = wt

	envTpl, err := readConfined(wt, envTplPath)
	if err != nil {
		return err
	}
	promptsBase := filepath.Join(r.runDir, "prompts-base")
	if err := copyPrompts(wt, promptsBase); err != nil {
		return err
	}

	// Credentials are resolved only now, after the writer gate and the
	// checks above.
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
	// The turn and cost caps are per run: implement gets what plan left.
	turns, cost := cfg.Budgets.MaxTurns, cfg.Budgets.MaxCostUSD
	for _, mode := range []agent.Mode{agent.ModePlan, agent.ModeImplement} {
		prompt, err := agent.Prompt(mode, promptsBase, data)
		if err != nil {
			return err
		}
		res, err := r.agentPhase(runCtx, ag, agent.Request{
			Mode: mode, Prompt: prompt, Worktree: wt, Scratch: r.scratch, Env: agentEnv,
			Model: ac.Model, MaxTurns: turns, MaxCostUSD: cost,
			Timeout: remaining(), Image: image, Name: containerName(r.out.RunID, string(mode)), Sandbox: r.kind,
		})
		if res.Blocked != "" {
			r.out.Blocked = strings.TrimSpace(StripControl(d.Red.String(res.Blocked)))
			r.logf("%s phase blocked; worktree kept at %s", mode, wt)
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s phase: %w", mode, err)
		}
		if res.IsError || res.ExitCode != 0 {
			return fmt.Errorf("%s phase: agent %s failed (exit %d, subtype %q): %s",
				mode, name, res.ExitCode, StripControl(res.Subtype), truncate(StripControl(d.Red.String(res.Summary)), 500))
		}
		summary = res.Summary
		if mode == agent.ModePlan {
			var err error
			if turns, cost, err = leftover(cfg.Budgets, res); err != nil {
				return err
			}
		}
	}

	// Record the branch tip the agents produced, read through a fetch into
	// RepoDir (never by running git in the clone).
	defer r.dropQuarantine()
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
	baseSHA, err := revParse(ctx, gitIn(o.RepoDir), "origin/"+r.base)
	if err != nil {
		return err
	}
	// Count in the quarantine, so a run without commits leaves no ref.
	n, err := r.qgit(ctx, "rev-list", "--count", tipSHA, "^"+baseSHA)
	if err != nil {
		return fmt.Errorf("count commits: %w", err)
	}
	if strings.TrimSpace(n) == "0" {
		return fmt.Errorf("no commits on %s beyond origin/%s; nothing to push", r.branch, r.base)
	}
	// Scan every new object in the quarantine; only a clean tip enters RepoDir.
	if err := r.scanSecrets(ctx, tipSHA, baseSHA); err != nil {
		r.dropQuarantine()
		return err
	}
	if err := r.importBranch(ctx, tipSHA); err != nil {
		return err
	}
	rep, ferr := frame.Check(o.RepoDir, gitdiff.Range, "origin/"+r.base+"..."+r.branch)
	r.rec.FrameChanges, r.rec.Violations = rep.FrameChanges, rep.Violations
	if ferr != nil {
		// Without a frame report the PR could hide frame changes: refuse,
		// and drop the imported branch (the clone is kept).
		r.rec.FrameError = ferr.Error()
		r.dropImported()
		return fmt.Errorf("frame check failed: %v", ferr)
	}
	for _, p := range rep.FrameChanges {
		r.warn("frame change: " + display(d.Red.String(p)))
	}
	for _, v := range rep.Violations {
		r.warn(fmt.Sprintf("frame violation: %s:%d %s: %s", display(d.Red.String(v.Path)), v.Line, d.Red.String(v.Rule), display(d.Red.String(v.Message))))
	}

	// 9. Push from the host, then a draft PR.
	if err := d.Push(ctx, o.RepoDir, r.branch); err != nil {
		return fmt.Errorf("push %s: %w", r.branch, err)
	}
	body := prBody(o.Issue, planPath, r.out.Phases, rep, nil, d.Red.String(summary), r.out.RunID, d.Red.String)
	pr, err := d.GH.CreatePR(o.Repo, r.branch, r.base, d.Red.String(r.iss.Title), d.Red.String(body), true)
	if err != nil {
		return fmt.Errorf("create PR (branch %s is pushed): %w", r.branch, err)
	}
	r.out.PR = pr
	r.logf("opened draft PR #%d; worktree kept at %s", pr, wt)
	return nil
}

// leftover returns the turn and cost caps left after the plan phase used
// res.Turns and res.CostUSD (each only when reported). A zero cap stays
// unlimited; a used-up cap is an error.
func leftover(b config.Budgets, res agent.Result) (int, float64, error) {
	turns, cost := b.MaxTurns, b.MaxCostUSD
	if turns > 0 && res.Turns > 0 {
		if turns -= res.Turns; turns <= 0 {
			return 0, 0, fmt.Errorf("budget: the plan phase used %d of the run's %d turns; none left to implement", res.Turns, b.MaxTurns)
		}
	}
	if cost > 0 && res.CostUSD > 0 {
		if cost -= res.CostUSD; cost <= 0 {
			return 0, 0, fmt.Errorf("budget: the plan phase used $%.2f of the run's $%.2f; none left to implement", res.CostUSD, b.MaxCostUSD)
		}
		cost = math.Round(cost*1e6) / 1e6
	}
	return turns, cost, nil
}

// baseConfig reads .factory/config.yaml from origin/<base> in repoDir.
func baseConfig(ctx context.Context, repoDir, base string) (*config.Config, error) {
	rev := "refs/remotes/origin/" + base + ":.factory/config.yaml"
	if _, err := git(ctx, repoDir, "cat-file", "-e", rev); err != nil {
		return nil, fmt.Errorf(`.factory/config.yaml not found on origin/%s; run "factory init"`, base)
	}
	data, err := git(ctx, repoDir, "cat-file", "blob", rev)
	if err != nil {
		return nil, fmt.Errorf("read .factory/config.yaml from origin/%s: %w", base, err)
	}
	return config.Parse([]byte(data))
}

func (r *run) importRef(name string) string { return "refs/factory/" + name }

// checkClone refuses a clone whose .git is not a real directory, that
// borrows objects through alternates or shares a common dir (commondir), or
// whose objects or refs are symlinks.
func checkClone(clone string) error {
	fi, err := os.Lstat(filepath.Join(clone, ".git"))
	if err != nil || !fi.IsDir() {
		return errors.New("import: the task clone's .git is not a directory; refusing to import")
	}
	if _, err := os.Lstat(filepath.Join(clone, ".git", "commondir")); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("import: the task clone has .git/commondir; refusing to import")
	}
	for _, d := range []string{"objects", "refs"} {
		if fi, err := os.Lstat(filepath.Join(clone, ".git", d)); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("import: the task clone's .git/%s is a symlink; refusing to import", d)
		}
	}
	for _, alt := range []string{"objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(clone, ".git", filepath.FromSlash(alt))); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("import: the task clone has .git/%s; refusing to import", alt)
		}
	}
	return nil
}

// importFetch is the git config and fetch prefix for every import fetch:
// hooks and fsmonitor off, object checking on, no tags or submodules.
func importFetch(src string, refspecs ...string) []string {
	return append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "protocol.file.allow=always", "-c", "transfer.fsckObjects=true",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--", "file://" + src}, refspecs...)
}

// ensureQuarantine creates <rundir>/import.git, a bare repo that borrows
// RepoDir's objects through alternates. The agent's objects are fetched
// there, never straight into RepoDir, so refused content is discarded by
// deleting the quarantine (git prune cannot drop the packs a checked
// fetch writes).
func (r *run) ensureQuarantine(ctx context.Context) (string, error) {
	if r.quarantine != "" {
		return r.quarantine, nil
	}
	q := filepath.Join(r.runDir, "import.git")
	if _, err := gitRun(ctx, nil, "init", "--quiet", "--bare", "--", q); err != nil {
		return "", fmt.Errorf("import quarantine: %w", err)
	}
	r.quarantine = q
	if err := os.Chmod(q, 0o700); err != nil {
		return "", fmt.Errorf("import quarantine: %w", err)
	}
	common, err := git(ctx, r.o.RepoDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("import quarantine: %w", err)
	}
	alt := filepath.Join(q, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(filepath.Join(strings.TrimSpace(common), "objects")+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("import quarantine: %w", err)
	}
	if _, err := r.qgit(ctx, "config", "core.hooksPath", "/dev/null"); err != nil {
		return "", fmt.Errorf("import quarantine: %w", err)
	}
	return q, nil
}

// dropQuarantine deletes the quarantine repo and everything fetched into it.
func (r *run) dropQuarantine() {
	if r.quarantine == "" {
		return
	}
	if err := removeTree(r.quarantine); err != nil {
		r.warn(fmt.Sprintf("import quarantine %s was not removed: %v", r.quarantine, err))
		return
	}
	r.logf("removed the import quarantine %s", r.quarantine)
	r.quarantine = ""
}

// snapshot fetches the clone's branch (and, with checkHead, its HEAD) into
// the quarantine and returns the branch tip. With checkHead the clone's HEAD
// must be the branch tip. Git never runs with the clone as its repository;
// the clone is only a fetch source.
func (r *run) snapshot(ctx context.Context, clone, label string, checkHead bool) (string, error) {
	if err := checkClone(clone); err != nil {
		return "", err
	}
	q, err := r.ensureQuarantine(ctx)
	if err != nil {
		return "", err
	}
	tmp := r.importRef(label)
	refspecs := []string{"+refs/heads/" + r.branch + ":" + tmp}
	if checkHead {
		refspecs = append(refspecs, "+HEAD:"+r.importRef(label+"-head"))
	}
	if _, err := r.qgit(ctx, importFetch(clone, refspecs...)...); err != nil {
		return "", fmt.Errorf("import %s from the task clone: %w", r.branch, err)
	}
	tip, err := revParse(ctx, gitAt(q), tmp)
	if err != nil {
		return "", err
	}
	if checkHead {
		head, err := revParse(ctx, gitAt(q), r.importRef(label+"-head"))
		if err != nil {
			return "", err
		}
		if head != tip {
			return "", fmt.Errorf("import: the clone's HEAD (%s) is not the tip of %s (%s); the agent left HEAD elsewhere", head, r.branch, tip)
		}
	}
	return tip, nil
}

// revParse resolves ref to a commit in the repo that loc selects
// (gitIn(dir) or gitAt(gitDir)).
func revParse(ctx context.Context, loc []string, ref string) (string, error) {
	out, err := gitRun(ctx, loc, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("import: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// importBranch fetches the scanned sha from the quarantine into RepoDir's
// refs/heads/<branch>, which must not exist yet.
func (r *run) importBranch(ctx context.Context, sha string) error {
	if exists, err := branchExists(ctx, r.o.RepoDir, r.branch); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("import: branch %s already exists in %s; refusing to overwrite it", r.branch, r.o.RepoDir)
	}
	accepted := r.importRef("accepted")
	if _, err := r.qgit(ctx, "update-ref", accepted, sha); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	branchRef := "refs/heads/" + r.branch
	if _, err := git(ctx, r.o.RepoDir, importFetch(r.quarantine, accepted+":"+branchRef)...); err != nil {
		return fmt.Errorf("import %s: %w", r.branch, err)
	}
	if got, err := revParse(ctx, gitIn(r.o.RepoDir), branchRef); err != nil || got != sha {
		r.dropImported()
		return fmt.Errorf("import: %s is not at the scanned commit %s", r.branch, sha)
	}
	r.logf("imported %s at %s from the task clone", r.branch, sha)
	return nil
}

// dropImported deletes the imported branch from RepoDir.
func (r *run) dropImported() {
	if _, err := git(context.Background(), r.o.RepoDir, "update-ref", "-d", "refs/heads/"+r.branch); err != nil {
		r.warn(fmt.Sprintf("imported branch %s was not deleted: %v", r.branch, err))
	}
}

// scanSecrets refuses a branch in which any new object holds a registered
// secret value: every blob's full content, every commit's raw text
// (message and identities), every tree's entry names and every path
// rev-list prints, for all objects in origin/<base>..tip, read from the
// quarantine. A secret
// committed and later deleted or renamed away is still caught. Objects are
// read with cat-file --batch (no filters, textconv or external drivers).
func (r *run) scanSecrets(ctx context.Context, tip, base string) error {
	refused := errors.New("a registered secret appears in the branch; refusing to push")
	list, err := r.qgit(ctx, "rev-list", "--objects", tip, "^"+base)
	if err != nil {
		return fmt.Errorf("secret scan: %w", err)
	}
	var shas bytes.Buffer
	n := 0
	for _, line := range strings.Split(list, "\n") {
		if line == "" {
			continue
		}
		sha, path, _ := strings.Cut(line, " ")
		if r.d.Red.Contains(path) {
			return refused
		}
		shas.WriteString(sha + "\n")
		n++
	}
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+r.quarantine, "cat-file", "--batch")
	cmd.Stdin = &shas
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("secret scan: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("secret scan: %w", err)
	}
	hit, scanErr := scanBatch(bufio.NewReader(stdout), n, r.d.Red.Contains)
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	switch {
	case hit:
		return refused
	case scanErr != nil:
		return fmt.Errorf("secret scan: %w", scanErr)
	case waitErr != nil:
		return fmt.Errorf("secret scan: git cat-file: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// maxScanObject is the largest object scanSecrets reads (100 MiB); a larger
// one refuses the push.
const maxScanObject = 100 << 20

// scanBatch reads n objects of `git cat-file --batch` output and reports
// whether contains matched any object's content.
func scanBatch(br *bufio.Reader, n int, contains func(string) bool) (bool, error) {
	for i := 0; i < n; i++ {
		header, err := br.ReadString('\n')
		if err != nil {
			return false, fmt.Errorf("cat-file: %w", err)
		}
		f := strings.Fields(header)
		if len(f) != 3 {
			return false, fmt.Errorf("cat-file: unexpected header %q", strings.TrimSpace(header))
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || size < 0 {
			return false, fmt.Errorf("cat-file: bad size in %q", strings.TrimSpace(header))
		}
		if size > maxScanObject {
			return false, errors.New("object too large to scan; refusing to push")
		}
		body := make([]byte, size+1) // content plus the trailing newline
		if _, err := io.ReadFull(br, body); err != nil {
			return false, fmt.Errorf("cat-file: %w", err)
		}
		if contains(string(body[:size])) {
			return true, nil
		}
	}
	return false, nil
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
		return fmt.Errorf("verify timed out; last %d lines:\n%s", verifyTail, StripControl(tail.String()))
	case res.ExitCode != 0:
		return fmt.Errorf("verify failed (exit %d); last %d lines:\n%s", res.ExitCode, verifyTail, StripControl(tail.String()))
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

// fail redacts err, strips control characters (errors quote git and agent
// output) and, when the worktree exists, says it was kept.
func (r *run) fail(err error) error {
	msg := StripControl(r.d.Red.String(err.Error()))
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
		case userconfig.IsReservedEnv(k):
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
	return gitRun(ctx, gitIn(dir), args...)
}

// gitIn runs git in the work tree or repo at dir; gitAt names a bare
// repo's git dir directly, so no repository discovery happens.
func gitIn(dir string) []string    { return []string{"-C", dir} }
func gitAt(gitDir string) []string { return []string{"--git-dir=" + gitDir} }

// qgit runs git on the import quarantine.
func (r *run) qgit(ctx context.Context, args ...string) (string, error) {
	return gitRun(ctx, gitAt(r.quarantine), args...)
}

// gitRun runs git with the loc arguments (see gitIn and gitAt) before args.
func gitRun(ctx context.Context, loc []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(slices.Clone(loc), args...)...)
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

// StripControl removes control and format characters, and invalid UTF-8
// bytes, from agent-controlled text before it reaches a terminal, so ESC,
// OSC and CSI sequences, carriage returns and bidi overrides cannot rewrite
// the screen. Newlines and tabs are kept. Redact before stripping: a secret
// is matched on its raw bytes.
func StripControl(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == '\n' || r == '\t':
		case r == utf8.RuneError && n == 1, unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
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
