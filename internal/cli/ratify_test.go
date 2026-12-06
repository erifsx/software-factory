package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/gitdiff"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/ratify"
)

const (
	tRepo = "acme/widgets"
	tPR   = 7
	tBase = "base1"
	tHead = "head1"
)

const ratifyOwners = "# factory:frame-begin\n" +
	"/.github/CODEOWNERS @alice\n" +
	"/.github/workflows/ @org/platform\n" +
	"/.factory/ @alice @mallory\n" +
	"/.claude/settings.json @alice\n" +
	"/.claude/hooks/ @alice\n" +
	"/AGENTS.md @alice\n" +
	"/Makefile @alice\n" +
	"/eslint.config.js @alice\n" +
	"# factory:frame-end\n"

type keys struct{ alice, bob, mallory string }

func genKeys(t *testing.T) keys {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Fatalf("ssh-keygen not available: %v", err)
	}
	dir := t.TempDir()
	gen := func(name string) string {
		p := filepath.Join(dir, name)
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", p).CombinedOutput(); err != nil {
			t.Fatalf("keygen: %v: %s", err, out)
		}
		return p
	}
	return keys{alice: gen("alice"), bob: gen("bob"), mallory: gen("mallory")}
}

func signerLine(t *testing.T, principal, key string) string {
	t.Helper()
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return principal + " " + strings.TrimSpace(string(pub)) + "\n"
}

// newFakePR builds a fake with PR 7: base has CODEOWNERS, allowed_signers and
// .factory/rules.json; head modifies rules.json and src/main.go.
func newFakePR(t *testing.T, allowed string) *github.Fake {
	t.Helper()
	f := github.NewFake()
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: ".factory/rules.json", Status: 'M'},
		gitdiff.Change{Path: "src/main.go", Status: 'M'},
	)
	for _, ref := range []string{tBase, tHead} {
		f.SetFile(tRepo, ref, ".github/CODEOWNERS", ratifyOwners)
		f.SetFile(tRepo, ref, ".factory/allowed_signers", allowed)
		f.SetFile(tRepo, ref, "src/main.go", "package main // "+ref+"\n")
	}
	f.SetFile(tRepo, tBase, ".factory/rules.json", `{"v":1}`)
	f.SetFile(tRepo, tHead, ".factory/rules.json", `{"v":2}`)
	f.Login = "alice" // the token's user: ratify posts as alice by default
	return f
}

// useFake makes commands use f; the returned pointer holds the host they
// asked for. It clears the environment that selects a host or repo.
func useFake(t *testing.T, f *github.Fake) *ghhost.Host {
	t.Helper()
	for _, v := range []string{"GH_HOST", "GITHUB_SERVER_URL", "GITHUB_API_URL", "GITHUB_REPOSITORY"} {
		t.Setenv(v, "")
	}
	var got ghhost.Host
	old := newGitHubClient
	newGitHubClient = func(h ghhost.Host) (github.Client, error) { got = h; return f, nil }
	t.Cleanup(func() { newGitHubClient = old })
	return &got
}

func runFactory(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	root := NewRoot(&out)
	root.SetErr(&errb)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		var ee *ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("non-exit error: %v", err)
		}
		code = ee.Code
	}
	return code, out.String(), errb.String()
}

var codeRE = regexp.MustCompile(`(?m)^code: ([0-9a-f]{8})$`)

func listCode(t *testing.T) string {
	t.Helper()
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo)
	if code != 0 {
		t.Fatalf("list exit %d: %s%s", code, out, errOut)
	}
	m := codeRE.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no code in output:\n%s", out)
	}
	return m[1]
}

