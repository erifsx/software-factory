package ratify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// maxPrivateKey bounds the private key read from op; an OpenSSH ed25519 or
// ECDSA key is well under 1 KiB.
const maxPrivateKey = 64 << 10

// agentKeyLifetime bounds how long the private agent holds the key, in case
// cleanup never runs.
const agentKeyLifetime = "5"

// ErrSignoutFailed reports that the final `op signout --all` failed, so the
// 1Password CLI session may still be authorized. Sign and PublicKey wrap it.
var ErrSignoutFailed = errors.New("op signout failed; your 1Password CLI session may still be authorized — run `op signout --all`")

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
//
// Residual risk: the private agent runs as the invoking user, so another
// process of the same user could connect to its socket (0700 dir) during the
// few seconds it holds the key. Proof of presence rests on 1Password's prompt.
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

// baseEnv holds the harmless variables every child keeps.
var baseEnv = map[string]bool{"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "TMPDIR": true}

// opEnv is op's environment: the base variables, XDG_CONFIG_HOME and OP_*
// except OP_SESSION_* (session tokens would let op skip the prompt). Never
// SSH_AUTH_SOCK.
func opEnv() []string {
	out := []string{}
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if baseEnv[k] || k == "XDG_CONFIG_HOME" || (strings.HasPrefix(k, "OP_") && !strings.HasPrefix(k, "OP_SESSION_")) {
			out = append(out, e)
		}
	}
	return out
}

// sshEnv is the ssh tools' environment: the base variables and the private
// agent's socket. No OP_* and never the user's SSH_AUTH_SOCK.
func sshEnv(sock string) []string {
	out := []string{}
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); baseEnv[k] {
			out = append(out, e)
		}
	}
	return append(out, "SSH_AUTH_SOCK="+sock)
}

// sshTool prefers the system binary on macOS, so a PATH entry earlier than
// /usr/bin cannot stand in for the tools that handle the key.
func sshTool(name string) string {
	if runtime.GOOS == "darwin" {
		p := "/usr/bin/" + name
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}

func (o OPSigner) mk(name string, args ...string) *exec.Cmd {
	if o.Command != nil {
		return o.Command(name, args...)
	}
	return exec.Command(name, args...)
}

func (o OPSigner) op(args ...string) *exec.Cmd {
	c := o.mk("op", args...)
	c.Env = opEnv()
	return c
}

func (o OPSigner) ssh(sock, name string, args ...string) *exec.Cmd {
	c := o.mk(sshTool(name), args...)
	c.Env = sshEnv(sock)
	return c
}

// run starts c and waits for it, killing it (and closing extra, e.g. a
// stdout pipe) if ctx ends first.
func run(ctx context.Context, c *exec.Cmd, extra io.Closer) error {
	if err := c.Start(); err != nil {
		if extra != nil {
			extra.Close()
		}
		return err
	}
	return wait(ctx, c, extra, nil)
}

// wait waits for a started c; body, if set, runs before Wait (e.g. to read a
// pipe). If ctx ends first, c is killed and extra closed.
func wait(ctx context.Context, c *exec.Cmd, extra io.Closer, body func() error) error {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Process.Kill()
			if extra != nil {
				extra.Close()
			}
		case <-done:
		}
	}()
	var berr error
	if body != nil {
		berr = body()
	}
	err := c.Wait()
	close(done)
	if ctx.Err() != nil {
		return errors.New("interrupted by signal")
	}
	if berr != nil {
		return berr
	}
	return err
}

// firstLines bounds a child's stderr for an error message.
func firstLines(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	return s
}

// signalContext returns a context cancelled on SIGINT, SIGTERM or SIGHUP.
// While it is active those signals do not kill the process, so cleanup (agent
// kill, temp dir removal, op signout) still runs.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
}

