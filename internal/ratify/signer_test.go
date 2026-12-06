package ratify

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func samplePayload() Payload {
	return Payload{
		Repo: "acme/widgets", PR: 7, BaseSHA: "abc123",
		Files: []FileHash{
			{Path: "b.txt", Before: "", After: "bb"},
			{Path: "a.txt", Before: "aa", After: "a2"},
		},
	}
}

func genKey(t *testing.T, dir, name string) string {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not available")
	}
	path := filepath.Join(dir, name)
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
		t.Fatalf("keygen: %v: %s", err, out)
	}
	return path
}

func allowed(t *testing.T, principal, key string) []byte {
	t.Helper()
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return []byte(principal + " " + strings.TrimSpace(string(pub)) + "\n")
}

func TestSignVerifyRoundTrip(t *testing.T) {
	key := genKey(t, t.TempDir(), "k")
	s := FileSigner{KeyPath: key}
	data := samplePayload().Canonical()
	sig, err := s.Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(sig), "-----BEGIN SSH SIGNATURE-----") {
		t.Fatalf("unexpected sig: %q", sig)
	}
	if err := Verify(data, sig, allowed(t, "alice", key), "alice"); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if pk, err := s.PublicKey(); err != nil || !strings.HasPrefix(pk, "ssh-ed25519 ") {
		t.Fatalf("pubkey %q %v", pk, err)
	}
}

func TestVerifyTamperedPayload(t *testing.T) {
	key := genKey(t, t.TempDir(), "k")
	p := samplePayload()
	sig, err := FileSigner{KeyPath: key}.Sign(p.Canonical())
	if err != nil {
		t.Fatal(err)
	}
	p.Files[0].After = "tampered"
	if err := Verify(p.Canonical(), sig, allowed(t, "alice", key), "alice"); err == nil {
		t.Fatal("expected failure for tampered payload")
	}
}

func TestVerifyWrongPrincipal(t *testing.T) {
	key := genKey(t, t.TempDir(), "k")
	data := samplePayload().Canonical()
	sig, err := FileSigner{KeyPath: key}.Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, sig, allowed(t, "alice", key), "mallory"); err == nil {
		t.Fatal("expected failure for wrong principal")
	}
}

func TestVerifyBadPrincipals(t *testing.T) {
	for _, p := range []string{"", "a b", "a,b", "-alice", "a\tb", "a\nb"} {
		if err := Verify([]byte("x"), []byte("y"), []byte("z"), p); err == nil || !strings.Contains(err.Error(), "principal") {
			t.Errorf("principal %q: expected principal error, got %v", p, err)
		}
	}
}

func TestVerifyWrongNamespace(t *testing.T) {
	dir := t.TempDir()
	key := genKey(t, dir, "k")
	data := samplePayload().Canonical()
	df := filepath.Join(dir, "data")
	if err := os.WriteFile(df, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-n", "other", "-f", key, df).CombinedOutput(); err != nil {
		t.Fatalf("sign: %v: %s", err, out)
	}
	sig, err := os.ReadFile(df + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, sig, allowed(t, "alice", key), "alice"); err == nil {
		t.Fatal("expected failure for wrong namespace")
	}
}

func TestAgentSigner(t *testing.T) {
	for _, b := range []string{"ssh-agent", "ssh-add", "ssh-keygen"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not available", b)
		}
	}
	dir, err := os.MkdirTemp("", "fa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	key := genKey(t, dir, "k")
	sock := filepath.Join(dir, "a.sock")
	agent := exec.Command("ssh-agent", "-D", "-a", sock)
	if err := agent.Start(); err != nil {
		t.Skipf("cannot start ssh-agent: %v", err)
	}
	t.Cleanup(func() { _ = agent.Process.Kill(); _ = agent.Wait() })
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		exec.Command("sleep", "0.05").Run()
	}
	add := exec.Command("ssh-add", key)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+sock)
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("ssh-add: %v: %s", err, out)
	}
	// Remove the private key so only the agent can sign.
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	s := AgentSigner{Socket: sock, PubKeyPath: key + ".pub"}
	data := samplePayload().Canonical()
	sig, err := s.Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(data, sig, allowed(t, "alice", key), "alice"); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if pk, err := s.PublicKey(); err != nil || !strings.HasPrefix(pk, "ssh-ed25519 ") {
		t.Fatalf("pubkey %q %v", pk, err)
	}
}

func TestCodeStable(t *testing.T) {
	a := samplePayload()
	b := samplePayload()
	b.Files[0], b.Files[1] = b.Files[1], b.Files[0]
	if a.Code() != b.Code() {
		t.Fatalf("codes differ: %s vs %s", a.Code(), b.Code())
	}
	if len(a.Code()) != 8 {
		t.Fatalf("code len: %q", a.Code())
	}
	want := `{"base_sha":"abc123","files":[{"after":"a2","before":"aa","path":"a.txt"},{"after":"bb","before":"","path":"b.txt"}],"pr":7,"repo":"acme/widgets"}`
	if string(a.Canonical()) != want {
		t.Fatalf("canonical:\n%s\nwant\n%s", a.Canonical(), want)
	}
	c := samplePayload()
	c.Files[0].After = "zz"
	if c.Code() == a.Code() {
		t.Fatal("code should change with content")
	}
}
