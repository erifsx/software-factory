package agent

import (
	"strings"
	"testing"
)

func TestCommandsCodex(t *testing.T) {
	a, _ := Get("codex")
	runCmdCases(t, a, []cmdCase{
		{"container", Request{Prompt: "P", Worktree: "/host/wt", Sandbox: SandboxContainer},
			[]string{"codex", "exec", "--json", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "-C", "/work", "P"}},
		{"container model", Request{Prompt: "P", Worktree: "/host/wt", Model: "gpt-5", MaxTurns: 9, MaxCostUSD: 3, Sandbox: SandboxContainer},
			[]string{"codex", "exec", "--json", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "-C", "/work", "-m", "gpt-5", "P"}},
		{"host", Request{Prompt: "P", Worktree: "/host/wt", Model: "gpt-5", Sandbox: SandboxHost},
			[]string{"codex", "exec", "--json", "--full-auto", "--skip-git-repo-check", "-C", "/host/wt", "-m", "gpt-5", "P"}},
	})
}

func TestParseCodex(t *testing.T) {
	a, _ := Get("codex")
	res, err := a.Parse(readFixture(t, "codex.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.Summary != "done" || res.Turns != 1 || res.CostUSD != 0 {
		t.Fatalf("Result = %+v", res)
	}
	_, err = a.Parse(readFixture(t, "codex-failed.jsonl"))
	if err == nil || !strings.Contains(err.Error(), "model_not_found") {
		t.Fatalf("failed turn: err = %v, want the turn error", err)
	}
}
