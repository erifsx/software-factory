package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/task"
)

// fakeTask replaces task.Run and the image check for one test.
func fakeTask(t *testing.T, out task.Outcome, err error) *task.Options {
	t.Helper()
	useFake(t, github.NewFake())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var got task.Options
	old, oldEnsure := taskRun, ensureImage
	taskRun = func(_ context.Context, o task.Options, d task.Deps) (task.Outcome, error) {
		got = o
		if d.GH == nil || d.Runner == nil || d.Red == nil || d.Creds == nil || d.Push == nil {
			t.Errorf("incomplete deps: %+v", d)
		}
		return out, err
	}
	ensureImage = func(context.Context, string, bool) error { return nil }
	t.Cleanup(func() { taskRun, ensureImage = old, oldEnsure })
	return &got
}

func TestTaskPR(t *testing.T) {
	got := fakeTask(t, task.Outcome{RunID: "r1", Worktree: "/w", PR: 7, Warnings: []string{"frame changed"}}, nil)
	dir := gitRepo(t, "https://github.com/a/b.git")
	code, so, se := runFactory(t, "task", "12", "--agent", "codex", "--sandbox", "host", "--repo-dir", dir)
	if code != 0 {
		t.Fatalf("code %d\n%s\n%s", code, so, se)
	}
	if !strings.Contains(so, "https://github.com/a/b/pull/7") || !strings.Contains(so, "r1") || !strings.Contains(so, "/w") {
		t.Fatalf("stdout %q", so)
	}
	if !strings.Contains(se, "warning: frame changed") || !strings.Contains(se, "no filesystem isolation") {
		t.Fatalf("stderr %q", se)
	}
	if got.Issue != 12 || got.Agent != "codex" || got.Sandbox != "host" || got.Repo != "a/b" || got.RepoDir != dir {
		t.Fatalf("options %+v", *got)
	}
}

func TestTaskDefaultsToContainer(t *testing.T) {
	got := fakeTask(t, task.Outcome{PR: 1}, nil)
	dir := gitRepo(t, "https://github.com/a/b.git")
	if code, so, se := runFactory(t, "task", "3", "--repo-dir", dir); code != 0 {
		t.Fatalf("code %d\n%s\n%s", code, so, se)
	}
	if got.Sandbox != "container" {
		t.Fatalf("sandbox %q", got.Sandbox)
	}
}

func TestTaskBlocked(t *testing.T) {
	fakeTask(t, task.Outcome{RunID: "r", Blocked: "need a decision"}, nil)
	dir := gitRepo(t, "https://github.com/a/b.git")
	code, so, _ := runFactory(t, "task", "3", "--sandbox", "host", "--repo-dir", dir)
	if code != 2 || !strings.Contains(so, "need a decision") {
		t.Fatalf("code %d %q", code, so)
	}
}

func TestTaskRefusal(t *testing.T) {
	fakeTask(t, task.Outcome{}, errors.New("issue #3 has no acceptance criteria"))
	dir := gitRepo(t, "https://github.com/a/b.git")
	code, _, se := runFactory(t, "task", "3", "--sandbox", "host", "--repo-dir", dir)
	if code != 3 || !strings.Contains(se, "no acceptance criteria") {
		t.Fatalf("code %d %q", code, se)
	}
}

func TestTaskDockerDown(t *testing.T) {
	fakeTask(t, task.Outcome{PR: 1}, nil)
	ensureImage = func(context.Context, string, bool) error { return errors.New("no daemon") }
	dir := gitRepo(t, "https://github.com/a/b.git")
	code, _, se := runFactory(t, "task", "3", "--repo-dir", dir)
	if code != 3 || !strings.Contains(se, "factory doctor") {
		t.Fatalf("code %d %q", code, se)
	}
}

func TestTaskUsageErrors(t *testing.T) {
	fakeTask(t, task.Outcome{PR: 1}, nil)
	dir := gitRepo(t, "https://github.com/a/b.git")
	for name, args := range map[string][]string{
		"agent":   {"task", "3", "--agent", "gpt", "--repo-dir", dir},
		"sandbox": {"task", "3", "--sandbox", "vm", "--repo-dir", dir},
		"number":  {"task", "x", "--repo-dir", dir},
		"none":    {"task"},
	} {
		code, _, se := runFactory(t, args...)
		if code != 3 {
			t.Errorf("%s: code %d %q", name, code, se)
		}
		if name == "agent" && !strings.Contains(se, "claude, codex, opencode, bob") {
			t.Errorf("agent: %q", se)
		}
	}
}

func TestHostPushPlainRemote(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bare := t.TempDir()
	work := gitRepo(t, bare)
	for _, args := range [][]string{
		{"init", "-q", "--bare", bare},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", work, "branch", "-M", "factory/1-x"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	// A pre-push hook in the repo must not run (or block) the factory push.
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", work, "config", "core.hooksPath", hooks).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := hostPush(context.Background(), work, "factory/1-x"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", bare, "rev-parse", "--verify", "refs/heads/factory/1-x").CombinedOutput(); err != nil {
		t.Fatalf("branch not pushed: %v: %s", err, out)
	}
}