// signout ends every op CLI session so the next op command must be approved.
// Not being signed in is not an error. It deliberately ignores ctx: it must
// run during cleanup after an interrupt.
func (o OPSigner) signout() error {
	c := o.op("signout", "--all")
	out, err := c.CombinedOutput()
	if err == nil {
		return nil
	}
	if l := strings.ToLower(string(out)); strings.Contains(l, "not signed in") || strings.Contains(l, "not currently signed in") {
		return nil
	}
	return fmt.Errorf("op signout --all: %w: %s", err, firstLines(out))
}

// finalSignout runs the closing signout and folds a failure into *err.
func (o OPSigner) finalSignout(err *error) {
	if serr := o.signout(); serr != nil {
		*err = errors.Join(*err, fmt.Errorf("%w: %v", ErrSignoutFailed, serr))
	}
}

// PublicKey reads the item's public key with `op read <ref>/public key`,
// signing out before and after so no authorized session is left behind.
func (o OPSigner) PublicKey() (line string, err error) {
	if err := ValidateOPRef(o.ItemRef); err != nil {
		return "", err
	}
	ctx, stop := signalContext()
	defer stop()
	if err := o.signout(); err != nil {
		return "", fmt.Errorf("cannot end the existing 1Password CLI session: %w", err)
	}
	defer o.finalSignout(&err)
	c := o.op("read", o.ItemRef+"/public key")
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := run(ctx, c, nil); err != nil {
		return "", fmt.Errorf("op read public key of %s: %w: %s", o.ItemRef, err, firstLines(stderr.Bytes()))
	}
	line = strings.TrimSpace(strings.SplitN(stdout.String(), "\n", 2)[0])
	if line == "" {
		return "", fmt.Errorf("op read public key of %s: empty", o.ItemRef)
	}
	return line, nil
}

// readPrivateKey runs op read for the private key, reading stdout straight
// into one fixed buffer so no other copy of the key is made, and normalizes
// CRLF to LF in place. On error the buffer is zeroed and only op's stderr is
// reported.
func (o OPSigner) readPrivateKey(ctx context.Context) ([]byte, error) {
	c := o.op("read", o.ItemRef+"/private key?ssh-format=openssh")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	pipe, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		pipe.Close()
		return nil, fmt.Errorf("op read private key: %w", err)
	}
	buf := make([]byte, maxPrivateKey)
	n := 0
	err = wait(ctx, c, pipe, func() error {
		var rerr error
		n, rerr = io.ReadFull(pipe, buf)
		switch {
		case rerr == nil:
			// Full buffer: the item is not a plain SSH key. Drain and fail.
			_, _ = io.Copy(io.Discard, pipe)
			return errors.New("private key too large")
		case errors.Is(rerr, io.EOF), errors.Is(rerr, io.ErrUnexpectedEOF):
			return nil
		}
		return rerr
	})
	if err != nil {
		clear(buf)
		return nil, fmt.Errorf("op read private key of %s: %w: %s", o.ItemRef, err, firstLines(stderr.Bytes()))
	}
	key := crlfToLF(buf[:n])
	clear(buf[len(key):n])
	if len(key) == 0 {
		return nil, fmt.Errorf("op read private key of %s: empty", o.ItemRef)
	}
	return key, nil
}

// crlfToLF rewrites CRLF as LF in place and returns the shortened slice.
func crlfToLF(b []byte) []byte {
	j := 0
	for i := 0; i < len(b); i++ {
		if b[i] == '\r' && i+1 < len(b) && b[i+1] == '\n' {
			continue
		}
		b[j] = b[i]
		j++
	}
	return b[:j]
}

// nonInteractiveAuth names op credentials that bypass the approval prompt.
var nonInteractiveAuth = []string{"OP_SERVICE_ACCOUNT_TOKEN", "OP_CONNECT_TOKEN"}

