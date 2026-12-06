package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/gitdiff"
	"github.com/erifsx/software-factory/internal/github"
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
	f.SetFile(tRepo, aBefore, ".factory/allowed_signers", "") // bootstrapped
	var changes []gitdiff.Change
	for _, p := range paths {
		changes = append(changes, gitdiff.Change{Path: p, Status: 'M'})
	}
	f.AddRange(tRepo, aBefore, aAfter, []string{aCommit}, changes...)
	f.AddRange(tRepo, aAfter, aBefore, nil) // a plain push drops nothing
	// The PR landed as its head: the same frame bytes at the pushed commit.
	f.SetFile(tRepo, aAfter, ".factory/rules.json", `{"v":2}`)
	return f
}

func auditRun(t *testing.T, f *github.Fake) (int, string) {
	t.Helper()
	t.Setenv("GITHUB_REF_NAME", "")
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

func TestAuditIssueLinksUseHost(t *testing.T) {
	f := auditFake(t, ".factory/rules.json")
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	t.Setenv("GITHUB_REF_NAME", "")
	got := useFake(t, f)
	code, out, errOut := runFactory(t, "--host", "ghes.corp.example:8443", "frame", "audit", "--before", aBefore, "--after", aAfter, "--repo", tRepo)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	is := oneIssue(t, f)
	for _, want := range []string{
		"https://ghes.corp.example:8443/acme/widgets/pull/7",
		"https://ghes.corp.example:8443/acme/widgets/commit/" + aAfter,
		"https://ghes.corp.example:8443/acme/widgets/blob/" + aAfter + "/docs/factory/break-glass.md",
	} {
		if !strings.Contains(is.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, is.Body)
		}
	}
	if strings.Contains(is.Body, "github.com") {
		t.Errorf("body names github.com:\n%s", is.Body)
	}
	if got.Web != "ghes.corp.example:8443" {
		t.Errorf("client host %+v", *got)
	}
}

