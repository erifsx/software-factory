package agent

import (
	"strings"
	"testing"
)

func TestCommandsOpencode(t *testing.T) {
	a, _ := Get("opencode")
	runCmdCases(t, a, []cmdCase{
		{"container", Request{Prompt: "P", Sandbox: SandboxContainer},
			[]string{"opencode", "run", "--format", "json", "P"}},
		{"container model", Request{Prompt: "P", Model: "anthropic/claude-sonnet-4", MaxTurns: 3, Sandbox: SandboxContainer},
			[]string{"opencode", "run", "--format", "json", "-m", "anthropic/claude-sonnet-4", "P"}},
		{"host", Request{Prompt: "P", Model: "anthropic/claude-sonnet-4", Sandbox: SandboxHost},
			[]string{"opencode", "run", "--format", "json", "-m", "anthropic/claude-sonnet-4", "P"}},
	})
}

func TestParseOpencode(t *testing.T) {
	a, _ := Get("opencode")
	res, err := a.Parse(readFixture(t, "opencode.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.Summary != "done" || res.Turns != 2 || res.CostUSD < 0.0299 || res.CostUSD > 0.0301 || res.IsError {
		t.Fatalf("Result = %+v", res)
	}
	res, err = a.Parse([]byte(`{"type":"text","part":{"type":"text","text":"half"}}
{"type":"error","error":{"name":"APIError","data":{"message":"overloaded"}}}`))
	if err != nil || !res.IsError || res.Summary != "half" {
		t.Fatalf("error after text: %+v %v", res, err)
	}
	errStream := `{"type":"step_start","part":{"type":"step-start"}}
{"type":"error","error":{"name":"ProviderModelNotFoundError","data":{"message":"model not found"}}}
`
	if _, err := a.Parse([]byte(errStream)); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("error event: %v", err)
	}
}
