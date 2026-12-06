package ratify

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeOPScript is a stand-in for the 1Password CLI. Configuration comes from
// OP_* variables, the only ones (besides HOME/PATH) the signer passes through.
const fakeOPScript = `#!/bin/sh
echo "op $* sock=${SSH_AUTH_SOCK:-none}" >> "$OP_FAKE_LOG"
case "$1" in
signout)
  if [ -n "$OP_FAKE_SIGNOUT_ERR" ]; then echo "$OP_FAKE_SIGNOUT_ERR" >&2; exit 1; fi
  if [ -n "$OP_FAKE_SIGNOUT_FAIL_AFTER_READ" ] && [ -e "$OP_FAKE_LOG.read" ]; then echo "[ERROR] network unreachable" >&2; exit 1; fi
  exit 0;;
read)
  touch "$OP_FAKE_LOG.read"
  case "$2" in
  */"public key") cat "$OP_FAKE_KEY.pub"; exit 0;;
  */"private key?ssh-format=openssh")
    if [ -n "$OP_FAKE_READ_SLEEP" ]; then exec sleep 30; fi
    if [ -n "$OP_FAKE_READ_FAIL" ]; then cat "$OP_FAKE_KEY"; echo "[ERROR] authorization denied" >&2; exit 1; fi
    if [ -n "$OP_FAKE_GARBAGE" ]; then echo "not a key"; exit 0; fi
    if [ -n "$OP_FAKE_CRLF" ]; then awk '{printf "%s\r\n", $0}' "$OP_FAKE_KEY"; exit 0; fi
    cat "$OP_FAKE_KEY"; exit 0;;
  esac;;
esac
echo "[ERROR] unexpected: $*" >&2
exit 1
`

type opFixture struct {
	key, log, root string
	body           []string // private key body lines (base64)
	mu             sync.Mutex
	calls          []string
	cmds           []*exec.Cmd
	keyOnDisk      []string // files holding key material while ssh-keygen ran
}

func newOPFixture(t *testing.T) *opFixture {
	t.Helper()
	for _, b := range []string{"ssh-agent", "ssh-add", "ssh-keygen"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Fatalf("%s not available: %v", b, err)
		}
	}
	// Short paths: the agent socket must fit in sun_path.
	keys, err := os.MkdirTemp("", "fopk")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "fopr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(keys); os.RemoveAll(root) })
	f := &opFixture{key: genKey(t, keys, "k"), log: filepath.Join(keys, "op.log"), root: root}
	priv, err := os.ReadFile(f.key)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(priv), "\n") {
		if l != "" && !strings.HasPrefix(l, "-----") {
			f.body = append(f.body, l)
		}
	}
	bin := filepath.Join(keys, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "op"), []byte(fakeOPScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Hermetic: none of the developer's own OP_* settings reach the test.
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); strings.HasPrefix(k, "OP_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("OP_FAKE_LOG", f.log)
	t.Setenv("OP_FAKE_KEY", f.key)
	t.Setenv("SSH_AUTH_SOCK", "/nonexistent/user-agent.sock")
	return f
}

func (f *opFixture) holdsKey(b []byte) bool {
	for _, l := range f.body {
		if bytes.Contains(b, []byte(l)) {
			return true
		}
	}
	return false
}

