// Package doctor checks that the local machine and repo are ready for the
// factory and says how to fix each problem. It never installs anything.
package doctor

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/erifsx/software-factory/internal/agent"
	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/ratify"
	"github.com/erifsx/software-factory/internal/sandbox"
	"github.com/erifsx/software-factory/internal/userconfig"
)

// Status is the outcome of one check.
type Status int

const (
	OK Status = iota
	Warn
	Fail
)

// Result is one check's outcome. Fix is shown for Warn and Fail.
type Result struct {
	Name   string
	Status Status
	Detail string
	Fix    string
}

// Env is everything doctor touches outside the repo files, so tests can fake it.
type Env struct {
	LookPath func(string) (string, error)
	// Run executes a command and returns its combined stdout and stderr.
	Run  func(name string, args ...string) (string, error)
	Stat func(string) (os.FileInfo, error)
	// Repo is "owner/name" ("" if unknown); Branch is its base branch ("" means
	// ask GH for the default branch). GH is nil when no client could be made.
	Repo, Branch string
	GH           github.Client
	// Host is the resolved GitHub instance; HostErr is set if resolving failed.
	Host    ghhost.Host
	HostErr error
	// Root is the repo top-level ("" when not in a git repo). ConfigErr is the
	// error from loading .factory/config.yaml, if any.
	Root      string
	ConfigErr error
	// User is the per-person config (~/.config/factory/factory.yaml); UserErr
	// is the error loading it. Getenv reads the environment (nil: os.Getenv).
	User    *userconfig.Config
	UserErr error
	Getenv  func(string) string
}

const notInRepoFix = "run inside a factory-enabled git repo"

var agentHints = map[string]string{
	"claude":   "npm install -g @anthropic-ai/claude-code",
	"codex":    "npm install -g @openai/codex",
	"bob":      "see https://bob.ibm.com/docs/shell/getting-started/install-and-setup",
	"opencode": "brew install sst/tap/opencode",
}

var sshVersionRE = regexp.MustCompile(`OpenSSH_(\d+)\.(\d+)`)

var gitVersionRE = regexp.MustCompile(`git version (\d+)\.(\d+)(?:\.(\d+))?`)

// minGit is the oldest git factory task supports (2.45.1 fixes the clone
// and hook CVEs of 2024-05).
var minGit = [3]int{2, 45, 1}

func gitVersionCheck(env Env) Result {
	const name = "git version"
	const fix = "brew install git (or brew upgrade git), then put it first on PATH"
	out, _ := env.Run("git", "--version")
	m := gitVersionRE.FindStringSubmatch(out)
	if m == nil {
		return Result{name, Fail, "could not read the version from `git --version`", fix}
	}
	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	s := fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
	if slices.Compare(v[:], minGit[:]) < 0 {
		return Result{name, Fail, "git " + s + " is older than 2.45.1", fix}
	}
	return Result{name, OK, "git " + s, ""}
}

// Failed reports whether any result is a Fail.
func Failed(rs []Result) bool {
	return slices.ContainsFunc(rs, func(r Result) bool { return r.Status == Fail })
}

// Print writes one line per result, plus an indented fix line for Warn/Fail.
func Print(w io.Writer, rs []Result) {
	for _, r := range rs {
		mark := map[Status]string{OK: "✓", Warn: "!", Fail: "✗"}[r.Status]
		fmt.Fprintf(w, "%s %s — %s\n", mark, r.Name, r.Detail)
		if r.Status != OK && r.Fix != "" {
			fmt.Fprintf(w, "  fix: %s\n", r.Fix)
		}
	}
}

