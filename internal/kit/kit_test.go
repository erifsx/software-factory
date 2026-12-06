package kit

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/frame"
)

var kitFiles = []string{
	"AGENTS.md",
	"CLAUDE.md",
	".factory/config.yaml",
	".factory/banned-text.json",
	".factory/json-pins.json",
	".factory/env.tpl",
	".github/CODEOWNERS",
	".github/workflows/ci.yml",
	".github/workflows/frame.yml",
	".github/workflows/frame-verify.yml",
	".github/workflows/frame-audit.yml",
	".github/pull_request_template.md",
	".github/ISSUE_TEMPLATE/factory-task.md",
	".githooks/pre-commit",
	".githooks/pre-push",
	".claude/settings.json",
	"docs/superpowers/specs/.gitkeep",
	"docs/superpowers/plans/.gitkeep",
	"docs/factory/break-glass.md",
	"Makefile",
	".gitignore",
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func apply(t *testing.T, dir string, opts Options) Result {
	t.Helper()
	res, err := Apply(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestApplyFreshRepo(t *testing.T) {
	dir := t.TempDir()
	res := apply(t, dir, Options{Owner: "alice", Profile: "ts-web"})

	got := slices.Sorted(slices.Values(res.Created))
	want := slices.Sorted(slices.Values(kitFiles))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("created:\n got %v\nwant %v", got, want)
	}
	if len(res.Updated) != 0 || len(res.Skipped) != 0 {
		t.Fatalf("updated %v skipped %v", res.Updated, res.Skipped)
	}
	for _, f := range kitFiles {
		if s := read(t, dir, f); strings.Contains(s, "{{.") {
			t.Errorf("%s has unrendered template text", f)
		}
	}

	f, err := frame.ParseFrame([]byte(read(t, dir, ".github/CODEOWNERS")))
	if err != nil {
		t.Fatal(err)
	}
	if m := f.MissingRequired(); len(m) != 0 {
		t.Fatalf("missing required: %v", m)
	}
	for _, p := range []string{".gitattributes", ".githooks/pre-push", "CLAUDE.md", "docs/factory/break-glass.md",
		"GNUmakefile", "makefile", ".claude/settings.local.json", ".claude/agents/x.md",
		"package.json", "pnpm-lock.yaml", "tsconfig.json", "web/eslint.config.mjs", "vitest.config.ts",
		"playwright.config.ts", ".npmrc"} {
		if o := f.Owners(p); !reflect.DeepEqual(o, []frame.Owner{{Login: "alice"}}) {
			t.Errorf("owners of %s: %v", p, o)
		}
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantCfg := config.Default()
	wantCfg.Profile = "ts-web"
	if len(cfg.Critical) == 0 {
		cfg.Critical = nil // "critical_paths: []" decodes to an empty slice
	}
	if !reflect.DeepEqual(cfg, wantCfg) {
		t.Fatalf("config:\n got %+v\nwant %+v", cfg, wantCfg)
	}
	banned, err := frame.LoadBanned([]byte(read(t, dir, ".factory/banned-text.json")))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(banned, frame.DefaultBanned()) {
		t.Fatalf("banned: %v", banned)
	}
	if pins, err := frame.LoadPins([]byte(read(t, dir, ".factory/json-pins.json"))); err != nil || len(pins) != 0 {
		t.Fatalf("pins %v err %v", pins, err)
	}
	if s := read(t, dir, ".factory/env.tpl"); s != "# op://vault/item/field references, no values\n" {
		t.Fatalf("env.tpl: %q", s)
	}
	if s := read(t, dir, "CLAUDE.md"); s != "@AGENTS.md\n" {
		t.Fatalf("CLAUDE.md: %q", s)
	}

	var settings, wantSettings any
	if err := json.Unmarshal([]byte(read(t, dir, ".claude/settings.json")), &settings); err != nil {
		t.Fatal(err)
	}
	hookJSON, _ := json.Marshal(map[string]any{"hooks": map[string]any{
		"PostToolUse": []any{map[string]any{"matcher": "Edit|Write|MultiEdit", "hooks": []any{map[string]any{"type": "command", "command": postHook}}}},
		"Stop":        []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": stopHook}}}},
	}})
	_ = json.Unmarshal(hookJSON, &wantSettings)
	if !reflect.DeepEqual(settings, wantSettings) {
		t.Fatalf("settings.json: %v", settings)
	}

	for _, h := range []string{".githooks/pre-commit", ".githooks/pre-push"} {
		st, err := os.Stat(filepath.Join(dir, h))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o755 {
			t.Errorf("%s mode %v", h, st.Mode())
		}
		if !strings.HasPrefix(read(t, dir, h), "#!/bin/sh\n") {
			t.Errorf("%s lacks #!/bin/sh", h)
		}
	}
	if s := read(t, dir, ".githooks/pre-commit"); !strings.Contains(s, "exec factory frame check --staged\n") {
		t.Errorf("pre-commit: %q", s)
	}

	agents := read(t, dir, "AGENTS.md")
	last := -1
	for _, h := range []string{"## Purpose", "## Commands", "## Layout", "## Rules", "## The frame",
		"## Running under the factory", "## Specs and plans"} {
		i := strings.Index(agents, "\n"+h+"\n")
		if i <= last {
			t.Errorf("AGENTS.md section %q missing or out of order", h)
		}
		last = i
	}
	for _, s := range []string{"FACTORY_RUN=1", ".factory-run/blocked.md", "fix the code, not the rule", "ts-web"} {
		if !strings.Contains(agents, s) {
			t.Errorf("AGENTS.md lacks %q", s)
		}
	}

	// pull_request_target workflows must never check out (and run) PR code.
	for _, w := range []string{"frame.yml", "frame-verify.yml", "frame-audit.yml"} {
		s := read(t, dir, ".github/workflows/"+w)
		if strings.Contains(s, "actions/checkout") {
			t.Errorf("%s checks out the repo", w)
		}
	}
	for _, w := range []string{"ci.yml", "frame.yml", "frame-verify.yml", "frame-audit.yml"} {
		s := read(t, dir, ".github/workflows/"+w)
		if !strings.Contains(s, "\npermissions:\n") || !strings.Contains(s, "# TODO(1c): replace with pinned release download") {
			t.Errorf("%s lacks permissions or the install step", w)
		}
	}
}

func TestApplyNoProfile(t *testing.T) {
	dir := t.TempDir()
	apply(t, dir, Options{Owner: "alice"})
	f, err := frame.ParseFrame([]byte(read(t, dir, ".github/CODEOWNERS")))
	if err != nil {
		t.Fatal(err)
	}
	if f.Contains("package.json") {
		t.Fatal("profile entries written without a profile")
	}
}

func TestApplyRejectsBadOptions(t *testing.T) {
	for _, o := range []Options{
		{Owner: ""},
		{Owner: "bad\n/x @evil"},
		{Owner: "alice", Profile: "rails"},
	} {
		dir := t.TempDir()
		if _, err := Apply(dir, o); err == nil {
			t.Errorf("Apply(%+v) succeeded", o)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("Apply(%+v) wrote files", o)
		}
	}
}

func TestApplyIdempotent(t *testing.T) {
	dir := t.TempDir()
	apply(t, dir, Options{Owner: "alice", Profile: "ts-web"})
	for _, force := range []bool{false, true} {
		res := apply(t, dir, Options{Owner: "alice", Profile: "ts-web", Force: force})
		if len(res.Created) != 0 || len(res.Updated) != 0 {
			t.Fatalf("force=%v: created %v updated %v", force, res.Created, res.Updated)
		}
		if len(res.Skipped) != len(kitFiles) {
			t.Fatalf("force=%v: skipped %v", force, res.Skipped)
		}
	}
}

func TestCodeownersMerge(t *testing.T) {
	t.Run("append", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, ".github/CODEOWNERS", "* @team")
		res := apply(t, dir, Options{Owner: "alice"})
		if !slices.Contains(res.Updated, ".github/CODEOWNERS") {
			t.Fatalf("updated: %v", res.Updated)
		}
		s := read(t, dir, ".github/CODEOWNERS")
		if !strings.HasPrefix(s, "* @team\n") || strings.Count(s, "# factory:frame-begin") != 1 {
			t.Fatalf("CODEOWNERS:\n%s", s)
		}
		f, err := frame.ParseFrame([]byte(s))
		if err != nil || len(f.MissingRequired()) != 0 {
			t.Fatalf("frame %v err %v", f, err)
		}
	})
	t.Run("replace", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, ".github/CODEOWNERS", "* @team\r\n# factory:frame-begin\r\n/old @bob\r\n# factory:frame-end\r\n/docs/ @writers\r\n")
		res := apply(t, dir, Options{Owner: "alice"})
		if !slices.Contains(res.Updated, ".github/CODEOWNERS") {
			t.Fatalf("updated: %v", res.Updated)
		}
		s := read(t, dir, ".github/CODEOWNERS")
		if strings.Count(s, "# factory:frame-begin") != 1 || strings.Contains(s, "/old") ||
			!strings.HasPrefix(s, "* @team\r\n# factory:frame-begin\r\n") || !strings.HasSuffix(s, "# factory:frame-end\r\n/docs/ @writers\r\n") {
			t.Fatalf("CODEOWNERS:\n%q", s)
		}
		f, err := frame.ParseFrame([]byte(s))
		if err != nil || len(f.MissingRequired()) != 0 {
			t.Fatalf("frame %v err %v", f, err)
		}
		if res := apply(t, dir, Options{Owner: "alice"}); !slices.Contains(res.Skipped, ".github/CODEOWNERS") {
			t.Fatalf("second merge not skipped: %+v", res)
		}
	})
	t.Run("malformed", func(t *testing.T) {
		for _, c := range []string{
			"# factory:frame-begin\n/x @a\n",
			"# factory:frame-end\n# factory:frame-begin\n",
			"# factory:frame-begin\n# factory:frame-end\n# factory:frame-begin\n# factory:frame-end\n",
		} {
			dir := t.TempDir()
			write(t, dir, ".github/CODEOWNERS", c)
			if _, err := Apply(dir, Options{Owner: "alice"}); err == nil {
				t.Errorf("no error for %q", c)
			}
			if got := read(t, dir, ".github/CODEOWNERS"); got != c {
				t.Errorf("malformed CODEOWNERS rewritten: %q", got)
			}
		}
	})
}

