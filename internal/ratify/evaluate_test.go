package ratify

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/frame"
)

type fakeTeams struct {
	members map[string][]string
	err     error
	calls   int
}

func (f *fakeTeams) Members(team string) ([]string, error) {
	f.calls++
	return f.members[team], f.err
}

const testOwners = "# factory:frame-begin\n" +
	"/.factory/ @alice\r\n" +
	"/.github/workflows/ @org/platform\n" +
	"/AGENTS.md\n" +
	"# factory:frame-end\n"

func testFrame(t *testing.T) *frame.Frame {
	t.Helper()
	f, err := frame.ParseFrame([]byte(testOwners))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func payload(pr int, base string, files ...FileHash) Payload {
	return Payload{Repo: "acme/widgets", PR: pr, BaseSHA: base, Files: files}
}

func signAs(t *testing.T, key, principal string, p Payload) Ratification {
	t.Helper()
	sig, err := FileSigner{KeyPath: key}.Sign(canon(t, p))
	if err != nil {
		t.Fatal(err)
	}
	return Ratification{Principal: principal, Payload: p, Sig: sig, Author: principal}
}

// parse parses bodies as comments posted by alice.
func parse(bodies ...string) []Ratification {
	var cs []Comment
	for _, b := range bodies {
		cs = append(cs, Comment{Author: "alice", Body: b})
	}
	return ParseComments(cs)
}

func joinAllowed(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

var (
	fx = FileHash{Path: ".factory/x", Before: "a", After: "b"}
	fy = FileHash{Path: ".github/workflows/y", Before: "", After: "c"}
)

func TestEvaluateSingleOwner(t *testing.T) {
	dir := t.TempDir()
	ak := genKey(t, dir, "alice")
	p := payload(7, "base1", fx)
	st, err := Evaluate(testFrame(t), p, []Ratification{signAs(t, ak, "alice", p)}, allowed(t, "alice", ak), nil)
	if err != nil || !st.Ratified || len(st.Unsigned) != 0 {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestEvaluateTwoOwnersNeedsBoth(t *testing.T) {
	dir := t.TempDir()
	ak, bk := genKey(t, dir, "alice"), genKey(t, dir, "bob")
	al := joinAllowed(allowed(t, "alice", ak), allowed(t, "bob", bk))
	teams := &fakeTeams{members: map[string][]string{"org/platform": {"Bob"}}}
	p := payload(7, "base1", fy, fx)
	f := testFrame(t)

	ra := signAs(t, ak, "alice", p)
	st, err := Evaluate(f, p, []Ratification{ra}, al, teams)
	if err != nil || st.Ratified || !reflect.DeepEqual(st.Unsigned, []string{".github/workflows/y"}) {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	rb := signAs(t, bk, "bob", p)
	st, err = Evaluate(f, p, []Ratification{rb, ra}, al, teams)
	if err != nil || !st.Ratified || !reflect.DeepEqual(st.Signers, []string{"alice", "bob"}) {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	// Bob owns only the workflows path, not .factory/.
	st, _ = Evaluate(f, p, []Ratification{rb}, al, teams)
	if !reflect.DeepEqual(st.Unsigned, []string{".factory/x"}) {
		t.Fatalf("st=%+v", st)
	}
}

func TestEvaluateStaleAfterFramePush(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	old := payload(7, "base1", fx)
	r := signAs(t, ak, "alice", old)
	moved := fx
	moved.After = "different"
	st, err := Evaluate(testFrame(t), payload(7, "base1", moved), []Ratification{r}, allowed(t, "alice", ak), nil)
	if err != nil || st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestEvaluateReplayOtherPR(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	r := signAs(t, ak, "alice", payload(7, "base1", fx))
	st, _ := Evaluate(testFrame(t), payload(8, "base1", fx), []Ratification{r}, allowed(t, "alice", ak), nil)
	if st.Ratified {
		t.Fatal("replayed signature counted")
	}
}

func TestEvaluateBaseMoved(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	r := signAs(t, ak, "alice", payload(7, "base1", fx))
	st, _ := Evaluate(testFrame(t), payload(7, "base2", fx), []Ratification{r}, allowed(t, "alice", ak), nil)
	if st.Ratified {
		t.Fatal("signature counted after base moved")
	}
}

func TestEvaluateNonOwnerSigner(t *testing.T) {
	dir := t.TempDir()
	ak, ck := genKey(t, dir, "alice"), genKey(t, dir, "carol")
	p := payload(7, "base1", fx)
	r := signAs(t, ck, "carol", p)
	st, err := Evaluate(testFrame(t), p, []Ratification{r}, joinAllowed(allowed(t, "alice", ak), allowed(t, "carol", ck)), nil)
	if err != nil || st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

// A comment whose payload is doctored to match current but whose signature was
// made over a different payload must not count.
func TestEvaluateForgedPayloadInComment(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	r := signAs(t, ak, "alice", payload(7, "base1", fx))
	current := payload(8, "base1", fx)
	r.Payload = current
	st, _ := Evaluate(testFrame(t), current, []Ratification{r}, allowed(t, "alice", ak), nil)
	if st.Ratified {
		t.Fatal("forged payload counted")
	}
}

func TestEvaluateImpersonation(t *testing.T) {
	dir := t.TempDir()
	ak, ck := genKey(t, dir, "alice"), genKey(t, dir, "carol")
	p := payload(7, "base1", fx)
	r := signAs(t, ck, "alice", p) // carol's key claiming to be alice
	st, _ := Evaluate(testFrame(t), p, []Ratification{r}, joinAllowed(allowed(t, "alice", ak), allowed(t, "carol", ck)), nil)
	if st.Ratified {
		t.Fatal("impersonation counted")
	}
}

func TestEvaluateFailClosed(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	al := allowed(t, "alice", ak)
	f := testFrame(t)

	// No owners for the path: never covered.
	p := payload(7, "base1", FileHash{Path: "AGENTS.md", After: "z"})
	st, _ := Evaluate(f, p, []Ratification{signAs(t, ak, "alice", p)}, al, nil)
	if st.Ratified || !reflect.DeepEqual(st.Unsigned, []string{"AGENTS.md"}) {
		t.Fatalf("st=%+v", st)
	}

	// Team resolver error propagates.
	p = payload(7, "base1", fy)
	_, err := Evaluate(f, p, []Ratification{signAs(t, ak, "alice", p)}, al, &fakeTeams{err: fmt.Errorf("boom")})
	if err == nil {
		t.Fatal("want error")
	}

	// nil resolver: team owners unsatisfiable.
	st, err = Evaluate(f, p, []Ratification{signAs(t, ak, "alice", p)}, al, nil)
	if err != nil || st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}

	// Empty change set is ratified; invalid current payload is an error.
	st, err = Evaluate(f, payload(7, "b"), nil, al, nil)
	if err != nil || !st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	if _, err = Evaluate(f, payload(7, "b", FileHash{Path: ""}), nil, al, nil); err == nil {
		t.Fatal("want canonicalization error")
	}
}

func TestEvaluateCachesTeamLookups(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	al := allowed(t, "alice", ak)
	p := payload(7, "base1", fy, FileHash{Path: ".github/workflows/z", After: "q"})
	teams := &fakeTeams{members: map[string][]string{"org/platform": {"alice"}}}
	st, err := Evaluate(testFrame(t), p, []Ratification{signAs(t, ak, "alice", p)}, al, teams)
	if err != nil || !st.Ratified || teams.calls != 1 {
		t.Fatalf("st=%+v err=%v calls=%d", st, err, teams.calls)
	}
}

func TestEvaluateLoginCaseInsensitive(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	r := signAs(t, ak, "Alice", p)
	st, err := Evaluate(testFrame(t), p, []Ratification{r}, allowed(t, "Alice", ak), nil)
	if err != nil || !st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestFormatParseRoundTrip(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	r := signAs(t, ak, "alice", payload(7, "base1", fx, fy))
	c, err := FormatComment(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c, "<!-- factory:ratify v1 -->\nprincipal: alice\n```json\n") ||
		!strings.HasSuffix(c, "```\n<!-- /factory:ratify -->\n") {
		t.Fatalf("layout:\n%s", c)
	}
	for _, body := range []string{c, strings.ReplaceAll(c, "\n", "\r\n"), "hello\n" + c + "\nbye\n" + c} {
		got := parse(body)
		if len(got) == 0 {
			t.Fatalf("nothing parsed from %q", body)
		}
		gc, _ := got[0].Payload.Canonical()
		wc, _ := r.Payload.Canonical()
		if got[0].Principal != "alice" || string(gc) != string(wc) || string(got[0].Sig) != string(r.Sig) {
			t.Fatalf("round trip mismatch: %+v", got[0])
		}
	}
	if n := len(parse("x" + c + c)); n != 2 {
		t.Fatalf("want 2 blocks, got %d", n)
	}
	// A parsed comment still verifies.
	got := parse(c)
	cc := canon(t, got[0].Payload)
	if err := Verify(cc, got[0].Sig, allowed(t, "alice", ak), "alice"); err != nil {
		t.Fatal(err)
	}
}

func TestParseIgnoresGarbage(t *testing.T) {
	const sig = "-----BEGIN SSH SIGNATURE-----\nAAAA\n-----END SSH SIGNATURE-----"
	const js = `{"base_sha":"b","files":[],"pr":1,"repo":"a/b"}`
	blk := func(principal, json, sig string) string {
		return "<!-- factory:ratify v1 -->\nprincipal: " + principal + "\n```json\n" + json + "\n```\n```\n" + sig + "\n```\n<!-- /factory:ratify -->"
	}
	if n := len(parse(blk("alice", js, sig))); n != 1 {
		t.Fatalf("control block should parse, got %d", n)
	}
	bad := []string{
		"",
		"<!-- factory:ratify v1 -->",
		"<!-- factory:ratify v1 -->\n<!-- /factory:ratify -->",
		"<!-- /factory:ratify --><!-- factory:ratify v1 -->",
		blk("al ice", js, sig),
		blk("../x", js, sig),
		blk("alice", `{"base_sha":"b","files":[],"pr":1,"repo":"a/b","extra":1}`, sig),
		blk("alice", `{"base_sha":"b","files":[],"pr":"1","repo":"a/b"}`, sig),
		blk("alice", js+js, sig),
		blk("alice", `not json`, sig),
		blk("alice", js, "not a signature"),
		blk("alice", js, "-----BEGIN SSH SIGNATURE-----\nAAAA"),
		strings.Replace(blk("alice", js, sig), "```json", "```yaml", 1),
		"<!-- factory:ratify v1 -->\n" + blk("alice", js, sig),
		"<!-- factory:ratify v1 -->\nprincipal: alice\n```json\na\nb\nc\nd\n```\n<!-- /factory:ratify -->",
		strings.Repeat("A", 64*1024) + blk("alice", js, sig),
	}
	for i, b := range bad {
		if got := parse(b); len(got) != 0 {
			t.Errorf("case %d parsed: %+v", i, got)
		}
	}
}

func FuzzParseComments(f *testing.F) {
	const sig = "-----BEGIN SSH SIGNATURE-----\nAAAA\n-----END SSH SIGNATURE-----"
	f.Add("<!-- factory:ratify v1 -->\nprincipal: alice\n```json\n{\"base_sha\":\"b\",\"files\":[],\"pr\":1,\"repo\":\"a/b\"}\n```\n```\n" + sig + "\n```\n<!-- /factory:ratify -->")
	f.Add("<!-- factory:ratify v1 -->\nprincipal: alice\n```json\na\nb\nc\nd\n```\n<!-- /factory:ratify -->")
	f.Add("<!-- factory:ratify v1 -->\r\n```\r\n<!-- /factory:ratify -->")
	f.Add("")
	f.Fuzz(func(t *testing.T, body string) { parse(body) })
}

func TestFormatCommentRejectsBadPrincipal(t *testing.T) {
	r := Ratification{Principal: "al ice\n```", Payload: payload(1, "b"), Sig: []byte("x")}
	if _, err := FormatComment(r); err == nil {
		t.Fatal("want error")
	}
}

func TestEvaluateCaseVariedFailingCopyDoesNotSuppress(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	good := signAs(t, ak, "alice", p)
	bad := good
	bad.Principal = "ALICE" // ssh-keygen principal match is case-sensitive: fails
	st, err := Evaluate(testFrame(t), p, []Ratification{bad, good}, allowed(t, "alice", ak), nil)
	if err != nil || !st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestEvaluateSkipsNonOwnersWithoutVerify(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	good := signAs(t, ak, "alice", p)
	// 200 distinct non-owner candidates must not hit the verify cap.
	var rs []Ratification
	for i := 0; i < 200; i++ {
		rs = append(rs, Ratification{Principal: fmt.Sprintf("user%d", i), Payload: p, Sig: []byte(fmt.Sprint(i)), Author: fmt.Sprintf("user%d", i)})
	}
	rs = append(rs, Ratification{Principal: "bad name", Payload: p, Sig: good.Sig, Author: "bad name"})
	rs = append(rs, good)
	st, err := Evaluate(testFrame(t), p, rs, allowed(t, "alice", ak), nil)
	if err != nil || !st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestEvaluateStopsAfterVerifiedPrincipal(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	good := signAs(t, ak, "alice", p)
	rs := []Ratification{good}
	for i := 0; i < 200; i++ { // would exceed the cap if each were verified
		rs = append(rs, Ratification{Principal: "alice", Payload: p, Sig: []byte(fmt.Sprint(i)), Author: "alice"})
	}
	st, err := Evaluate(testFrame(t), p, rs, allowed(t, "alice", ak), nil)
	if err != nil || !st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestEvaluateVerifyCap(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	var rs []Ratification
	for i := 0; i < maxVerifyCalls+1; i++ { // distinct failing sigs from an owner
		rs = append(rs, Ratification{Principal: "alice", Payload: p, Sig: []byte(fmt.Sprint(i)), Author: "alice"})
	}
	rs = append(rs, signAs(t, ak, "alice", p))
	_, err := Evaluate(testFrame(t), p, rs, allowed(t, "alice", ak), nil)
	if err == nil || !strings.Contains(err.Error(), "too many candidate ratifications") {
		t.Fatalf("err=%v", err)
	}
}

func TestParseCommentsAttachesAuthor(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	c, err := FormatComment(signAs(t, ak, "alice", payload(7, "base1", fx)))
	if err != nil {
		t.Fatal(err)
	}
	got := ParseComments([]Comment{{Author: "bob", Body: c}, {Author: "Alice", Body: c + c}})
	if len(got) != 3 || got[0].Author != "bob" || got[1].Author != "Alice" || got[2].Author != "Alice" {
		t.Fatalf("got %+v", got)
	}
}

// A ratification counts only when posted by its principal (case-insensitively).
func TestEvaluateRequiresAuthorIsPrincipal(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	for author, want := range map[string]bool{"alice": true, "ALICE": true, "mallory": false, "": false} {
		r := signAs(t, ak, "alice", p)
		r.Author = author
		st, err := Evaluate(testFrame(t), p, []Ratification{r}, allowed(t, "alice", ak), nil)
		if err != nil || st.Ratified != want {
			t.Errorf("author %q: st=%+v err=%v, want ratified=%v", author, st, err, want)
		}
	}
}

// Comments by other users are filtered out before the verify cap, so they can
// never block a PR.
func TestEvaluateForeignJunkDoesNotUseVerifyCap(t *testing.T) {
	ak := genKey(t, t.TempDir(), "alice")
	p := payload(7, "base1", fx)
	var rs []Ratification
	for i := 0; i < 100; i++ {
		rs = append(rs, Ratification{Principal: "alice", Payload: p, Sig: []byte(fmt.Sprint(i)), Author: "mallory"})
	}
	rs = append(rs, signAs(t, ak, "alice", p))
	st, err := Evaluate(testFrame(t), p, rs, allowed(t, "alice", ak), nil)
	if err != nil || !st.Ratified {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}