// Run executes every check in order. cfg may be nil when the config failed to
// load (then all four agents are checked).
func Run(env Env, cfg *config.Config) []Result {
	var rs []Result
	add := func(name string, s Status, detail, fix string) {
		rs = append(rs, Result{name, s, detail, fix})
	}
	tool := func(name string, missing Status, fix string) bool {
		if _, err := env.LookPath(name); err != nil {
			add(name, missing, "not found on PATH", fix)
			return false
		}
		add(name, OK, "found", "")
		return true
	}

	if tool("git", Fail, "brew install git") {
		rs = append(rs, gitVersionCheck(env))
	}
	tool("gh", Fail, "brew install gh")
	if tool("op", Fail, "brew install 1password-cli") {
		if _, err := env.Run("op", "whoami"); err != nil {
			add("op signed in", Warn, "not signed in", "op signin")
		} else {
			add("op signed in", OK, "signed in", "")
		}
	}

	if _, err := env.LookPath("docker"); err != nil {
		add("docker", Fail, "not found on PATH", "install Rancher Desktop and start it")
	} else if _, err := env.Run("docker", "info"); err != nil {
		add("docker", Fail, "daemon not reachable", "start Rancher Desktop")
	} else {
		add("docker", OK, "daemon reachable", "")
		if _, err := env.Run("docker", "image", "inspect", sandbox.ImageTag); err != nil {
			add("docker image", Warn, sandbox.ImageTag+" (factory "+sandbox.FactoryVersion+") not built", "factory doctor --build-images")
		} else {
			add("docker image", OK, sandbox.ImageTag+" (factory "+sandbox.FactoryVersion+") present", "")
		}
	}

	rs = append(rs, sshCheck(env))

	agents := slices.Clone(config.KnownAgents)
	if cfg != nil {
		agents = cfg.Agents.Enabled
	}
	for _, a := range agents {
		if tool(a, Warn, agentHints[a]) {
			rs = append(rs, adapterCheck(env, a))
		}
		rs = append(rs, credentialsCheck(env, a))
	}

	signers, haveSigners := countSigners(env)

	if sock := ratify.OnePasswordSocket(); sock != "" && exists(env, sock) {
		add("1password agent", OK, `socket found; the agent reuses approvals unless 1Password is set to "Ask approval for each new: request"`, "")
	} else {
		add("1password agent", Warn, `socket not found; if enabled, the agent reuses approvals unless 1Password is set to "Ask approval for each new: request"`,
			"1Password → Settings → Developer → Use the SSH agent; set 'Ask approval for each new application' to every use")
	}
	if _, err := env.LookPath("op"); err != nil {
		add("op signer", Warn, "op not found on PATH", "brew install 1password-cli")
	} else {
		add("op signer", OK, "prefer --signer op:op://<vault>/<item>: 1Password asks on every signature", "")
	}
	if sock := ratify.SecretiveSocket(); sock != "" && exists(env, sock) {
		add("secretive agent", OK, "socket found", "")
	} else if haveSigners && signers >= 1 {
		add("secretive agent", OK, "not used", "")
	} else {
		add("secretive agent", Warn, "socket not found", "brew install secretive")
	}

	rs = append(rs, signingCheck(env))
	rs = append(rs, configChecks(env, cfg)...)
	rs = append(rs, signersCheck(env, signers, haveSigners))
	rs = append(rs, hostCheck(env))
	rs = append(rs, enforcement(env))
	return rs
}

// adapterCheck reports the flag set the agent adapter uses. For bob it asks
// `bob --help` which form the installed CLI has; bob is not in the agent
// image, so factory task cannot use it yet.
func adapterCheck(env Env, name string) Result {
	rname := "adapter " + name
	if name == "bob" {
		help, _ := env.Run("bob", "--help")
		form := "v2"
		if agent.DetectBob(help).V1 {
			form = "v1"
		}
		return Result{rname, Warn, "detected " + form + " on host; not available for factory task (not in image)", ""}
	}
	ag, err := agent.Get(name)
	if err != nil {
		return Result{rname, Warn, err.Error(), ""}
	}
	const marker = "\x00prompt\x00"
	argv := ag.Command(agent.Request{Prompt: marker, Sandbox: agent.SandboxContainer, MaxTurns: 1, MaxCostUSD: 1, Model: "m"})
	var parts []string
	for _, a := range argv {
		if a != marker {
			parts = append(parts, a)
		}
	}
	return Result{rname, OK, strings.Join(parts, " ") + " <prompt>", ""}
}