func TestNoOverwriteWithoutForce(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "AGENTS.md", "mine\n")
	write(t, dir, "Makefile", "verify:\n\tgo test ./...\n")
	res := apply(t, dir, Options{Owner: "alice"})
	if !slices.Contains(res.Skipped, "AGENTS.md") || read(t, dir, "AGENTS.md") != "mine\n" {
		t.Fatalf("AGENTS.md not skipped: %+v", res)
	}
	res = apply(t, dir, Options{Owner: "alice", Force: true})
	if !reflect.DeepEqual(res.Updated, []string{"AGENTS.md"}) || read(t, dir, "AGENTS.md") == "mine\n" {
		t.Fatalf("AGENTS.md not updated with Force: %+v", res)
	}
	// The Makefile belongs to the profile: it is only written when absent.
	if read(t, dir, "Makefile") != "verify:\n\tgo test ./...\n" {
		t.Fatal("Makefile overwritten")
	}
}

func TestFrameWorkflowsUseCheckRuns(t *testing.T) {
	dir := t.TempDir()
	apply(t, dir, Options{Owner: "alice"})
	for _, w := range []string{"frame.yml", "frame-verify.yml"} {
		s := read(t, dir, ".github/workflows/"+w)
		if !strings.Contains(s, "\n  checks: write\n") || strings.Contains(s, "statuses:") {
			t.Errorf("%s permissions:\n%s", w, s)
		}
		if !strings.Contains(s, "\n    name: frame-verify-runner\n") {
			t.Errorf("%s job is not named frame-verify-runner", w)
		}
	}
	// Check runs need the Actions app token; the org PAT is only for team lookups.
	for _, w := range []string{"frame.yml", "frame-verify.yml", "frame-audit.yml"} {
		s := read(t, dir, ".github/workflows/"+w)
		if !strings.Contains(s, "GITHUB_TOKEN: ${{ github.token }}\n") ||
			!strings.Contains(s, "FACTORY_ORG_TOKEN: ${{ secrets.FACTORY_ORG_TOKEN }}\n") || strings.Contains(s, "FACTORY_ORG_TOKEN ||") {
			t.Errorf("%s token env:\n%s", w, s)
		}
	}
	for _, w := range []string{"ci.yml", "frame.yml", "frame-verify.yml", "frame-audit.yml"} {
		s := read(t, dir, ".github/workflows/"+w)
		for _, l := range strings.Split(s, "\n") {
			if strings.Contains(l, "name:") && strings.Contains(l, "factory/frame") {
				t.Errorf("%s names something factory/frame: %q", w, l)
			}
		}
	}
}

