// Package kit writes the files that make a repository factory-enabled.
package kit

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"

	"software-factory/internal/config"
	"software-factory/internal/frame"
	"software-factory/internal/ratify"
)

//go:embed all:templates
var templates embed.FS

const (
	codeownersPath = ".github/CODEOWNERS"
	makefilePath   = "Makefile"
	beginMarker    = "# factory:frame-begin"
	endMarker      = "# factory:frame-end"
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
	// leaves the repo untouched.
	codeowners, err := mergeCodeowners(repoRoot, block(opts))
	if err != nil {
		return Result{}, err
	}
	files = append(files, file{path: codeownersPath, content: codeowners, mode: 0o644})

	var res Result
	for _, f := range files {
		status, err := put(repoRoot, f, opts.Force || f.path == codeownersPath)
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
		beginMarker,
		"# Guardrail frame: changes below need a `factory frame ratify` signature",
		"# from an owner. If a check fails, fix the code, not the rule.",
	}
	for _, e := range append(append([]string(nil), frameEntries...), profileEntries[opts.Profile]...) {
		lines = append(lines, e+" @"+opts.Owner)
	}
	return append(lines, endMarker)
}

// mergeCodeowners returns CODEOWNERS with the frame block replaced, or
// appended when the file has no markers. Line endings follow the file's.
func mergeCodeowners(repoRoot string, blk []string) ([]byte, error) {
	old, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(codeownersPath)))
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
		case beginMarker:
			if begin >= 0 {
				return nil, fmt.Errorf("%s has more than one %q marker", codeownersPath, beginMarker)
			}
			begin = i
		case endMarker:
			if end >= 0 {
				return nil, fmt.Errorf("%s has more than one %q marker", codeownersPath, endMarker)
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
		return nil, fmt.Errorf("%s has unbalanced frame markers; fix them by hand", codeownersPath)
	}
	// lines[end] keeps its own "\r" (if any) after the last block line.
	tail := lines[end][len(strings.TrimRight(lines[end], "\r")):]
	merged := append(append([]string(nil), lines[:begin]...), strings.Join(blk, eol)+tail)
	merged = append(merged, lines[end+1:]...)
	return []byte(strings.Join(merged, "\n")), nil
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