func signArgs(c, key, as string) []string {
	return []string{"frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "file:" + key, "--as", as}
}

func lastCheck(t *testing.T, f *github.Fake) github.CheckRunCall {
	t.Helper()
	if len(f.CheckRuns) == 0 {
		t.Fatal("no check run created")
	}
	s := f.CheckRuns[len(f.CheckRuns)-1]
	if s.Repo != tRepo || s.Name != "factory/frame" {
		t.Fatalf("status %+v", s)
	}
	return s
}

func runVerify(t *testing.T) (int, string) {
	t.Helper()
	code, out, errOut := runFactory(t, "frame", "verify", "--pr", "7", "--repo", tRepo)
	return code, out + errOut
}

// postSigned posts a ratify comment for the fake's current payload signed by key as principal.
func postSigned(t *testing.T, f *github.Fake, key, principal string) {
	t.Helper()
	pf, err := buildPayload(f, tRepo, tPR)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pf.payload.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := ratify.FileSigner{KeyPath: key}.Sign(c)
	if err != nil {
		t.Fatal(err)
	}
	body, err := ratify.FormatComment(ratify.Ratification{Principal: principal, Payload: pf.payload, Sig: sig})
	if err != nil {
		t.Fatal(err)
	}
	f.AddComment(tRepo, tPR, principal, body)
}

func TestRatifyListPrintsCode(t *testing.T) {
	f := newFakePR(t, "")
	f.SetFile(tRepo, tHead, ".github/CODEOWNERS", strings.Replace(ratifyOwners, "/Makefile @alice\n", "/Makefile @alice\n/src/ @alice\n", 1))
	useFake(t, f)
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	for _, want := range []string{".factory/rules.json", "@alice", "@mallory", "https://github.com/acme/widgets/pull/7/files", "before: 100644 blob ", "after:  100644 blob "} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if !codeRE.MatchString(out) {
		t.Errorf("no code line:\n%s", out)
	}
	if !strings.Contains(out, "newly framed (covered by the CODEOWNERS signature): src/main.go") {
		t.Errorf("newly framed path not listed:\n%s", out)
	}
	if len(f.Posted) != 0 {
		t.Errorf("list mode posted comments: %v", f.Posted)
	}
}

func TestRatifyListNoFrameChanges(t *testing.T) {
	f := newFakePR(t, "")
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: "src/main.go", Status: 'M'})
	useFake(t, f)
	code, out, _ := runFactory(t, "frame", "ratify", "7", "--repo", tRepo)
	if code != 0 || !strings.Contains(out, "no frame changes") || codeRE.MatchString(out) {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestRatifySignCodeMismatch(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	useFake(t, f)
	old := listCode(t)
	// The PR is pushed again: same frame file, new content.
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: "head2"},
		gitdiff.Change{Path: ".factory/rules.json", Status: 'M'})
	f.SetFile(tRepo, "head2", ".factory/rules.json", `{"v":3}`)
	code, out, errOut := runFactory(t, signArgs(old, k.alice, "alice")...)
	if code == 0 || !strings.Contains(out+errOut, "frame changed since listing; re-run without --sign") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if len(f.Posted) != 0 {
		t.Fatalf("posted despite mismatch: %v", f.Posted)
	}
}

func TestRatifySignRefusesUnenrolledKey(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	useFake(t, f)
	c := listCode(t)
	code, out, errOut := runFactory(t, signArgs(c, k.bob, "alice")...)
	if code == 0 || !strings.Contains(out+errOut, "allowed_signers") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if len(f.Posted) != 0 {
		t.Fatalf("posted with an unenrolled key: %v", f.Posted)
	}
}

func TestVerifySetsSuccess(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	f.Labels[github.Key(tRepo, tPR)] = []string{"factory:frame-unsigned", "keep"}
	f.Login = "alice" // the signer posts with their own GitHub account
	useFake(t, f)
	c := listCode(t)
	if code, out, errOut := runFactory(t, signArgs(c, k.alice, "alice")...); code != 0 {
		t.Fatalf("sign exit %d: %s%s", code, out, errOut)
	}
	if len(f.Posted) != 1 {
		t.Fatalf("want one posted comment, got %d", len(f.Posted))
	}
	code, out := runVerify(t)
	if code != 0 {
		t.Fatalf("verify exit %d: %s", code, out)
	}
	s := lastCheck(t, f)
	if s.SHA != tHead || s.Conclusion != "success" || s.Title != "frame changes ratified" {
		t.Fatalf("status %+v", s)
	}
	if got := f.Labels[github.Key(tRepo, tPR)]; len(got) != 1 || got[0] != "keep" {
		t.Fatalf("labels %v", got)
	}
}

