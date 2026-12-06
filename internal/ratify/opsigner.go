package ratify

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// maxPrivateKey bounds the private key read from op; an OpenSSH ed25519 or
// ECDSA key is well under 1 KiB.
const maxPrivateKey = 64 << 10

// ValidateOPRef checks that ref is a 1Password item reference
// op://<vault>/<item>: no field, no query, no empty segment, no control
// characters and no surrounding space.
func ValidateOPRef(ref string) error {
	bad := func(why string) error {
		return fmt.Errorf("invalid 1Password item reference %q: %s (want op://<vault>/<item>)", ref, why)
	}
	rest, ok := strings.CutPrefix(ref, "op://")
	if !ok {
		return bad("must start with op://")
	}
	if strings.ContainsFunc(ref, unicode.IsControl) {
		return bad("contains control characters")
	}
	if strings.ContainsAny(rest, "?#") {
		return bad("must not have a query")
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		return bad("want exactly a vault and an item, with no field")
	}
	for _, p := range parts {
		if p == "" || strings.TrimSpace(p) != p {
			return bad("empty or space-padded segment")
		}
	}
	return nil
}

// OPSigner signs with an SSH key held in a 1Password item, fetched with the
// 1Password CLI for each signature. It signs out of op before and after, so
// 1Password asks for approval every time. The private key lives only in
// memory and in a private, short-lived ssh-agent; it is never written to disk.
type OPSigner struct {
	// ItemRef is the item reference, op://<vault>/<item>.
	ItemRef string
	// Command builds child processes (op, ssh-agent, ssh-add, ssh-keygen);
	// nil means exec.Command. Tests inject it.
	Command func(name string, args ...string) *exec.Cmd
	// TempRoot is where the private temp dir is made ("" means os.TempDir()).
	TempRoot string
}

func (o OPSigner) Name() string { return "op:" + o.ItemRef }

// opEnv returns a scrubbed child environment: HOME, PATH, a few harmless
// locale/user variables and OP_*. The user's SSH_AUTH_SOCK never passes; sock,
// when set, becomes the child's SSH_AUTH_SOCK.
func opEnv(sock string) []string {
	keep := map[string]bool{"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "TMPDIR": true, "XDG_CONFIG_HOME": true}
	out := []string{}
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if keep[k] || strings.HasPrefix(k, "OP_") {
			out = append(out, e)
		}
	}
	if sock != "" {
		out = append(out, "SSH_AUTH_SOCK="+sock)
	}
	return out
}

func (o OPSigner) cmd(sock, name string, args ...string) *exec.Cmd {
	mk := o.Command
	if mk == nil {
		mk = exec.Command
	}
	c := mk(name, args...)
	c.Env = opEnv(sock)
	return c
}

// firstLines bounds a child's stderr for an error message.
func firstLines(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	return s
}

// PublicKey reads the item's public key with `op read <ref>/public key`.
func (o OPSigner) PublicKey() (string, error) {
	if err := ValidateOPRef(o.ItemRef); err != nil {
		return "", err
	}
	c := o.cmd("", "op", "read", o.ItemRef+"/public key")
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("op read public key of %s: %w: %s", o.ItemRef, err, firstLines(stderr.Bytes()))
	}
	line := strings.TrimSpace(strings.SplitN(stdout.String(), "\n", 2)[0])
	if line == "" {
		return "", fmt.Errorf("op read public key of %s: empty", o.ItemRef)
	}
	return line, nil
}

// signout ends any op CLI session so the next op command must be approved.
// Not being signed in is not an error.
func (o OPSigner) signout() error {
	c := o.cmd("", "op", "signout")
	out, err := c.CombinedOutput()
	if err == nil {
		return nil
	}
	if l := strings.ToLower(string(out)); strings.Contains(l, "not signed in") || strings.Contains(l, "not currently signed in") {
		return nil
	}
	return fmt.Errorf("op signout: %w: %s", err, firstLines(out))
}

