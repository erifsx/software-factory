// Package agent drives coding-agent CLIs (claude, codex, opencode, bob)
// headlessly. Each adapter builds the CLI's non-interactive command line and
// parses its JSON output; Run executes an adapter inside a sandbox.Runner.
package agent

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/erifsx/software-factory/internal/sandbox"
)

// Mode selects the prompt: plan or implement.
type Mode string

const (
	ModePlan      Mode = "plan"
	ModeImplement Mode = "implement"
)

// Sandbox kinds. The permission-bypass flags are used only for
// SandboxContainer; any other value gets the host-safe flags.
const (
	SandboxContainer = "container"
	SandboxHost      = "host"
)

// BlockedPath is where a headless agent writes the reason it is blocked,
// relative to the worktree.
const BlockedPath = ".factory-run/blocked.md"

// maxBlocked caps how much of blocked.md is read.
const maxBlocked = 64 << 10

// Request is one agent invocation.
type Request struct {
	Mode              Mode
	Prompt            string
	Worktree, Scratch string            // host paths
	Env               map[string]string // resolved credentials; Run adds FACTORY_RUN=1
	Model             string
	MaxTurns          int     // 0 omits the flag
	MaxCostUSD        float64 // 0 omits the flag
	Timeout           time.Duration
	Image             string
	Sandbox           string    // SandboxContainer or SandboxHost
	Log               io.Writer // redacting; receives stdout and stderr
}

// Result is the parsed outcome of a run.
type Result struct {
	Agent    string
	ExitCode int
	Summary  string  // final assistant message
	CostUSD  float64 // 0 if unknown
	Turns    int     // 0 if unknown
	Blocked  string  // contents of .factory-run/blocked.md if present
}

// Agent is one coding-agent CLI adapter.
type Agent interface {
	Name() string
	// Command returns the argv to run inside the container or on the host.
	// It is pure. The prompt is the final argument (bob v1: the -p value).
	Command(r Request) []string
	// Parse extracts the final message, cost and turns from stdout.
	Parse(stdout []byte) (Result, error)
}

// Names lists the supported agents.
var Names = []string{"claude", "codex", "opencode", "bob"}

// Get returns the adapter for name. Bob defaults to the v2 (`bob run`)
// form; use DetectBob with `bob --help` output to pick the right one.
func Get(name string) (Agent, error) {
	switch name {
	case "claude":
		return Claude{}, nil
	case "codex":
		return Codex{}, nil
	case "opencode":
		return Opencode{}, nil
	case "bob":
		return Bob{}, nil
	}
	return nil, fmt.Errorf("unknown agent %q (want one of %s)", name, strings.Join(Names, ", "))
}

// Validate checks r before a run with runner: the sandbox kind must be
// known and must match the runner, so bypass flags never run on the host.
func Validate(a Agent, runner sandbox.Runner, r Request) error {
	switch r.Sandbox {
	case SandboxContainer, SandboxHost:
	default:
		return fmt.Errorf("agent %s: unknown sandbox %q (want %s or %s)", a.Name(), r.Sandbox, SandboxContainer, SandboxHost)
	}
	switch runner.(type) {
	case sandbox.HostRunner, *sandbox.HostRunner:
		if r.Sandbox != SandboxHost {
			return fmt.Errorf("agent %s: sandbox %q does not match the host runner", a.Name(), r.Sandbox)
		}
	case sandbox.DockerRunner, *sandbox.DockerRunner:
		if r.Sandbox != SandboxContainer {
			return fmt.Errorf("agent %s: sandbox %q does not match the container runner", a.Name(), r.Sandbox)
		}
	}
	if _, ok := a.(Bob); ok && r.Sandbox != SandboxContainer {
		// Without --yolo bob's non-interactive mode is read-only.
		return errors.New("agent bob: bob requires the container sandbox")
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return fmt.Errorf("agent %s: empty prompt", a.Name())
	}
	if strings.HasPrefix(r.Prompt, "-") {
		return fmt.Errorf("agent %s: prompt must not start with '-'", a.Name())
	}
	if r.Worktree == "" {
		return fmt.Errorf("agent %s: empty worktree", a.Name())
	}
	return nil
}

