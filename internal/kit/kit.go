// Package kit writes the files that make a repository factory-enabled.
package kit

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"

	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/ratify"
)

//go:embed all:templates
var templates embed.FS

const (
	makefilePath  = "Makefile"
	settingsPath  = ".claude/settings.json"
	gitignorePath = ".gitignore"
	// runDirIgnore keeps headless-run scratch files (such as blocked.md) out
	// of git; it lives outside .factory/, which is frame.
	runDirIgnore = ".factory-run/"
)

// frameEntries are always in the frame block init writes.
var frameEntries = []string{
	"/.github/CODEOWNERS",
	"/.github/workflows/",
	"/.factory/",
	"/.claude/settings.json",
	"/.claude/hooks/",
	"/AGENTS.md",
	"/Makefile",
	// make also reads GNUmakefile and makefile, ahead of Makefile.
	"/GNUmakefile",
	"/makefile",
	// Anything else under .claude/ (such as settings.local.json) can override
	// the framed settings and hooks.
	"/.claude/",
	"/.gitattributes",
	"/.githooks/",
	"/CLAUDE.md",
	"/docs/factory/",
}

// profileEntries adds each profile's lint, typecheck and test configuration.
var profileEntries = map[string][]string{
	"": nil,
	"ts-web": {
		"/package.json",
		"/pnpm-lock.yaml",
		"/tsconfig.json",
		"eslint.config.*",
		"/vitest.config.*",
		"/playwright.config.*",
		"/.npmrc",
	},
}

// Options selects what Apply writes.
type Options struct {
	Profile string // "" or "ts-web"
	Owner   string // GitHub login owning every frame entry
	Force   bool   // overwrite existing kit files
}

// Result lists repo-relative paths by what Apply did to them.
type Result struct {
	Created, Updated, Skipped []string
}

// Paths returns every kit path in r.
func (r Result) Paths() []string {
	return append(append(append([]string(nil), r.Created...), r.Updated...), r.Skipped...)
}

type file struct {
	path         string
	content      []byte
	mode         fs.FileMode
	onlyIfAbsent bool // never overwritten, even with Force
}

// Apply writes the repo kit into repoRoot. Existing files are skipped unless
// opts.Force is set; CODEOWNERS is always merged, replacing only the frame
// block (or appending one). Files whose content would not change are skipped.
func Apply(repoRoot string, opts Options) (Result, error) {
	if !ratify.ValidPrincipal(opts.Owner) {
		return Result{}, fmt.Errorf("invalid owner %q: want a GitHub login", opts.Owner)
	}
	if _, ok := profileEntries[opts.Profile]; !ok {
		return Result{}, fmt.Errorf("unknown profile %q (want ts-web or none)", opts.Profile)
	}
	files, err := render(opts)
	if err != nil {
		return Result{}, err
	}
	// Compute every change before writing anything, so a malformed CODEOWNERS
	// or settings.json leaves the repo untouched.
	codeowners, err := mergeCodeowners(repoRoot, block(opts))
	if err != nil {
		return Result{}, err
	}
	files = append(files, file{path: frame.CodeownersPath, content: codeowners, mode: 0o644})
	gitignore, err := mergeGitignore(repoRoot)
	if err != nil {
		return Result{}, err
	}
	files = append(files, file{path: gitignorePath, content: gitignore, mode: 0o644})
	for i, f := range files {
		if f.path == settingsPath {
			if files[i].content, err = mergeSettings(repoRoot, f.content); err != nil {
				return Result{}, err
			}
		}
	}

	var res Result
	for _, f := range files {
		// Merged files are always rewritten when the merge changed them.
		merged := f.path == frame.CodeownersPath || f.path == settingsPath || f.path == gitignorePath
		status, err := put(repoRoot, f, opts.Force || merged)
		if err != nil {
			return res, fmt.Errorf("write %s: %w", f.path, err)
		}
		switch status {
		case created:
			res.Created = append(res.Created, f.path)
		case updated:
			res.Updated = append(res.Updated, f.path)
		default:
			res.Skipped = append(res.Skipped, f.path)
		}
	}
	return res, nil
}

