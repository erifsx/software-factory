package agent

import (
	"fmt"
)

// Codex drives the OpenAI Codex CLI (`codex exec`).
type Codex struct{}

// Name implements Agent.
func (Codex) Name() string { return "codex" }

// Command implements Agent. In the container codex's own sandbox is
// bypassed (the container is the sandbox) and -C is /work; on the host it
// runs --full-auto (workspace-write sandbox) in the worktree. Codex has no
// turn or cost cap flags.
func (Codex) Command(r Request) []string {
	a := []string{"codex", "exec", "--json"}
	dir := r.Worktree
	if r.Sandbox == SandboxContainer {
		a = append(a, "--dangerously-bypass-approvals-and-sandbox")
		dir = "/work"
	} else {
		a = append(a, "--full-auto")
	}
	a = append(a, "--skip-git-repo-check", "-C", dir)
	if r.Model != "" {
		a = append(a, "-m", r.Model)
	}
	return append(a, r.Prompt)
}

// Parse implements Agent. The summary is the text of the last completed
// agent_message item; turns counts turn.completed events. Codex reports no
// cost. A stream with no message but an error or turn.failed event returns
// that error.
func (c Codex) Parse(stdout []byte) (Result, error) {
	var res Result
	var found bool
	var lastErr string
	for _, m := range objects(stdout) {
		switch str(m, "type") {
		case "item.completed":
			item := obj(m, "item")
			t := str(item, "type")
			if t == "" {
				t = str(item, "item_type") // older codex
			}
			if t == "agent_message" || t == "assistant_message" {
				res.Summary, found = str(item, "text"), true
			}
		case "turn.completed":
			res.Turns++
		case "turn.failed":
			if msg := str(obj(m, "error"), "message"); msg != "" {
				lastErr = msg
			}
		case "error":
			if msg := str(m, "message"); msg != "" {
				lastErr = msg
			}
		}
	}
	if found {
		res.IsError = lastErr != ""
		return res, nil
	}
	if lastErr != "" {
		return Result{}, fmt.Errorf("%s: turn failed: %s", c.Name(), snippet([]byte(lastErr)))
	}
	return Result{}, malformed(c.Name(), "agent_message", stdout)
}
