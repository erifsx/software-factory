package gitdiff

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	run(t, dir, "init", "-q", "-b", "main")
	run(t, dir, "config", "user.email", "t@example.com")
	run(t, dir, "config", "user.name", "T")
	run(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	run(t, dir, "add", "-A")
	run(t, dir, "commit", "-q", "-m", msg)
}

func byPath(cs []Change) map[string]Change {
	m := map[string]Change{}
	for _, c := range cs {
		m[c.Path] = c
	}
	return m
}

func TestRangeAddedLines(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "a.go", "one\ntwo\n")
	commitAll(t, dir, "base")
	write(t, dir, "a.go", "one\nnew1\ntwo\nnew2\n")
	commitAll(t, dir, "add")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Path != "a.go" || cs[0].Status != 'M' {
		t.Fatalf("got %+v", cs)
	}
	want := []Line{{2, "new1"}, {4, "new2"}}
	if !reflect.DeepEqual(cs[0].Added, want) {
		t.Fatalf("added = %+v, want %+v", cs[0].Added, want)
	}
}

func TestRenameReportsBoth(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "eslint.config.js", "module.exports = {rules: 1};\nline2\nline3\n")
	commitAll(t, dir, "base")
	run(t, dir, "mv", "eslint.config.js", "tmp.js")
	commitAll(t, dir, "rename")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Status != 'R' || cs[0].Path != "tmp.js" || cs[0].OldPath != "eslint.config.js" {
		t.Fatalf("got %+v", cs)
	}
	got := Touched(cs[0])
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"eslint.config.js", "tmp.js"}) {
		t.Fatalf("touched = %v", got)
	}
}

func TestDeleteReported(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "gone.txt", "x\n")
	commitAll(t, dir, "base")
	run(t, dir, "rm", "-q", "gone.txt")
	commitAll(t, dir, "del")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Status != 'D' || !reflect.DeepEqual(Touched(cs[0]), []string{"gone.txt"}) {
		t.Fatalf("got %+v", cs)
	}
}

func TestWeirdPaths(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "base.txt", "b\n")
	commitAll(t, dir, "base")
	name := "dir with space/ü\"q.txt"
	write(t, dir, name, "hello\n")
	commitAll(t, dir, "weird")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Path != name || cs[0].Status != 'A' {
		t.Fatalf("got %+v", cs)
	}
	if !reflect.DeepEqual(cs[0].Added, []Line{{1, "hello"}}) {
		t.Fatalf("added = %+v", cs[0].Added)
	}
	// Staged + worktree too.
	write(t, dir, name, "hello\nmore\n")
	cs, err = Changes(dir, Worktree, "")
	if err != nil || len(cs) != 1 || cs[0].Path != name {
		t.Fatalf("worktree: %+v %v", cs, err)
	}
	if !reflect.DeepEqual(cs[0].Added, []Line{{2, "more"}}) {
		t.Fatalf("worktree added = %+v", cs[0].Added)
	}
	run(t, dir, "add", "-A")
	cs, err = Changes(dir, Staged, "")
	if err != nil || len(cs) != 1 || cs[0].Path != name || !reflect.DeepEqual(cs[0].Added, []Line{{2, "more"}}) {
		t.Fatalf("staged: %+v %v", cs, err)
	}
}

func TestGlobCharsAreLiteral(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "x1.txt", "a\n")
	write(t, dir, "x[1].txt", "a\n")
	commitAll(t, dir, "base")
	write(t, dir, "x[1].txt", "a\nb\n")
	commitAll(t, dir, "edit")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil || len(cs) != 1 || cs[0].Path != "x[1].txt" {
		t.Fatalf("got %+v %v", cs, err)
	}
	if !reflect.DeepEqual(cs[0].Added, []Line{{2, "b"}}) {
		t.Fatalf("added = %+v", cs[0].Added)
	}
}