const (
	needFactory = `command -v factory >/dev/null 2>&1 || { echo "factory is not installed; install it (see AGENTS.md) — CI still enforces the frame" >&2; exit 2; }; `
	frameCheck  = "factory frame check --worktree 1>&2 || exit 2"
	postHook    = needFactory + frameCheck
	stopHook    = `input=$(cat); printf '%s' "$input" | grep -q '"stop_hook_active": *true' && exit 0; ` + needFactory + frameCheck
)

func TestClaudeSettingsMerge(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".claude/settings.json", `{
  "permissions": {"allow": ["Bash(make verify)"]},
  "hooks": {
    "PostToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo hi"}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "guard"}]}]
  }
}`)
	res := apply(t, dir, Options{Owner: "alice"})
	if !slices.Contains(res.Updated, ".claude/settings.json") {
		t.Fatalf("not updated: %+v", res)
	}
	raw := read(t, dir, ".claude/settings.json")
	var s struct {
		Permissions map[string][]string `json:"permissions"`
		Hooks       map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Permissions["allow"], []string{"Bash(make verify)"}) {
		t.Fatalf("permissions lost:\n%s", raw)
	}
	if len(s.Hooks["PreToolUse"]) != 1 || s.Hooks["PreToolUse"][0].Hooks[0].Command != "guard" {
		t.Fatalf("PreToolUse lost:\n%s", raw)
	}
	post := s.Hooks["PostToolUse"]
	if len(post) != 2 || post[0].Hooks[0].Command != "echo hi" ||
		post[1].Matcher != "Edit|Write|MultiEdit" || post[1].Hooks[0].Command != postHook {
		t.Fatalf("PostToolUse:\n%s", raw)
	}
	if st := s.Hooks["Stop"]; len(st) != 1 || st[0].Hooks[0].Command != stopHook {
		t.Fatalf("Stop:\n%s", raw)
	}
	if !strings.Contains(raw, "\n  \"hooks\": {\n") || !strings.HasSuffix(raw, "}\n") || !strings.Contains(raw, "1>&2") {
		t.Fatalf("not pretty-printed:\n%s", raw)
	}
	// Merging again finds the hooks present and changes nothing.
	if res := apply(t, dir, Options{Owner: "alice"}); !slices.Contains(res.Skipped, ".claude/settings.json") {
		t.Fatalf("second merge: %+v", res)
	}
	if read(t, dir, ".claude/settings.json") != raw {
		t.Fatal("second merge rewrote settings.json")
	}
}

