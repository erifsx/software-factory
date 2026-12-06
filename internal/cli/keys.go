package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/erifsx/software-factory/internal/ratify"
	"github.com/erifsx/software-factory/internal/userconfig"
)

var acceptedKeyTypes = map[string]bool{
	"ssh-ed25519":                        true,
	"ecdsa-sha2-nistp256":                true,
	"ecdsa-sha2-nistp384":                true,
	"ecdsa-sha2-nistp521":                true,
	"sk-ssh-ed25519@openssh.com":         true,
	"sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// listAgentKeys lists public keys held by the ssh-agent at socket. It is a
// variable so tests can replace it.
var listAgentKeys = func(socket string) ([]string, error) {
	cmd := exec.Command("ssh-add", "-L")
	cmd.Env = append(os.Environ(), "SSH_AUTH_SOCK="+socket)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 &&
			strings.Contains(stdout.String()+stderr.String(), "The agent has no identities") {
			return nil, nil
		}
		return nil, fmt.Errorf("ssh-add -L: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var lines []string
	for _, l := range strings.Split(stdout.String(), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

// parseKeyLine splits an ssh public key line into type, base64 and comment,
// validating the type and the embedded type string.
func parseKeyLine(line string) (typ, b64, comment string, err error) {
	f := strings.Fields(line)
	if len(f) < 2 {
		return "", "", "", errors.New("malformed public key line")
	}
	typ, b64 = f[0], f[1]
	comment = strings.Join(f[2:], " ")
	if !acceptedKeyTypes[typ] {
		return "", "", "", fmt.Errorf("unsupported key type %q (accepted: ssh-ed25519, ecdsa-sha2-nistp256/384/521, sk-ssh-ed25519@openssh.com, sk-ecdsa-sha2-nistp256@openssh.com)", typ)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", "", "", fmt.Errorf("key is not valid base64: %w", err)
	}
	if len(raw) < 4 {
		return "", "", "", errors.New("key blob too short")
	}
	n := binary.BigEndian.Uint32(raw)
	if uint64(n) > uint64(len(raw)-4) || string(raw[4:4+n]) != typ {
		return "", "", "", fmt.Errorf("key blob does not match declared type %q", typ)
	}
	return typ, b64, comment, nil
}

// AddKey appends a signer line for login and keyLine (a public key line) to
// <repoDir>/.factory/allowed_signers, creating it if needed. It errors if the
// key is already present for any principal.
func AddKey(repoDir, login, keyLine string) error {
	if !ratify.ValidPrincipal(login) {
		return fmt.Errorf("invalid GitHub login %q", login)
	}
	typ, b64, _, err := parseKeyLine(keyLine)
	if err != nil {
		return err
	}
	path := filepath.Join(repoDir, filepath.FromSlash(allowedSignersPath))
	dir := filepath.Dir(path)
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, l := range strings.Split(string(existing), "\n") {
		f := strings.Fields(l)
		for i := 0; i+1 < len(f); i++ {
			if f[i] == typ && f[i+1] == b64 {
				return fmt.Errorf("key already present in .factory/allowed_signers (principal %s)", f[0])
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	content := string(existing)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += fmt.Sprintf("%s namespaces=%q %s %s\n", login, ratify.Namespace, typ, b64)
	tmp, err := os.CreateTemp(dir, ".allowed_signers-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// signerHelp documents --signer for keys add and init (file: names a public key).
const signerHelp = "1password, mac, op:op://<vault>/<item>, op, or file:<pubkey path>. " +
	"op fetches the key with the 1Password CLI, so 1Password asks on every use; bare op reads the item " +
	"reference from $FACTORY_OP_KEY_REF or signing.op_key_ref in ~/.config/factory/factory.yaml. " +
	"The 1password (SSH agent) signer may reuse cached approvals: prefer op when proof of presence matters. " +
	"Default: signing.signer from ~/.config/factory/factory.yaml"

// opSigner builds the op signer for spec (op or op:<ref>). The item reference
// comes from the spec, else $FACTORY_OP_KEY_REF, else the user config's
// signing.op_key_ref; no vault is ever assumed. The user config is read only
// for a bare op.
func opSigner(spec string) (ratify.OPSigner, error) {
	var cfg *userconfig.Config
	if spec == "op" {
		c, err := userconfig.Load()
		if err != nil {
			return ratify.OPSigner{}, err
		}
		cfg = c
	}
	ref, _, err := userconfig.ResolveOPRef(spec, cfg, os.Getenv)
	if err != nil {
		return ratify.OPSigner{}, err
	}
	return ratify.OPSigner{ItemRef: ref}, nil
}

// configSigner returns signing.signer from the user config ("" if unset).
// pub is true for keys add and init, whose file: names a public key: the
// configured file:<private key> then becomes file:<private key>.pub.
func configSigner(pub bool) (string, error) {
	cfg, err := userconfig.Load()
	if err != nil {
		return "", err
	}
	s := cfg.Signing.Signer
	if p, ok := strings.CutPrefix(s, "file:"); ok && pub && !strings.HasSuffix(p, ".pub") {
		s += ".pub"
	}
	return s, nil
}

// resolveKey returns the public key line for signer.
func resolveKey(signer, comment string) (string, error) {
	if userconfig.IsOP(signer) {
		s, err := opSigner(signer)
		if err != nil {
			return "", err
		}
		return s.PublicKey()
	}
	if p, ok := strings.CutPrefix(signer, "file:"); ok {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("read public key: %w", err)
		}
		line := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
		if line == "" {
			return "", fmt.Errorf("public key file %s is empty", p)
		}
		return line, nil
	}
	var sock, hint string
	switch signer {
	case "1password":
		sock = ratify.OnePasswordSocket()
		hint = `enable it in 1Password: Settings → Developer → "Use the SSH agent"`
	case "mac":
		sock = ratify.SecretiveSocket()
		hint = "install Secretive and create a key"
	default:
		return "", fmt.Errorf("unknown signer %q (want 1password, mac, op[:op://<vault>/<item>] or file:<pubkey path>)", signer)
	}
	if sock == "" {
		return "", fmt.Errorf("signer %s is unavailable: %s", signer, hint)
	}
	if _, err := os.Stat(sock); err != nil {
		return "", fmt.Errorf("signer %s agent socket not found at %s: %s", signer, sock, hint)
	}
	keys, err := listAgentKeys(sock)
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("no keys in %s agent", signer)
	}
	var matches, comments []string
	for _, k := range keys {
		_, _, c, perr := parseKeyLine(k)
		if perr != nil {
			// unsupported agent keys are never candidates
			continue
		}
		comments = append(comments, fmt.Sprintf("%q", c))
		if comment == "" || strings.Contains(c, comment) {
			matches = append(matches, k)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) == 0 && comment == "" {
		return "", fmt.Errorf("no supported keys in %s agent", signer)
	}
	return "", fmt.Errorf("want exactly one key, %d match; use --key-comment to pick one of: %s", len(matches), strings.Join(comments, ", "))
}

func newKeysCmd() *cobra.Command {
	keys := &cobra.Command{Use: "keys", Short: "Manage ratification signing keys"}
	keys.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	var signer, login, comment, repoDir string
	add := &cobra.Command{
		Use:   "add [--signer 1password|mac|op[:op://<vault>/<item>]|file:<pubkey>] --as <login> [--key-comment <substr>]",
		Short: "Enroll a signing key in .factory/allowed_signers",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr(cmd, fmt.Errorf("unexpected arguments: %v", args))
			}
			if login == "" {
				return usageErr(cmd, errors.New("--as is required"))
			}
			if signer == "" {
				s, err := configSigner(true)
				if err != nil {
					return usageErr(cmd, err)
				}
				if s == "" {
					return usageErr(cmd, errors.New("--signer is required (or set signing.signer in ~/.config/factory/factory.yaml)"))
				}
				signer = s
			}
			if !ratify.ValidPrincipal(login) {
				return usageErr(cmd, fmt.Errorf("invalid GitHub login %q", login))
			}
			if repoDir == "" {
				out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
				if err != nil {
					return usageErr(cmd, errors.New("not in a git repository (use --repo-dir)"))
				}
				repoDir = strings.TrimSpace(string(out))
			}
			line, err := resolveKey(signer, comment)
			if err != nil {
				return fail(cmd, err)
			}
			if err := AddKey(repoDir, login, line); err != nil {
				return fail(cmd, err)
			}
			typ := strings.Fields(line)[0]
			fmt.Fprintf(cmd.OutOrStdout(), "added %s key for %s to .factory/allowed_signers\n", typ, login)
			fmt.Fprintln(cmd.OutOrStdout(), "this is a frame change: it must be ratified by an existing signer before merge")
			return nil
		},
	}
	add.Flags().StringVar(&signer, "signer", "", signerHelp)
	add.Flags().StringVar(&login, "as", "", "GitHub login to enroll the key for")
	add.Flags().StringVar(&comment, "key-comment", "", "select the agent key whose comment contains this text")
	add.Flags().StringVar(&repoDir, "repo-dir", "", "repository top-level (default: git top-level of cwd)")
	add.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	keys.AddCommand(add)
	return keys
}