// credentialsCheck warns when the user config has no env for an agent, since
// the agent then cannot authenticate inside the sandbox.
func credentialsCheck(env Env, name string) Result {
	rname := "agent credentials " + name
	if env.UserErr != nil {
		return Result{rname, Warn, "user config unreadable: " + env.UserErr.Error(), "fix ~/.config/factory/factory.yaml"}
	}
	if env.User != nil && len(env.User.Agents[name].Env) > 0 {
		return Result{rname, OK, "agents." + name + ".env set (op:// references)", ""}
	}
	return Result{rname, Warn, "no agents." + name + ".env in the user config",
		"set agents." + name + ".env in ~/.config/factory/factory.yaml to op://<vault>/<item>/<field> references"}
}

// signingCheck reports the user config's default signer and where a bare
// --signer op would find its 1Password item reference.
func signingCheck(env Env) Result {
	const name = "signing config"
	const fix = "set signing.op_key_ref: op://<vault>/<item> in ~/.config/factory/factory.yaml (or export FACTORY_OP_KEY_REF)"
	if env.UserErr != nil {
		return Result{name, Fail, env.UserErr.Error(), "fix ~/.config/factory/factory.yaml (or the file named by $FACTORY_CONFIG)"}
	}
	user := env.User
	if user == nil {
		user = &userconfig.Config{}
	}
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	signer := "signer not set (each command uses its default)"
	isOP := user.Signing.Signer == "op"
	if s := user.Signing.Signer; s != "" {
		signer = "signer " + s
	}
	if user.Signing.Signer == "1password" {
		return Result{name, Warn, signer + ": agent signer may reuse cached approvals; prefer op",
			"set signing.signer: op and signing.op_key_ref: op://<vault>/<item> in ~/.config/factory/factory.yaml"}
	}
	ref, src, err := userconfig.ResolveOPRef("op", user, getenv)
	switch {
	case src == userconfig.SourceMissing && isOP:
		return Result{name, Warn, signer + "; op_key_ref missing", fix}
	case src == userconfig.SourceMissing:
		return Result{name, OK, signer + "; op_key_ref missing (needed only for --signer op)", ""}
	case err != nil && isOP:
		return Result{name, Fail, signer + "; " + err.Error(), fix}
	case err != nil:
		return Result{name, Warn, signer + "; " + err.Error(), fix}
	}
	return Result{name, OK, fmt.Sprintf("%s; op_key_ref %s (from %s)", signer, ref, src), ""}
}

// ghesNote warns that Actions on GitHub Enterprise Server only has the actions
// the instance provides.
const ghesNote = "GitHub Enterprise Server: ensure actions/checkout and actions/setup-go are available on this instance"

func hostCheck(env Env) Result {
	const name = "github host"
	switch h := env.Host; {
	case env.HostErr != nil:
		return Result{name, Fail, env.HostErr.Error(), "pass --host <host>, or fix $GH_HOST / $GITHUB_SERVER_URL"}
	case h.Web == "":
		return Result{name, Warn, "unknown", "pass --host <host>"}
	case h.IsServer():
		return Result{name, Warn, fmt.Sprintf("%s (API %s); %s", h.Web, h.APIBase, ghesNote), ""}
	default:
		return Result{name, OK, fmt.Sprintf("%s (API %s)", h.Web, h.APIBase), ""}
	}
}

func exists(env Env, path string) bool {
	_, err := env.Stat(path)
	return err == nil
}