func TestStagedVsWorktree(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "a.txt", "1\n")
	write(t, dir, "b.txt", "1\n")
	commitAll(t, dir, "base")
	write(t, dir, "a.txt", "1\n2\n")
	run(t, dir, "add", "a.txt")
	write(t, dir, "b.txt", "1\nunstaged")
	write(t, dir, "new.txt", "u1\nu2\n")

	st, err := Changes(dir, Staged, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(st) != 1 || st[0].Path != "a.txt" {
		t.Fatalf("staged = %+v", st)
	}
	wt, err := Changes(dir, Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	m := byPath(wt)
	if len(wt) != 3 {
		t.Fatalf("worktree = %+v", wt)
	}
	if !reflect.DeepEqual(m["b.txt"].Added, []Line{{2, "unstaged"}}) {
		t.Fatalf("b.txt added = %+v", m["b.txt"].Added)
	}
	if m["new.txt"].Status != 'A' || !reflect.DeepEqual(m["new.txt"].Added, []Line{{1, "u1"}, {2, "u2"}}) {
		t.Fatalf("new.txt = %+v", m["new.txt"])
	}
}

func TestStagedNoCommitsYet(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "a.txt", "1\n")
	run(t, dir, "add", "a.txt")
	cs, err := Changes(dir, Staged, "")
	if err != nil || len(cs) != 1 || cs[0].Status != 'A' || len(cs[0].Added) != 1 {
		t.Fatalf("got %+v %v", cs, err)
	}
	cs, err = Changes(dir, Worktree, "")
	if err != nil || len(cs) != 1 {
		t.Fatalf("worktree got %+v %v", cs, err)
	}
}

func TestBinaryAndNoTrailingNewline(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "base.txt", "b\n")
	commitAll(t, dir, "base")
	write(t, dir, "bin.dat", "a\x00b\nc\n")
	write(t, dir, "nonl.txt", "x\ny")
	commitAll(t, dir, "add")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil {
		t.Fatal(err)
	}
	m := byPath(cs)
	if _, ok := m["bin.dat"]; !ok {
		t.Fatalf("bin.dat missing: %+v", cs)
	}
	if !reflect.DeepEqual(m["nonl.txt"].Added, []Line{{1, "x"}, {2, "y"}}) {
		t.Fatalf("nonl added = %+v", m["nonl.txt"].Added)
	}
	write(t, dir, "bin2.dat", "\x00\x01")
	cs, err = Changes(dir, Worktree, "")
	if err != nil || len(cs) != 1 {
		t.Fatalf("untracked binary: %+v %v", cs, err)
	}
}

func TestTypeChangeIsModified(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "f", "content\n")
	commitAll(t, dir, "base")
	if err := os.Remove(filepath.Join(dir, "f")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "f")); err != nil {
		t.Fatal(err)
	}
	cs, err := Changes(dir, Worktree, "")
	if err != nil || len(cs) != 1 || cs[0].Status != 'M' {
		t.Fatalf("got %+v %v", cs, err)
	}
	if !reflect.DeepEqual(cs[0].Added, []Line{{1, "target"}}) {
		t.Fatalf("added = %+v", cs[0].Added)
	}
}

func TestDirReplacedByFile(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "foo/bar", "x\n")
	commitAll(t, dir, "base")
	run(t, dir, "rm", "-rq", "foo")
	write(t, dir, "foo", "new\n")
	commitAll(t, dir, "swap")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil {
		t.Fatal(err)
	}
	m := byPath(cs)
	if len(cs) != 2 || m["foo/bar"].Status != 'D' || m["foo"].Status != 'A' ||
		!reflect.DeepEqual(m["foo"].Added, []Line{{1, "new"}}) {
		t.Fatalf("got %+v", cs)
	}
}

func TestGitattributesCannotHideLines(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, ".gitattributes", "*.go binary\n*.ts -diff\n")
	write(t, dir, "a.go", "package a\n")
	write(t, dir, "b.ts", "let x\n")
	commitAll(t, dir, "base")
	write(t, dir, "a.go", "package a\n// eslint-disable\n")
	write(t, dir, "b.ts", "let x\n// eslint-disable\n")
	for _, mode := range []Mode{Worktree, Staged} {
		if mode == Staged {
			run(t, dir, "add", "-A")
		}
		cs, err := Changes(dir, mode, "")
		if err != nil || len(cs) != 2 {
			t.Fatalf("mode %d: %+v %v", mode, cs, err)
		}
		for _, c := range cs {
			if !reflect.DeepEqual(c.Added, []Line{{2, "// eslint-disable"}}) {
				t.Fatalf("mode %d %s added = %+v", mode, c.Path, c.Added)
			}
		}
	}
	commitAll(t, dir, "edit")
	cs, err := Changes(dir, Range, "HEAD~1...HEAD")
	if err != nil || len(cs) != 2 || len(cs[0].Added) != 1 || len(cs[1].Added) != 1 {
		t.Fatalf("range: %+v %v", cs, err)
	}
}

