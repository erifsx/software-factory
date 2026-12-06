package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"Add Funnel view!": "add-funnel-view",
		"../../etc":        "etc",
		"!!!":              "task",
		"":                 "task",
		"Café résumé":      "caf-r-sum",
		"--a--b--":         "a-b",
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q)=%q want %q", in, got, want)
		}
	}
	long := Slug(strings.Repeat("ab ", 100))
	if len(long) > 40 || strings.HasSuffix(long, "-") || long == "" {
		t.Errorf("bad long slug %q", long)
	}
	if got := Slug(strings.Repeat("a", 39) + " b"); got != strings.Repeat("a", 39) {
		t.Errorf("trailing dash not trimmed: %q", got)
	}
}

func TestBranch(t *testing.T) {
	if got := Branch(12, "X"); got != "factory/12-x" {
		t.Errorf("got %q", got)
	}
}

func TestPath(t *testing.T) {
	state := t.TempDir()
	p, err := Path(state, "owner/name", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(state, "factory", "worktrees", "owner-name", "7")
	if p != want {
		t.Errorf("got %q want %q", p, want)
	}
	for _, bad := range []string{"../x/y", "../x", "./x", "x/..", "../..", ".../x", "x", "a/b/c", "a b/c", "a/b;c", "/a/b", ""} {
		if _, err := Path(state, bad, 1); err == nil {
			t.Errorf("repo %q accepted", bad)
		}
	}
	for _, n := range []int{0, -1} {
		if _, err := Path(state, "a/b", n); err == nil {
			t.Errorf("issue %d accepted", n)
		}
	}
	if _, err := Path("", "a/b", 1); err == nil {
		t.Error("empty state accepted")
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func newRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	d := t.TempDir()
	git(t, d, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, d, "add", "f")
	git(t, d, "commit", "-m", "init")
	return d
}

func TestCreateRemove(t *testing.T) {
	repo := newRepo(t)
	state := t.TempDir()
	p, err := Path(state, "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := Create(repo, p, "factory/1-x", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p, "f")); err != nil {
		t.Fatal(err)
	}
	// A standalone clone: .git is a directory, not a gitdir file.
	if fi, err := os.Lstat(filepath.Join(p, ".git")); err != nil || !fi.IsDir() {
		t.Fatalf(".git is not a directory: %v", err)
	}
	if got := strings.TrimSpace(git(t, p, "branch", "--show-current")); got != "factory/1-x" {
		t.Errorf("branch %q", got)
	}
	if got := strings.TrimSpace(git(t, p, "remote")); got != "" {
		t.Errorf("remotes %q", got)
	}
	for k, want := range map[string]string{
		"user.name": "factory-agent", "user.email": "factory-agent@users.noreply.github.com", "core.hooksPath": "/dev/null",
	} {
		if got := strings.TrimSpace(git(t, p, "config", "--local", k)); got != want {
			t.Errorf("%s = %q", k, got)
		}
	}
	// The source repo is untouched: its only worktree is itself, and it has
	// no new branch.
	wts := strings.Count(git(t, repo, "worktree", "list", "--porcelain"), "worktree ")
	if wts != 1 || strings.Contains(git(t, repo, "branch"), "factory/1-x") {
		t.Errorf("source repo changed: %d worktrees", wts)
	}
	if err := Create(repo, p, "factory/1-y", "main"); err == nil {
		t.Error("second create at same path succeeded")
	}
	if err := Remove(state, repo, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p); err == nil {
		t.Error("path remains")
	}
}

func TestCreatePrefersOriginTrackingRef(t *testing.T) {
	repo := newRepo(t)
	pushed := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	git(t, repo, "update-ref", "refs/remotes/origin/main", pushed)
	// An unpushed local commit must never enter the clone.
	if err := os.WriteFile(filepath.Join(repo, "local"), []byte("unpushed"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "local")
	git(t, repo, "commit", "-m", "local only")
	local := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	p := filepath.Join(t.TempDir(), "c")
	if err := Create(repo, p, "factory/1-x", "main"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(git(t, p, "rev-parse", "HEAD")); got != pushed {
		t.Errorf("clone HEAD %s, want origin/main %s", got, pushed)
	}
	if got := strings.TrimSpace(git(t, p, "branch", "--show-current")); got != "factory/1-x" {
		t.Errorf("branch %q", got)
	}
	if err := exec.Command("git", "-C", p, "cat-file", "-e", local).Run(); err == nil {
		t.Error("unpushed local commit is in the clone")
	}
	if fi, err := os.Lstat(filepath.Join(p, ".git")); err != nil || !fi.IsDir() {
		t.Fatalf(".git is not a directory: %v", err)
	}
	if got := strings.TrimSpace(git(t, p, "remote")); got != "" {
		t.Errorf("remotes %q", got)
	}
	if got := strings.TrimSpace(git(t, p, "config", "--local", "core.hooksPath")); got != "/dev/null" {
		t.Errorf("hooksPath %q", got)
	}
	if got := strings.TrimSpace(git(t, p, "for-each-ref", "refs/factory/")); got != "" {
		t.Errorf("temp refs left: %q", got)
	}
}

func TestCreateRejects(t *testing.T) {
	repo := newRepo(t)
	base := t.TempDir()
	abs := func(n string) string { return filepath.Join(base, n) }
	if err := Create(repo, base+"/x/../y", "factory/1-a", "main"); err == nil {
		t.Error("non-clean path accepted")
	}
	if err := Create(repo, "rel/path", "factory/1-a", "main"); err == nil {
		t.Error("relative path accepted")
	}
	for _, b := range []string{"-x", "a..b", "a b", "", "x/", "a~b"} {
		if err := Create(repo, abs("b"), b, "main"); err == nil {
			t.Errorf("branch %q accepted", b)
		}
	}
	if err := Create(repo, abs("c"), "factory/1-a", "-main"); err == nil {
		t.Error("dash base accepted")
	}
	// existing dir, file, symlink
	if err := os.Mkdir(abs("d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs("f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(abs("nowhere"), abs("l")); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"d", "f", "l"} {
		if err := Create(repo, abs(n), "factory/1-"+n, "main"); err == nil {
			t.Errorf("existing %s accepted", n)
		}
	}
	// a dash-leading absolute-looking leaf is fine because path is absolute
	if err := Create(repo, abs("-dash"), "factory/1-dash", "main"); err != nil {
		t.Errorf("dash leaf: %v", err)
	}
}

func TestRemoveGuards(t *testing.T) {
	repo := newRepo(t)
	state := t.TempDir()
	if err := Remove(state, repo, "rel/x"); err == nil {
		t.Error("relative accepted")
	}
	outside := t.TempDir()
	if err := Remove(state, repo, outside); err == nil {
		t.Error("outside accepted")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("outside dir removed")
	}
	root := filepath.Join(state, "factory", "worktrees")
	if err := Remove(state, repo, root); err == nil {
		t.Error("root itself accepted")
	}
	if err := Remove(state, repo, filepath.Join(root, "..", "..", "x")); err == nil {
		t.Error("traversal accepted")
	}
	// a missing path inside root is fine; a clone inside root is removed
	p, _ := Path(state, "o/r", 5)
	if err := Remove(state, repo, p); err != nil {
		t.Errorf("missing path: %v", err)
	}
	if err := Create(repo, p, "factory/5-s", "main"); err != nil {
		t.Fatal(err)
	}
	if err := Remove(state, repo, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p); err == nil {
		t.Error("clone remains")
	}
}

func TestCreateFailureCleansParent(t *testing.T) {
	repo := newRepo(t)
	p := filepath.Join(t.TempDir(), "new", "1")
	if err := Create(repo, p, "factory/1-a", "nobase"); err == nil {
		t.Fatal("bad base accepted")
	}
	if _, err := os.Lstat(filepath.Dir(p)); err == nil {
		t.Error("parent dir left behind")
	}
}
