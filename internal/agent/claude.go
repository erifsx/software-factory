package agent

import (
	"strconv"
)

// Claude drives Claude Code (`claude -p`).
type Claude struct{}

// Name implements Agent.
func (Claude) Name() string { return "claude" }

// Command implements Agent. --dangerously-skip-permissions is used only in
// the container. On the host (development only) edits are auto-accepted,
// git and make commands are allowed so the agent can commit and verify, and
// everything else is denied. --allowedTools takes a variadic list, so the
// next flag must follow it to end the list before the prompt.
func (Claude) Command(r Request) []string {
	a := []string{"claude", "-p", "--output-format", "json"}
	if r.Sandbox == SandboxContainer {
		a = append(a, "--dangerously-skip-permissions")
	} else {
		a = append(a, "--permission-mode", "acceptEdits", "--allowedTools", "Bash(git *)", "Bash(make *)")
	}
	a = append(a, "--no-session-persistence")
	if r.MaxTurns > 0 {
		a = append(a, "--max-turns", strconv.Itoa(r.MaxTurns))
	}
	if r.MaxCostUSD > 0 {
		a = append(a, "--max-budget-usd", formatCost(r.MaxCostUSD))
	}
	if r.Model != "" {
		a = append(a, "--model", r.Model)
	}
	return append(a, r.Prompt)
}

// Parse implements Agent. It takes the last object with type "result",
// which covers --output-format json (one object) as well as stream-json and
// verbose array output.
func (c Claude) Parse(stdout []byte) (Result, error) {
	var found bool
	var res Result
	for _, m := range objects(stdout) {
		if str(m, "type") != "result" {
			continue
		}
		found = true
		res = Result{Summary: str(m, "result"), Subtype: str(m, "subtype")}
		if raw, ok := m["is_error"]; ok && string(raw) == "true" {
			res.IsError = true
		}
		if v, ok := num(m, "total_cost_usd"); ok {
			res.CostUSD = v
		}
		if v, ok := num(m, "num_turns"); ok {
			res.Turns = int(v)
		}
	}
	if !found {
		return Result{}, malformed(c.Name(), `"result" object`, stdout)
	}
	return res, nil
}

// formatCost renders a dollar cap without trailing zeros.
func formatCost(c float64) string { return strconv.FormatFloat(c, 'f', -1, 64) }
