//go:build e2e

// Package e2e drives the built factory binary against throwaway git repos.
package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type env struct {
	bin, repo, pub string
	environ        []string
}

// run executes name in the repo and returns combined output and exit code.
func (e *env) run(t *testing.T, name string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = e.repo
	cmd.Env = e.environ
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	}
	t.Fatalf("%s %v: %v", name, args, err)
	return "", -1
}

func (e *env) must(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, code := e.run(t, name, args...)
	if code != 0 {
		t.Fatalf("%s %v: exit %d:\n%s", name, args, code, out)
	}
	return out
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) *env {
	t.Helper()
	for _, tool := range []string{"git", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s not available: %v", tool, err)
		}
	}
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(binDir, "factory"), "github.com/erifsx/software-factory/cmd/factory")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	key := filepath.Join(tmp, "alice")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	var environ []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "SSH_AUTH_SOCK=") || strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "PATH=") {
			continue
		}
		environ = append(environ, kv)
	}
	environ = append(environ,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	e := &env{bin: filepath.Join(binDir, "factory"), repo: repo, pub: key + ".pub", environ: environ}
	e.must(t, "git", "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "README.md"), "hello\n")
	e.must(t, "git", "add", "README.md")
	e.must(t, "git", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")
	return e
}

func TestBootstrapTripwireAndHook(t *testing.T) {
	e := setup(t)

	// init --bootstrap enrolls alice and creates the bootstrap commit.
	out := e.must(t, e.bin, "init", "--bootstrap", "--owner", "alice", "--signer", "file:"+e.pub)
	if !strings.Contains(out, "bootstrap commit created") {
		t.Fatalf("init output:\n%s", out)
	}
	if msg := e.must(t, "git", "log", "-1", "--format=%s"); strings.TrimSpace(msg) != "factory: bootstrap frame" {
		t.Fatalf("HEAD subject %q", msg)
	}
	pub, err := os.ReadFile(e.pub)
	if err != nil {
		t.Fatal(err)
	}
	keyBody := strings.Fields(string(pub))[1]
	signers, err := os.ReadFile(filepath.Join(e.repo, ".factory", "allowed_signers"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(signers), "alice ") || !strings.Contains(string(signers), keyBody) {
		t.Fatalf("allowed_signers does not hold alice's key:\n%s", signers)
	}

	// A frame file edit is reported as a frame change (warning, exit 0).
	banned := filepath.Join(e.repo, ".factory", "banned-text.json")
	body, err := os.ReadFile(banned)
	if err != nil {
		t.Fatal(err)
	}
	write(t, banned, string(body)+"\n")
	e.must(t, "git", "add", ".factory/banned-text.json")
	// Frame edits are what the hook guards against; bypass it for this commit only.
	e.must(t, "git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "touch frame")
	out, code := e.run(t, e.bin, "frame", "check", "--range", "HEAD~1...HEAD")
	if code != 0 || !strings.Contains(out, "frame change: .factory/banned-text.json") {
		t.Fatalf("range check: exit %d\n%s", code, out)
	}

	// A banned construct in source fails the check with the fix hint.
	write(t, filepath.Join(e.repo, "src", "a.ts"), "// eslint-disable\nexport const a = 1\n")
	e.must(t, "git", "add", "src/a.ts")
	out, code = e.run(t, e.bin, "frame", "check", "--worktree")
	if code != 1 || !strings.Contains(out, "src/a.ts") || !strings.Contains(out, "fix the code, not the rule") {
		t.Fatalf("worktree check: exit %d\n%s", code, out)
	}

	// The installed pre-commit hook blocks committing that file.
	out, code = e.run(t, "git", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "add a.ts")
	if code == 0 {
		t.Fatalf("commit with banned text succeeded:\n%s", out)
	}
	if !strings.Contains(out, "fix the code, not the rule") {
		t.Fatalf("hook output lacks the hint:\n%s", out)
	}
}
