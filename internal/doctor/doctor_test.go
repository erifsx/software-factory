package doctor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/sandbox"
	"github.com/erifsx/software-factory/internal/userconfig"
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

const keyLine = "o ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"

func repoDir(t *testing.T, co string, signers string) string {
	t.Helper()
	d := t.TempDir()
	for p, c := range map[string]string{".github/CODEOWNERS": co, ".factory/allowed_signers": signers} {
		if c == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(d, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func healthy(t *testing.T) (Env, *config.Config) {
	root := repoDir(t, codeowners, "# c\n"+keyLine+keyLine)
	gh := github.NewFake()
	gh.Required["a/b@main"] = []string{"ci", "factory/frame"}
	return Env{
		LookPath: func(n string) (string, error) { return "/bin/" + n, nil },
		Run: func(name string, args ...string) (string, error) {
			if name == "ssh" {
				return "OpenSSH_10.3p1, LibreSSL 3.3.6", nil
			}
			if name == "git" {
				return "git version 2.50.1 (Apple Git-155)\n", nil
			}
			return "ok", nil
		},
		Stat:   func(string) (os.FileInfo, error) { return os.Stat(root) },
		Repo:   "a/b",
		Branch: "main",
		GH:     gh,
		Host:   ghhost.ForHost("github.com"),
		Root:   root,
		User: &userconfig.Config{
			Signing: userconfig.Signing{Signer: "op", OPKeyRef: "op://Work/abc"},
			Agents: map[string]userconfig.AgentConfig{
				"claude":   {Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "op://V/i/f"}},
				"codex":    {Env: map[string]string{"OPENAI_API_KEY": "op://V/i/f"}},
				"opencode": {Env: map[string]string{"ANTHROPIC_API_KEY": "op://V/i/f"}},
				"bob":      {Env: map[string]string{"BOBSHELL_API_KEY": "op://V/i/f"}},
			},
		},
		Getenv: func(string) string { return "" },
	}, config.Default()
}

func find(t *testing.T, rs []Result, name string) Result {
	t.Helper()
	for _, r := range rs {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no check %q in %+v", name, rs)
	return Result{}
}

func TestHealthy(t *testing.T) {
	env, cfg := healthy(t)
	rs := Run(env, cfg)
	for _, r := range rs {
		// bob is enabled by default but cannot run in the image yet.
		if r.Status != OK && r.Name != "adapter bob" {
			t.Errorf("%s: %v %s", r.Name, r.Status, r.Detail)
		}
	}
	if Failed(rs) {
		t.Fatal("Failed on healthy")
	}
}

func TestMissingBinaries(t *testing.T) {
	for _, tc := range []struct {
		name, check string
		want        Status
		fix         string
	}{
		{"git", "git", Fail, "brew install git"},
		{"gh", "gh", Fail, "brew install gh"},
		{"op", "op", Fail, "brew install 1password-cli"},
		{"claude", "claude", Warn, "npm install -g @anthropic-ai/claude-code"},
		{"codex", "codex", Warn, "npm install -g @openai/codex"},
		{"bob", "bob", Warn, "see https://bob.ibm.com/docs/shell/getting-started/install-and-setup"},
		{"opencode", "opencode", Warn, "brew install sst/tap/opencode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, cfg := healthy(t)
			env.LookPath = func(n string) (string, error) {
				if n == tc.name {
					return "", errors.New("not found")
				}
				return "/bin/" + n, nil
			}
			r := find(t, Run(env, cfg), tc.check)
			if r.Status != tc.want || r.Fix != tc.fix {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestDisabledAgentNotChecked(t *testing.T) {
	env, cfg := healthy(t)
	cfg.Agents.Enabled = []string{"claude"}
	for _, r := range Run(env, cfg) {
		if r.Name == "codex" {
			t.Fatal("codex checked though disabled")
		}
	}
}

func TestOpNotSignedIn(t *testing.T) {
	env, cfg := healthy(t)
	env.Run = func(name string, args ...string) (string, error) {
		if name == "op" {
			return "", errors.New("exit 1")
		}
		return "OpenSSH_10.3p1", nil
	}
	r := find(t, Run(env, cfg), "op signed in")
	if r.Status != Warn || r.Fix != "op signin" {
		t.Fatalf("%+v", r)
	}
}

func TestDockerDown(t *testing.T) {
	env, cfg := healthy(t)
	env.Run = func(name string, args ...string) (string, error) {
		if name == "docker" {
			return "", errors.New("exit 1")
		}
		return "OpenSSH_10.3p1", nil
	}
	r := find(t, Run(env, cfg), "docker")
	if r.Status != Fail || !strings.Contains(r.Fix, "start Rancher Desktop") {
		t.Fatalf("%+v", r)
	}
}

func TestOpenSSHVersion(t *testing.T) {
	for out, want := range map[string]Status{
		"OpenSSH_7.9p1, OpenSSL": Fail,
		"OpenSSH_8.1p1":          Fail,
		"OpenSSH_8.2p1":          OK,
		"OpenSSH_10.3p1":         OK,
		"weird":                  Warn,
	} {
		env, cfg := healthy(t)
		env.Run = func(name string, args ...string) (string, error) { return out, nil }
		if r := find(t, Run(env, cfg), "openssh"); r.Status != want {
			t.Errorf("%q: %+v", out, r)
		}
	}
}

func TestSockets(t *testing.T) {
	env, cfg := healthy(t)
	env.Stat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	rs := Run(env, cfg)
	if r := find(t, rs, "1password agent"); r.Status != Warn || !strings.Contains(r.Fix, "every use") {
		t.Fatalf("%+v", r)
	}
	if r := find(t, rs, "secretive agent"); r.Status != OK || !strings.Contains(r.Detail, "not used") {
		t.Fatalf("%+v", r)
	}
	// With no signers at all, a missing Secretive warns with an install hint.
	env.Root = repoDir(t, codeowners, "")
	if r := find(t, Run(env, cfg), "secretive agent"); r.Status != Warn || r.Fix != "brew install secretive" {
		t.Fatalf("%+v", r)
	}
}

func TestSignerCount(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want Status
		fix  string
	}{
		"none": {"# only comment\n\n", Fail, "factory init --bootstrap"},
		"one":  {keyLine, Warn, ""},
		"two":  {keyLine + keyLine, OK, ""},
	} {
		env, cfg := healthy(t)
		env.Root = repoDir(t, codeowners, tc.body)
		r := find(t, Run(env, cfg), "allowed_signers")
		if r.Status != tc.want || !strings.Contains(r.Fix+r.Detail, tc.fix) {
			t.Errorf("%s: %+v", name, r)
		}
		if name == "one" && !strings.Contains(r.Detail+r.Fix, "enroll both 1Password and Mac keys") {
			t.Errorf("%+v", r)
		}
	}
}

func TestConfigAndFrame(t *testing.T) {
	env, cfg := healthy(t)
	env.ConfigErr = errors.New("bad yaml")
	if r := find(t, Run(env, cfg), "config"); r.Status != Fail || !strings.Contains(r.Detail, "bad yaml") {
		t.Fatalf("%+v", r)
	}
	env, cfg = healthy(t)
	env.Root = repoDir(t, "# factory:frame-begin\n/Makefile @o\n# factory:frame-end\n", keyLine+keyLine)
	r := find(t, Run(env, cfg), "frame")
	if r.Status != Fail || !strings.Contains(r.Detail, "/AGENTS.md") {
		t.Fatalf("%+v", r)
	}
	env.Root = ""
	rs := Run(env, cfg)
	for _, n := range []string{"config", "frame", "allowed_signers"} {
		if r := find(t, rs, n); r.Status != Fail || r.Fix != "run inside a factory-enabled git repo" {
			t.Errorf("%s: %+v", n, r)
		}
	}
}

func TestEnforcement(t *testing.T) {
	const advisory = "advisory mode: factory/frame is not a required check here; you are the enforcer"
	for name, tc := range map[string]struct {
		setup  func(*github.Fake)
		noGH   bool
		want   Status
		detail string
		// askDefault leaves Env.Branch empty, so doctor asks for the default branch.
		askDefault bool
	}{
		"no required checks": {setup: func(f *github.Fake) { delete(f.Required, "a/b@main") }, want: Warn, detail: advisory},
		// Requiring some checks is not enough: factory/frame must be one of them.
		"frame not required": {setup: func(f *github.Fake) { f.Required["a/b@main"] = []string{"ci", "ci-frame-tripwire"} }, want: Warn, detail: advisory},
		"unknown": {setup: func(f *github.Fake) { f.Err["RequiredChecks"] = fmt.Errorf("x: %w", github.ErrProtectionUnknown) }, want: Warn,
			detail: advisory + " (protection not readable or not available on this plan)"},
		"enforced": {setup: func(f *github.Fake) {}, want: OK, detail: "enforced"},
		"default branch": {setup: func(f *github.Fake) {
			f.DefaultBr["a/b"] = "trunk"
			f.Required["a/b@trunk"] = []string{"factory/frame"}
			delete(f.Required, "a/b@main")
		}, want: OK, detail: "enforced", askDefault: true},
		"api error":            {setup: func(f *github.Fake) { f.Err["RequiredChecks"] = errors.New("boom") }, want: Warn, detail: "could not determine enforcement mode: boom"},
		"default branch error": {setup: func(f *github.Fake) { f.Err["DefaultBranch"] = errors.New("boom") }, want: Warn, detail: "could not determine enforcement mode: boom", askDefault: true},
		"no github":            {noGH: true, want: Warn, detail: "skipped: no GitHub access"},
	} {
		t.Run(name, func(t *testing.T) {
			env, cfg := healthy(t)
			if tc.askDefault {
				env.Branch = ""
			}
			if tc.noGH {
				env.GH = nil
			} else {
				tc.setup(env.GH.(*github.Fake))
			}
			r := find(t, Run(env, cfg), "enforcement")
			if r.Status != tc.want || !strings.Contains(r.Detail, tc.detail) {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestHostCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		host   ghhost.Host
		err    error
		want   Status
		detail string
	}{
		"github.com": {ghhost.ForHost("github.com"), nil, OK, "github.com (API https://api.github.com/)"},
		"ghe.com":    {ghhost.ForHost("acme.ghe.com"), nil, OK, "acme.ghe.com (API https://api.acme.ghe.com/)"},
		"ghes": {ghhost.ForHost("ghes.corp.example"), nil, Warn,
			"ghes.corp.example (API https://ghes.corp.example/api/v3/); GitHub Enterprise Server: ensure actions/checkout and actions/setup-go are available on this instance"},
		"error":   {ghhost.Host{}, errors.New("GH_HOST: bad"), Fail, "GH_HOST: bad"},
		"unknown": {ghhost.Host{}, nil, Warn, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			env, cfg := healthy(t)
			env.Host, env.HostErr = tc.host, tc.err
			r := find(t, Run(env, cfg), "github host")
			if r.Status != tc.want || r.Detail != tc.detail {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestFormat(t *testing.T) {
	var b strings.Builder
	Print(&b, []Result{{"a", OK, "fine", ""}, {"b", Warn, "meh", "do x"}, {"c", Fail, "bad", ""}})
	want := "✓ a — fine\n! b — meh\n  fix: do x\n✗ c — bad\n"
	if b.String() != want {
		t.Fatalf("%q", b.String())
	}
}

func TestOPSignerCheck(t *testing.T) {
	env, cfg := healthy(t)
	r := find(t, Run(env, cfg), "op signer")
	if r.Status != OK || r.Detail != "prefer --signer op:op://<vault>/<item>: 1Password asks on every signature" {
		t.Fatalf("%+v", r)
	}
	env.LookPath = func(n string) (string, error) {
		if n == "op" {
			return "", errors.New("not found")
		}
		return "/bin/" + n, nil
	}
	if r := find(t, Run(env, cfg), "op signer"); r.Status != Warn || r.Fix != "brew install 1password-cli" {
		t.Fatalf("%+v", r)
	}
	// The 1Password agent line warns that it reuses approvals.
	if r := find(t, Run(env, cfg), "1password agent"); !strings.Contains(r.Detail, "reuses approvals") ||
		!strings.Contains(r.Detail, `"Ask approval for each new: request"`) {
		t.Fatalf("%+v", r)
	}
}

func TestSigningConfigCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		user   *userconfig.Config
		err    error
		env    string
		want   Status
		detail []string
	}{
		"op from user config": {&userconfig.Config{Signing: userconfig.Signing{Signer: "op", OPKeyRef: "op://Work/abc"}}, nil, "",
			OK, []string{"signer op", "op://Work/abc", "user config"}},
		"op from env": {&userconfig.Config{Signing: userconfig.Signing{Signer: "op", OPKeyRef: "op://Work/abc"}}, nil, "op://Env/x",
			OK, []string{"signer op", "op://Env/x", "env $FACTORY_OP_KEY_REF"}},
		"op missing ref": {&userconfig.Config{Signing: userconfig.Signing{Signer: "op"}}, nil, "",
			Warn, []string{"signer op", "missing"}},
		"no signer": {&userconfig.Config{}, nil, "",
			OK, []string{"signer not set", "op_key_ref missing"}},
		"1password agent signer": {&userconfig.Config{Signing: userconfig.Signing{Signer: "1password"}}, nil, "",
			Warn, []string{"signer 1password", "agent signer may reuse cached approvals; prefer op"}},
		"mac with ref": {&userconfig.Config{Signing: userconfig.Signing{Signer: "mac", OPKeyRef: "op://W/i"}}, nil, "",
			OK, []string{"signer mac", "op://W/i", "user config"}},
		"bad config": {nil, errors.New("parse f.yaml: boom"), "",
			Fail, []string{"parse f.yaml: boom"}},
	} {
		t.Run(name, func(t *testing.T) {
			env, cfg := healthy(t)
			env.User, env.UserErr = tc.user, tc.err
			env.Getenv = func(k string) string {
				if k == userconfig.EnvOPKeyRef {
					return tc.env
				}
				return ""
			}
			r := find(t, Run(env, cfg), "signing config")
			if r.Status != tc.want {
				t.Fatalf("%+v", r)
			}
			for _, d := range tc.detail {
				if !strings.Contains(r.Detail, d) {
					t.Errorf("detail %q lacks %q", r.Detail, d)
				}
			}
			if r.Status != OK && r.Fix == "" {
				t.Errorf("no fix: %+v", r)
			}
		})
	}
}

func TestDockerImageCheck(t *testing.T) {
	env, cfg := healthy(t)
	if r := find(t, Run(env, cfg), "docker image"); r.Status != OK {
		t.Fatalf("%+v", r)
	}
	env.Run = func(name string, args ...string) (string, error) {
		if name == "docker" && len(args) > 0 && args[0] == "image" {
			return "", errors.New("exit 1")
		}
		return "OpenSSH_10.3p1", nil
	}
	r := find(t, Run(env, cfg), "docker image")
	if r.Status != Warn || r.Fix != "factory doctor --build-images" ||
		!strings.Contains(r.Detail, sandbox.ImageTag) || !strings.Contains(r.Detail, "factory "+sandbox.FactoryVersion) {
		t.Fatalf("%+v", r)
	}
}

func TestAdapterLines(t *testing.T) {
	env, cfg := healthy(t)
	env.Run = func(name string, args ...string) (string, error) {
		if name == "bob" {
			return "Commands:\n  bob run <prompt>   run headless\n", nil
		}
		return "ok", nil
	}
	rs := Run(env, cfg)
	if r := find(t, rs, "adapter claude"); r.Status != OK || !strings.Contains(r.Detail, "--output-format") {
		t.Fatalf("%+v", r)
	}
	if r := find(t, rs, "adapter bob"); r.Status != Warn || r.Detail != "detected v2 on host; not available for factory task (not in image)" {
		t.Fatalf("%+v", r)
	}
	env.Run = func(name string, args ...string) (string, error) { return "no subcommands", nil }
	if r := find(t, Run(env, cfg), "adapter bob"); r.Detail != "detected v1 on host; not available for factory task (not in image)" {
		t.Fatalf("%+v", r)
	}
}

func TestAdapterMissingCLISkipped(t *testing.T) {
	env, cfg := healthy(t)
	env.LookPath = func(n string) (string, error) {
		if n == "codex" {
			return "", errors.New("nf")
		}
		return "/bin/" + n, nil
	}
	for _, r := range Run(env, cfg) {
		if r.Name == "adapter codex" {
			t.Fatalf("unexpected %+v", r)
		}
	}
}

func TestAgentCredentialsWarn(t *testing.T) {
	env, cfg := healthy(t)
	delete(env.User.Agents, "codex")
	r := find(t, Run(env, cfg), "agent credentials codex")
	if r.Status != Warn || !strings.Contains(r.Fix, "agents.codex.env") {
		t.Fatalf("%+v", r)
	}
	if r := find(t, Run(env, cfg), "agent credentials claude"); r.Status != OK {
		t.Fatalf("%+v", r)
	}
}

func TestGitVersion(t *testing.T) {
	for out, want := range map[string]Status{
		"git version 2.45.1\n":               OK,
		"git version 2.50.1 (Apple Git-155)": OK,
		"git version 3.0.0":                  OK,
		"git version 2.45.0":                 Fail,
		"git version 2.39.5 (Apple Git-154)": Fail,
		"garbage":                            Fail,
	} {
		env, cfg := healthy(t)
		run := env.Run
		env.Run = func(name string, args ...string) (string, error) {
			if name == "git" {
				return out, nil
			}
			return run(name, args...)
		}
		r := find(t, Run(env, cfg), "git version")
		if r.Status != want || (want == Fail && !strings.Contains(r.Fix, "git")) {
			t.Errorf("%q: %+v", out, r)
		}
	}
}
