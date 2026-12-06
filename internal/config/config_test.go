package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	c := Default()
	all := []string{"claude", "codex", "bob", "opencode"}
	if !reflect.DeepEqual(c.Agents.Enabled, all) {
		t.Errorf("Enabled = %v", c.Agents.Enabled)
	}
	if !reflect.DeepEqual(c.Review.Panel, all) {
		t.Errorf("Panel = %v", c.Review.Panel)
	}
	if c.Review.FixRounds != 2 || c.Review.CIFixRounds != 3 {
		t.Errorf("rounds = %d/%d", c.Review.FixRounds, c.Review.CIFixRounds)
	}
	if c.Verify.Command != "make verify" {
		t.Errorf("verify = %q", c.Verify.Command)
	}
	if c.Runner.Sandbox != "container" {
		t.Errorf("sandbox = %q", c.Runner.Sandbox)
	}
	if c.SpecDelta.AutoReady {
		t.Error("AutoReady should default false")
	}
	if c.GitHub.Auth != "pat" {
		t.Errorf("auth = %q", c.GitHub.Auth)
	}
	if c.Budgets.WallClock.Duration != 2*time.Hour || c.Budgets.MaxTurns != 200 || c.Budgets.MaxCostUSD != 0 {
		t.Errorf("budgets = %+v", c.Budgets)
	}
	if c.PlanReviewThreshold != 10 {
		t.Errorf("threshold = %d", c.PlanReviewThreshold)
	}
	if c.Agents.Implementer.Default != "claude" || !reflect.DeepEqual(c.Agents.Implementer.Fallback, []string{"codex", "opencode", "bob"}) {
		t.Errorf("implementer = %+v", c.Agents.Implementer)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("default invalid: %v", err)
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".factory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".factory", "config.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLoadMergesOverDefaults(t *testing.T) {
	root := writeConfig(t, "agents:\n  enabled: [opencode, bob]\n  implementer:\n    default: bob\n    fallback: [opencode]\nbudgets:\n  wall_clock: 30m\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Agents.Enabled, []string{"opencode", "bob"}) {
		t.Errorf("Enabled = %v", c.Agents.Enabled)
	}
	if !reflect.DeepEqual(c.Review.Panel, []string{"opencode", "bob"}) {
		t.Errorf("Panel = %v", c.Review.Panel)
	}
	if c.Budgets.WallClock.Duration != 30*time.Minute || c.Budgets.MaxTurns != 200 {
		t.Errorf("budgets = %+v", c.Budgets)
	}
	if c.Verify.Command != "make verify" || c.Runner.Sandbox != "container" || c.Review.FixRounds != 2 {
		t.Errorf("defaults lost: %+v", c)
	}
}

func TestValidate(t *testing.T) {
	cases := map[string]func(*Config){
		"unknown agent": func(c *Config) { c.Agents.Enabled = append(c.Agents.Enabled, "gpt") },
		"panel not enabled": func(c *Config) {
			c.Agents.Enabled = []string{"claude", "codex", "opencode"}
			c.Agents.Implementer.Fallback = []string{"codex", "opencode"}
			c.Review.Panel = []string{"claude", "bob"}
		},
		"implementer not enabled": func(c *Config) {
			c.Agents.Enabled = []string{"codex", "bob", "opencode"}
			c.Review.Panel = []string{"codex"}
			c.Agents.Implementer.Fallback = []string{"codex"}
		},
		"fallback not enabled": func(c *Config) {
			c.Agents.Enabled = []string{"claude", "codex"}
			c.Review.Panel = []string{"claude"}
			c.Agents.Implementer.Fallback = []string{"bob"}
		},
		"bad github auth": func(c *Config) { c.GitHub.Auth = "oauth" },
		"bad sandbox":     func(c *Config) { c.Runner.Sandbox = "vm" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			c := Default()
			mut(c)
			if err := c.Validate(); err == nil {
				t.Error("expected error")
			}
		})
	}
}

func TestLoadEnabledOnlyIsValid(t *testing.T) {
	c, err := Load(writeConfig(t, "agents:\n  enabled: [opencode, bob]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if c.Agents.Implementer.Default != "opencode" || !reflect.DeepEqual(c.Agents.Implementer.Fallback, []string{"bob"}) {
		t.Errorf("implementer = %+v", c.Agents.Implementer)
	}
	if !reflect.DeepEqual(c.Review.Panel, []string{"opencode", "bob"}) {
		t.Errorf("panel = %v", c.Review.Panel)
	}
}

func TestLoadUnknownKey(t *testing.T) {
	_, err := Load(writeConfig(t, "review:\n  review_fix_round: 5\n"))
	if err == nil || !strings.Contains(err.Error(), "config.yaml") || !strings.Contains(err.Error(), "review_fix_round") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `.factory/config.yaml not found; run "factory init"`) {
		t.Fatalf("err = %v", err)
	}
}
