package cli

import (
	"errors"
	"strings"
	"testing"

	"software-factory/internal/gitdiff"
	"software-factory/internal/github"
)

const (
	aBefore = "b0b0b0b0b0b0"
	aAfter  = "a1a1a1a1a1a1a1a1"
	aCommit = "c1c1c1c1"
)

// auditFake builds a push b0..a1 of one commit that changes the given paths,
// with the frame at b0.
func auditFake(t *testing.T, paths ...string) *github.Fake {
	t.Helper()
	f := newFakePR(t, "")
	f.SetFile(tRepo, aBefore, ".github/CODEOWNERS", ratifyOwners)
	var changes []gitdiff.Change
	for _, p := range paths {
		changes = append(changes, gitdiff.Change{Path: p, Status: 'M'})
	}
	f.AddRange(tRepo, aBefore, aAfter, []string{aCommit}, changes...)
	return f
}

func auditRun(t *testing.T, f *github.Fake) (int, string) {
	t.Helper()
	useFake(t, f)
	code, out, errOut := runFactory(t, "frame", "audit", "--before", aBefore, "--after", aAfter, "--repo", tRepo)
	return code, out + errOut
}

func mergedPR() github.PR {
	return github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead, Merged: true}
}

func oneIssue(t *testing.T, f *github.Fake) github.IssueCall {
	t.Helper()
	if len(f.Issues) != 1 {
		t.Fatalf("want 1 issue, got %+v", f.Issues)
	}
	is := f.Issues[0]
	if len(is.Labels) != 1 || is.Labels[0] != "factory:frame-audit" {
		t.Fatalf("labels %v", is.Labels)
	}
	return is
}

func TestAuditDirectPush(t *testing.T) {
	f := auditFake(t, "Makefile", "src/a.go")
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	is := oneIssue(t, f)
	if is.Title != "Unsigned frame change landed: a1a1a1a" {
		t.Fatalf("title %q", is.Title)
	}
	for _, want := range []string{"`Makefile`", "pushed directly (no pull request)",
		"https://github.com/acme/widgets/commit/" + aAfter, "docs/factory/break-glass.md"} {
		if !strings.Contains(is.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, is.Body)
		}
	}
	if strings.Contains(is.Body, "src/a.go") {
		t.Errorf("non-frame path listed:\n%s", is.Body)
	}
}

func TestAuditRatifiedPR(t *testing.T) {
	k := genKeys(t)
	f := auditFake(t, ".factory/rules.json")
	f.SetFile(tRepo, tBase, ".factory/allowed_signers", signerLine(t, "alice", k.alice))
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	postSigned(t, f, k.alice, "alice")
	if code, out := auditRun(t, f); code != 0 || len(f.Issues) != 0 {
		t.Fatalf("exit %d issues %+v: %s", code, f.Issues, out)
	}
}

func TestAuditUnratifiedPR(t *testing.T) {
	f := auditFake(t, ".factory/rules.json")
	f.AddCommitPRs(tRepo, aCommit, mergedPR(), mergedPR()) // duplicate is deduped
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	is := oneIssue(t, f)
	for _, want := range []string{"#7", "/pull/7", "`.factory/rules.json`", "/commit/" + aAfter, "break-glass.md"} {
		if !strings.Contains(is.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, is.Body)
		}
	}
	if strings.HasPrefix(is.Title, "[signers]") {
		t.Errorf("title %q", is.Title)
	}
}

func TestAuditSignersChanged(t *testing.T) {
	f := auditFake(t, ".factory/allowed_signers")
	f.AddPR(tRepo, mergedPR(), gitdiff.Change{Path: ".factory/allowed_signers", Status: 'M'})
	f.SetFile(tRepo, tHead, ".factory/allowed_signers", "mallory ssh-ed25519 AAAA\n")
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if is := oneIssue(t, f); !strings.HasPrefix(is.Title, "[signers] Unsigned frame change landed: ") {
		t.Fatalf("title %q", is.Title)
	}
}

func TestAuditSignersDirectPush(t *testing.T) {
	f := auditFake(t, ".factory/allowed_signers")
	auditRun(t, f)
	if is := oneIssue(t, f); !strings.HasPrefix(is.Title, "[signers] ") {
		t.Fatalf("title %q", is.Title)
	}
}

func TestAuditNonFrame(t *testing.T) {
	f := auditFake(t, "src/a.go", "README.md")
	code, out := auditRun(t, f)
	if code != 0 || len(f.Issues) != 0 || !strings.Contains(out, "no frame changes") {
		t.Fatalf("exit %d issues %+v: %s", code, f.Issues, out)
	}
}

func TestAuditNewBranchSkips(t *testing.T) {
	f := auditFake(t, "Makefile")
	useFake(t, f)
	code, out, _ := runFactory(t, "frame", "audit", "--before", strings.Repeat("0", 40), "--after", aAfter, "--repo", tRepo)
	if code != 0 || len(f.Issues) != 0 || len(f.Calls) != 0 || !strings.Contains(out, "no previous commit; skipping audit") {
		t.Fatalf("exit %d calls %v: %s", code, f.Calls, out)
	}
}

func TestAuditPRCoversOnlySomeFramePaths(t *testing.T) {
	k := genKeys(t)
	f := auditFake(t, ".factory/rules.json", "Makefile")
	f.SetFile(tRepo, tBase, ".factory/allowed_signers", signerLine(t, "alice", k.alice))
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	postSigned(t, f, k.alice, "alice")
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	is := oneIssue(t, f)
	if !strings.Contains(is.Body, "`Makefile`") || strings.Contains(is.Body, "rules.json") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditMissingBeforeCodeownersFallsBack(t *testing.T) {
	f := auditFake(t, ".github/workflows/ci.yml", "src/a.go")
	delete(f.Contents, tRepo+"@"+aBefore+":.github/CODEOWNERS")
	code, out := auditRun(t, f)
	if code != 0 || !strings.Contains(out, "warning:") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if is := oneIssue(t, f); !strings.Contains(is.Body, ".github/workflows/ci.yml") || strings.Contains(is.Body, "src/a.go") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditRenameSourceCounts(t *testing.T) {
	f := auditFake(t)
	f.AddRange(tRepo, aBefore, aAfter, []string{aCommit}, gitdiff.Change{Path: "tmp.js", OldPath: "eslint.config.js", Status: 'R'})
	auditRun(t, f)
	if is := oneIssue(t, f); !strings.Contains(is.Body, "eslint.config.js") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditInternalErrorExits3WithoutIssue(t *testing.T) {
	for _, method := range []string{"PRsForCommit", "CompareCommits", "Comments", "OpenIssue"} {
		f := auditFake(t, ".factory/rules.json")
		f.AddCommitPRs(tRepo, aCommit, mergedPR())
		f.Err[method] = errors.New("boom")
		code, out := auditRun(t, f)
		if code != 3 || len(f.Issues) != 0 || !strings.Contains(out, "boom") {
			t.Errorf("%s: exit %d issues %+v: %s", method, code, f.Issues, out)
		}
	}
}