func sshCheck(env Env) Result {
	const name = "openssh"
	out, _ := env.Run("ssh", "-V")
	m := sshVersionRE.FindStringSubmatch(out)
	if m == nil {
		return Result{name, Warn, "could not read the OpenSSH version from `ssh -V`", "install OpenSSH 8.2 or newer (brew install openssh)"}
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	v := m[1] + "." + m[2]
	if maj < 8 || (maj == 8 && min < 2) {
		return Result{name, Fail, "OpenSSH " + v + " lacks ssh-keygen -Y; need 8.2 or newer", "brew install openssh"}
	}
	return Result{name, OK, "OpenSSH " + v, ""}
}

func configChecks(env Env, cfg *config.Config) []Result {
	if env.Root == "" {
		return []Result{
			{"config", Fail, "not in a git repo", notInRepoFix},
			{"frame", Fail, "not in a git repo", notInRepoFix},
		}
	}
	var rs []Result
	switch err := env.ConfigErr; {
	case err != nil:
		rs = append(rs, Result{"config", Fail, err.Error(), `fix .factory/config.yaml, or run "factory init"`})
	case cfg == nil:
		rs = append(rs, Result{"config", Fail, "no configuration loaded", `run "factory init"`})
	default:
		if err := cfg.Validate(); err != nil {
			rs = append(rs, Result{"config", Fail, err.Error(), "fix .factory/config.yaml"})
		} else {
			rs = append(rs, Result{"config", OK, ".factory/config.yaml is valid", ""})
		}
	}
	data, err := os.ReadFile(filepath.Join(env.Root, filepath.FromSlash(frame.CodeownersPath)))
	if err != nil {
		return append(rs, Result{"frame", Fail, "cannot read .github/CODEOWNERS: " + err.Error(), `run "factory init"`})
	}
	f, err := frame.ParseFrame(data)
	if err != nil {
		return append(rs, Result{"frame", Fail, err.Error(), `run "factory init"`})
	}
	if miss := f.MissingRequired(); len(miss) > 0 {
		return append(rs, Result{"frame", Fail, "missing required frame entries: " + strings.Join(miss, ", "), `run "factory init" to merge the frame block`})
	}
	return append(rs, Result{"frame", OK, "CODEOWNERS frame has every required entry", ""})
}

// countSigners counts the keys in .factory/allowed_signers; ok is false when
// the file cannot be read.
func countSigners(env Env) (n int, ok bool) {
	if env.Root == "" {
		return 0, false
	}
	fh, err := os.Open(filepath.Join(env.Root, ".factory", "allowed_signers"))
	if err != nil {
		return 0, false
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			n++
		}
	}
	return n, true
}

func signersCheck(env Env, n int, ok bool) Result {
	const name = "allowed_signers"
	switch {
	case env.Root == "":
		return Result{name, Fail, "not in a git repo", notInRepoFix}
	case !ok || n == 0:
		return Result{name, Fail, "no signer keys in .factory/allowed_signers", "run factory init --bootstrap"}
	case n == 1:
		return Result{name, Warn, "only 1 signer key; enroll both 1Password and Mac keys", "factory keys add (enroll both 1Password and Mac keys)"}
	}
	return Result{name, OK, fmt.Sprintf("%d signer keys", n), ""}
}

// checkName is the check run that enforces the frame.
const checkName = "factory/frame"

func enforcement(env Env) Result {
	const name = "enforcement"
	skipped := Result{name, Warn, "skipped: no GitHub access", ""}
	if env.GH == nil || env.Repo == "" {
		return skipped
	}
	couldNot := func(err error) Result {
		return Result{name, Warn, "could not determine enforcement mode: " + err.Error(), ""}
	}
	branch := env.Branch
	if branch == "" {
		var err error
		if branch, err = env.GH.DefaultBranch(env.Repo); err != nil {
			return couldNot(err)
		}
	}
	const advisory = "advisory mode: factory/frame is not a required check here; you are the enforcer"
	checks, err := env.GH.RequiredChecks(env.Repo, branch)
	switch {
	case errors.Is(err, github.ErrProtectionUnknown):
		return Result{name, Warn, advisory + " (protection not readable or not available on this plan)", ""}
	case err != nil:
		return couldNot(err)
	case !slices.Contains(checks, checkName):
		return Result{name, Warn, advisory, ""}
	}
	return Result{name, OK, "enforced", ""}
}
