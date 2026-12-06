package cli

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/gitdiff"
	"github.com/erifsx/software-factory/internal/github"
)

// statusComments returns the PR's comments that carry the status marker.
func statusComments(f *github.Fake) []github.Comment {
	var out []github.Comment
	for _, c := range f.PRComments[github.Key(tRepo, tPR)] {
		if isStatusComment(c.Body) {
			out = append(out, c)
		}
	}
	return out
}

func mustVerify(t *testing.T) string {
	t.Helper()
	code, out, errOut := runFactory(t, "frame", "verify", "--pr", "7", "--repo", tRepo)
	if code != 0 {
		t.Fatalf("verify exit %d: %s%s", code, out, errOut)
	}
	return errOut
}

func TestVerifyUnsignedCreatesStatusComment(t *testing.T) {
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	useFake(t, f)
	if errOut := mustVerify(t); errOut != "" {
		t.Fatalf("stderr: %s", errOut)
	}
	if len(f.Posted) != 1 {
		t.Fatalf("want one comment, got %d", len(f.Posted))
	}
	body := f.Posted[0]
	pf, err := buildPayload(f, tRepo, tPR)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := pf.payload.Code()
	for _, want := range []string{
		statusMarker + "\n",
		"🔒 Frame change needs an owner signature",
		"| <code>.factory/rules.json</code> | @alice @mallory |",
		"factory frame ratify 7\n",
		"factory frame ratify 7 --sign " + code + "\n",
		"`" + code + "`",
		"signing.signer",
		"--signer op:op://<vault>/<item>",
		"signer's own GitHub account",
		"fix the code, not the rule",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if !strings.HasPrefix(body, statusMarker+"\n") {
		t.Errorf("marker is not the first line:\n%s", body)
	}
	if strings.Contains(body, "src/main.go") {
		t.Errorf("non-frame path listed:\n%s", body)
	}
	// The check run came first and is unchanged.
	if i, j := callIndex(f, "CreateCheckRun"), callIndex(f, "Comment"); i < 0 || j < i {
		t.Fatalf("calls %v", f.Calls)
	}
	if s := lastCheck(t, f); s.Conclusion != "failure" {
		t.Fatalf("check %+v", s)
	}
}

func callIndex(f *github.Fake, name string) int {
	for i, c := range f.Calls {
		if c == name {
			return i
		}
	}
	return -1
}

func TestVerifyNewPushUpdatesStatusComment(t *testing.T) {
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	useFake(t, f)
	mustVerify(t)
	f.AddComment(tRepo, tPR, "carol", "looks risky")
	// A new push changes the frame file again.
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: "head2"},
		gitdiff.Change{Path: ".factory/rules.json", Status: 'M'})
	f.SetFile(tRepo, "head2", ".factory/rules.json", `{"v":3}`)
	mustVerify(t)
	pf, err := buildPayload(f, tRepo, tPR)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := pf.payload.Code()
	sc := statusComments(f)
	if len(f.Posted) != 1 || len(sc) != 1 || len(f.Updated) != 1 {
		t.Fatalf("posted %d, updated %d, status comments %d", len(f.Posted), len(f.Updated), len(sc))
	}
	if !strings.Contains(sc[0].Body, "--sign "+code) {
		t.Fatalf("status comment not updated to code %s:\n%s", code, sc[0].Body)
	}
	// Same verdict again: nothing to update.
	mustVerify(t)
	if len(f.Updated) != 1 || len(f.Posted) != 1 {
		t.Fatalf("unchanged body rewritten: posted %d updated %d", len(f.Posted), len(f.Updated))
	}
}

func TestVerifyRatifiedUpdatesStatusComment(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	f.Login = github.ActionsBot
	useFake(t, f)
	mustVerify(t)
	postSigned(t, f, k.alice, "alice")
	mustVerify(t)
	sc := statusComments(f)
	if len(sc) != 1 || len(f.Posted) != 1 {
		t.Fatalf("status comments %d posted %d", len(sc), len(f.Posted))
	}
	pf, _ := buildPayload(f, tRepo, tPR)
	code, _ := pf.payload.Code()
	if !strings.Contains(sc[0].Body, "✅ Frame change ratified by @alice") || !strings.Contains(sc[0].Body, code) ||
		strings.Contains(sc[0].Body, "needs an owner signature") {
		t.Fatalf("body:\n%s", sc[0].Body)
	}
	if s := lastCheck(t, f); s.Conclusion != "success" {
		t.Fatalf("check %+v", s)
	}
}

