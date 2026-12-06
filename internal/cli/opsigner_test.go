package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/ratify"
	"github.com/erifsx/software-factory/internal/userconfig"
)

// TestMain keeps every CLI test away from the developer's own user config.
func TestMain(m *testing.M) {
	os.Setenv(userconfig.EnvPath, filepath.Join(os.TempDir(), "factory-cli-test-no-such-config.yaml"))
	os.Unsetenv(userconfig.EnvOPKeyRef)
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); strings.HasPrefix(k, "OP_") {
			os.Unsetenv(k)
		}
	}
	os.Exit(m.Run())
}

// fakeOP puts a fake 1Password CLI first on PATH that serves key (an
// unencrypted private key path; key+".pub" its public key) for any item, and
// logs each call with its item reference to the returned log path.
func fakeOP(t *testing.T, key string) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "op.log")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> '" + log + "'\n" +
		"case \"$1 $2\" in\n" +
		"'signout --all') if [ -n \"$OP_FAKE_SIGNOUT_FAIL_AFTER_READ\" ] && [ -e '" + log + ".read' ]; then echo '[ERROR] network unreachable' >&2; exit 1; fi; exit 0;;\n" +
		"read\\ */'public key') : > '" + log + ".read'; /bin/cat '" + key + ".pub'; exit 0;;\n" +
		"read\\ */'private key?ssh-format=openssh') : > '" + log + ".read'; /bin/cat '" + key + "'; exit 0;;\n" +
		"esac\n" +
		"echo \"[ERROR] unexpected: $*\" >&2; exit 1\n"
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "op"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func genOPKey(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Fatalf("ssh-keygen not available: %v", err)
	}
	k := filepath.Join(t.TempDir(), "id")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", k).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return k
}

// userConfig writes a user config and points $FACTORY_CONFIG at it.
func userConfig(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "factory.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(userconfig.EnvPath, p)
}

func readSigners(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".factory", "allowed_signers"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantSignerLine(t *testing.T, login, key string) string {
	t.Helper()
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(pub))
	return login + ` namespaces="factory-ratify" ` + f[0] + " " + f[1] + "\n"
}

func lastOPRead(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return lines[len(lines)-1]
}

func TestKeysAddOP(t *testing.T) {
	key := genOPKey(t)
	log := fakeOP(t, key)
	dir := t.TempDir()
	if _, err := runKeys(t, dir, "--signer", "op:op://Work/abc123", "--as", "alice"); err != nil {
		t.Fatal(err)
	}
	if got := readSigners(t, dir); got != wantSignerLine(t, "alice", key) {
		t.Fatalf("allowed_signers %q", got)
	}
	if b, _ := os.ReadFile(log); string(b) != "signout --all\nread op://Work/abc123/public key\nsignout --all\n" {
		t.Fatalf("op calls %q", b)
	}
}

// Resolution order: --signer op:<ref> > (bare op) $FACTORY_OP_KEY_REF >
// signing.op_key_ref; --signer omitted uses signing.signer.
func TestOPRefResolutionOrder(t *testing.T) {
	key := genOPKey(t)
	log := fakeOP(t, key)
	userConfig(t, "signing:\n  signer: op\n  op_key_ref: op://Cfg/item\n")

	for _, tc := range []struct {
		name, env string
		args      []string
		want      string
	}{
		{"flag ref beats env and config", "op://Env/item", []string{"--signer", "op:op://Flag/item"}, "op://Flag/item"},
		{"bare op uses env", "op://Env/item", []string{"--signer", "op"}, "op://Env/item"},
		{"bare op uses config", "", []string{"--signer", "op"}, "op://Cfg/item"},
		{"omitted signer uses config signer", "", nil, "op://Cfg/item"},
		{"omitted signer, env ref", "op://Env/item", nil, "op://Env/item"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(userconfig.EnvOPKeyRef, tc.env)
			args := append([]string{"--as", "alice"}, tc.args...)
			if _, err := runKeys(t, t.TempDir(), args...); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(log); !strings.HasSuffix(string(b), "read "+tc.want+"/public key\nsignout --all\n") {
				t.Fatalf("op calls %q", b)
			}
		})
	}
}

func TestOPRefMissing(t *testing.T) {
	fakeOP(t, genOPKey(t))
	for name, cfg := range map[string]string{
		"no config":           "",
		"signer but no ref":   "signing:\n  signer: op\n",
		"ref of other signer": "signing:\n  signer: mac\n",
	} {
		t.Run(name, func(t *testing.T) {
			if cfg != "" {
				userConfig(t, cfg)
			}
			_, err := runKeys(t, t.TempDir(), "--signer", "op", "--as", "alice")
			if err == nil || !strings.Contains(err.Error(), userconfig.MissingRefMsg) {
				t.Fatalf("err = %v", err)
			}
			if strings.Contains(err.Error(), "Personal") {
				t.Fatalf("error assumes a vault: %v", err)
			}
		})
	}
	// Omitted --signer with no config signer: still required for keys add.
	if _, err := runKeys(t, t.TempDir(), "--as", "alice"); err == nil || !strings.Contains(err.Error(), "--signer") {
		t.Fatalf("err = %v", err)
	}
}