// Sign signs data with the item's key: op signout, op read the private key
// into memory, op signout, load the key into a private ssh-agent over stdin,
// sign with ssh-keygen -U against that agent, then kill the agent, remove the
// temp dir, zero the key and op signout again. SIGINT, SIGTERM and SIGHUP
// abort the signature but not the cleanup. If the final signout fails, the
// error wraps ErrSignoutFailed and the signature must not be used.
func (o OPSigner) Sign(data []byte) (sig []byte, err error) {
	if err := ValidateOPRef(o.ItemRef); err != nil {
		return nil, err
	}
	for _, v := range nonInteractiveAuth {
		if os.Getenv(v) != "" {
			return nil, fmt.Errorf("%s is set: 1Password would sign without asking; unset it to sign with op:", v)
		}
	}
	ctx, stop := signalContext()
	defer stop()
	if err := o.signout(); err != nil {
		return nil, fmt.Errorf("cannot end the existing 1Password CLI session: %w", err)
	}
	defer func() {
		o.finalSignout(&err)
		if err != nil {
			sig = nil
		}
	}()

	dir, err := os.MkdirTemp(o.TempRoot, "factory-op-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}

	key, err := o.readPrivateKey(ctx)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	// End the session at once; the deferred signout is the backstop.
	_ = o.signout()

	sock := filepath.Join(dir, "agent.sock")
	agent := o.ssh(sock, "ssh-agent", "-D", "-a", sock)
	if err := agent.Start(); err != nil {
		return nil, fmt.Errorf("start ssh-agent: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = agent.Wait(); close(exited) }()
	defer func() {
		_ = agent.Process.Kill()
		<-exited
	}()
	if err := waitForSocket(ctx, sock, exited, 5*time.Second); err != nil {
		return nil, err
	}

	add := o.ssh(sock, "ssh-add", "-q", "-t", agentKeyLifetime, "-")
	add.Stdin = bytes.NewReader(key)
	var out bytes.Buffer
	add.Stdout, add.Stderr = &out, &out
	if err := run(ctx, add, nil); err != nil {
		return nil, fmt.Errorf("ssh-add (private agent): %w: %s", err, firstLines(out.Bytes()))
	}
	clear(key)

	list := o.ssh(sock, "ssh-add", "-L")
	var stdout, stderr bytes.Buffer
	list.Stdout, list.Stderr = &stdout, &stderr
	if err := run(ctx, list, nil); err != nil {
		return nil, fmt.Errorf("ssh-add -L (private agent): %w: %s", err, firstLines(stderr.Bytes()))
	}
	pub := strings.TrimSpace(stdout.String())
	if lines := strings.Split(pub, "\n"); len(lines) != 1 || len(strings.Fields(pub)) < 2 {
		return nil, errors.New("private agent does not hold exactly one key")
	}
	pubFile := filepath.Join(dir, "key.pub")
	if err := os.WriteFile(pubFile, []byte(pub+"\n"), 0o600); err != nil {
		return nil, err
	}
	df := filepath.Join(dir, "payload")
	if err := os.WriteFile(df, data, 0o600); err != nil {
		return nil, err
	}
	kg := o.ssh(sock, "ssh-keygen", "-Y", "sign", "-n", Namespace, "-f", pubFile, "-U", df)
	stderr.Reset()
	kg.Stderr = &stderr
	if err := run(ctx, kg, nil); err != nil {
		return nil, fmt.Errorf("ssh-keygen sign: %w: %s", err, firstLines(stderr.Bytes()))
	}
	sig, err = os.ReadFile(df + ".sig")
	if err != nil {
		return nil, fmt.Errorf("read signature: %w", err)
	}
	return sig, nil
}

func waitForSocket(ctx context.Context, sock string, exited <-chan struct{}, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(sock); err == nil {
			return nil
		}
		select {
		case <-exited:
			return errors.New("private ssh-agent exited before creating its socket")
		case <-ctx.Done():
			return errors.New("interrupted by signal")
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("private ssh-agent did not create its socket within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
