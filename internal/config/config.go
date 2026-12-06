// Package config defines the schema of a repo's .factory/config.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"gopkg.in/yaml.v3"
)

// KnownAgents lists the agents the factory can drive.
var KnownAgents = []string{"claude", "codex", "bob", "opencode"}

// Duration is a time.Duration that unmarshals from YAML strings such as "2h".
type Duration struct{ time.Duration }

// UnmarshalYAML parses a duration string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = v
	return nil
}

// MarshalYAML renders the duration as a string.
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

type Config struct {
	Profile             string      `yaml:"profile"`
	Agents              Agents      `yaml:"agents"`
	Review              Review      `yaml:"review"`
	Budgets             Budgets     `yaml:"budgets"`
	GitHub              GitHub      `yaml:"github"`
	OnePassword         OnePassword `yaml:"onepassword"`
	Critical            []PathRule  `yaml:"critical_paths"`
	Verify              Verify      `yaml:"verify"`
	SpecDelta           SpecDelta   `yaml:"spec_delta"`
	Runner              Runner      `yaml:"runner"`
	PlanReviewThreshold int         `yaml:"plan_review_threshold"`
}

type Implementer struct {
	Default  string   `yaml:"default"`
	Fallback []string `yaml:"fallback"`
}

type Agents struct {
	Enabled     []string    `yaml:"enabled"`
	Implementer Implementer `yaml:"implementer"`
}

type Review struct {
	Panel       []string `yaml:"panel"`
	FixRounds   int      `yaml:"review_fix_rounds"`
	CIFixRounds int      `yaml:"ci_fix_rounds"`
}

// Budgets caps a run. A zero MaxCostUSD means unlimited.
type Budgets struct {
	WallClock  Duration `yaml:"wall_clock"`
	MaxTurns   int      `yaml:"max_turns"`
	MaxCostUSD float64  `yaml:"max_cost_usd"`
}

type GitHub struct {
	Auth      string `yaml:"auth"` // "pat" or "app"
	Repo      string `yaml:"repo"`
	TokenRef  string `yaml:"token_ref"` // op:// reference
	AppIDRef  string `yaml:"app_id_ref"`
	AppKeyRef string `yaml:"app_key_ref"`
}

type OnePassword struct {
	Account string `yaml:"account"`
	Vault   string `yaml:"vault"`
}

type PathRule struct {
	Name string `yaml:"name"`
	Glob string `yaml:"glob"`
	Why  string `yaml:"why"`
}

type Verify struct {
	Command string `yaml:"command"`
}

type SpecDelta struct {
	AutoReady bool `yaml:"auto_ready"`
}

type Runner struct {
	// Sandbox is "container" or "host". factory task ignores it: the
	// sandbox is chosen only by the explicit --sandbox flag (default
	// container), because the host sandbox has no filesystem isolation and
	// a repo file (which an issue's author or a past agent run can change)
	// must never opt a person's machine out of the container.
	Sandbox string `yaml:"sandbox"`
}

// Default returns the built-in configuration.
func Default() *Config {
	return &Config{
		Agents: Agents{
			Enabled:     slices.Clone(KnownAgents),
			Implementer: Implementer{Default: "claude", Fallback: []string{"codex", "opencode", "bob"}},
		},
		Review:              Review{Panel: slices.Clone(KnownAgents), FixRounds: 2, CIFixRounds: 3},
		Budgets:             Budgets{WallClock: Duration{2 * time.Hour}, MaxTurns: 200},
		GitHub:              GitHub{Auth: "pat"},
		Verify:              Verify{Command: "make verify"},
		Runner:              Runner{Sandbox: "container"},
		PlanReviewThreshold: 10,
	}
}

// Load reads <repoRoot>/.factory/config.yaml over the defaults.
func Load(repoRoot string) (*Config, error) {
	data, err := os.ReadFile(filepath.Join(repoRoot, ".factory", "config.yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf(`.factory/config.yaml not found; run "factory init"`)
	}
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse reads config.yaml content over the defaults, as Load does.
func Parse(data []byte) (*Config, error) {
	c := Default()
	// Unset panel and implementer follow the effective Enabled list.
	c.Review.Panel = nil
	c.Agents.Implementer = Implementer{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse .factory/config.yaml: %w", err)
	}
	if c.Review.Panel == nil {
		c.Review.Panel = slices.Clone(c.Agents.Enabled)
	}
	imp := &c.Agents.Implementer
	if imp.Default == "" && len(c.Agents.Enabled) > 0 {
		imp.Default = c.Agents.Enabled[0]
	}
	if imp.Fallback == nil {
		for _, a := range c.Agents.Enabled {
			if a != imp.Default {
				imp.Fallback = append(imp.Fallback, a)
			}
		}
	}
	return c, nil
}

// Validate checks the configuration for consistency.
func (c *Config) Validate() error {
	for _, a := range c.Agents.Enabled {
		if !slices.Contains(KnownAgents, a) {
			return fmt.Errorf("agents.enabled: unknown agent %q", a)
		}
	}
	for _, a := range c.Review.Panel {
		if !slices.Contains(c.Agents.Enabled, a) {
			return fmt.Errorf("review.panel: agent %q is not enabled", a)
		}
	}
	if d := c.Agents.Implementer.Default; !slices.Contains(c.Agents.Enabled, d) {
		return fmt.Errorf("agents.implementer.default: agent %q is not enabled", d)
	}
	for _, a := range c.Agents.Implementer.Fallback {
		if !slices.Contains(c.Agents.Enabled, a) {
			return fmt.Errorf("agents.implementer.fallback: agent %q is not enabled", a)
		}
	}
	if c.GitHub.Auth != "pat" && c.GitHub.Auth != "app" {
		return fmt.Errorf(`github.auth: %q must be "pat" or "app"`, c.GitHub.Auth)
	}
	if c.Runner.Sandbox != "container" && c.Runner.Sandbox != "host" {
		return fmt.Errorf(`runner.sandbox: %q must be "container" or "host"`, c.Runner.Sandbox)
	}
	return nil
}
