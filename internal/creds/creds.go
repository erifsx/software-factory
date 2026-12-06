// Package creds resolves 1Password op:// references into secret values and
// registers each with the redactor.
package creds

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/erifsx/software-factory/internal/redact"
	"github.com/erifsx/software-factory/internal/userconfig"
)

// Resolver reads secrets through the op CLI.
type Resolver struct {
	Run func(ctx context.Context, args ...string) ([]byte, error)
	Red *redact.Redactor
}

// NewResolver returns a Resolver that execs op with a scrubbed environment
// (no SSH_AUTH_SOCK, no OP_SESSION_*).
func NewResolver(red *redact.Redactor) *Resolver {
	return &Resolver{Red: red, Run: runOP}
}

func childEnv(in []string) []string {
	var out []string
	for _, kv := range in {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME", k == "PATH", k == "USER", k == "TMPDIR":
			out = append(out, kv)
		case strings.HasPrefix(k, "OP_") && !strings.HasPrefix(k, "OP_SESSION_"):
			out = append(out, kv)
		}
	}
	return out
}

func runOP(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "op", args...)
	cmd.Env = childEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Resolve runs `op read ref`, trims one trailing newline and registers the
// value with the redactor. Errors name the ref, never a value.
func (r *Resolver) Resolve(ctx context.Context, ref string) (string, error) {
	if !userconfig.ValidOPFieldRef(ref) {
		return "", fmt.Errorf("resolve: invalid 1Password reference (want op://<vault>/<item>/<field>)")
	}
	out, err := r.Run(ctx, "read", ref)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %s", ref, r.Red.String(err.Error()))
	}
	v := strings.TrimSuffix(string(out), "\n")
	r.Red.Add(v)
	return v, nil
}

// ResolveEnv resolves every reference in m, in key order.
func (r *Resolver) ResolveEnv(ctx context.Context, m map[string]string) (map[string]string, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(m))
	for _, k := range keys {
		v, err := r.Resolve(ctx, m[k])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = v
	}
	return out, nil
}
