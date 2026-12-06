package agent

import (
	"strings"
	"testing"
)

func TestCommandsClaude(t *testing.T) {
	a, _ := Get("claude")
	runCmdCases(t, a, []cmdCase{
		{"container minimal", Request{Prompt: "P", MaxTurns: 40, Sandbox: SandboxContainer},
			[]string{"claude", "-p", "--output-format", "json", "--dangerously-skip-permissions", "--no-session-persistence", "--max-turns", "40", "P"}},
		{"container full", Request{Prompt: "P", MaxTurns: 7, MaxCostUSD: 2.5, Model: "opus", Sandbox: SandboxContainer},
			[]string{"claude", "-p", "--output-format", "json", "--dangerously-skip-permissions", "--no-session-persistence", "--max-turns", "7", "--max-budget-usd", "2.5", "--model", "opus", "P"}},
		{"host", Request{Prompt: "P", MaxTurns: 7, MaxCostUSD: 1, Model: "sonnet", Sandbox: SandboxHost},
			[]string{"claude", "-p", "--output-format", "json", "--permission-mode", "acceptEdits", "--allowedTools", "Bash(git *)", "Bash(make *)", "--no-session-persistence", "--max-turns", "7", "--max-budget-usd", "1", "--model", "sonnet", "P"}},
		{"unset sandbox is host", Request{Prompt: "P", MaxTurns: 1},
			[]string{"claude", "-p", "--output-format", "json", "--permission-mode", "acceptEdits", "--allowedTools", "Bash(git *)", "Bash(make *)", "--no-session-persistence", "--max-turns", "1", "P"}},
	})
}

func TestParseClaude(t *testing.T) {
	a, _ := Get("claude")
	res, err := a.Parse(readFixture(t, "claude.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.Summary != "done" || res.CostUSD != 0.12 || res.Turns != 7 || res.IsError || res.Subtype != "success" {
		t.Fatalf("Result = %+v", res)
	}
	// stream-json / verbose array forms: the last result object wins.
	stream := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}
{"type":"result","result":"first","num_turns":1}
{"type":"result","result":"last","num_turns":2,"total_cost_usd":0.5}
`
	res, err = a.Parse([]byte(stream))
	if err != nil || res.Summary != "last" || res.Turns != 2 || res.CostUSD != 0.5 {
		t.Fatalf("stream: %+v %v", res, err)
	}
	arr := `[{"type":"system"},{"type":"result","result":"arr","num_turns":3}]`
	res, err = a.Parse([]byte(arr))
	if err != nil || res.Summary != "arr" || res.Turns != 3 {
		t.Fatalf("array: %+v %v", res, err)
	}
	// Non-JSON noise around the result is tolerated.
	res, err = a.Parse([]byte("some warning\n" + string(readFixture(t, "claude.json"))))
	if err != nil || res.Summary != "done" {
		t.Fatalf("noise: %+v %v", res, err)
	}
	res, err = a.Parse([]byte(`{"type":"result","is_error":true,"subtype":"error_max_turns","num_turns":40}`))
	if err != nil || !res.IsError || res.Subtype != "error_max_turns" || res.Turns != 40 {
		t.Fatalf("an error result still parses with IsError: %+v %v", res, err)
	}
	if _, err := a.Parse([]byte(`{"type":"assistant"}`)); err == nil || !strings.Contains(err.Error(), "result") {
		t.Fatalf("no result: %v", err)
	}
}