func TestAuditRatifiedPR(t *testing.T) {
	k := genKeys(t)
	f := auditFake(t, ".factory/rules.json")
	f.SetFile(tRepo, tBase, ".factory/allowed_signers", signerLine(t, "alice", k.alice))
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	postSigned(t, f, k.alice, "alice")
	if code, out := auditRun(t, f); code != 0 || len(f.Issues) != 0 || !strings.Contains(out, "frame changes are ratified") {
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
	if !strings.HasSuffix(is.Title, " (PR #7)") || !strings.Contains(is.Body, "`main`") {
		t.Errorf("title %q body:\n%s", is.Title, is.Body)
	}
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
	f.SetFile(tRepo, aAfter, ".factory/allowed_signers", "mallory ssh-ed25519 AAAA\n")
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

// A run-level error opens one best-effort "could not run" issue, then exits 3.
func TestAuditInternalErrorOpensIssueAndExits3(t *testing.T) {
	for _, method := range []string{"PRsForCommit", "CompareCommits", "Compare", "Entry", "DefaultBranch"} {
		f := auditFake(t, ".factory/rules.json")
		f.AddCommitPRs(tRepo, aCommit, mergedPR())
		f.Err[method] = errors.New("boom\nforged line")
		code, out := auditRun(t, f)
		if code != 3 || !strings.Contains(out, "boom") {
			t.Errorf("%s: exit %d: %s", method, code, out)
			continue
		}
		is := oneIssue(t, f)
		if is.Title != "Frame audit could not run: a1a1a1a" {
			t.Errorf("%s: title %q", method, is.Title)
		}
		for _, want := range []string{`"boom\nforged line"`, "https://github.com/acme/widgets/commit/" + aAfter} {
			if !strings.Contains(is.Body, want) {
				t.Errorf("%s: body lacks %q:\n%s", method, want, is.Body)
			}
		}
		if strings.Contains(is.Body, "\nforged line") {
			t.Errorf("%s: raw error text in body:\n%s", method, is.Body)
		}
	}
}

// When OpenIssue itself fails, the audit just exits 3.
func TestAuditOpenIssueErrorExits3(t *testing.T) {
	f := auditFake(t, ".factory/rules.json")
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	f.Err["OpenIssue"] = errors.New("boom")
	code, out := auditRun(t, f)
	if code != 3 || len(f.Issues) != 0 || !strings.Contains(out, "boom") {
		t.Fatalf("exit %d issues %+v: %s", code, f.Issues, out)
	}
}

// The bootstrap push introduces allowed_signers: there is no frame at
// --before to audit against.
func TestAuditBootstrapPushSkips(t *testing.T) {
	f := auditFake(t, ".github/CODEOWNERS", ".factory/allowed_signers", "Makefile")
	delete(f.Contents, tRepo+"@"+aBefore+":.factory/allowed_signers")
	f.SetFile(tRepo, aAfter, ".factory/allowed_signers", "alice ssh-ed25519 AAAA\n")
	code, out := auditRun(t, f)
	if code != 0 || len(f.Issues) != 0 || !strings.Contains(out, "frame not bootstrapped at "+aBefore+"; skipping audit") {
		t.Fatalf("exit %d issues %+v: %s", code, f.Issues, out)
	}
}

// allowed_signers missing on both sides is not a bootstrap push: the audit runs.
func TestAuditSignersMissingBothSidesAudits(t *testing.T) {
	f := auditFake(t, "Makefile")
	delete(f.Contents, tRepo+"@"+aBefore+":.factory/allowed_signers")
	code, out := auditRun(t, f)
	if code != 0 || strings.Contains(out, "skipping audit") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if is := oneIssue(t, f); !strings.Contains(is.Body, "`Makefile`") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditLaterDirectCommitToCoveredPath(t *testing.T) {
	k := genKeys(t)
	f := auditFake(t, ".factory/rules.json")
	f.SetFile(tRepo, tBase, ".factory/allowed_signers", signerLine(t, "alice", k.alice))
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	postSigned(t, f, k.alice, "alice")
	f.SetFile(tRepo, aAfter, ".factory/rules.json", `{"v":3}`) // differs from the PR head
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if is := oneIssue(t, f); !strings.Contains(is.Body, "`.factory/rules.json`") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditRatifiedPRLandedAsHeadCovers(t *testing.T) {
	k := genKeys(t)
	f := auditFake(t, ".factory/rules.json")
	f.SetFile(tRepo, tBase, ".factory/allowed_signers", signerLine(t, "alice", k.alice))
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	postSigned(t, f, k.alice, "alice")
	if code, out := auditRun(t, f); code != 0 || len(f.Issues) != 0 {
		t.Fatalf("exit %d issues %+v: %s", code, f.Issues, out)
	}
}

func TestAuditPROnOtherBranchDoesNotCover(t *testing.T) {
	k := genKeys(t)
	f := auditFake(t, ".factory/rules.json")
	f.SetFile(tRepo, tBase, ".factory/allowed_signers", signerLine(t, "alice", k.alice))
	pr := mergedPR()
	pr.BaseRef = "other"
	f.AddPR(tRepo, pr, gitdiff.Change{Path: ".factory/rules.json", Status: 'M'})
	f.AddCommitPRs(tRepo, aCommit, pr)
	postSigned(t, f, k.alice, "alice")
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if is := oneIssue(t, f); !strings.Contains(is.Body, "rules.json") || !strings.Contains(is.Body, "pushed directly") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditBranchFlag(t *testing.T) {
	f := auditFake(t, "Makefile")
	pr := mergedPR()
	pr.BaseRef = "release"
	f.AddCommitPRs(tRepo, aCommit, pr)
	useFake(t, f)
	code, out, _ := runFactory(t, "frame", "audit", "--before", aBefore, "--after", aAfter, "--repo", tRepo, "--branch", "release")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	// The PR is for "release", so it is evaluated (unsigned) and Makefile, which
	// its payload lacks, is reported as a direct push.
	if len(f.Issues) != 2 || !strings.Contains(f.Issues[1].Body, "`release`") || !strings.Contains(f.Issues[1].Body, "Makefile") {
		t.Fatalf("issues %+v", f.Issues)
	}
}

func TestAuditPREvaluationErrorIsReportedNotFatal(t *testing.T) {
	f := auditFake(t, ".factory/rules.json")
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	f.Err["Comments"] = errors.New("boom")
	code, out := auditRun(t, f)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	is := oneIssue(t, f)
	if !strings.Contains(is.Body, "could not evaluate PR #7") || !strings.Contains(is.Body, "boom") || !strings.Contains(is.Body, "rules.json") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditPRMissingBaseCodeownersIsReported(t *testing.T) {
	f := auditFake(t, ".factory/rules.json")
	delete(f.Contents, tRepo+"@"+tBase+":.github/CODEOWNERS")
	f.AddCommitPRs(tRepo, aCommit, mergedPR())
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if is := oneIssue(t, f); !strings.Contains(is.Body, "could not evaluate PR #7") {
		t.Fatalf("body:\n%s", is.Body)
	}
}

func TestAuditForcePushDroppedFramePath(t *testing.T) {
	f := auditFake(t)
	f.AddRange(tRepo, aBefore, aAfter, []string{aCommit})
	f.AddRange(tRepo, aAfter, aBefore, nil, gitdiff.Change{Path: "Makefile", Status: 'M'})
	if code, out := auditRun(t, f); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	is := oneIssue(t, f)
	if !strings.Contains(is.Body, "`Makefile`") || !strings.Contains(is.Body, "force-push removed/reverted changes") {
		t.Fatalf("body:\n%s", is.Body)
	}
}