func TestVerifyNoFrameChanges(t *testing.T) {
	f := newFakePR(t, "")
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: "src/main.go", Status: 'M'})
	useFake(t, f)
	code, out := runVerify(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	s := lastCheck(t, f)
	if s.Conclusion != "success" || s.Title != "no frame changes" || s.SHA != tHead {
		t.Fatalf("status %+v", s)
	}
}

func TestVerifyUsesBaseAllowedSigners(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	// The PR enrolls mallory (a listed owner of /.factory/) in its own head.
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: ".factory/rules.json", Status: 'M'},
		gitdiff.Change{Path: ".factory/allowed_signers", Status: 'M'})
	f.SetFile(tRepo, tHead, ".factory/allowed_signers", signerLine(t, "alice", k.alice)+signerLine(t, "mallory", k.mallory))
	useFake(t, f)
	postSigned(t, f, k.mallory, "mallory")
	code, out := runVerify(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	s := lastCheck(t, f)
	if s.Conclusion != "failure" || !strings.Contains(s.Title, ".factory/allowed_signers") {
		t.Fatalf("status %+v", s)
	}
}

func TestVerifyRejectsNonOwnerSigner(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice)+signerLine(t, "bob", k.bob))
	useFake(t, f)
	postSigned(t, f, k.bob, "bob")
	if code, out := runVerify(t); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if s := lastCheck(t, f); s.Conclusion != "failure" || s.Title != "unsigned: .factory/rules.json" {
		t.Fatalf("status %+v", s)
	}
}

func TestVerifyUnsignedLabels(t *testing.T) {
	f := newFakePR(t, "")
	useFake(t, f)
	code, out := runVerify(t)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	s := lastCheck(t, f)
	if s.SHA != tHead || s.Conclusion != "failure" || s.Title != "unsigned: .factory/rules.json" ||
		!strings.Contains(s.Summary, "- `.factory/rules.json`") {
		t.Fatalf("check run %+v", s)
	}
	got := f.Labels[github.Key(tRepo, tPR)]
	if len(got) != 1 || got[0] != "factory:frame-unsigned" {
		t.Fatalf("labels %v", got)
	}
}

func TestVerifyRenameOutOfFrame(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: "tmp.js", OldPath: "eslint.config.js", Status: 'R'})
	f.SetFile(tRepo, tBase, "eslint.config.js", "export default []\n")
	f.SetFile(tRepo, tHead, "tmp.js", "export default []\n")
	useFake(t, f)
	pf, err := buildPayload(f, tRepo, tPR)
	if err != nil {
		t.Fatal(err)
	}
	if len(pf.payload.Files) != 1 || pf.payload.Files[0].Path != "eslint.config.js" ||
		pf.payload.Files[0].Before == "" || pf.payload.Files[0].After != "" {
		t.Fatalf("payload files %+v", pf.payload.Files)
	}
	if _, out := runVerify(t); lastCheck(t, f).Title != "unsigned: eslint.config.js" {
		t.Fatalf("status %+v\n%s", lastCheck(t, f), out)
	}
	postSigned(t, f, k.alice, "alice")
	runVerify(t)
	if s := lastCheck(t, f); s.Conclusion != "success" {
		t.Fatalf("status %+v", s)
	}
}

