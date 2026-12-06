package creds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/redact"
)

func TestResolveRegisters(t *testing.T) {
	red := redact.New()
	r := &Resolver{Red: red, Run: func(_ context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") != "read op://V/I/f" {
			t.Fatalf("args %v", args)
		}
		return []byte("tok-value\n"), nil
	}}
	got, err := r.Resolve(context.Background(), "op://V/I/f")
	if err != nil || got != "tok-value" {
		t.Fatalf("%q %v", got, err)
	}
	if red.String("tok-value") != "[REDACTED]" {
		t.Fatal("not registered")
	}
}

func TestResolveErrorNoValue(t *testing.T) {
	red := redact.New()
	red.Add("hunter2-secret")
	r := &Resolver{Red: red, Run: func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("[ERROR] item not found hunter2-secret")
	}}
	_, err := r.Resolve(context.Background(), "op://V/I/f")
	if err == nil || strings.Contains(err.Error(), "hunter2-secret") || !strings.Contains(err.Error(), "[REDACTED]") || !strings.Contains(err.Error(), "op://V/I/f") || !strings.Contains(err.Error(), "item not found") {
		t.Fatalf("err %v", err)
	}
}

func TestResolveEnv(t *testing.T) {
	r := &Resolver{Red: redact.New(), Run: func(_ context.Context, args ...string) ([]byte, error) {
		return []byte("val-" + args[1][len(args[1])-1:] + "\n"), nil
	}}
	m, err := r.ResolveEnv(context.Background(), map[string]string{"A": "op://V/I/a", "B": "op://V/I/b"})
	if err != nil || m["A"] != "val-a" || m["B"] != "val-b" {
		t.Fatalf("%v %v", m, err)
	}
}

func TestChildEnv(t *testing.T) {
	in := []string{"HOME=/h", "PATH=/p", "USER=u", "TMPDIR=/t", "SSH_AUTH_SOCK=/s", "OP_SERVICE_ACCOUNT_TOKEN=x", "OP_SESSION_my=y", "AWS_KEY=z"}
	got := strings.Join(childEnv(in), ",")
	if got != "HOME=/h,PATH=/p,USER=u,TMPDIR=/t,OP_SERVICE_ACCOUNT_TOKEN=x" {
		t.Fatalf("got %s", got)
	}
}

func TestResolveRejectsBadRef(t *testing.T) {
	called := false
	r := &Resolver{Red: redact.New(), Run: func(context.Context, ...string) ([]byte, error) { called = true; return nil, nil }}
	for _, ref := range []string{"--help", "sk-abc", "op://v/i"} {
		if _, err := r.Resolve(context.Background(), ref); err == nil {
			t.Errorf("%q accepted", ref)
		}
	}
	if called {
		t.Fatal("Run called for invalid ref")
	}
}
