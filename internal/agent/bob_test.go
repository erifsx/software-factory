package agent

import (
	"testing"
)

const bobV2Help = `Usage: bob [options] [command]

Commands:
  run [options] <prompt>   Run a prompt non-interactively
  auth                     Manage credentials
`

const bobV1Help = `Usage: bob [options]

Options:
  -p, --prompt <prompt>   Prompt to run non-interactively
  --format <format>       Output format
  --yolo                  Approve all tool calls
`

func TestBobDetect(t *testing.T) {
	if b := DetectBob(bobV2Help); b.V1 {
		t.Fatal("help with a run command must select v2")
	}
	if b := DetectBob(bobV1Help); !b.V1 {
		t.Fatal("help without a run command must select v1")
	}
	if b := DetectBob(""); !b.V1 {
		t.Fatal("empty help must select v1")
	}
}

func TestCommandsBob(t *testing.T) {
	runCmdCases(t, DetectBob(bobV2Help), []cmdCase{
		{"v2", Request{Prompt: "P", Sandbox: SandboxContainer},
			[]string{"bob", "run", "--format", "json", "--yolo", "P"}},
		{"v2 cost", Request{Prompt: "P", MaxCostUSD: 4.25, Model: "ignored", Sandbox: SandboxContainer},
			[]string{"bob", "run", "--format", "json", "--yolo", "--max-cost", "4.25", "P"}},
		{"v2 host has no yolo", Request{Prompt: "P", Sandbox: SandboxHost},
			[]string{"bob", "run", "--format", "json", "P"}},
	})
	runCmdCases(t, DetectBob(bobV1Help), []cmdCase{
		{"v1", Request{Prompt: "P", Sandbox: SandboxContainer},
			[]string{"bob", "-p", "P", "--format", "json", "--yolo"}},
		{"v1 cost", Request{Prompt: "P", MaxCostUSD: 1, Sandbox: SandboxContainer},
			[]string{"bob", "-p", "P", "--format", "json", "--yolo", "--max-cost", "1"}},
		{"v1 host has no yolo", Request{Prompt: "P", Sandbox: SandboxHost},
			[]string{"bob", "-p", "P", "--format", "json"}},
	})
}

func TestParseBob(t *testing.T) {
	a, _ := Get("bob")
	res, err := a.Parse(readFixture(t, "bob.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.Summary != "done" {
		t.Fatalf("Result = %+v", res)
	}
	// A result-style object with cost and turns.
	res, err = a.Parse([]byte(`{"type":"result","result":"ok","total_cost_usd":0.2,"num_turns":4}`))
	if err != nil || res.Summary != "ok" || res.CostUSD != 0.2 || res.Turns != 4 || res.IsError {
		t.Fatalf("result form: %+v %v", res, err)
	}
	// A stream of assistant message deltas.
	stream := `{"type":"init"}
{"type":"message","role":"user","content":"go"}
{"type":"message","role":"assistant","content":"do","delta":true}
{"type":"message","role":"assistant","content":"ne","delta":true}
{"type":"result","status":"success"}
`
	res, err = a.Parse([]byte(stream))
	if err != nil || res.Summary != "done" || res.IsError {
		t.Fatalf("stream form: %+v %v", res, err)
	}
	res, err = a.Parse([]byte(`{"type":"message","role":"assistant","content":"partial"}
{"type":"result","status":"error","error":{"message":"quota"}}`))
	if err != nil || !res.IsError || res.Summary != "partial" {
		t.Fatalf("error result: %+v %v", res, err)
	}
	res, err = a.Parse([]byte(`{"response":"x","error":{"message":"boom"}}`))
	if err != nil || !res.IsError {
		t.Fatalf("response with error: %+v %v", res, err)
	}
}
