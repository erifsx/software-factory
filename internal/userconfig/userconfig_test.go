package userconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "factory.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTORY_CONFIG", p)
	return p
}

func TestPath(t *testing.T) {
	t.Setenv("FACTORY_CONFIG", "")
	t.Setenv("HOME", "/h")
	t.Setenv("XDG_CONFIG_HOME", "")
	if p, err := Path(); err != nil || p != "/h/.config/factory/factory.yaml" {
		t.Fatalf("%q %v", p, err)
	}
	t.Setenv("XDG_CONFIG_HOME", "/x")
	if p, _ := Path(); p != "/x/factory/factory.yaml" {
		t.Fatalf("%q", p)
	}
	t.Setenv("FACTORY_CONFIG", "/f.yaml")
	if p, _ := Path(); p != "/f.yaml" {
		t.Fatalf("%q", p)
	}
}

func TestLoad(t *testing.T) {
	write(t, "signing:\n  signer: op\n  op_key_ref: op://Work/abc123\n")
	c, err := Load()
	if err != nil || c.Signing.Signer != "op" || c.Signing.OPKeyRef != "op://Work/abc123" {
		t.Fatalf("%+v %v", c, err)
	}

	// A missing file is an empty config.
	t.Setenv("FACTORY_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	if c, err := Load(); err != nil || !reflect.DeepEqual(*c, Config{}) {
		t.Fatalf("%+v %v", c, err)
	}
	write(t, "")
	if c, err := Load(); err != nil || !reflect.DeepEqual(*c, Config{}) {
		t.Fatalf("%+v %v", c, err)
	}

	for name, body := range map[string]string{
		"unknown field":   "signing:\n  signr: op\n",
		"unknown top":     "other: 1\n",
		"bad signer":      "signing:\n  signer: yubikey\n",
		"empty file path": "signing:\n  signer: 'file:'\n",
		"ref with field":  "signing:\n  op_key_ref: op://Work/item/private key\n",
		"ref with query":  "signing:\n  op_key_ref: op://Work/item?ssh-format=openssh\n",
		"ref no scheme":   "signing:\n  op_key_ref: Work/item\n",
	} {
		p := write(t, body)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: err = %v (want error naming %s)", name, err, p)
		}
	}
	for _, s := range []string{"op", "1password", "mac", "file:/k/id"} {
		write(t, "signing:\n  signer: '"+s+"'\n")
		if _, err := Load(); err != nil {
			t.Errorf("signer %q: %v", s, err)
		}
	}
}

func TestResolveOPRef(t *testing.T) {
	cfg := &Config{Signing: Signing{OPKeyRef: "op://Cfg/item"}}
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	// Explicit op:<ref> wins over everything.
	env[EnvOPKeyRef] = "op://Env/item"
	if ref, src, err := ResolveOPRef("op:op://Flag/item", cfg, getenv); err != nil || ref != "op://Flag/item" || src != SourceFlag {
		t.Fatalf("%q %q %v", ref, src, err)
	}
	// Bare op: env, then user config.
	if ref, src, err := ResolveOPRef("op", cfg, getenv); err != nil || ref != "op://Env/item" || src != SourceEnv {
		t.Fatalf("%q %q %v", ref, src, err)
	}
	delete(env, EnvOPKeyRef)
	if ref, src, err := ResolveOPRef("op", cfg, getenv); err != nil || ref != "op://Cfg/item" || src != SourceUserConfig {
		t.Fatalf("%q %q %v", ref, src, err)
	}
	// Nothing configured: the documented error, and no vault is assumed.
	for _, c := range []*Config{nil, {}} {
		ref, src, err := ResolveOPRef("op", c, getenv)
		if err == nil || err.Error() != MissingRefMsg || ref != "" || src != SourceMissing {
			t.Fatalf("%q %q %v", ref, src, err)
		}
	}
	// Invalid refs are rejected wherever they come from.
	if _, _, err := ResolveOPRef("op:op://v/i/f", nil, getenv); err == nil {
		t.Fatal("flag ref with a field accepted")
	}
	if _, _, err := ResolveOPRef("op:", nil, getenv); err == nil {
		t.Fatal("empty flag ref accepted")
	}
	env[EnvOPKeyRef] = "op://v/i?x"
	if _, src, err := ResolveOPRef("op", cfg, getenv); err == nil || src != SourceEnv {
		t.Fatalf("bad env ref: %q %v", src, err)
	}
}

func TestDefaultSigner(t *testing.T) {
	if got := DefaultSigners(nil, []string{"1password", "mac"}); strings.Join(got, ",") != "1password,mac" {
		t.Fatal(got)
	}
	cfg := &Config{Signing: Signing{Signer: "op"}}
	if got := DefaultSigners(cfg, []string{"1password", "mac"}); strings.Join(got, ",") != "op" {
		t.Fatal(got)
	}
}

func TestUserConfigAgents(t *testing.T) {
	write(t, "agents:\n  claude:\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: op://V/I/token\n  opencode:\n    model: p/m\n")
	c, err := Load()
	if err != nil || c.Agents["claude"].Env["CLAUDE_CODE_OAUTH_TOKEN"] != "op://V/I/token" || c.Agents["opencode"].Model != "p/m" {
		t.Fatalf("%+v %v", c, err)
	}
	write(t, "agents:\n  claude:\n    env:\n      CLAUDE_CODE_OAUTH_TOKEN: sk-abc\n")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "op://") || strings.Contains(err.Error(), "sk-abc") {
		t.Fatalf("plain value: %v", err)
	}
	write(t, "agents:\n  gemini:\n    model: x\n")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("unknown agent: %v", err)
	}
	write(t, "agents:\n  claude:\n    env:\n      K: op://V/I\n")
	if _, err := Load(); err == nil {
		t.Fatal("two-segment ref must fail")
	}
}

func TestValidOPFieldRef(t *testing.T) {
	for s, want := range map[string]bool{"op://v/i/f": true, "op://v/i/s/f": true, "op://v/i/s/f/x": false, "op://v/i": false, "op://v/i/f?x=1": false, "sk-abc": false, "op://v//f": false} {
		if ValidOPFieldRef(s) != want {
			t.Errorf("%q want %v", s, want)
		}
	}
}

func TestUserConfigReservedEnv(t *testing.T) {
	for _, k := range ReservedEnv {
		write(t, "agents:\n  claude:\n    env:\n      "+k+": op://V/I/f\n")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), k) || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%s: %v", k, err)
		}
	}
	if len(ReservedEnv) != 3 || !IsReservedEnv("HOME") || !IsReservedEnv("PATH") || !IsReservedEnv("FACTORY_RUN") || IsReservedEnv("TOKEN") {
		t.Fatalf("ReservedEnv %v", ReservedEnv)
	}
}
