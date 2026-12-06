package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// initRepo makes an empty git repo, isolated from the user's git config. PATH
// holds only git, so no `factory` binary is available to any hook.
func initRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("HOME", t.TempDir()) // no 1Password or Secretive sockets
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "config", "user.name", "Alice")
	gitIn(t, dir, "config", "user.email", "alice@example.com")
	return dir
}

func pubKeyFile(t *testing.T) string {
	t.Helper()
	pub := filepath.Join(t.TempDir(), "id.pub")
	if err := os.WriteFile(pub, []byte("ssh-ed25519 "+keyA+" laptop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return pub
}

func runInit(t *testing.T, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	root := NewRoot(&out)
	root.SetErr(&errb)
	root.SetArgs(append([]string{"init", "--repo-dir", dir}, args...))
	err = root.Execute()
	return out.String(), errb.String(), err
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func TestInitRequiresBootstrap(t *testing.T) {
	dir := initRepo(t)
	_, _, err := runInit(t, dir, "--owner", "alice")
	if err == nil || !strings.Contains(err.Error(), "--bootstrap") {
		t.Fatalf("err: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 { // only .git
		t.Fatalf("init wrote files without --bootstrap: %v", entries)
	}
}

func TestInitRequiresOwner(t *testing.T) {
	dir := initRepo(t)
	for _, args := range [][]string{{"--bootstrap"}, {"--bootstrap", "--owner", "-bad"}} {
		if _, _, err := runInit(t, dir, args...); err == nil || !strings.Contains(err.Error(), "owner") {
			t.Errorf("%v: err %v", args, err)
		}
	}
}

func TestInitNotARepo(t *testing.T) {
	_, _, err := runInit(t, t.TempDir(), "--owner", "alice", "--bootstrap")
	if err == nil || !strings.Contains(err.Error(), "git repository") {
		t.Fatalf("err: %v", err)
	}
}

func TestInitBootstrap(t *testing.T) {
	dir := initRepo(t)
	pub := pubKeyFile(t)
	stdout, stderr, err := runInit(t, dir, "--owner", "alice", "--profile", "ts-web", "--bootstrap",
		"--signer", "file:"+pub, "--signer", "1password")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
	if !strings.Contains(stderr, "skipping 1password: ") {
		t.Fatalf("stderr: %q", stderr)
	}
	if !strings.Contains(stdout, "created AGENTS.md\n") || !strings.Contains(stdout, "created .github/CODEOWNERS\n") {
		t.Fatalf("stdout: %q", stdout)
	}
	sha := gitOut(t, dir, "rev-parse", "--short", "HEAD")
	for _, s := range []string{
		"bootstrap commit created: " + sha + "\n",
		"push this commit yourself, then apply the branch ruleset:\n",
		"Require status checks to pass: factory/frame, ci and ci-frame-tripwire, each with its source restricted to the \"GitHub Actions\" app",
		"Require branches to be up to date before merging", "1 approving review", "force pushes", "bypass list",
		"Required for factory/frame to be meaningful: automation/agent tokens (including the factory daemon's PAT) must not have the Workflows permission, otherwise a PR can add a workflow that posts a fake factory/frame check.",
		".github/workflows/**",
	} {
		if !strings.Contains(stdout, s) {
			t.Errorf("stdout lacks %q:\n%s", s, stdout)
		}
	}
	if msg := gitOut(t, dir, "log", "-1", "--format=%s"); msg != "factory: bootstrap frame" {
		t.Fatalf("commit message %q", msg)
	}
	files := gitOut(t, dir, "ls-files")
	for _, f := range []string{".factory/allowed_signers", ".github/CODEOWNERS", ".githooks/pre-push", "Makefile", "docs/superpowers/plans/.gitkeep"} {
		if !strings.Contains(files, f) {
			t.Errorf("commit lacks %s:\n%s", f, files)
		}
	}
	if st := gitOut(t, dir, "status", "--porcelain"); st != "" {
		t.Fatalf("uncommitted after bootstrap: %s", st)
	}
	signers, _ := os.ReadFile(filepath.Join(dir, ".factory", "allowed_signers"))
	if want := `alice namespaces="factory-ratify" ssh-ed25519 ` + keyA + "\n"; string(signers) != want {
		t.Fatalf("allowed_signers %q", signers)
	}
	if hp := gitOut(t, dir, "config", "core.hooksPath"); hp != ".githooks" {
		t.Fatalf("hooksPath %q", hp)
	}

	// Re-running is idempotent and needs no --bootstrap.
	stdout, _, err = runInit(t, dir, "--owner", "alice", "--profile", "ts-web")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "created ") || strings.Contains(stdout, "updated ") || !strings.Contains(stdout, "skipped AGENTS.md\n") {
		t.Fatalf("re-run stdout: %q", stdout)
	}
	if st := gitOut(t, dir, "status", "--porcelain"); st != "" {
		t.Fatalf("re-run changed files: %s", st)
	}

	// Bootstrapping twice is refused.
	if _, _, err := runInit(t, dir, "--owner", "alice", "--bootstrap", "--signer", "file:"+pub); err == nil ||
		!strings.Contains(err.Error(), "already bootstrapped") {
		t.Fatalf("err: %v", err)
	}
}

func TestInitBootstrapCommitsOnlyKit(t *testing.T) {
	dir := initRepo(t)
	putFile(t, dir, "notes.txt", "wip\n")
	gitIn(t, dir, "add", "notes.txt")
	pub := filepath.Join(t.TempDir(), "id.pub")
	if err := os.WriteFile(pub, []byte("ssh-ed25519 "+keyA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap", "--signer", "file:"+pub); err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	if files := gitOut(t, dir, "ls-tree", "-r", "--name-only", "HEAD"); strings.Contains(files, "notes.txt") {
		t.Fatalf("bootstrap commit included unrelated staged file:\n%s", files)
	}
}

func TestInitBootstrapNoKeys(t *testing.T) {
	dir := initRepo(t)
	_, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap")
	if err == nil {
		t.Fatal("bootstrap without keys succeeded")
	}
	if !strings.Contains(stderr, "skipping 1password: ") || !strings.Contains(stderr, "skipping mac: ") {
		t.Fatalf("stderr: %q", stderr)
	}
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", "HEAD").Output(); err == nil {
		t.Fatalf("commit created: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Fatal("kit files should stay written")
	}
}

// An existing repo with history and a committed CODEOWNERS without frame
// markers: the bootstrap commit introduces the frame, so the kit's own hooks
// (which need a frame at the base, and a factory binary) must not block it.
func TestInitBootstrapExistingRepo(t *testing.T) {
	dir := initRepo(t)
	putFile(t, dir, ".github/CODEOWNERS", "* @team\n")
	putFile(t, dir, "Makefile", "verify:\n\tgo test ./...\n")
	putFile(t, dir, "src/main.go", "package main\n")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "initial")
	putFile(t, dir, "Makefile", "verify:\n\tgo test ./... # local edit\n") // unrelated local change

	stdout, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap", "--signer", "file:"+pubKeyFile(t))
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
	if msg := gitOut(t, dir, "log", "-1", "--format=%s"); msg != "factory: bootstrap frame" {
		t.Fatalf("commit %q", msg)
	}
	files := gitOut(t, dir, "show", "--name-only", "--format=", "HEAD")
	for _, f := range []string{".github/CODEOWNERS", ".factory/allowed_signers", "AGENTS.md"} {
		if !strings.Contains(files, f) {
			t.Errorf("bootstrap commit lacks %s:\n%s", f, files)
		}
	}
	// Skipped kit files that were already tracked are not committed.
	if strings.Contains(files, "Makefile") {
		t.Errorf("bootstrap commit includes the skipped Makefile:\n%s", files)
	}
	if co := gitOut(t, dir, "show", "HEAD:.github/CODEOWNERS"); !strings.HasPrefix(co, "* @team\n") || !strings.Contains(co, "# factory:frame-begin") {
		t.Fatalf("CODEOWNERS:\n%s", co)
	}
}

func TestInitBootstrapRetryAfterFailedCommit(t *testing.T) {
	dir := initRepo(t)
	pub := pubKeyFile(t)
	t.Setenv("GIT_AUTHOR_DATE", "not a date") // makes git commit fail
	_, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap", "--signer", "file:"+pub)
	if err == nil {
		t.Fatal("bootstrap succeeded despite failing commit")
	}
	if _, serr := os.Stat(filepath.Join(dir, ".factory", "allowed_signers")); !os.IsNotExist(serr) {
		t.Fatalf("allowed_signers left behind after failed commit (%v): %s", serr, stderr)
	}
	if st := gitOut(t, dir, "status", "--porcelain", "--", ".factory/allowed_signers"); st != "" {
		t.Fatalf("allowed_signers still staged: %s", st)
	}

	os.Unsetenv("GIT_AUTHOR_DATE")
	stdout, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap", "--signer", "file:"+pub)
	if err != nil {
		t.Fatalf("retry: %v\n%s\n%s", err, stdout, stderr)
	}
	files := gitOut(t, dir, "ls-tree", "-r", "--name-only", "HEAD")
	for _, f := range []string{".factory/allowed_signers", "AGENTS.md", ".github/CODEOWNERS"} {
		if !strings.Contains(files, f) {
			t.Errorf("retry commit lacks %s:\n%s", f, files)
		}
	}
}

// allowed_signers on disk but not committed is not "bootstrapped".
func TestInitUntrackedSignersNeedBootstrap(t *testing.T) {
	dir := initRepo(t)
	putFile(t, dir, ".factory/allowed_signers", "")
	if _, _, err := runInit(t, dir, "--owner", "alice"); err == nil || !strings.Contains(err.Error(), "--bootstrap") {
		t.Fatalf("err: %v", err)
	}
}