// Run validates r, clears any stale blocked.md, runs a's command through
// runner, tees stdout and stderr into r.Log, parses stdout and reads
// .factory-run/blocked.md. A timeout or parse failure is returned as an
// error alongside the partial Result (ExitCode and Blocked are set).
func Run(ctx context.Context, a Agent, runner sandbox.Runner, r Request) (Result, error) {
	res := Result{Agent: a.Name(), ExitCode: -1}
	if err := Validate(a, runner, r); err != nil {
		return res, err
	}
	if err := clearBlocked(r.Worktree); err != nil {
		return res, fmt.Errorf("agent %s: %w", a.Name(), err)
	}

	env := make(map[string]string, len(r.Env)+1)
	for k, v := range r.Env {
		env[k] = v
	}
	env["FACTORY_RUN"] = "1"

	var out bytes.Buffer
	var log io.Writer
	if r.Log != nil {
		log = &lockedWriter{w: r.Log}
	}
	stdout := &teeWriter{buf: &out, log: log}
	var stderr io.Writer
	if log != nil {
		stderr = &teeWriter{log: log}
	}
	sr, err := runner.Run(ctx, sandbox.Spec{
		Image:    r.Image,
		Worktree: r.Worktree,
		Scratch:  r.Scratch,
		Env:      env,
		Cmd:      a.Command(r),
		Timeout:  r.Timeout,
		Stdout:   stdout,
		Stderr:   stderr,
	})
	res.ExitCode = sr.ExitCode
	res.Blocked = readBlocked(r.Worktree)
	if err != nil {
		return res, fmt.Errorf("agent %s: %w", a.Name(), err)
	}
	if sr.TimedOut {
		return res, fmt.Errorf("agent %s: timed out after %s", a.Name(), r.Timeout)
	}
	parsed, perr := a.Parse(out.Bytes())
	if perr != nil {
		return res, fmt.Errorf("agent %s: exit %d: %w", a.Name(), sr.ExitCode, perr)
	}
	parsed.Agent, parsed.ExitCode, parsed.Blocked = res.Agent, res.ExitCode, res.Blocked
	return parsed, nil
}

// clearBlocked removes a blocked.md left by an earlier run, without
// following symlinks out of the worktree.
func clearBlocked(worktree string) error {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return fmt.Errorf("open worktree: %w", err)
	}
	defer root.Close()
	if err := root.Remove(BlockedPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale %s: %w", BlockedPath, err)
	}
	return nil
}

// readBlocked returns the contents of blocked.md, at most maxBlocked bytes.
// The worktree is agent-controlled, so the read is confined to it: a
// symlink that escapes is not followed, and its presence still counts as
// blocked.
func readBlocked(worktree string) string {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return ""
	}
	defer root.Close()
	if _, err := root.Lstat(BlockedPath); errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	f, err := root.Open(BlockedPath)
	if err != nil {
		return "(" + BlockedPath + " exists but could not be read safely)"
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBlocked))
	if err != nil || len(b) == 0 {
		return "(" + BlockedPath + " exists but could not be read)"
	}
	return string(b)
}

// teeWriter appends to buf and copies to log. A log failure is ignored so it
// never kills the agent; buf always gets every byte.
type teeWriter struct {
	buf *bytes.Buffer
	log io.Writer
}

func (t *teeWriter) Write(p []byte) (int, error) {
	if t.buf != nil {
		t.buf.Write(p)
	}
	if t.log != nil {
		_, _ = t.log.Write(p)
	}
	return len(p), nil
}

// lockedWriter serialises writes from the stdout and stderr copiers.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// --- output parsing helpers ---

// maxSnippet bounds how much raw output an error may quote.
const maxSnippet = 200

// snippet returns at most maxSnippet bytes of b, cut on a rune boundary.
func snippet(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) <= maxSnippet {
		return string(b)
	}
	cut := maxSnippet
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut]) + "..."
}

