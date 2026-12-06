package frame

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/gitdiff"
)

const testCodeowners = `# factory:frame-begin
/.github/CODEOWNERS @o
/.github/workflows/ @o
/.factory/ @o
/.claude/settings.json @o
/.claude/hooks/ @o
/AGENTS.md @o
/Makefile @o
/eslint.config.js @o
# factory:frame-end
`

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func put(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir, msg string) {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", msg)
}

// newRepo creates a committed repo with a valid frame.
func newRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "T")
	git(t, dir, "config", "commit.gpgsign", "false")
	put(t, dir, ".github/CODEOWNERS", testCodeowners)
	put(t, dir, ".factory/config.yaml", "a: 1\n")
	put(t, dir, "Makefile", "all:\n")
	put(t, dir, "eslint.config.js", "x\n")
	put(t, dir, "src/a.ts", "ok\n")
	commit(t, dir, "init")
	return dir
}

func TestCheckFrameChangeWarnsOnly(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".factory/config.yaml", "a: 2\n")
	r, err := Check(dir, gitdiff.Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.FrameChanges, []string{".factory/config.yaml"}) || r.Failed() {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckRenameOutOfFrame(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "mv", "Makefile", "build.mk")
	r, err := Check(dir, gitdiff.Staged, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range r.FrameChanges {
		found = found || p == "Makefile"
	}
	if !found {
		t.Fatalf("Makefile missing from %v", r.FrameChanges)
	}
}

func TestCheckDroppingEntryDoesNotShrinkFrame(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".github/CODEOWNERS", strings.Replace(testCodeowners, "/eslint.config.js @o\n", "", 1))
	put(t, dir, "eslint.config.js", "// eslint-disable\n")
	r, err := Check(dir, gitdiff.Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.FrameChanges, []string{".github/CODEOWNERS", "eslint.config.js"}) && !reflect.DeepEqual(r.FrameChanges, []string{"eslint.config.js", ".github/CODEOWNERS"}) {
		t.Fatalf("frame changes %v", r.FrameChanges)
	}
	if r.Failed() {
		t.Fatalf("frame file was scanned for banned text: %+v", r.Violations)
	}
}

func TestCheckBannedOutsideFrame(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, "src/a.ts", "ok\n// @ts-ignore\n")
	r, err := Check(dir, gitdiff.Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 1 || r.Violations[0].Path != "src/a.ts" || r.Violations[0].Line != 2 {
		t.Fatalf("got %+v", r.Violations)
	}
}

func TestCheckPinsStagedReadsIndex(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".factory/json-pins.json", `[{"files":"tsconfig.json","key":"strict","value":true,"why":"strict"}]`)
	put(t, dir, "tsconfig.json", `{"strict":true}`)
	commit(t, dir, "pins")
	put(t, dir, "tsconfig.json", `{"strict":false}`)
	git(t, dir, "add", "tsconfig.json")
	put(t, dir, "tsconfig.json", `{"strict":true}`) // working tree looks fine; index is not
	r, err := Check(dir, gitdiff.Staged, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 1 || r.Violations[0].Rule != "pin:strict" {
		t.Fatalf("staged: %+v", r.Violations)
	}
	r, err = Check(dir, gitdiff.Worktree, "")
	if err != nil || r.Failed() {
		t.Fatalf("worktree: %+v %v", r, err)
	}
}

