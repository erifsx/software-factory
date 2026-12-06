package cli

import (
	"strings"
	"testing"
)

// TestFrameFlowHappyPath walks the whole ratification flow through the CLI
// with a fake GitHub: list the frame changes, sign with the owner's key, then
// verify and expect a success factory/frame check run on the head SHA.
func TestFrameFlowHappyPath(t *testing.T) {
	k := genKeys(t)
	f := newFakePR(t, signerLine(t, "alice", k.alice))
	f.Login = "alice" // the signer posts with their own GitHub account
	useFake(t, f)

	// Before ratification the PR is unsigned.
	if code, out := runVerify(t); code != 0 || lastCheck(t, f).Conclusion != "failure" {
		t.Fatalf("pre-sign verify: exit %d: %s", code, out)
	}

	code := listCode(t)
	if c, out, errOut := runFactory(t, signArgs(code, k.alice, "alice")...); c != 0 {
		t.Fatalf("sign exit %d: %s%s", c, out, errOut)
	}
	// The first comment is verify's status comment; the second the signature.
	if len(f.Posted) != 2 || !isStatusComment(f.Posted[0]) || !strings.Contains(f.Posted[1], "alice") {
		t.Fatalf("posted comments: %+v", f.Posted)
	}

	if c, out := runVerify(t); c != 0 {
		t.Fatalf("verify exit %d: %s", c, out)
	}
	s := lastCheck(t, f)
	if s.SHA != tHead || s.Conclusion != "success" {
		t.Fatalf("check run %+v", s)
	}
	if sc := statusComments(f); len(sc) != 1 || !strings.Contains(sc[0].Body, "ratified by @alice") {
		t.Fatalf("status comments %+v", sc)
	}
}