// malformed reports output with nothing usable in it.
func malformed(name, what string, stdout []byte) error {
	return fmt.Errorf("%s: no %s in output (%d bytes): %q", name, what, len(stdout), snippet(stdout))
}

// objects decodes stdout as a sequence of JSON values: one document, a
// top-level array, or JSON lines. Top-level arrays are flattened. Lines
// that are not JSON (warnings, progress) are skipped. Values that are not
// objects are dropped.
func objects(stdout []byte) []map[string]json.RawMessage {
	var out []map[string]json.RawMessage
	add := func(raw json.RawMessage) {
		raw = bytes.TrimSpace(raw)
		if len(raw) > 0 && raw[0] == '[' {
			var arr []json.RawMessage
			if json.Unmarshal(raw, &arr) == nil {
				for _, v := range arr {
					var m map[string]json.RawMessage
					if json.Unmarshal(v, &m) == nil && m != nil {
						out = append(out, m)
					}
				}
			}
			return
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil && m != nil {
			out = append(out, m)
		}
	}
	// Fast path: the whole output is a stream of JSON values.
	dec := json.NewDecoder(bytes.NewReader(stdout))
	var vals []json.RawMessage
	ok := true
	for {
		var v json.RawMessage
		if err := dec.Decode(&v); err == io.EOF {
			break
		} else if err != nil {
			ok = false
			break
		}
		vals = append(vals, v)
	}
	if ok {
		for _, v := range vals {
			add(v)
		}
		return out
	}
	// Fallback: JSON lines with noise.
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if l := bytes.TrimSpace(line); len(l) > 0 && (l[0] == '{' || l[0] == '[') {
			add(l)
		}
	}
	return out
}

// str returns m[key] as a string, or "".
func str(m map[string]json.RawMessage, key string) string {
	var s string
	if raw, ok := m[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// num returns m[key] as a float64 and whether it was a number.
func num(m map[string]json.RawMessage, key string) (float64, bool) {
	var f float64
	raw, ok := m[key]
	if !ok || json.Unmarshal(raw, &f) != nil {
		return 0, false
	}
	return f, true
}

// obj returns m[key] as an object, or nil.
func obj(m map[string]json.RawMessage, key string) map[string]json.RawMessage {
	var o map[string]json.RawMessage
	if raw, ok := m[key]; ok {
		_ = json.Unmarshal(raw, &o)
	}
	return o
}

// --- prompts ---

//go:embed prompts/*.md
var promptFS embed.FS

// PromptData fills the prompt templates.
type PromptData struct {
	Repo                                         string
	Issue                                        int
	Title, Body, Branch, PlanPath, VerifyCommand string
}

// Prompt renders the prompt for mode. The repo's .factory/prompts/<mode>.md
// (a frame path, so changes need an owner signature) overrides the
// embedded default. The override is read without following symlinks out of
// repoDir. Errors name the template file.
func Prompt(mode Mode, repoDir string, data PromptData) (string, error) {
	if mode != ModePlan && mode != ModeImplement {
		return "", fmt.Errorf("unknown prompt mode %q (want %s or %s)", mode, ModePlan, ModeImplement)
	}
	name := ".factory/prompts/" + string(mode) + ".md"
	src, err := readOverride(repoDir, name)
	if err != nil {
		return "", err
	}
	if src == nil {
		name = "embedded prompts/" + string(mode) + ".md"
		if src, err = promptFS.ReadFile("prompts/" + string(mode) + ".md"); err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
	}
	tmpl, err := template.New(name).Option("missingkey=error").Parse(string(src))
	if err != nil {
		return "", fmt.Errorf("prompt %s: %w", name, err)
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, data); err != nil {
		return "", fmt.Errorf("prompt %s: %w", name, err)
	}
	return b.String(), nil
}

// readOverride returns the override's bytes, or nil if there is none.
func readOverride(repoDir, name string) ([]byte, error) {
	if repoDir == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return nil, fmt.Errorf("prompt %s: open repo: %w", name, err)
	}
	defer root.Close()
	b, err := root.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("prompt %s: %w", name, err)
	}
	return b, nil
}
