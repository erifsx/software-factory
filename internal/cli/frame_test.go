package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func putFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runCheck(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	root := NewRoot(&out)
	root.SetErr(&errb)
	root.SetArgs(append([]string{"frame", "check"}, args...))
	err := root.Execute()
	if err != nil {
		var ee *ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("non-exit error: %v", err)
		}
		code = ee.Code
	}
	return code, out.String(), errb.String()
}

func TestCLIExitCodes(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "config", "user.email", "t@example.com")
	gitIn(t, dir, "config", "user.name", "T")
	gitIn(t, dir, "config", "commit.gpgsign", "false")
	putFile(t, dir, ".github/CODEOWNERS", codeowners)
	putFile(t, dir, "Makefile", "all:\n")
	putFile(t, dir, "src/a.ts", "ok\n")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "init")
	t.Chdir(dir)

	// Clean.
	if code, _, _ := runCheck(t, "--worktree"); code != 0 {
		t.Fatalf("clean: code %d", code)
	}

	// Frame change only: exit 0, warning on stderr.
	putFile(t, dir, "Makefile", "all:\n\techo\n")
	code, out, errs := runCheck(t, "--worktree")
	if code != 0 || out != "" || !strings.Contains(errs, "frame change: Makefile — needs `factory frame ratify` signature before merge") {
		t.Fatalf("frame change: code %d out %q err %q", code, out, errs)
	}

	// Violation: exit 1, line on stdout.
	putFile(t, dir, "src/a.ts", "ok\n// @ts-ignore\n")
	code, out, _ = runCheck(t, "--worktree")
	if code != 1 || !strings.HasPrefix(out, "src/a.ts:2: ") {
		t.Fatalf("violation: code %d out %q", code, out)
	}

	// JSON: only JSON on stdout, nothing on stderr.
	code, out, errs = runCheck(t, "--worktree", "--json")
	if code != 1 || errs != "" {
		t.Fatalf("json: code %d err %q", code, errs)
	}
	var rep struct {
		FrameChanges []string `json:"frame_changes"`
		Violations   []struct {
			Rule, Path, Message string
			Line                int
		} `json:"violations"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("bad json %q: %v", out, err)
	}
	if len(rep.FrameChanges) != 1 || len(rep.Violations) != 1 || rep.Violations[0].Line != 2 {
		t.Fatalf("json content: %+v", rep)
	}

	// Config error: exit 3.
	putFile(t, dir, ".github/CODEOWNERS", "* @o\n")
	if code, _, _ := runCheck(t, "--worktree"); code != 3 {
		t.Fatalf("config: code %d", code)
	}
	// Conflicting flags: exit 3.
	if code, _, _ := runCheck(t, "--staged", "--worktree"); code != 3 {
		t.Fatalf("flags: code %d", code)
	}
}

func TestCLIUsageErrorsExit3(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"extra"}} {
		if code, _, _ := runCheck(t, args...); code != 3 {
			t.Errorf("%v: code %d", args, code)
		}
	}
}
