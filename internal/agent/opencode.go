package agent

import (
	"fmt"
)

// Opencode drives opencode (`opencode run`). It has no permission-bypass
// flag, so the argv is the same in the container and on the host; its
// permissions come from its own config.
type Opencode struct{}

// Name implements Agent.
func (Opencode) Name() string { return "opencode" }

// Command implements Agent. Model is provider/model. opencode has no turn
// or cost cap flags.
func (Opencode) Command(r Request) []string {
	a := []string{"opencode", "run", "--format", "json"}
	if r.Model != "" {
		a = append(a, "-m", r.Model)
	}
	return append(a, r.Prompt)
}

// Parse implements Agent. The summary is the last non-empty text part;
// cost sums the step_finish parts' cost and turns counts them. A stream
// with no text but an error event returns that error.
func (o Opencode) Parse(stdout []byte) (Result, error) {
	var res Result
	var found bool
	var lastErr string
	for _, m := range objects(stdout) {
		part := obj(m, "part")
		switch str(m, "type") {
		case "text":
			if t := str(part, "text"); t != "" {
				res.Summary, found = t, true
			}
		case "step_finish":
			res.Turns++
			if v, ok := num(part, "cost"); ok {
				res.CostUSD += v
			}
		case "error":
			e := obj(m, "error")
			msg := str(obj(e, "data"), "message")
			if msg == "" {
				msg = str(e, "name")
			}
			if msg == "" {
				msg = "unknown error"
			}
			lastErr = msg
		}
	}
	if found {
		res.IsError = lastErr != ""
		return res, nil
	}
	if lastErr != "" {
		return Result{}, fmt.Errorf("%s: %s", o.Name(), snippet([]byte(lastErr)))
	}
	return Result{}, malformed(o.Name(), "text part", stdout)
}