// render produces every kit file except CODEOWNERS.
func render(opts Options) ([]file, error) {
	var files []file
	err := fs.WalkDir(templates, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := templates.ReadFile(p)
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, "templates/")
		if name, ok := strings.CutSuffix(rel, ".tmpl"); ok {
			t, err := template.New(rel).Option("missingkey=error").Parse(string(b))
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			if err := t.Execute(&buf, struct{ Owner, Profile string }{opts.Owner, opts.Profile}); err != nil {
				return err
			}
			rel, b = name, buf.Bytes()
		}
		mode := fs.FileMode(0o644)
		if path.Dir(rel) == ".githooks" {
			mode = 0o755
		}
		files = append(files, file{path: rel, content: b, mode: mode, onlyIfAbsent: rel == makefilePath})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("render kit: %w", err)
	}

	cfg := config.Default()
	cfg.Profile = opts.Profile
	y, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	files = append(files, file{path: ".factory/config.yaml", content: y, mode: 0o644})

	type bannedJSON struct {
		Text string `json:"text"`
		Why  string `json:"why"`
	}
	var banned []bannedJSON
	for _, r := range frame.DefaultBanned() {
		banned = append(banned, bannedJSON{r.Text, r.Why})
	}
	j, err := json.MarshalIndent(banned, "", "  ")
	if err != nil {
		return nil, err
	}
	files = append(files, file{path: ".factory/banned-text.json", content: append(j, '\n'), mode: 0o644})
	return files, nil
}

// block returns the frame block lines, markers included.
func block(opts Options) []string {
	lines := []string{
		frame.BeginMarker,
		"# Guardrail frame: changes below need a `factory frame ratify` signature",
		"# from an owner. If a check fails, fix the code, not the rule.",
	}
	for _, e := range append(append([]string(nil), frameEntries...), profileEntries[opts.Profile]...) {
		lines = append(lines, e+" @"+opts.Owner)
	}
	return append(lines, frame.EndMarker)
}

// mergeCodeowners returns CODEOWNERS with the frame block replaced, or
// appended when the file has no markers. Line endings follow the file's.
func mergeCodeowners(repoRoot string, blk []string) ([]byte, error) {
	old, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(frame.CodeownersPath)))
	if errors.Is(err, fs.ErrNotExist) {
		return []byte(strings.Join(blk, "\n") + "\n"), nil
	}
	if err != nil {
		return nil, err
	}
	text := string(old)
	eol := "\n"
	if strings.Contains(text, "\r\n") {
		eol = "\r\n"
	}
	lines := strings.Split(text, "\n")
	begin, end := -1, -1
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case frame.BeginMarker:
			if begin >= 0 {
				return nil, fmt.Errorf("%s has more than one %q marker", frame.CodeownersPath, frame.BeginMarker)
			}
			begin = i
		case frame.EndMarker:
			if end >= 0 {
				return nil, fmt.Errorf("%s has more than one %q marker", frame.CodeownersPath, frame.EndMarker)
			}
			end = i
		}
	}
	switch {
	case begin < 0 && end < 0:
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += eol
		}
		if text != "" {
			text += eol
		}
		return []byte(text + strings.Join(blk, eol) + eol), nil
	case begin < 0 || end < 0 || end < begin:
		return nil, fmt.Errorf("%s has unbalanced frame markers; fix them by hand", frame.CodeownersPath)
	}
	// lines[end] keeps its own "\r" (if any) after the last block line.
	tail := lines[end][len(strings.TrimRight(lines[end], "\r")):]
	merged := append(append([]string(nil), lines[:begin]...), strings.Join(blk, eol)+tail)
	merged = append(merged, lines[end+1:]...)
	return []byte(strings.Join(merged, "\n")), nil
}

// mergeGitignore returns .gitignore with a runDirIgnore line appended when no
// line already ignores it (a new file when there is none). Line endings
// follow the file's.
func mergeGitignore(repoRoot string) ([]byte, error) {
	old, err := os.ReadFile(filepath.Join(repoRoot, gitignorePath))
	if errors.Is(err, fs.ErrNotExist) {
		return []byte(runDirIgnore + "\n"), nil
	}
	if err != nil {
		return nil, err
	}
	text := string(old)
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l == runDirIgnore || l == "/"+runDirIgnore {
			return old, nil
		}
	}
	eol := "\n"
	if strings.Contains(text, "\r\n") {
		eol = "\r\n"
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += eol
	}
	return []byte(text + runDirIgnore + eol), nil
}

