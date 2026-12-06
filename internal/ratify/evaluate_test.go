package ratify

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"software-factory/internal/frame"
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
	return Ratification{Principal: principal, Payload: p, Sig: sig}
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
	st, err = Evaluate(f, p, []Ratification{ra, rb}, al, teams)
	if err != nil || !st.Ratified {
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
		got := ParseComments([]string{body})
		if len(got) == 0 {
			t.Fatalf("nothing parsed from %q", body)
		}
		gc, _ := got[0].Payload.Canonical()
		wc, _ := r.Payload.Canonical()
		if got[0].Principal != "alice" || string(gc) != string(wc) || string(got[0].Sig) != string(r.Sig) {
			t.Fatalf("round trip mismatch: %+v", got[0])
		}
	}
	if n := len(ParseComments([]string{"x" + c + c})); n != 2 {
		t.Fatalf("want 2 blocks, got %d", n)
	}
	// A parsed comment still verifies.
	got := ParseComments([]string{c})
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
	if n := len(ParseComments([]string{blk("alice", js, sig)})); n != 1 {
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
		strings.Repeat("A", 64*1024) + blk("alice", js, sig),
	}
	for i, b := range bad {
		if got := ParseComments([]string{b}); len(got) != 0 {
			t.Errorf("case %d parsed: %+v", i, got)
		}
	}
}