func TestCheckRangeUsesRightSide(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "checkout", "-q", "-b", "feat")
	put(t, dir, "src/a.ts", "ok\n// eslint-disable\n")
	put(t, dir, "Makefile", "all:\n\techo\n")
	commit(t, dir, "change")
	git(t, dir, "checkout", "-q", "main")
	put(t, dir, "src/main-only.ts", "x\n")
	commit(t, dir, "main moves")
	r, err := Check(dir, gitdiff.Range, "main...feat")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.FrameChanges, []string{"Makefile"}) || len(r.Violations) != 1 {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckNoCommitsYet(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	put(t, dir, ".github/CODEOWNERS", testCodeowners)
	git(t, dir, "add", "-A")
	r, err := Check(dir, gitdiff.Staged, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.FrameChanges, []string{".github/CODEOWNERS"}) {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckConfigErrors(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"missing codeowners": func(t *testing.T, dir string) { _ = os.Remove(filepath.Join(dir, ".github/CODEOWNERS")) },
		"no markers":         func(t *testing.T, dir string) { put(t, dir, ".github/CODEOWNERS", "* @o\n") },
		"missing required": func(t *testing.T, dir string) {
			put(t, dir, ".github/CODEOWNERS", strings.Replace(testCodeowners, "/Makefile @o\n", "", 1))
		},
		"bad banned": func(t *testing.T, dir string) { put(t, dir, ".factory/banned-text.json", `{`) },
		"bad pins":   func(t *testing.T, dir string) { put(t, dir, ".factory/json-pins.json", `{`) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dir := newRepo(t)
			mutate(t, dir)
			commit(t, dir, "mutate") // rule files are read from the base
			_, err := Check(dir, gitdiff.Worktree, "")
			var ce *ConfigError
			if !errors.As(err, &ce) {
				t.Fatalf("want ConfigError, got %v", err)
			}
		})
	}
}

func TestCheckEmptyRuleFilesAllowed(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".factory/banned-text.json", `[]`)
	put(t, dir, ".factory/json-pins.json", `[]`)
	commit(t, dir, "rules")
	put(t, dir, "src/a.ts", "// eslint-disable\n")
	r, err := Check(dir, gitdiff.Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 0 {
		t.Fatalf("empty banned list should ban nothing: %+v", r.Violations)
	}
}

func TestSplitRange(t *testing.T) {
	l, r, three, err := splitRange("a...b")
	if err != nil || l != "a" || r != "b" || !three {
		t.Fatal(l, r, three, err)
	}
	l, r, three, err = splitRange("a..b")
	if err != nil || l != "a" || r != "b" || three {
		t.Fatal(l, r, three, err)
	}
	for _, bad := range []string{"a", "a..b..c", "a....b"} {
		if _, _, _, err := splitRange(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCheckStagedUnstagedRuleFileCannotSilence(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, "src/a.ts", "ok\n// @ts-ignore\n")
	git(t, dir, "add", "src/a.ts")
	put(t, dir, ".factory/banned-text.json", `[]`) // untracked, unstaged
	r, err := Check(dir, gitdiff.Staged, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 1 {
		t.Fatalf("got %+v", r.Violations)
	}
}

func TestCheckWorktreeRuleFileCannotSilence(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, "src/a.ts", "ok\n// @ts-ignore\n")
	put(t, dir, ".factory/banned-text.json", `[]`)
	r, err := Check(dir, gitdiff.Worktree, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 1 || !reflect.DeepEqual(r.FrameChanges, []string{".factory/banned-text.json"}) {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckRangeRuleFileOnRightCannotSilence(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "checkout", "-q", "-b", "feat")
	put(t, dir, ".factory/banned-text.json", `[]`)
	put(t, dir, "src/a.ts", "ok\n// @ts-ignore\n")
	commit(t, dir, "loosen")
	for _, spec := range []string{"main...feat", "main..feat"} {
		r, err := Check(dir, gitdiff.Range, spec)
		if err != nil {
			t.Fatal(spec, err)
		}
		if len(r.Violations) != 1 || !reflect.DeepEqual(r.FrameChanges, []string{".factory/banned-text.json"}) {
			t.Fatalf("%s: %+v", spec, r)
		}
	}
}

func TestCheckNoCommitsUsesHeadSideRules(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	put(t, dir, ".github/CODEOWNERS", testCodeowners)
	put(t, dir, ".factory/banned-text.json", `[{"text":"zzz","why":"w"}]`)
	put(t, dir, "src/a.ts", "// zzz and @ts-ignore\n")
	git(t, dir, "add", "-A")
	r, err := Check(dir, gitdiff.Staged, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 1 || r.Violations[0].Rule != "zzz" {
		t.Fatalf("got %+v", r.Violations)
	}
}

func TestCheckRangeMergeBaseDiffersFromLeft(t *testing.T) {
	dir := newRepo(t)
	dropped := strings.Replace(testCodeowners, "/eslint.config.js @o\n", "", 1)
	git(t, dir, "checkout", "-q", "-b", "feat")
	put(t, dir, "src/a.ts", "ok\nmore\n")
	commit(t, dir, "feat")
	git(t, dir, "checkout", "-q", "main")
	// main drops eslint.config.js from the frame after the branch point.
	put(t, dir, ".github/CODEOWNERS", dropped)
	commit(t, dir, "main drops entry")
	git(t, dir, "checkout", "-q", "feat")
	// feat drops it too, then edits the file: only the merge-base still frames it.
	put(t, dir, ".github/CODEOWNERS", dropped)
	put(t, dir, "eslint.config.js", "// eslint-disable\n")
	commit(t, dir, "feat drops entry and touches eslint config")
	// Three-dot: the base is the merge-base, whose frame has the entry, so the
	// file is a frame change and its banned text is not scanned. Using main
	// (the left side) instead would make it a plain file with a violation.
	r, err := Check(dir, gitdiff.Range, "main...feat")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.FrameChanges, []string{".github/CODEOWNERS", "eslint.config.js"}) || r.Failed() {
		t.Fatalf("three-dot: %+v", r)
	}
	// Two-dot: left is main itself, whose frame lacks the entry, as does the
	// head's: the file is not frame and its banned text is reported.
	r, err = Check(dir, gitdiff.Range, "main..feat")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Failed() || r.Violations[0].Path != "eslint.config.js" {
		t.Fatalf("two-dot: %+v", r)
	}
}

func TestCheckRangePinsReadRightSide(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".factory/json-pins.json", `[{"files":"tsconfig.json","key":"strict","value":true,"why":"strict"}]`)
	put(t, dir, "tsconfig.json", `{"strict":true}`)
	commit(t, dir, "pins")
	git(t, dir, "checkout", "-q", "-b", "feat")
	put(t, dir, "tsconfig.json", `{"strict":false}`)
	commit(t, dir, "weaken")
	git(t, dir, "checkout", "-q", "main") // worktree is clean/compliant; right side is not
	r, err := Check(dir, gitdiff.Range, "main..feat")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 1 || r.Violations[0].Rule != "pin:strict" {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckBaseCodeownersParseFailureIsConfigError(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".github/CODEOWNERS", "* @o\n") // broken at base
	commit(t, dir, "break")
	put(t, dir, ".github/CODEOWNERS", testCodeowners) // fixed in worktree
	_, err := Check(dir, gitdiff.Worktree, "")
	var ce *ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("want ConfigError, got %v", err)
	}
}

func TestCheckStagedReadsCodeownersFromIndex(t *testing.T) {
	dir := newRepo(t)
	put(t, dir, ".github/CODEOWNERS", "* @o\n") // unstaged breakage
	r, err := Check(dir, gitdiff.Staged, "")
	if err != nil {
		t.Fatalf("index CODEOWNERS is fine, got %v", err)
	}
	_ = r
	git(t, dir, "add", ".github/CODEOWNERS")
	var ce *ConfigError
	if _, err := Check(dir, gitdiff.Staged, ""); !errors.As(err, &ce) {
		t.Fatalf("want ConfigError, got %v", err)
	}
}