func TestVerifyTruncatesDescription(t *testing.T) {
	f := newFakePR(t, "")
	var changes []gitdiff.Change
	for i := 0; i < 20; i++ {
		changes = append(changes, gitdiff.Change{Path: ".factory/a-rather-long-rule-file-name-" + strings.Repeat("é", 5) + string(rune('a'+i)) + ".json", Status: 'A'})
	}
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead}, changes...)
	useFake(t, f)
	runVerify(t)
	s := lastCheck(t, f)
	if s.Conclusion != "failure" || !strings.HasPrefix(s.Title, "unsigned: .factory/") ||
		utf8.RuneCountInString(s.Title) > 140 || !utf8.ValidString(s.Title) {
		t.Fatalf("status %+v (%d runes)", s, utf8.RuneCountInString(s.Title))
	}
	for _, c := range changes {
		if !strings.Contains(s.Summary, "- `"+c.Path+"`\n") {
			t.Fatalf("summary lacks %s:\n%s", c.Path, s.Summary)
		}
	}
}

func TestVerifyMissingBaseCodeowners(t *testing.T) {
	f := newFakePR(t, "")
	f.SetFile(tRepo, tBase, ".github/CODEOWNERS", "* @alice\n") // no frame markers
	useFake(t, f)
	code, _ := runVerify(t)
	if code == 0 {
		t.Fatal("want non-zero exit on invalid base CODEOWNERS")
	}
	if s := lastCheck(t, f); s.Conclusion != "failure" || s.Title != "base CODEOWNERS missing or invalid" {
		t.Fatalf("status %+v", s)
	}
}

// A base frame lacking a required entry cannot judge the PR: verify fails closed.
func TestVerifyBaseFrameMissingRequired(t *testing.T) {
	f := newFakePR(t, "")
	f.SetFile(tRepo, tBase, ".github/CODEOWNERS", strings.Replace(ratifyOwners, "/Makefile @alice\n", "", 1))
	useFake(t, f)
	code, out := runVerify(t)
	if code != 3 || !strings.Contains(out, "/Makefile") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if s := lastCheck(t, f); s.Conclusion != "failure" || s.Title != "base frame missing required entries" || s.SHA != tHead {
		t.Fatalf("status %+v", s)
	}
}

// Paths in check run text go through display(), so a crafted name cannot
// forge lines in the check run.
func TestUnsignedCheckRunTextQuotesPaths(t *testing.T) {
	paths := []string{"a\nforged", "b"}
	if d := unsignedDescription(paths); d != `unsigned: "a\nforged", b` {
		t.Errorf("description %q", d)
	}
	if s := unsignedSummary(7, paths); !strings.Contains(s, "- `\"a\\nforged\"`\n") || strings.Contains(s, "a\nforged") {
		t.Errorf("summary %q", s)
	}
	if s := unsignedSummary(7, paths); !strings.HasSuffix(s, "\nRatifications count only when posted by the signer's own GitHub account.\n") {
		t.Errorf("summary lacks the author rule: %q", s)
	}
}

func TestParseRemote(t *testing.T) {
	for in, want := range map[string][2]string{
		"git@github.com:Acme/Widgets.git":                {"github.com", "acme/widgets"},
		"https://github.com/acme/widgets":                {"github.com", "acme/widgets"},
		"https://github.com/acme/widgets.git\n":          {"github.com", "acme/widgets"},
		"ssh://git@github.com/acme/widgets.git":          {"github.com", "acme/widgets"},
		"https://x@github.com/acme/my.repo.git":          {"github.com", "acme/my.repo"},
		"git@github.com:acme/widgets":                    {"github.com", "acme/widgets"},
		"https://GHES.corp.example/acme/widgets.git":     {"ghes.corp.example", "acme/widgets"},
		"https://ghes.corp.example:8443/acme/widgets":    {"ghes.corp.example:8443", "acme/widgets"},
		"ssh://git@ghes.corp.example:2222/acme/w.git":    {"ghes.corp.example", "acme/w"},
		"git@ghes.corp.example:acme/w.git":               {"ghes.corp.example", "acme/w"},
		"https://github.com.evil.example/acme/w":         {"github.com.evil.example", "acme/w"}, // the host is data
		"https://ghes.corp.example/acme/widgets/extra":   {},
		"https://ghes.corp.example/acme/widgets?x=1":     {},
		"https://ghes.corp.example/acme/widgets#x":       {},
		"https://ghes.corp.example/acme/../widgets.git":  {},
		"ssh://git@ghes.corp.example/acme/widgets/extra": {},
		"git@ghes.corp.example:acme/widgets/extra":       {},
		"git@ghes.corp.example:/acme/widgets":            {},
		"ftp://ghes.corp.example/acme/widgets":           {},
		"https://ghes.corp.example:99999/acme/w":         {},
		"/local/acme/widgets":                            {},
		"":                                               {},
	} {
		host, repo, err := parseRemote(in)
		if want[0] == "" {
			if err == nil {
				t.Errorf("%q: want error, got %q %q", in, host, repo)
			}
			continue
		}
		if err != nil || host != want[0] || repo != want[1] {
			t.Errorf("%q: got %q %q, %v; want %q", in, host, repo, err, want)
		}
	}
}