func TestOPRefInvalid(t *testing.T) {
	fakeOP(t, genOPKey(t))
	for _, s := range []string{"op:", "op:op://Work/item/public key", "op:op://Work/item?ssh-format=openssh", "op:Work/item"} {
		if _, err := runKeys(t, t.TempDir(), "--signer", s, "--as", "alice"); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	userConfig(t, "signing:\n  op_key_ref: op://Work/item/field\n")
	if _, err := runKeys(t, t.TempDir(), "--signer", "op", "--as", "alice"); err == nil || !strings.Contains(err.Error(), "op_key_ref") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseSignerOP(t *testing.T) {
	s, cleanup, err := parseSigner("op:op://Work/abc", "", "")
	defer cleanup()
	if err != nil || s.(ratify.OPSigner).ItemRef != "op://Work/abc" {
		t.Fatalf("%#v %v", s, err)
	}
	userConfig(t, "signing:\n  op_key_ref: op://Cfg/x\n")
	s, _, err = parseSigner("op", "", "")
	if err != nil || s.(ratify.OPSigner).ItemRef != "op://Cfg/x" {
		t.Fatalf("%#v %v", s, err)
	}
	if _, _, err := parseSigner("op:op://Work", "", ""); err == nil {
		t.Fatal("bad ref accepted")
	}
}

func TestRatifySignOP(t *testing.T) {
	key := genOPKey(t)
	log := fakeOP(t, key)
	f := newFakePR(t, signerLine(t, "alice", key))
	useFake(t, f)
	c := listCode(t)
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "op:op://Work/abc", "--as", "alice")
	if code != 0 || len(f.Posted) != 1 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	b, _ := os.ReadFile(log)
	if want := "signout --all\nread op://Work/abc/private key?ssh-format=openssh\nsignout --all\nsignout --all\n"; string(b) != want {
		t.Fatalf("op calls %q", b)
	}

	// With --signer omitted, signing.signer and signing.op_key_ref apply.
	userConfig(t, "signing:\n  signer: op\n  op_key_ref: op://Cfg/abc\n")
	f.Posted = nil
	code, out, errOut = runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--as", "alice")
	if code != 0 || len(f.Posted) != 1 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if got := lastOPRead(t, log); got != "signout --all" {
		t.Fatalf("last op call %q", got)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "read op://Cfg/abc/private key") {
		t.Fatalf("op calls %q", b)
	}

	// Without a user config, --signer is still required.
	t.Setenv(userconfig.EnvPath, filepath.Join(t.TempDir(), "none.yaml"))
	if code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--as", "alice"); code != 3 || !strings.Contains(out+errOut, "--signer") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

func TestInitBootstrapOP(t *testing.T) {
	key := genOPKey(t)
	dir := initRepo(t)
	fakeOP(t, key)
	stdout, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap", "--signer", "op:op://Work/abc")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
	if got := readSigners(t, dir); got != wantSignerLine(t, "alice", key) {
		t.Fatalf("allowed_signers %q", got)
	}
}

// init --bootstrap without --signer uses signing.signer instead of the
// 1password+mac default.
func TestInitBootstrapUserConfigSigner(t *testing.T) {
	key := genOPKey(t)
	dir := initRepo(t)
	fakeOP(t, key)
	userConfig(t, "signing:\n  signer: op\n  op_key_ref: op://Cfg/abc\n")
	stdout, stderr, err := runInit(t, dir, "--owner", "alice", "--bootstrap")
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stderr, "skipping") || !strings.Contains(stdout, "from op") {
		t.Fatalf("stdout %q stderr %q", stdout, stderr)
	}
	if got := readSigners(t, dir); got != wantSignerLine(t, "alice", key) {
		t.Fatalf("allowed_signers %q", got)
	}
}

// A failed final op signout fails the ratification: nothing is posted and
// the user is told to sign out by hand.
func TestRatifySignOPSignoutFails(t *testing.T) {
	key := genOPKey(t)
	fakeOP(t, key)
	t.Setenv("OP_FAKE_SIGNOUT_FAIL_AFTER_READ", "1")
	f := newFakePR(t, signerLine(t, "alice", key))
	useFake(t, f)
	c := listCode(t)
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "op:op://Work/abc", "--as", "alice")
	if code == 0 || len(f.Posted) != 0 {
		t.Fatalf("exit %d, posted %v: %s%s", code, f.Posted, out, errOut)
	}
	if !strings.Contains(errOut, "op signout failed; your 1Password CLI session may still be authorized — run `op signout --all`") {
		t.Fatalf("stderr: %s", errOut)
	}
}

// An --as that is not the posting account is refused before the signer runs:
// 1Password is never asked.
func TestRatifySignAsMismatchRefusedBeforeSigning(t *testing.T) {
	key := genOPKey(t)
	log := fakeOP(t, key)
	f := newFakePR(t, signerLine(t, "alice", key))
	f.Login = "mallory"
	useFake(t, f)
	c := listCode(t)
	code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "op:op://Work/abc", "--as", "Alice")
	want := "--as Alice doesn't match the GitHub account that would post the ratification (mallory); ratifications only count when posted by the signer's own account"
	if code != 3 || !strings.Contains(errOut, want) || len(f.Posted) != 0 {
		t.Fatalf("exit %d posted %v: %s%s", code, f.Posted, out, errOut)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		b, _ := os.ReadFile(log)
		t.Fatalf("op was invoked: %q", b)
	}
	// Same login in another case is accepted.
	f.Login = "ALICE"
	if code, out, errOut := runFactory(t, "frame", "ratify", "7", "--repo", tRepo, "--sign", c, "--signer", "op:op://Work/abc", "--as", "alice"); code != 0 || len(f.Posted) != 1 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}
