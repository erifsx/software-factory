package cli

import (
	"bytes"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"software-factory/internal/ghhost"
	"software-factory/internal/github"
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

// The repo and host come from the origin remote of --repo-dir, not the cwd.
func TestDoctorUsesRepoDirRemote(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@ghes.corp.example:acme/widgets.git"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	f := github.NewFake()
	f.Err["RepoPrivate"] = errors.New("fake: no such repo")
	got := useFake(t, f)
	var out bytes.Buffer
	root := NewRoot(&out)
	root.SetArgs([]string{"doctor", "--repo-dir", dir})
	_ = root.Execute()
	if *got != ghhost.ForHost("ghes.corp.example") {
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
