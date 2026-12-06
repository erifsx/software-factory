package cli

import (
	"bytes"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/github"
)

func TestDoctorOutsideRepoFails(t *testing.T) {
	got := useFake(t, github.NewFake())
	var out bytes.Buffer
	root := NewRoot(&out)
	root.SetArgs([]string{"doctor", "--repo-dir", t.TempDir()})
	err := root.Execute()
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("run inside a factory-enabled git repo")) {
		t.Fatalf("%s", out.String())
	}
	if !strings.Contains(out.String(), "✓ github host — github.com (API https://api.github.com/)") {
		t.Fatalf("%s", out.String())
	}
	if got.Web != "" {
		t.Fatalf("client built without a repo: %+v", *got)
	}
}

// gitRepo makes a git repository with the given origin, isolated from the
// user's and system git configuration.
func gitRepo(t *testing.T, origin string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", origin}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

// The repo and host come from the origin remote of --repo-dir, not the cwd.
func TestDoctorUsesRepoDirRemote(t *testing.T) {
	dir := gitRepo(t, "git@ghes.corp.example:acme/widgets.git")
	f := github.NewFake()
	f.Err["DefaultBranch"] = errors.New("fake: no such repo")
	got := useFake(t, f)
	var out bytes.Buffer
	root := NewRoot(&out)
	root.SetArgs([]string{"doctor", "--repo-dir", dir})
	_ = root.Execute()
	if got.Web != "ghes.corp.example" || got.APIBase != "https://ghes.corp.example/api/v3/" || got.Source != ghhost.SourceOrigin {
		t.Fatalf("client host %+v\n%s", *got, out.String())
	}
	for _, want := range []string{
		"! github host — ghes.corp.example (API https://ghes.corp.example/api/v3/); GitHub Enterprise Server: ensure actions/checkout and actions/setup-go are available on this instance",
		"enforcement — could not determine enforcement mode: fake: no such repo",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// An origin that is not a GitHub remote URL fails the host check; no client is built.
func TestDoctorUnparseableOriginFails(t *testing.T) {
	dir := gitRepo(t, "/srv/git/widgets.git")
	got := useFake(t, github.NewFake())
	var out bytes.Buffer
	root := NewRoot(&out)
	root.SetArgs([]string{"doctor", "--repo-dir", dir})
	err := root.Execute()
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), `✗ github host — cannot determine the GitHub host from origin "/srv/git/widgets.git": pass --host`) {
		t.Fatalf("%s", out.String())
	}
	if got.Web != "" {
		t.Fatalf("client built: %+v", *got)
	}
}

func TestFlagErrorsExit3(t *testing.T) {
	for _, args := range [][]string{
		{"doctor", "--bogus"},
		{"keys", "--bogus"},
		{"keys", "add", "--bogus"},
	} {
		var out bytes.Buffer
		root := NewRoot(&out)
		root.SetArgs(args)
		err := root.Execute()
		var ee *ExitError
		if !errors.As(err, &ee) || ee.Code != 3 {
			t.Errorf("%v: err = %v\n%s", args, err, out.String())
		}
	}
}
