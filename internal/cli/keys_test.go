package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/ratify"
)

const (
	keyA = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqhPDDhPx7aTcOBc7NfLrzHBP0V7bNCQQa3Z3Yv8W"
	keyB = "AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

func fakeAgent(t *testing.T, lines ...string) {
	t.Helper()
	old := listAgentKeys
	listAgentKeys = func(string) ([]string, error) { return lines, nil }
	t.Cleanup(func() { listAgentKeys = old })
}

// fakeSock makes the 1Password socket path resolvable via HOME.
func fakeSock(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := ratify.OnePasswordSocket()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runKeys(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := NewRoot(&out)
	root.SetArgs(append([]string{"keys", "add", "--repo-dir", dir}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestKeysAddFromAgent(t *testing.T) {
	fakeSock(t)
	fakeAgent(t, "ssh-ed25519 "+keyA+" personal", "ssh-ed25519 "+keyB+" work laptop")
	dir := t.TempDir()
	out, err := runKeys(t, dir, "--signer", "1password", "--as", "alice", "--key-comment", "work")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".factory", "allowed_signers"))
	want := `alice namespaces="factory-ratify" ssh-ed25519 ` + keyB + "\n"
	if string(b) != want {
		t.Fatalf("got %q want %q", b, want)
	}
	if !strings.Contains(out, "added ssh-ed25519 key for alice to .factory/allowed_signers\n") ||
		!strings.Contains(out, "this is a frame change: it must be ratified by an existing signer before merge") {
		t.Fatalf("output: %q", out)
	}
}

func TestKeysAddAmbiguous(t *testing.T) {
	fakeSock(t)
	fakeAgent(t, "ssh-ed25519 "+keyA+" personal", "ssh-ed25519 "+keyB+" work")
	_, err := runKeys(t, t.TempDir(), "--signer", "1password", "--as", "alice")
	if err == nil || !strings.Contains(err.Error(), "personal") || !strings.Contains(err.Error(), "work") {
		t.Fatalf("err: %v", err)
	}
}

func TestKeysAddDuplicate(t *testing.T) {
	fakeSock(t)
	fakeAgent(t, "ssh-ed25519 "+keyA+" personal")
	dir := t.TempDir()
	if _, err := runKeys(t, dir, "--signer", "1password", "--as", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := runKeys(t, dir, "--signer", "1password", "--as", "bob"); err == nil {
		t.Fatal("want duplicate error")
	}
}

func TestKeysAddPreservesAndRejectsBadInput(t *testing.T) {
	fakeSock(t)
	fakeAgent(t, "ssh-rsa "+keyA+" rsa")
	dir := t.TempDir()
	if _, err := runKeys(t, dir, "--signer", "1password", "--as", "alice"); err == nil {
		t.Fatal("want rsa rejected")
	}
	if _, err := runKeys(t, dir, "--signer", "1password", "--as", "-bad"); err == nil {
		t.Fatal("want bad login rejected")
	}
	fakeAgent(t, "ssh-ed25519 "+keyB+" k")
	os.MkdirAll(filepath.Join(dir, ".factory"), 0o755)
	p := filepath.Join(dir, ".factory", "allowed_signers")
	os.WriteFile(p, []byte("# hi\n\n\n"), 0o644)
	if _, err := runKeys(t, dir, "--signer", "1password", "--as", "alice"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "# hi\n\n\nalice namespaces=\"factory-ratify\" ssh-ed25519 "+keyB+"\n" {
		t.Fatalf("got %q", b)
	}
}

func TestKeysAddMissingSocket(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, err := runKeys(t, t.TempDir(), "--signer", "mac", "--as", "alice")
	if err == nil || !strings.Contains(err.Error(), "Secretive") {
		t.Fatalf("err: %v", err)
	}
}

func TestKeysAddedLineVerifies(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Fatalf("ssh-keygen not available: %v", err)
	}
	kd := t.TempDir()
	key := filepath.Join(kd, "id")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dir := t.TempDir()
	if _, err := runKeys(t, dir, "--signer", "file:"+key+".pub", "--as", "alice"); err != nil {
		t.Fatal(err)
	}
	data := []byte("payload")
	sig, err := ratify.FileSigner{KeyPath: key}.Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	allowed, _ := os.ReadFile(filepath.Join(dir, ".factory", "allowed_signers"))
	if err := ratify.Verify(data, sig, allowed, "alice"); err != nil {
		t.Fatal(err)
	}
}

// frame ratify's agent signers pick the public key from the agent listing,
// as keys add does; --pubkey overrides the lookup.
func TestParseSignerUsesAgentKey(t *testing.T) {
	fakeSock(t)
	fakeAgent(t, "ssh-ed25519 "+keyA+" laptop", "ssh-ed25519 "+keyB+" desk")

	s, cleanup, err := parseSigner("1password", "", "desk")
	if err != nil {
		t.Fatal(err)
	}
	as, ok := s.(ratify.AgentSigner)
	if !ok || as.Socket != ratify.OnePasswordSocket() {
		t.Fatalf("signer %#v", s)
	}
	if pub, err := as.PublicKey(); err != nil || pub != "ssh-ed25519 "+keyB+" desk" {
		t.Fatalf("public key %q, %v", pub, err)
	}
	cleanup()
	if _, err := os.Stat(as.PubKeyPath); !os.IsNotExist(err) {
		t.Fatalf("temporary public key not removed: %v", err)
	}

	// Two keys and no comment: ambiguous, as in keys add.
	if _, cleanup, err := parseSigner("1password", "", ""); err == nil || !strings.Contains(err.Error(), "--key-comment") {
		t.Fatalf("err = %v", err)
	} else {
		cleanup()
	}

	// --pubkey overrides the agent lookup.
	fakeAgent(t) // an empty agent would fail the lookup
	s, cleanup, err = parseSigner("1password", "/keys/id.pub", "")
	defer cleanup()
	if err != nil || s.(ratify.AgentSigner).PubKeyPath != "/keys/id.pub" {
		t.Fatalf("signer %#v, %v", s, err)
	}

	// file: is the private key path.
	s, _, err = parseSigner("file:/keys/id", "", "")
	if err != nil || s.(ratify.FileSigner).KeyPath != "/keys/id" {
		t.Fatalf("signer %#v, %v", s, err)
	}
}
