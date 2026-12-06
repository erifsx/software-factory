// Package userconfig loads the per-person factory configuration,
// ~/.config/factory/factory.yaml. It holds settings that differ between
// engineers, such as which signing key to use, and so never lives in a repo.
package userconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/ratify"
)

// EnvPath overrides the config file path. EnvOPKeyRef supplies the 1Password
// item reference for a bare --signer op.
const (
	EnvPath     = "FACTORY_CONFIG"
	EnvOPKeyRef = "FACTORY_OP_KEY_REF"
)

// MissingRefMsg is the error for a bare op signer with no item reference.
const MissingRefMsg = "no 1Password key reference: set signing.op_key_ref in ~/.config/factory/factory.yaml or pass --signer op:op://<vault>/<item>"

// Config is the user-level configuration.
type Config struct {
	Signing Signing `yaml:"signing"`
	// Agents holds per-agent credentials and model, keyed by agent name.
	Agents map[string]AgentConfig `yaml:"agents"`
}

// AgentConfig is one agent's per-person settings. Every Env value must be an
// op://<vault>/<item>/<field> reference; plain secrets are rejected.
type AgentConfig struct {
	Env   map[string]string `yaml:"env"`
	Model string            `yaml:"model"`
}

// ReservedEnv lists environment names the factory sets itself (HOME and
// PATH in the sandbox, FACTORY_RUN for headless runs). Neither agent
// credentials nor the repo's .factory/env.tpl may set them.
var ReservedEnv = []string{"FACTORY_RUN", "HOME", "PATH"}

// IsReservedEnv reports whether k is in ReservedEnv.
func IsReservedEnv(k string) bool { return slices.Contains(ReservedEnv, k) }

// ValidOPFieldRef reports whether s is op://<vault>/<item>/<field> or
// op://<vault>/<item>/<section>/<field> with no
// query, control characters or empty or space-padded segments.
func ValidOPFieldRef(s string) bool {
	rest, ok := strings.CutPrefix(s, "op://")
	if !ok || strings.ContainsAny(rest, "?#") || strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 && len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.TrimSpace(p) != p {
			return false
		}
	}
	return true
}

// Signing selects the default signer and the 1Password key for the op signer.
type Signing struct {
	// Signer is the default --signer: op, 1password, mac or file:<path>.
	Signer string `yaml:"signer"`
	// OPKeyRef is the 1Password item reference op://<vault>/<item>.
	OPKeyRef string `yaml:"op_key_ref"`
}

// Path returns $FACTORY_CONFIG, else $XDG_CONFIG_HOME/factory/factory.yaml,
// else ~/.config/factory/factory.yaml.
func Path() (string, error) {
	if p := os.Getenv(EnvPath); p != "" {
		return p, nil
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "factory", "factory.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("cannot locate the user config: home directory unknown")
	}
	return filepath.Join(home, ".config", "factory", "factory.yaml"), nil
}

// Load reads and validates the user config. A missing file is an empty
// config; unknown fields and invalid values are errors naming the file.
func Load() (*Config, error) {
	p, err := Path()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	c := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return c, nil
}

// ValidSigner reports whether s is a signer name allowed in signing.signer.
func ValidSigner(s string) bool {
	switch s {
	case "op", "1password", "mac":
		return true
	}
	return strings.HasPrefix(s, "file:") && len(s) > len("file:")
}

// Validate checks signing.signer and signing.op_key_ref.
func (c *Config) Validate() error {
	if s := c.Signing.Signer; s != "" && !ValidSigner(s) {
		return fmt.Errorf("signing.signer %q: want op, 1password, mac or file:<path>", s)
	}
	if r := c.Signing.OPKeyRef; r != "" {
		if err := ratify.ValidateOPRef(r); err != nil {
			return fmt.Errorf("signing.op_key_ref: %w", err)
		}
	}
	names := make([]string, 0, len(c.Agents))
	for n := range c.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !slices.Contains(config.KnownAgents, n) {
			return fmt.Errorf("agents.%s: unknown agent (want one of %s)", n, strings.Join(config.KnownAgents, ", "))
		}
		keys := make([]string, 0, len(c.Agents[n].Env))
		for k := range c.Agents[n].Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if IsReservedEnv(k) {
				return fmt.Errorf("agents.%s.env.%s: %s is reserved (set by the factory)", n, k, k)
			}
			if !ValidOPFieldRef(c.Agents[n].Env[k]) {
				// The value is deliberately not echoed: it may be a pasted secret.
				return fmt.Errorf("agents.%s.env.%s: must be an op://<vault>/<item>/<field> reference; plain values are not allowed", n, k)
			}
		}
	}
	return nil
}

// Source says where an op key reference came from.
type Source string

const (
	SourceFlag       Source = "flag"
	SourceEnv        Source = "env $" + EnvOPKeyRef
	SourceUserConfig Source = "user config"
	SourceMissing    Source = "missing"
)

// IsOP reports whether spec selects the op signer (bare or with a ref).
func IsOP(spec string) bool { return spec == "op" || strings.HasPrefix(spec, "op:") }

// ResolveOPRef resolves the item reference for an op signer spec: op:<ref>
// uses ref; bare op uses $FACTORY_OP_KEY_REF, then signing.op_key_ref. No
// vault is ever assumed. cfg may be nil.
func ResolveOPRef(spec string, cfg *Config, getenv func(string) string) (string, Source, error) {
	var ref string
	var src Source
	if r, ok := strings.CutPrefix(spec, "op:"); ok {
		ref, src = r, SourceFlag
	} else if spec != "op" {
		return "", SourceMissing, fmt.Errorf("signer %q is not op", spec)
	} else if r := getenv(EnvOPKeyRef); r != "" {
		ref, src = r, SourceEnv
	} else if cfg != nil && cfg.Signing.OPKeyRef != "" {
		ref, src = cfg.Signing.OPKeyRef, SourceUserConfig
	} else {
		return "", SourceMissing, errors.New(MissingRefMsg)
	}
	if err := ratify.ValidateOPRef(ref); err != nil {
		return "", src, fmt.Errorf("%s: %w", src, err)
	}
	return ref, src, nil
}

// DefaultSigners returns signing.signer when set, else fallback.
func DefaultSigners(cfg *Config, fallback []string) []string {
	if cfg != nil && cfg.Signing.Signer != "" {
		return []string{cfg.Signing.Signer}
	}
	return fallback
}