func TestRatifyListLinkUsesHost(t *testing.T) {
	f := newFakePR(t, "")
	got := useFake(t, f)
	code, out, errOut := runFactory(t, "--host", "ghes.corp.example", "frame", "ratify", "7", "--repo", tRepo)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if !strings.Contains(out, "https://ghes.corp.example/acme/widgets/pull/7/files") || strings.Contains(out, "github.com") {
		t.Fatalf("link:\n%s", out)
	}
	if got.Web != "ghes.corp.example" || got.APIBase != "https://ghes.corp.example/api/v3/" || got.Source != ghhost.SourceFlag {
		t.Fatalf("client host %+v", *got)
	}
}

func TestHostFromEnvAndBadHost(t *testing.T) {
	f := newFakePR(t, "")
	got := useFake(t, f)
	t.Setenv("GITHUB_SERVER_URL", "https://ghes.corp.example")
	t.Setenv("GITHUB_API_URL", "https://ghes.corp.example/api/v3")
	if code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo); code != 0 || !strings.Contains(out, "https://ghes.corp.example/acme/widgets/pull/7/files") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if *got != (ghhost.Host{Web: "ghes.corp.example", APIBase: "https://ghes.corp.example/api/v3/", Source: ghhost.SourceServerURL}) {
		t.Fatalf("client host %+v", *got)
	}
	if code, _, errOut := runFactory(t, "--host", "https://x", "frame", "ratify", "7", "--repo", tRepo); code != exitConfig || !strings.Contains(errOut, "invalid GitHub host") {
		t.Fatalf("bad host: exit %d: %s", code, errOut)
	}
}