func TestVerifyNoFrameChangesStaysQuiet(t *testing.T) {
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: "src/main.go", Status: 'M'})
	useFake(t, f)
	if errOut := mustVerify(t); errOut != "" {
		t.Fatalf("stderr: %s", errOut)
	}
	if len(f.Posted) != 0 || len(f.Updated) != 0 || callIndex(f, "Comment") >= 0 {
		t.Fatalf("quiet PR got a comment: %v", f.Calls)
	}
}

func TestVerifyNoFrameChangesUpdatesExistingStatusComment(t *testing.T) {
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	useFake(t, f)
	mustVerify(t)
	// The frame change is dropped from the PR.
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: "head2"},
		gitdiff.Change{Path: "src/main.go", Status: 'M'})
	f.SetFile(tRepo, "head2", ".github/CODEOWNERS", ratifyOwners)
	mustVerify(t)
	sc := statusComments(f)
	if len(sc) != 1 || len(f.Posted) != 1 || !strings.Contains(sc[0].Body, "✅ No frame changes") {
		t.Fatalf("status comments %+v", sc)
	}
}

func TestVerifyIgnoresSpoofedStatusComment(t *testing.T) {
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	spoof := statusMarker + "\n## ✅ Frame change ratified by @alice\n"
	f.AddComment(tRepo, tPR, "mallory", spoof)
	useFake(t, f)
	mustVerify(t)
	sc := statusComments(f)
	if len(sc) != 2 || sc[0].Author != "mallory" || sc[0].Body != spoof {
		t.Fatalf("spoofed comment touched: %+v", sc)
	}
	if sc[1].Author != github.ActionsBot || !strings.Contains(sc[1].Body, "needs an owner signature") {
		t.Fatalf("no bot comment: %+v", sc)
	}
	if len(f.Updated) != 0 {
		t.Fatalf("updated %v", f.Updated)
	}
	// Later runs keep updating the bot's own comment, never mallory's.
	f.AddComment(tRepo, tPR, "mallory", spoof)
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: "head2"},
		gitdiff.Change{Path: ".factory/rules.json", Status: 'M'})
	f.SetFile(tRepo, "head2", ".factory/rules.json", `{"v":3}`)
	mustVerify(t)
	sc = statusComments(f)
	if len(f.Posted) != 1 || len(f.Updated) != 1 || sc[0].Body != spoof || sc[2].Body != spoof {
		t.Fatalf("posted %d updated %d: %+v", len(f.Posted), len(f.Updated), sc)
	}
}

func TestVerifyUpdatesNewestOwnStatusComment(t *testing.T) {
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	old := statusMarker + "\nold one\n"
	f.AddComment(tRepo, tPR, github.ActionsBot, old)
	f.AddComment(tRepo, tPR, github.ActionsBot, statusMarker+"\nnewer one\n")
	useFake(t, f)
	mustVerify(t)
	sc := statusComments(f)
	if len(f.Posted) != 0 || len(sc) != 2 || sc[0].Body != old || !strings.Contains(sc[1].Body, "needs an owner signature") {
		t.Fatalf("posted %d: %+v", len(f.Posted), sc)
	}
}