func TestSubdirRepoDir(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "sub/s.txt", "s\n")
	write(t, dir, "top.txt", "t\n")
	commitAll(t, dir, "base")
	write(t, dir, "top.txt", "t\nmore\n")
	write(t, dir, "untracked.txt", "u\n")
	sub := filepath.Join(dir, "sub")
	want, err := Changes(dir, Worktree, "")
	if err != nil || len(want) != 2 {
		t.Fatalf("root: %+v %v", want, err)
	}
	got, err := Changes(sub, Worktree, "")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("sub: %+v %v", got, err)
	}
	b, ok, err := FileAt(sub, "HEAD", "top.txt")
	if err != nil || !ok || string(b) != "t\n" {
		t.Fatalf("FileAt sub: %q %v %v", b, ok, err)
	}
}

func TestParseAddedRejectsCombined(t *testing.T) {
	if _, err := parseAdded("@@@ -1,1 -1,1 +1,2 @@@\n+x\n"); err == nil {
		t.Fatal("expected error")
	}
}

func TestParseAddedIgnoresLaterHeaders(t *testing.T) {
	d := "diff --git a/f b/f\n--- a/f\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\ndiff --git a/f b/f\n--- /dev/null\n+++ b/f\n@@ -0,0 +1 @@\n+y\n"
	got, err := parseAdded(d)
	if err != nil || !reflect.DeepEqual(got, []Line{{1, "y"}}) {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestFileAt(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "d/a.txt", "hi\n")
	commitAll(t, dir, "base")
	b, ok, err := FileAt(dir, "HEAD", "d/a.txt")
	if err != nil || !ok || string(b) != "hi\n" {
		t.Fatalf("got %q %v %v", b, ok, err)
	}
	if _, ok, err := FileAt(dir, "HEAD", "nope.txt"); err != nil || ok {
		t.Fatalf("absent: %v %v", ok, err)
	}
	if _, ok, err := FileAt(dir, "HEAD", "d"); err != nil || ok {
		t.Fatalf("dir: %v %v", ok, err)
	}
	if _, _, err := FileAt(dir, "nosuchref", "d/a.txt"); err == nil {
		t.Fatal("expected error for bad ref")
	}
}

func TestNulByteCannotHideLines(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "base.txt", "b\n")
	commitAll(t, dir, "base")
	want := Line{2, "// eslint-disable"}
	has := func(label string, cs []Change, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		for _, c := range cs {
			if c.Path == "a.ts" {
				for _, l := range c.Added {
					if l == want {
						return
					}
				}
			}
		}
		t.Fatalf("%s: line hidden: %+v", label, cs)
	}
	// untracked
	write(t, dir, "a.ts", "/*\x00*/\n// eslint-disable\n")
	cs, err := Changes(dir, Worktree, "")
	has("untracked", cs, err)
	// staged
	run(t, dir, "add", "a.ts")
	cs, err = Changes(dir, Staged, "")
	has("staged", cs, err)
	// range
	commitAll(t, dir, "add ts")
	cs, err = Changes(dir, Range, "HEAD~1...HEAD")
	has("range", cs, err)
	// tracked-modified worktree
	write(t, dir, "a.ts", "/*\x00*/\n// eslint-disable\n// eslint-disable\n")
	cs, err = Changes(dir, Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range cs[0].Added {
		if l.Text == "// eslint-disable" && l.N == 3 {
			found = true
		}
	}
	if !found {
		t.Fatalf("worktree: line hidden: %+v", cs)
	}
}

// A conflicted index has no single staged state: TreeFS("") refuses it.
func TestTreeFSUnmergedIndexIsError(t *testing.T) {
	dir := initRepo(t)
	write(t, dir, "a.txt", "base\n")
	commitAll(t, dir, "base")
	run(t, dir, "checkout", "-q", "-b", "x")
	write(t, dir, "a.txt", "x\n")
	commitAll(t, dir, "x")
	run(t, dir, "checkout", "-q", "main")
	write(t, dir, "a.txt", "main\n")
	commitAll(t, dir, "main")
	merge := exec.Command("git", "merge", "-q", "x")
	merge.Dir = dir
	if out, err := merge.CombinedOutput(); err == nil {
		t.Fatalf("merge did not conflict:\n%s", out)
	}
	_, err := TreeFS(dir, "")
	if err == nil || !strings.Contains(err.Error(), `unmerged entry "a.txt"`) {
		t.Fatalf("err = %v", err)
	}
	// A commit's tree is unaffected by the conflicted index.
	if _, err := TreeFS(dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
}