// mergeSettings adds the kit's Claude Code hooks (kit, the template
// settings.json) to an existing settings.json. A hook entry is added only when
// no entry for that event has the same matcher and identical commands; every other key
// is kept. It returns the existing bytes unchanged when nothing is added, and
// errors (writing nothing) on invalid JSON.
func mergeSettings(repoRoot string, kit []byte) ([]byte, error) {
	old, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(settingsPath)))
	if errors.Is(err, fs.ErrNotExist) {
		return kit, nil
	}
	if err != nil {
		return nil, err
	}
	invalid := func(why string) error {
		return fmt.Errorf("%s: %s; fix it by hand and re-run", settingsPath, why)
	}
	var cur map[string]any
	dec := json.NewDecoder(bytes.NewReader(old))
	dec.UseNumber()
	if err := dec.Decode(&cur); err != nil || cur == nil {
		return nil, invalid(fmt.Sprintf("not a JSON object (%v)", err))
	}
	if dec.More() {
		return nil, invalid("trailing data after the JSON object")
	}
	var want struct {
		Hooks map[string][]map[string]any `json:"hooks"`
	}
	if err := json.Unmarshal(kit, &want); err != nil {
		return nil, err
	}
	hooks := map[string]any{}
	if h, ok := cur["hooks"]; ok {
		if hooks, ok = h.(map[string]any); !ok {
			return nil, invalid(`"hooks" is not an object`)
		}
	}
	changed := false
	for _, event := range slices.Sorted(maps.Keys(want.Hooks)) {
		var entries []any
		if e, ok := hooks[event]; ok {
			if entries, ok = e.([]any); !ok {
				return nil, invalid(fmt.Sprintf("hooks.%s is not an array", event))
			}
		}
		for _, w := range want.Hooks[event] {
			if !hasCommand(entries, w) {
				entries = append(entries, w)
				changed = true
			}
		}
		hooks[event] = entries
	}
	if !changed {
		return old, nil
	}
	cur["hooks"] = hooks
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep "1>&2" readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(cur); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// commands lists the command strings of a hook entry's hooks.
func commands(entry any) []string {
	e, _ := entry.(map[string]any)
	hs, _ := e["hooks"].([]any)
	var out []string
	for _, h := range hs {
		if m, ok := h.(map[string]any); ok {
			if c, ok := m["command"].(string); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// hasCommand reports whether an entry with want's matcher (exactly, absent
// meaning "") runs every one of want's commands.
func hasCommand(entries []any, want map[string]any) bool {
	cmds := commands(want)
	for _, e := range entries {
		if matcher(e) != matcher(want) {
			continue
		}
		have := commands(e)
		if len(cmds) > 0 && !slices.ContainsFunc(cmds, func(c string) bool { return !slices.Contains(have, c) }) {
			return true
		}
	}
	return false
}

// matcher returns a hook entry's matcher, or "" when it has none.
func matcher(entry any) string {
	e, _ := entry.(map[string]any)
	m, _ := e["matcher"].(string)
	return m
}

type status int

const (
	skipped status = iota
	created
	updated
)

// put writes f under root. An existing file is replaced only when overwrite
// is set, f allows it and the content or mode differs.
func put(root string, f file, overwrite bool) (status, error) {
	dst := filepath.Join(root, filepath.FromSlash(f.path))
	st, err := os.Lstat(dst)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return created, writeAtomic(dst, f.content, f.mode)
	case err != nil:
		return skipped, err
	case !overwrite || f.onlyIfAbsent:
		return skipped, nil
	case st.IsDir():
		return skipped, errors.New("is a directory")
	}
	if st.Mode().IsRegular() && st.Mode().Perm() == f.mode {
		old, err := os.ReadFile(dst)
		if err != nil {
			return skipped, err
		}
		if bytes.Equal(old, f.content) {
			return skipped, nil
		}
	}
	return updated, writeAtomic(dst, f.content, f.mode)
}

// writeAtomic replaces dst (never following a symlink at dst) with content.
func writeAtomic(dst string, content []byte, mode fs.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".factory-kit-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