func TestPushArgs(t *testing.T) {
	got := pushArgs("https://github.com/a/b.git", "/repo", "factory/1-x")
	want := []string{"-C", "/repo", "-c", "core.hooksPath=/dev/null",
		"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential",
		"push", "-u", "origin", "factory/1-x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("https:\n got %q\nwant %q", got, want)
	}
	got = pushArgs("git@github.com:a/b.git", "/repo", "factory/1-x")
	want = []string{"-C", "/repo", "-c", "core.hooksPath=/dev/null", "push", "-u", "origin", "factory/1-x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plain:\n got %q\nwant %q", got, want)
	}
}

func TestHostPushNoPrompt(t *testing.T) {
	if got := pushEnv([]string{"A=1", "GIT_TERMINAL_PROMPT=1"}); !reflect.DeepEqual(got, []string{"A=1", "GIT_TERMINAL_PROMPT=0"}) {
		t.Fatalf("env %q", got)
	}
}

func TestTaskOutputIsStripped(t *testing.T) {
	const esc = "\x1b]0;pwned\x07\x1b[2J\r"
	dir := gitRepo(t, "https://github.com/a/b.git")
	fakeTask(t, task.Outcome{RunID: "r", Blocked: "need" + esc + " help", Warnings: []string{"w" + esc}}, nil)
	code, so, se := runFactory(t, "task", "3", "--sandbox", "host", "--repo-dir", dir)
	if code != 2 || strings.ContainsAny(so+se, "\x1b\x07\r") || !strings.Contains(so, "help") {
		t.Fatalf("code %d\nstdout %q\nstderr %q", code, so, se)
	}
	fakeTask(t, task.Outcome{RunID: "r"}, errors.New("verify failed:\n"+esc+"FAIL"))
	code, so, se = runFactory(t, "task", "3", "--sandbox", "host", "--repo-dir", dir)
	if code != 3 || strings.ContainsAny(so+se, "\x1b\x07\r") || !strings.Contains(se, "FAIL") {
		t.Fatalf("code %d\nstdout %q\nstderr %q", code, so, se)
	}
}

func TestTaskRepoMustMatchOrigin(t *testing.T) {
	for name, tc := range map[string]struct {
		origin string
		args   []string
		want   []string
	}{
		"other repo":   {"https://github.com/a/b.git", []string{"--repo", "c/d"}, []string{"a/b", "c/d"}},
		"other host":   {"https://github.com/a/b.git", []string{"--host", "ghes.example.com"}, []string{"github.com", "ghes.example.com"}},
		"not a remote": {"/some/local/path", []string{"--repo", "a/b"}, []string{"origin"}},
	} {
		t.Run(name, func(t *testing.T) {
			fakeTask(t, task.Outcome{PR: 1}, nil)
			called := false
			taskRun = func(context.Context, task.Options, task.Deps) (task.Outcome, error) {
				called = true
				return task.Outcome{PR: 1}, nil
			}
			dir := gitRepo(t, tc.origin)
			code, _, se := runFactory(t, append([]string{"task", "3", "--sandbox", "host", "--repo-dir", dir}, tc.args...)...)
			if code != 3 || called {
				t.Fatalf("code %d called %v %q", code, called, se)
			}
			for _, w := range tc.want {
				if !strings.Contains(se, w) {
					t.Errorf("stderr lacks %q: %q", w, se)
				}
			}
		})
	}
	// Case differences are not a mismatch.
	got := fakeTask(t, task.Outcome{PR: 1}, nil)
	dir := gitRepo(t, "git@GitHub.com:Acme/Widgets.git")
	if code, so, se := runFactory(t, "task", "3", "--sandbox", "host", "--repo-dir", dir, "--repo", "acme/widgets"); code != 0 {
		t.Fatalf("code %d %s %s", code, so, se)
	}
	if got.Repo != "acme/widgets" {
		t.Fatalf("repo %q", got.Repo)
	}
}

func TestTaskBobRefusedEarly(t *testing.T) {
	fakeTask(t, task.Outcome{PR: 1}, nil)
	called := false
	taskRun = func(context.Context, task.Options, task.Deps) (task.Outcome, error) {
		called = true
		return task.Outcome{}, nil
	}
	ensureImage = func(context.Context, string, bool) error { called = true; return nil }
	dir := gitRepo(t, "https://github.com/a/b.git")
	code, _, se := runFactory(t, "task", "3", "--agent", "bob", "--repo-dir", dir)
	if code != 3 || called || !strings.Contains(se, task.BobUnavailable) {
		t.Fatalf("code %d called %v %q", code, called, se)
	}
}

func TestTaskSandboxHelpSaysDevelopmentOnly(t *testing.T) {
	_, so, _ := runFactory(t, "task", "--help")
	if !strings.Contains(so, "development only") {
		t.Fatalf("help:\n%s", so)
	}
}