// scan returns files under root whose contents include private key material.
func (f *opFixture) scan(t *testing.T) []string {
	t.Helper()
	var hits []string
	err := filepath.WalkDir(f.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr == nil && f.holdsKey(b) {
			hits = append(hits, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func (f *opFixture) signer(t *testing.T) OPSigner {
	return OPSigner{
		ItemRef:  "op://Personal/knin3owftzaiucrbgck62mds5e",
		TempRoot: f.root,
		Command: func(name string, args ...string) *exec.Cmd {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, name+" "+strings.Join(args, " "))
			if name == "ssh-keygen" {
				f.keyOnDisk = append(f.keyOnDisk, f.scan(t)...)
			}
			c := exec.Command(name, args...)
			f.cmds = append(f.cmds, c)
			return c
		},
	}
}

func (f *opFixture) opLog(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// checkCleanup asserts every started child has exited, the temp root is
// empty and the user's agent socket never reached a child.
func (f *opFixture) checkCleanup(t *testing.T) {
	t.Helper()
	for _, c := range f.cmds {
		if c.Process != nil && c.ProcessState == nil {
			t.Errorf("%s still running (not waited)", c.Path)
		}
		isOP := filepath.Base(c.Path) == "op"
		for _, e := range c.Env {
			if strings.Contains(e, "/nonexistent/user-agent.sock") {
				t.Errorf("%s got the user's SSH_AUTH_SOCK", c.Path)
			}
			if strings.HasPrefix(e, "SSH_AUTH_SOCK=") && isOP {
				t.Errorf("op got SSH_AUTH_SOCK: %s", e)
			}
			if strings.HasPrefix(e, "OP_SESSION_") {
				t.Errorf("%s got a session token: %s", c.Path, e)
			}
			if strings.HasPrefix(e, "OP_") && !isOP {
				t.Errorf("%s got %s", c.Path, e)
			}
		}
		if a := os.Getenv("OP_ACCOUNT"); isOP && a != "" && !slicesContains(c.Env, "OP_ACCOUNT="+a) {
			t.Errorf("op lacks OP_ACCOUNT: %v", c.Env)
		}
		if c.Env == nil {
			t.Errorf("%s inherits the full environment", c.Path)
		}
	}
	ents, err := os.ReadDir(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Errorf("temp root not cleaned: %v", ents)
	}
	if hits := f.scan(t); len(hits) != 0 {
		t.Errorf("private key on disk after Sign: %v", hits)
	}
}

func slicesContains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestOPSignerSign(t *testing.T) {
	f := newOPFixture(t)
	t.Setenv("OP_ACCOUNT", "acme.1password.com")
	t.Setenv("OP_SESSION_acme", "secret-session-token")
	s := f.signer(t)
	data := canon(t, samplePayload())
	sig, err := s.Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, sig, allowed(t, "alice", f.key), "alice"); err != nil {
		t.Fatalf("verify: %v", err)
	}
	f.checkCleanup(t)
	if len(f.keyOnDisk) != 0 {
		t.Fatalf("private key written to disk while signing: %v", f.keyOnDisk)
	}

	ref := "op://Personal/knin3owftzaiucrbgck62mds5e"
	wantOP := []string{
		"op signout --all sock=none",
		"op read " + ref + "/private key?ssh-format=openssh sock=none",
		"op signout --all sock=none",
		"op signout --all sock=none",
	}
	if got := f.opLog(t); strings.Join(got, "\n") != strings.Join(wantOP, "\n") {
		t.Fatalf("op calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantOP, "\n"))
	}
	var names []string
	for _, c := range f.calls {
		names = append(names, filepath.Base(strings.SplitN(c, " ", 2)[0])+" "+strings.Fields(c)[1])
	}
	want := []string{"op signout", "op read", "op signout", "ssh-agent -D", "ssh-add -q", "ssh-add -L", "ssh-keygen -Y", "op signout"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("call order %v, want %v", names, want)
	}
	if !strings.Contains(f.calls[6], "-n "+Namespace) || !strings.Contains(f.calls[6], " -U ") {
		t.Fatalf("ssh-keygen call %q", f.calls[6])
	}
	if !strings.Contains(f.calls[4], "-t 5 -") {
		t.Fatalf("ssh-add call %q", f.calls[4])
	}
}

func TestOPSignerCRLFKey(t *testing.T) {
	f := newOPFixture(t)
	t.Setenv("OP_FAKE_CRLF", "1")
	data := canon(t, samplePayload())
	sig, err := f.signer(t).Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, sig, allowed(t, "alice", f.key), "alice"); err != nil {
		t.Fatal(err)
	}
	f.checkCleanup(t)
}

// A failed final signout is an error even though the signature was made.
func TestOPSignerFinalSignoutFails(t *testing.T) {
	f := newOPFixture(t)
	t.Setenv("OP_FAKE_SIGNOUT_FAIL_AFTER_READ", "1")
	_, err := f.signer(t).Sign(canon(t, samplePayload()))
	if !errors.Is(err, ErrSignoutFailed) || !strings.Contains(err.Error(), "run `op signout --all`") {
		t.Fatalf("err = %v", err)
	}
	f.checkCleanup(t)
	os.Remove(f.log + ".read")
	_, err = f.signer(t).PublicKey()
	if !errors.Is(err, ErrSignoutFailed) {
		t.Fatalf("PublicKey err = %v", err)
	}
}

func TestOPSignerInterrupted(t *testing.T) {
	f := newOPFixture(t)
	t.Setenv("OP_FAKE_READ_SLEEP", "1")
	go func() {
		// Wait until op read is running, then interrupt the process.
		for i := 0; i < 500; i++ {
			if _, err := os.Stat(f.log + ".read"); err == nil {
				time.Sleep(50 * time.Millisecond)
				_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	start := time.Now()
	_, err := f.signer(t).Sign([]byte("data"))
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Sign took %v after interrupt", d)
	}
	f.checkCleanup(t)
	if got := f.opLog(t); got[len(got)-1] != "op signout --all sock=none" {
		t.Fatalf("final signout missing: %q", got)
	}
}

func TestOPSignerPublicKey(t *testing.T) {
	f := newOPFixture(t)
	pk, err := f.signer(t).PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(f.key + ".pub")
	if pk != strings.TrimSpace(string(want)) {
		t.Fatalf("public key %q, want %q", pk, want)
	}
	if got := f.opLog(t); len(got) != 3 || got[0] != "op signout --all sock=none" || got[1] != "op read op://Personal/knin3owftzaiucrbgck62mds5e/public key sock=none" || got[2] != "op signout --all sock=none" {
		t.Fatalf("op calls %q", got)
	}
}

func TestOPSignerReadFailure(t *testing.T) {
	f := newOPFixture(t)
	t.Setenv("OP_FAKE_READ_FAIL", "1")
	_, err := f.signer(t).Sign([]byte("data"))
	if err == nil {
		t.Fatal("expected error")
	}
	if f.holdsKey([]byte(err.Error())) || strings.Contains(err.Error(), "PRIVATE KEY") {
		t.Fatalf("error leaks key material: %v", err)
	}
	if !strings.Contains(err.Error(), "authorization denied") {
		t.Fatalf("error lacks op's reason: %v", err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "ssh-") {
			t.Errorf("ran %q after op read failed", c)
		}
	}
	f.checkCleanup(t)
	if got := f.opLog(t); got[len(got)-1] != "op signout --all sock=none" {
		t.Fatalf("final signout missing: %q", got)
	}
}

// A failure after the agent started still kills it and cleans up.
func TestOPSignerAgentFailureCleansUp(t *testing.T) {
	f := newOPFixture(t)
	t.Setenv("OP_FAKE_GARBAGE", "1")
	if _, err := f.signer(t).Sign([]byte("data")); err == nil || !strings.Contains(err.Error(), "ssh-add") {
		t.Fatalf("err = %v", err)
	}
	started := false
	for _, c := range f.cmds {
		if filepath.Base(c.Path) == "ssh-agent" && c.Process != nil {
			started = true
		}
	}
	if !started {
		t.Fatal("agent never started")
	}
	f.checkCleanup(t)
	if got := f.opLog(t); got[len(got)-1] != "op signout --all sock=none" {
		t.Fatalf("final signout missing: %q", got)
	}
}

func TestOPSignerSignout(t *testing.T) {
	f := newOPFixture(t)
	// Not being signed in is fine.
	t.Setenv("OP_FAKE_SIGNOUT_ERR", "[ERROR] 2026/12/06 You are not currently signed in.")
	data := canon(t, samplePayload())
	sig, err := f.signer(t).Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, sig, allowed(t, "alice", f.key), "alice"); err != nil {
		t.Fatal(err)
	}
	// Any other signout failure stops before the key is read.
	t.Setenv("OP_FAKE_SIGNOUT_ERR", "[ERROR] something else broke")
	os.Remove(f.log)
	if _, err := f.signer(t).Sign(data); err == nil || !strings.Contains(err.Error(), "op signout") {
		t.Fatalf("err = %v", err)
	}
	if got := f.opLog(t); len(got) != 1 {
		t.Fatalf("op calls after failed signout: %q", got)
	}
}

func TestOPSignerRefusesNonInteractiveAuth(t *testing.T) {
	for _, v := range []string{"OP_SERVICE_ACCOUNT_TOKEN", "OP_CONNECT_TOKEN"} {
		t.Run(v, func(t *testing.T) {
			f := newOPFixture(t)
			t.Setenv(v, "x")
			if _, err := f.signer(t).Sign([]byte("data")); err == nil || !strings.Contains(err.Error(), v) {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(f.log); !os.IsNotExist(err) {
				t.Fatalf("op was run: %v", err)
			}
		})
	}
}

func TestValidateOPRef(t *testing.T) {
	for ref, ok := range map[string]bool{
		"op://Personal/knin3owftzaiucrbgck62mds5e": true,
		"op://Private Vault/My SSH Key":            true,
		"":                                         false,
		"Personal/item":                            false,
		"op:Personal/item":                         false,
		"op://":                                    false,
		"op://Personal":                            false,
		"op://Personal/":                           false,
		"op:///item":                               false,
		"op://Personal//item":                      false,
		"op://Personal/item/":                      false,
		"op://Personal/item/private key":           false,
		"op://Personal/item/section/field":         false,
		"op://Personal/item?ssh-format=openssh":    false,
		"op://Personal/it?em":                      false,
		"op://Personal/item\n":                     false,
		"op://Personal/it\x00em":                   false,
		" op://Personal/item":                      false,
	} {
		err := ValidateOPRef(ref)
		if (err == nil) != ok {
			t.Errorf("ValidateOPRef(%q) = %v, want ok=%v", ref, err, ok)
		}
	}
	if _, err := (OPSigner{ItemRef: "op://v/i/f"}).Sign(nil); err == nil {
		t.Error("Sign accepted an invalid ref")
	}
	if _, err := (OPSigner{ItemRef: "op://v/i?x"}).PublicKey(); err == nil {
		t.Error("PublicKey accepted an invalid ref")
	}
}