// readPrivateKey runs op read for the private key, reading stdout straight
// into one fixed buffer so no other copy of the key is made. On error the
// buffer is zeroed and only op's stderr is reported.
func (o OPSigner) readPrivateKey() ([]byte, error) {
	c := o.cmd("", "op", "read", o.ItemRef+"/private key?ssh-format=openssh")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	pipe, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("op read private key: %w", err)
	}
	buf := make([]byte, maxPrivateKey)
	n, rerr := io.ReadFull(pipe, buf)
	if rerr == nil {
		// Full buffer: the item is not a plain SSH key. Drain and fail.
		_, _ = io.Copy(io.Discard, pipe)
		rerr = errors.New("private key too large")
	} else if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
		rerr = nil
	}
	werr := c.Wait()
	if werr != nil || rerr != nil {
		clear(buf)
		if werr != nil {
			return nil, fmt.Errorf("op read private key of %s: %w: %s", o.ItemRef, werr, firstLines(stderr.Bytes()))
		}
		return nil, fmt.Errorf("op read private key of %s: %w", o.ItemRef, rerr)
	}
	if n == 0 {
		return nil, fmt.Errorf("op read private key of %s: empty", o.ItemRef)
	}
	return buf[:n], nil
}

// nonInteractiveAuth names op credentials that bypass the approval prompt.
var nonInteractiveAuth = []string{"OP_SERVICE_ACCOUNT_TOKEN", "OP_CONNECT_TOKEN"}

// Sign signs data with the item's key: op signout, op read the private key
// into memory, load it into a private ssh-agent over stdin, sign with
// ssh-keygen -U against that agent, then kill the agent, remove the temp dir,
// zero the key and op signout again.
func (o OPSigner) Sign(data []byte) (sig []byte, err error) {
	if err := ValidateOPRef(o.ItemRef); err != nil {
		return nil, err
	}
	for _, v := range nonInteractiveAuth {
		if os.Getenv(v) != "" {
			return nil, fmt.Errorf("%s is set: 1Password would sign without asking; unset it to sign with op:", v)
		}
	}
	if err := o.signout(); err != nil {
		return nil, fmt.Errorf("cannot end the existing 1Password CLI session: %w", err)
	}
	defer func() { _ = o.signout() }()

	dir, err := os.MkdirTemp(o.TempRoot, "factory-op-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}

	key, err := o.readPrivateKey()
	if err != nil {
		return nil, err
	}
	defer clear(key)

	sock := filepath.Join(dir, "agent.sock")
	agent := o.cmd(sock, "ssh-agent", "-D", "-a", sock)
	if err := agent.Start(); err != nil {
		return nil, fmt.Errorf("start ssh-agent: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = agent.Wait(); close(exited) }()
	defer func() {
		_ = agent.Process.Kill()
		<-exited
	}()
	if err := waitForSocket(sock, exited, 5*time.Second); err != nil {
		return nil, err
	}

	add := o.cmd(sock, "ssh-add", "-q", "-t", "60", "-")
	add.Stdin = bytes.NewReader(key)
	if out, err := add.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ssh-add (private agent): %w: %s", err, firstLines(out))
	}
	clear(key)

	list := o.cmd(sock, "ssh-add", "-L")
	var stdout, stderr bytes.Buffer
	list.Stdout, list.Stderr = &stdout, &stderr
	if err := list.Run(); err != nil {
		return nil, fmt.Errorf("ssh-add -L (private agent): %w: %s", err, firstLines(stderr.Bytes()))
	}
	pubs := strings.Fields(strings.TrimSpace(stdout.String()))
	if lines := strings.Split(strings.TrimSpace(stdout.String()), "\n"); len(lines) != 1 || len(pubs) < 2 {
		return nil, errors.New("private agent does not hold exactly one key")
	}
	pubFile := filepath.Join(dir, "key.pub")
	if err := os.WriteFile(pubFile, []byte(strings.TrimSpace(stdout.String())+"\n"), 0o600); err != nil {
		return nil, err
	}
	df := filepath.Join(dir, "payload")
	if err := os.WriteFile(df, data, 0o600); err != nil {
		return nil, err
	}
	kg := o.cmd(sock, "ssh-keygen", "-Y", "sign", "-n", Namespace, "-f", pubFile, "-U", df)
	stderr.Reset()
	kg.Stderr = &stderr
	if err := kg.Run(); err != nil {
		return nil, fmt.Errorf("ssh-keygen sign: %w: %s", err, firstLines(stderr.Bytes()))
	}
	sig, err = os.ReadFile(df + ".sig")
	if err != nil {
		return nil, fmt.Errorf("read signature: %w", err)
	}
	return sig, nil
}

func waitForSocket(sock string, exited <-chan struct{}, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(sock); err == nil {
			return nil
		}
		select {
		case <-exited:
			return errors.New("private ssh-agent exited before creating its socket")
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("private ssh-agent did not create its socket within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
