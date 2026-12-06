package ratify

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var principalRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// Namespace is the SSH signature namespace for ratification.
const Namespace = "factory-ratify"

// Signer produces SSH signatures over a payload.
type Signer interface {
	Name() string
	PublicKey() (string, error)
	Sign(data []byte) (sig []byte, err error)
}

// OnePasswordSocket is the 1Password SSH agent socket path. It returns "" when
// the home directory cannot be determined; callers must treat "" as unavailable.
func OnePasswordSocket() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Group Containers", "2BUA8C4S2C.com.1password", "t", "agent.sock")
}

// SecretiveSocket is the Secretive (macOS Secure Enclave) SSH agent socket
// path. It returns "" when the home directory cannot be determined.
func SecretiveSocket() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Containers", "com.maxgoedjen.Secretive.SecretAgent", "Data", "socket.ssh")
}

// AgentSigner signs through an ssh-agent (1Password, Secretive).
type AgentSigner struct{ Socket, PubKeyPath string }

// OnePassword returns a signer backed by the 1Password SSH agent.
func OnePassword(pubKeyPath string) AgentSigner {
	return AgentSigner{Socket: OnePasswordSocket(), PubKeyPath: pubKeyPath}
}

func (a AgentSigner) Name() string { return "agent:" + filepath.Base(a.Socket) }

func (a AgentSigner) PublicKey() (string, error) { return readFirstLine(a.PubKeyPath) }

func (a AgentSigner) Sign(data []byte) ([]byte, error) {
	return sign(data, a.PubKeyPath, true, a.Socket)
}

// FileSigner signs with a key file (sk-ecdsa handle or plain key).
type FileSigner struct{ KeyPath string }

func (f FileSigner) Name() string { return "file:" + filepath.Base(f.KeyPath) }

func (f FileSigner) PublicKey() (string, error) { return readFirstLine(f.KeyPath + ".pub") }

func (f FileSigner) Sign(data []byte) ([]byte, error) {
	return sign(data, f.KeyPath, false, "")
}

func readFirstLine(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read public key: %w", err)
	}
	line := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
	if line == "" {
		return "", fmt.Errorf("public key file %s is empty", path)
	}
	return line, nil
}

// childEnv returns the process environment with SSH_AUTH_SOCK replaced by sock, or
// removed when sock is empty.
func childEnv(sock string) []string {
	var out []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SSH_AUTH_SOCK=") {
			out = append(out, e)
		}
	}
	if sock != "" {
		out = append(out, "SSH_AUTH_SOCK="+sock)
	}
	return out
}

func privateTemp() (string, func(), error) {
	dir, err := os.MkdirTemp("", "factory-ratify-")
	if err != nil {
		return "", nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return dir, func() { os.RemoveAll(dir) }, nil
}

func sign(data []byte, keyPath string, useAgent bool, sock string) ([]byte, error) {
	dir, cleanup, err := privateTemp()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	df := filepath.Join(dir, "payload")
	if err := os.WriteFile(df, data, 0o600); err != nil {
		return nil, err
	}
	args := []string{"-Y", "sign", "-n", Namespace, "-f", keyPath}
	if useAgent {
		args = append(args, "-U")
	}
	args = append(args, df)
	cmd := exec.Command("ssh-keygen", args...)
	cmd.Env = childEnv(sock)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ssh-keygen sign: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	sig, err := os.ReadFile(df + ".sig")
	if err != nil {
		return nil, fmt.Errorf("read signature: %w", err)
	}
	return sig, nil
}

// Verify checks sig over data against allowedSigners for principal in the
// factory-ratify namespace.
func Verify(data, sig []byte, allowedSigners []byte, principal string) error {
	if !principalRE.MatchString(principal) {
		return fmt.Errorf("invalid principal %q", principal)
	}
	dir, cleanup, err := privateTemp()
	if err != nil {
		return err
	}
	defer cleanup()
	allowed := filepath.Join(dir, "allowed_signers")
	sigFile := filepath.Join(dir, "payload.sig")
	if err := os.WriteFile(allowed, allowedSigners, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(sigFile, sig, 0o600); err != nil {
		return err
	}
	cmd := exec.Command("ssh-keygen", "-Y", "verify", "-f", allowed, "-I", principal, "-n", Namespace, "-s", sigFile)
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return fmt.Errorf("signature verification failed: %w: %s", err, msg)
	}
	return nil
}

// ValidPrincipal reports whether s is a valid GitHub login usable as a principal.
func ValidPrincipal(s string) bool { return principalRE.MatchString(s) }