func TestClaudeSettingsHookAlreadyPresent(t *testing.T) {
	dir := t.TempDir()
	cmd := func(c string) string { b, _ := json.Marshal(c); return string(b) }
	orig := `{"hooks":{"PostToolUse":[{"matcher":"Edit|Write|MultiEdit","hooks":[{"type":"command","command":` + cmd(postHook) + `}]}],"Stop":[{"hooks":[{"type":"command","command":` + cmd(stopHook) + `}]}]}}`
	write(t, dir, ".claude/settings.json", orig)
	res := apply(t, dir, Options{Owner: "alice"})
	if !slices.Contains(res.Skipped, ".claude/settings.json") || read(t, dir, ".claude/settings.json") != orig {
		t.Fatalf("settings with the hooks already present were changed: %+v", res)
	}
}

// The same command under a narrower matcher does not cover the kit's hook.
func TestClaudeSettingsMatcherMustMatch(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".claude/settings.json", `{"hooks":{"PostToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"`+frameCheck+`"}]}]}}`)
	res := apply(t, dir, Options{Owner: "alice"})
	if !slices.Contains(res.Updated, ".claude/settings.json") {
		t.Fatalf("not updated: %+v", res)
	}
	var s struct {
		Hooks map[string][]struct{ Matcher string } `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(read(t, dir, ".claude/settings.json")), &s); err != nil {
		t.Fatal(err)
	}
	if p := s.Hooks["PostToolUse"]; len(p) != 2 || p[0].Matcher != "Edit" || p[1].Matcher != "Edit|Write|MultiEdit" {
		t.Fatalf("PostToolUse: %+v", p)
	}
}

func TestClaudeSettingsInvalid(t *testing.T) {
	for _, c := range []string{`{"hooks": `, `[]`, `{"hooks": []}`, `{"hooks": {"Stop": {}}}`} {
		dir := t.TempDir()
		write(t, dir, ".claude/settings.json", c)
		if _, err := Apply(dir, Options{Owner: "alice"}); err == nil {
			t.Errorf("no error for %q", c)
		}
		if read(t, dir, ".claude/settings.json") != c {
			t.Errorf("invalid settings overwritten: %q", c)
		}
		if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err == nil {
			t.Errorf("kit written despite invalid settings %q", c)
		}
	}
}

func runHook(t *testing.T, command, stdin, path string) (int, string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = []string{"PATH=" + path}
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), stderr.String()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, stderr.String()
}

func TestClaudeHooksBehaviour(t *testing.T) {
	noFactory := "/usr/bin:/bin"
	if code, _ := runHook(t, stopHook, `{"session_id":"x","stop_hook_active":true}`, noFactory); code != 0 {
		t.Fatalf("Stop hook with stop_hook_active: exit %d", code)
	}
	for _, c := range []string{postHook, stopHook} {
		code, stderr := runHook(t, c, `{"stop_hook_active": false}`, noFactory)
		if code != 2 || !strings.Contains(stderr, "factory is not installed") {
			t.Fatalf("missing factory: exit %d stderr %q", code, stderr)
		}
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "factory"), []byte("#!/bin/sh\necho violation >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, stderr := runHook(t, stopHook, `{}`, bin+":"+noFactory); code != 2 || !strings.Contains(stderr, "violation") {
		t.Fatalf("failing check: exit %d stderr %q", code, stderr)
	}
}

func TestBreakGlassResidualRisks(t *testing.T) {
	dir := t.TempDir()
	apply(t, dir, Options{Owner: "alice"})
	s := read(t, dir, "docs/factory/break-glass.md")
	if !strings.Contains(s, "\n## Residual risks\n") || !strings.Contains(s, "Workflows permission") {
		t.Fatalf("break-glass.md:\n%s", s)
	}
	if !strings.Contains(s, "\n## Branch ruleset\n") || !strings.Contains(s, "Require branches to be up to date before merging") ||
		!strings.Contains(s, "`factory/frame`, `ci` and\n   `ci-frame-tripwire`") {
		t.Fatalf("break-glass.md ruleset:\n%s", s)
	}
}

// jobBlock returns the lines of the job with key id in workflow s, up to the
// next line indented less than the job's steps (the next job or its comment).
func jobBlock(t *testing.T, s, id string) string {
	t.Helper()
	start := strings.Index(s, "\n  "+id+":\n")
	if start < 0 {
		t.Fatalf("no job %q in:\n%s", id, s)
	}
	lines := strings.SplitAfter(s[start+1:], "\n")
	var b strings.Builder
	b.WriteString(lines[0])
	for _, l := range lines[1:] {
		if !strings.HasPrefix(l, "    ") {
			break
		}
		b.WriteString(l)
	}
	return b.String()
}

// The tripwire runs in its own job that never runs repository code, so a PR
// cannot tamper with it through the Makefile or anything make verify runs.
func TestCIWorkflowSplitsTripwire(t *testing.T) {
	dir := t.TempDir()
	apply(t, dir, Options{Owner: "alice"})
	s := read(t, dir, ".github/workflows/ci.yml")
	if !strings.Contains(s, "\npermissions:\n  contents: read\n") {
		t.Errorf("ci.yml lacks top-level read-only permissions:\n%s", s)
	}
	trip := jobBlock(t, s, "frame-tripwire")
	verify := jobBlock(t, s, "verify")
	if strings.Index(s, trip) > strings.Index(s, verify) {
		t.Error("frame-tripwire is not the first job")
	}
	for _, want := range []string{
		"\n    name: ci-frame-tripwire\n",
		"\n    permissions:\n      contents: read\n",
		"actions/checkout@v4",
		"fetch-depth: 0",
		"persist-credentials: false",
		"/cmd/factory@",
		`factory frame check --range "origin/${BASE_REF}...HEAD"`,
	} {
		if !strings.Contains(trip, want) {
			t.Errorf("frame-tripwire lacks %q:\n%s", want, trip)
		}
	}
	for _, bad := range []string{"make", "needs:", "./"} {
		if strings.Contains(trip, bad) {
			t.Errorf("frame-tripwire contains %q (it must not run repository code):\n%s", bad, trip)
		}
	}
	for _, want := range []string{"\n    name: ci\n", "\n    permissions:\n      contents: read\n", "run: make verify",
		"# Profiles (1e) add their toolchain setup here, before make verify."} {
		if !strings.Contains(verify, want) {
			t.Errorf("verify job lacks %q:\n%s", want, verify)
		}
	}
	if strings.Contains(verify, "factory frame check") {
		t.Errorf("verify job runs the tripwire:\n%s", verify)
	}
}

// frame.yml and ratify comments in frame-verify.yml share one concurrency
// group per PR, so two verify runs never race to set factory/frame. Other
// comments get a unique group, so they cannot cancel a queued ratify run.
func TestFrameWorkflowsConcurrency(t *testing.T) {
	dir := t.TempDir()
	apply(t, dir, Options{Owner: "alice"})
	const frameWant = "\nconcurrency:\n" +
		"  group: factory-frame-${{ github.event.pull_request.number || github.event.issue.number }}\n" +
		"  cancel-in-progress: false\n"
	if s := read(t, dir, ".github/workflows/frame.yml"); !strings.Contains(s, frameWant) {
		t.Errorf("frame.yml lacks the per-PR concurrency group:\n%s", s)
	}
	const verifyWant = "\nconcurrency:\n" +
		"  group: ${{ contains(github.event.comment.body, 'factory:ratify') && " +
		"format('factory-frame-{0}', github.event.issue.number) || " +
		"format('factory-frame-noop-{0}', github.run_id) }}\n" +
		"  cancel-in-progress: false\n"
	s := read(t, dir, ".github/workflows/frame-verify.yml")
	if !strings.Contains(s, verifyWant) {
		t.Errorf("frame-verify.yml concurrency:\n%s", s)
	}
	// The non-ratify branch must be unique per run and never a per-PR group.
	if strings.Contains(s, "group: factory-frame-${{") || !strings.Contains(s, "'factory-frame-noop-{0}', github.run_id") {
		t.Errorf("frame-verify.yml: non-ratify comments may share a PR's group:\n%s", s)
	}
}

func TestGitignoreMerge(t *testing.T) {
	for name, tc := range map[string]struct {
		old, want string
		status    string // created, updated or skipped
	}{
		"missing":    {old: "\x00", want: ".factory-run/\n", status: "created"},
		"append":     {old: "node_modules/\n", want: "node_modules/\n.factory-run/\n", status: "updated"},
		"no newline": {old: "dist", want: "dist\n.factory-run/\n", status: "updated"},
		"crlf":       {old: "dist\r\n", want: "dist\r\n.factory-run/\r\n", status: "updated"},
		"present":    {old: "a\n.factory-run/\nb\n", want: "a\n.factory-run/\nb\n", status: "skipped"},
		"anchored":   {old: "/.factory-run/\n", want: "/.factory-run/\n", status: "skipped"},
		"empty":      {old: "", want: ".factory-run/\n", status: "updated"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.old != "\x00" {
				write(t, dir, ".gitignore", tc.old)
			}
			res := apply(t, dir, Options{Owner: "alice"})
			got := map[string][]string{"created": res.Created, "updated": res.Updated, "skipped": res.Skipped}
			if !slices.Contains(got[tc.status], ".gitignore") {
				t.Fatalf("want .gitignore %s: %+v", tc.status, res)
			}
			if s := read(t, dir, ".gitignore"); s != tc.want {
				t.Fatalf(".gitignore = %q, want %q", s, tc.want)
			}
			if res := apply(t, dir, Options{Owner: "alice"}); !slices.Contains(res.Skipped, ".gitignore") {
				t.Fatalf("second apply: %+v", res)
			}
		})
	}
}