func TestPayloadBindsModeAndType(t *testing.T) {
	for name, set := range map[string]func(f *github.Fake){
		"symlink with identical content": func(f *github.Fake) {
			f.SetEntry(tRepo, tHead, ".factory/rules.json", "120000 blob", `{"v":1}`)
		},
		"mode only": func(f *github.Fake) {
			f.SetEntry(tRepo, tHead, ".factory/rules.json", "100755 blob", `{"v":1}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePR(t, "")
			set(f)
			pf, err := buildPayload(f, tRepo, tPR)
			if err != nil {
				t.Fatal(err)
			}
			fh := pf.payload.Files[0]
			if fh.Path != ".factory/rules.json" || fh.Before == "" || fh.After == "" || fh.Before == fh.After {
				t.Fatalf("file %+v", fh)
			}
		})
	}
}

// noSuccess fails the test if any success check run was created.
func noSuccess(t *testing.T, f *github.Fake) {
	t.Helper()
	for _, s := range f.CheckRuns {
		if s.Conclusion == "success" {
			t.Fatalf("success check run created: %+v", s)
		}
	}
}

func TestVerifyPRChangedDuringCheck(t *testing.T) {
	for _, at := range []string{"Entry", "Comments"} {
		t.Run(at, func(t *testing.T) {
			k := genKeys(t)
			f := newFakePR(t, signerLine(t, "alice", k.alice))
			useFake(t, f)
			postSigned(t, f, k.alice, "alice") // valid for head1
			moved := false
			f.Hook = func(method string) {
				if method == at && !moved {
					moved = true
					f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: "head2"},
						gitdiff.Change{Path: ".factory/rules.json", Status: 'M'})
					f.SetFile(tRepo, "head2", ".factory/rules.json", `{"v":3}`)
				}
			}
			code, out := runVerify(t)
			if code != 3 || !moved {
				t.Fatalf("exit %d moved=%v: %s", code, moved, out)
			}
			noSuccess(t, f)
			if s := lastCheck(t, f); s.SHA != tHead || s.Conclusion != "failure" || s.Title != "PR changed during check; re-run" {
				t.Fatalf("status %+v", s)
			}
		})
	}
}

func TestVerifyAPIErrorsFailClosed(t *testing.T) {
	for _, method := range []string{"Entry", "FileAt", "Compare", "Comments", "TeamMembers", "AddLabels", "CreateCheckRun"} {
		t.Run(method, func(t *testing.T) {
			k := genKeys(t)
			f := newFakePR(t, signerLine(t, "alice", k.alice))
			// A team-owned change with alice's signature makes Evaluate ask for team members.
			f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
				gitdiff.Change{Path: ".github/workflows/ci.yml", Status: 'A'})
			f.SetFile(tRepo, tHead, ".github/workflows/ci.yml", "on: push\n")
			useFake(t, f)
			if method == "TeamMembers" {
				postSigned(t, f, k.alice, "alice")
			}
			f.Err[method] = errors.New("api down")
			code, out := runVerify(t)
			if code != 3 || !strings.Contains(out, "api down") {
				t.Fatalf("exit %d: %s", code, out)
			}
			noSuccess(t, f)
			if method != "CreateCheckRun" {
				if s := lastCheck(t, f); s.SHA != tHead || s.Conclusion != "failure" {
					t.Fatalf("status %+v", s)
				}
			}
		})
	}
}

func TestVerifyComparisonShorterThanPR(t *testing.T) {
	f := newFakePR(t, "")
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead, ChangedFiles: 3},
		gitdiff.Change{Path: "src/main.go", Status: 'M'})
	useFake(t, f)
	if code, out := runVerify(t); code != 3 {
		t.Fatalf("exit %d: %s", code, out)
	}
	noSuccess(t, f)
}

func TestVerifyBaseControlFilesMustBeRegular(t *testing.T) {
	f := newFakePR(t, "")
	f.SetEntry(tRepo, tBase, ".github/CODEOWNERS", "120000 blob", ratifyOwners)
	useFake(t, f)
	if code, _ := runVerify(t); code != 3 {
		t.Fatalf("exit %d", code)
	}
	if s := lastCheck(t, f); s.Conclusion != "failure" || s.Title != "base CODEOWNERS missing or invalid" {
		t.Fatalf("status %+v", s)
	}

	f = newFakePR(t, "")
	f.SetEntry(tRepo, tBase, ".factory/allowed_signers", "120000 blob", "anything")
	useFake(t, f)
	if code, _ := runVerify(t); code != 3 {
		t.Fatalf("allowed_signers symlink: exit %d", code)
	}
	noSuccess(t, f)
}

func TestUnsignedSummaryCapped(t *testing.T) {
	var paths []string
	for i := 0; i < 2000; i++ {
		paths = append(paths, fmt.Sprintf(".factory/%s-%04d.json", strings.Repeat("x", 60), i))
	}
	s := unsignedSummary(7, paths)
	if utf8.RuneCountInString(s) > maxSummary {
		t.Fatalf("summary has %d runes", utf8.RuneCountInString(s))
	}
	if !strings.Contains(s, "- `"+paths[0]+"`\n") || strings.Contains(s, paths[len(paths)-1]) {
		t.Fatal("summary should list the first paths and drop the last")
	}
	if !regexp.MustCompile(`- … \d+ more\n`).MatchString(s) || !strings.Contains(s, "factory frame ratify 7") {
		t.Fatalf("summary tail:\n%s", s[len(s)-200:])
	}
	if short := unsignedSummary(7, paths[:2]); strings.Contains(short, "more") {
		t.Fatalf("short summary truncated:\n%s", short)
	}
}

func TestVerifyFinalCheckRunErrorExits3(t *testing.T) {
	f := newFakePR(t, "")
	useFake(t, f)
	f.Err["CreateCheckRun"] = errors.New("api down")
	code, out := runVerify(t)
	if code != 3 || !strings.Contains(out, "creating the factory/frame check run failed: api down") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestUnparseableOriginNeedsHost(t *testing.T) {
	f := newFakePR(t, "")
	got := useFake(t, f)
	t.Chdir(gitRepo(t, "/srv/git/widgets.git"))
	code, _, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo)
	if code != exitConfig || !strings.Contains(errOut, `cannot determine the GitHub host from origin "/srv/git/widgets.git": pass --host`) || got.Web != "" {
		t.Fatalf("exit %d, host %+v: %s", code, *got, errOut)
	}
	if code, out, errOut := runFactory(t, "--host", "ghes.corp.example", "frame", "ratify", "7", "--repo", tRepo); code != 0 {
		t.Fatalf("with --host: exit %d: %s%s", code, out, errOut)
	}
}

// A valid signature counts only in a comment its principal posted: the same
// comment reposted by another account is ignored.
func TestVerifyIgnoresRatificationPostedByAnotherUser(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	useFake(t, f)
	postSigned(t, f, k.alice, "alice")
	// mallory reposts alice's valid ratification under her own account.
	cs := f.PRComments[github.Key(tRepo, tPR)]
	f.PRComments[github.Key(tRepo, tPR)] = nil
	f.AddComment(tRepo, tPR, "mallory", cs[len(cs)-1].Body)
	if code, out := runVerify(t); code != 0 || lastCheck(t, f).Conclusion != "failure" {
		t.Fatalf("verify exit %d check %+v: %s", code, lastCheck(t, f), out)
	}
}

// On a public repo anyone can comment: junk ratify comments from a non-owner
// must not use up the verify budget and block the owner's valid signature.
func TestVerifyForeignJunkCommentsCannotBlock(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	pf, err := buildPayload(f, tRepo, tPR)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		sig := fmt.Sprintf("-----BEGIN SSH SIGNATURE-----\nJUNK%d\n-----END SSH SIGNATURE-----\n", i)
		body, err := ratify.FormatComment(ratify.Ratification{Principal: "alice", Payload: pf.payload, Sig: []byte(sig)})
		if err != nil {
			t.Fatal(err)
		}
		f.AddComment(tRepo, tPR, "troll", body)
	}
	postSigned(t, f, k.alice, "alice")
	useFake(t, f)
	if code, out := runVerify(t); code != 0 {
		t.Fatalf("verify exit %d: %s", code, out)
	}
	if s := lastCheck(t, f); s.Conclusion != "success" {
		t.Fatalf("check run %+v", s)
	}
}

// --as defaults to the token's user.
func TestRatifySignDefaultsAsToLogin(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	useFake(t, f)
	c := listCode(t)
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "file:"+k.alice)
	if code != 0 || len(f.Posted) != 1 || !strings.Contains(f.Posted[0], "principal: alice") ||
		!strings.Contains(out, "posted ratification by alice") {
		t.Fatalf("exit %d posted %v: %s%s", code, f.Posted, out, errOut)
	}
	if code, out := runVerify(t); code != 0 || lastCheck(t, f).Conclusion != "success" {
		t.Fatalf("verify exit %d: %s", code, out)
	}
}

// Without --as, a /user failure is an error and nothing is posted.
func TestRatifySignLoginUnknownNeedsAs(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	useFake(t, f)
	c := listCode(t)
	f.Err["UserLogin"] = errors.New("401 Bad credentials")
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "file:"+k.alice)
	if code != 3 || !strings.Contains(errOut, "cannot determine your GitHub login; pass --as") || len(f.Posted) != 0 {
		t.Fatalf("exit %d posted %v: %s%s", code, f.Posted, out, errOut)
	}
}