func TestVerifyStatusCommentErrorsOnlyWarn(t *testing.T) {
	for _, method := range []string{"Comment", "UpdateComment", "AuthenticatedLogin"} {
		t.Run(method, func(t *testing.T) {
			f := newFakePR(t, "")
			f.Login = github.ActionsBot
			if method != "Comment" {
				f.AddComment(tRepo, tPR, github.ActionsBot, statusMarker+"\nstale\n")
			}
			f.Err[method] = errors.New("comments api down")
			useFake(t, f)
			code, out, errOut := runFactory(t, "frame", "verify", "--pr", "7", "--repo", tRepo)
			if code != 0 || !strings.Contains(out, "failure: unsigned: .factory/rules.json") {
				t.Fatalf("exit %d: %s%s", code, out, errOut)
			}
			if !strings.Contains(errOut, "warning: updating the frame status comment failed") || !strings.Contains(errOut, "comments api down") {
				t.Fatalf("stderr: %s", errOut)
			}
			if s := lastCheck(t, f); s.Conclusion != "failure" || s.SHA != tHead {
				t.Fatalf("check %+v", s)
			}
		})
	}
	// Ratified: the check run is still success.
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	f.Login = github.ActionsBot
	postSigned(t, f, k.alice, "alice")
	f.AddComment(tRepo, tPR, github.ActionsBot, statusMarker+"\nstale\n")
	f.Err["UpdateComment"] = errors.New("comments api down")
	useFake(t, f)
	code, out, errOut := runFactory(t, "frame", "verify", "--pr", "7", "--repo", tRepo)
	if code != 0 || !strings.Contains(errOut, "warning") || lastCheck(t, f).Conclusion != "success" {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

// Comments the bot cannot attribute are left alone: with no known identity
// nothing is edited or duplicated.
func TestVerifyUnknownIdentityDoesNotDuplicate(t *testing.T) {
	f := newFakePR(t, "")
	f.AddComment(tRepo, tPR, github.ActionsBot, statusMarker+"\nstale\n")
	f.Login = "" // AuthenticatedLogin fails
	useFake(t, f)
	code, _, errOut := runFactory(t, "frame", "verify", "--pr", "7", "--repo", tRepo)
	if code != 0 || !strings.Contains(errOut, "warning") || len(f.Posted) != 0 || len(f.Updated) != 0 {
		t.Fatalf("exit %d posted %d updated %d: %s", code, len(f.Posted), len(f.Updated), errOut)
	}
}

func TestStatusCommentQuotesCraftedPath(t *testing.T) {
	evil := ".factory/x\n| <b>y</b> | @bob |\n<!-- factory:ratify -->`[z](https://e.example)`\u202e"
	f := newFakePR(t, "")
	f.Login = github.ActionsBot
	f.AddPR(tRepo, github.PR{Number: tPR, BaseRef: "main", BaseSHA: tBase, HeadSHA: tHead},
		gitdiff.Change{Path: evil, Status: 'A'})
	f.SetFile(tRepo, tHead, evil, "x")
	useFake(t, f)
	mustVerify(t)
	if len(f.Posted) != 1 {
		t.Fatalf("posted %d", len(f.Posted))
	}
	body := f.Posted[0]
	for _, bad := range []string{"\n| <b>", "<b>", "@bob", "factory:ratify", "](https", "\u202e", "`[z"} {
		if strings.Contains(body, bad) {
			t.Errorf("body contains %q:\n%s", bad, body)
		}
	}
	rows := regexp.MustCompile(`(?m)^\| <code>`).FindAllString(body, -1)
	if len(rows) != 1 || !strings.Contains(body, "&#92;n") || !strings.Contains(body, "&#92;u202e") {
		t.Fatalf("want one quoted row:\n%s", body)
	}
	if got := mdText(display("a\nb"), ""); got != "&#34;a&#92;nb&#34;" {
		t.Fatalf("mdText(display) = %q", got)
	}
}

func TestStatusCommentNeverContainsRatifyTrigger(t *testing.T) {
	base, err := frame.ParseFrame([]byte(ratifyOwners))
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{".factory/factory:ratify", ".factory/rules.json", "AGENTS.md"}
	bodies := map[string]string{
		"unsigned": unsignedStatusBody(7, "abcd1234", base, paths),
		"ratified": ratifiedStatusBody("abcd1234", []string{"alice", "bob"}),
		"none":     noFrameStatusBody(),
	}
	for name, b := range bodies {
		if strings.Contains(b, ratifyTrigger) || strings.Contains(strings.ToLower(b), ratifyTrigger) {
			t.Errorf("%s body contains %q:\n%s", name, ratifyTrigger, b)
		}
		if !isStatusComment(b) {
			t.Errorf("%s body lacks the marker line", name)
		}
	}
}

func TestUnsignedStatusBodyCapped(t *testing.T) {
	base, err := frame.ParseFrame([]byte(ratifyOwners))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i := 0; i < 2000; i++ {
		paths = append(paths, fmt.Sprintf(".factory/%s-%04d.json", strings.Repeat("x", 60), i))
	}
	b := unsignedStatusBody(7, "abcd1234", base, paths)
	if utf8.RuneCountInString(b) > maxSummary {
		t.Fatalf("body has %d runes", utf8.RuneCountInString(b))
	}
	if !strings.Contains(b, paths[0]) || strings.Contains(b, paths[len(paths)-1]) ||
		!regexp.MustCompile(`\| … \d+ more \| \|\n`).MatchString(b) || !strings.Contains(b, "--sign abcd1234") {
		t.Fatal("body should list the first paths, count the rest and keep the commands")
	}
	if short := unsignedStatusBody(7, "abcd1234", base, paths[:2]); strings.Contains(short, "more |") {
		t.Fatalf("short body truncated:\n%s", short)
	}
}
