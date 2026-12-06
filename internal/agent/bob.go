package agent

import (
	"regexp"
	"strings"
)

// Bob drives IBM Bob Shell. V1 selects the older `bob -p <prompt>` form;
// the zero value is v2 (`bob run`). Use DetectBob to choose.
//
// Bob is not installed on the reference host, so its output format follows
// the documented Gemini-CLI-style JSON: a single {"response": ...} object,
// a {"type":"result", ...} object, or a stream of assistant message deltas.
type Bob struct{ V1 bool }

// bobRunRE matches a `run` subcommand line in `bob --help` output.
var bobRunRE = regexp.MustCompile(`(?m)^\s*(bob\s+)?run\s`)

// DetectBob picks the bob form from `bob --help` output: v2 when the help
// lists a `run ` subcommand, otherwise v1.
func DetectBob(help string) Bob { return Bob{V1: !bobRunRE.MatchString(help)} }

// Name implements Agent.
func (Bob) Name() string { return "bob" }

// Command implements Agent. --yolo is used only in the container; Run
// refuses bob on the host, since without --yolo its non-interactive mode is
// read-only. --max-cost is added when the cost cap is positive. Bob has no
// model or turn flags.
func (b Bob) Command(r Request) []string {
	var a []string
	if b.V1 {
		a = []string{"bob", "-p", r.Prompt, "--format", "json"}
	} else {
		a = []string{"bob", "run", "--format", "json"}
	}
	if r.Sandbox == SandboxContainer {
		a = append(a, "--yolo")
	}
	if r.MaxCostUSD > 0 {
		a = append(a, "--max-cost", formatCost(r.MaxCostUSD))
	}
	if !b.V1 {
		a = append(a, r.Prompt)
	}
	return a
}

// Parse implements Agent. An explicit final answer ("response", or
// "result" on a type=result object) wins; otherwise the concatenated
// deltas of the last assistant message are used. IsError is set when any
// object carries a non-null "error", is_error true, or a non-success
// result status.
func (b Bob) Parse(stdout []byte) (Result, error) {
	var res Result
	var final string
	var haveFinal bool
	var stream strings.Builder
	var haveStream bool
	for _, m := range objects(stdout) {
		if raw, ok := m["error"]; ok && string(raw) != "null" {
			res.IsError = true
		}
		if raw, ok := m["is_error"]; ok && string(raw) == "true" {
			res.IsError = true
		}
		if s := str(m, "response"); s != "" {
			final, haveFinal = s, true
		}
		switch str(m, "type") {
		case "result":
			if st := str(m, "status"); st != "" && st != "success" {
				res.IsError = true
			}
			if s := str(m, "result"); s != "" {
				final, haveFinal = s, true
			}
			if v, ok := num(m, "total_cost_usd"); ok {
				res.CostUSD = v
			} else if v, ok := num(m, "cost"); ok {
				res.CostUSD = v
			}
			if v, ok := num(m, "num_turns"); ok {
				res.Turns = int(v)
			}
		case "message":
			switch str(m, "role") {
			case "assistant":
				var delta bool
				if raw, ok := m["delta"]; ok {
					delta = string(raw) == "true"
				}
				if !delta {
					stream.Reset()
				}
				stream.WriteString(str(m, "content"))
				haveStream = true
			case "user":
				stream.Reset()
				haveStream = false
			}
		}
	}
	switch {
	case haveFinal:
		res.Summary = final
	case haveStream && stream.Len() > 0:
		res.Summary = stream.String()
	default:
		return Result{}, malformed(b.Name(), "response", stdout)
	}
	return res, nil
}
