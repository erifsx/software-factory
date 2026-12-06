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
			return "ok", nil
		},
		Stat:   func(string) (os.FileInfo, error) { return os.Stat(root) },
		Repo:   "a/b",
		Branch: "main",
		GH:     gh,
		Host:   ghhost.ForHost("github.com"),
		Root:   root,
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
		if r.Status != OK {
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
