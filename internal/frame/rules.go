package frame

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/erifsx/software-factory/internal/gitdiff"
)

const fixHint = "fix the code, not the rule"

// BannedRule forbids a piece of text on added lines outside the frame.
type BannedRule struct {
	Text, Why string
	Allow     []Allow
}

// Allow exempts lines in files matching any Files glob, and (when With is
// non-empty) containing With.
type Allow struct {
	Files     []string
	With, Why string
}

// Pin requires a dotted JSON Key in every file matching Files to equal Value.
// A nil Value means the key must be absent.
type Pin struct {
	Files string
	Key   string
	Value any
	Why   string
}

// Violation is one broken rule.
type Violation struct {
	Rule, Path string
	Line       int
	Message    string
}

type bannedJSON struct {
	Text  string `json:"text"`
	Why   string `json:"why"`
	Allow []struct {
		Files []string `json:"files"`
		With  string   `json:"with"`
		Why   string   `json:"why"`
	} `json:"allow"`
}

type pinJSON struct {
	Files string          `json:"files"`
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
	Why   string          `json:"why"`
}

func decodeStrict(b []byte, v any) error {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after JSON value")
	}
	return nil
}

func requireArray(b []byte) error {
	t := bytes.TrimSpace(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	if len(t) == 0 || t[0] != '[' {
		return errors.New("top level must be a JSON array")
	}
	return nil
}

// stripRoot removes one leading "/" (CODEOWNERS-style root anchor).
func stripRoot(g string) string { return strings.TrimPrefix(g, "/") }

// checkGlob rejects globs that doublestar would silently never match.
func checkGlob(g string) error {
	n := stripRoot(g)
	if n == "" {
		return fmt.Errorf("empty glob %q", g)
	}
	if strings.HasPrefix(n, "/") || strings.Contains(n, "//") {
		return fmt.Errorf("invalid glob %q: empty path segment", g)
	}
	if strings.HasSuffix(n, "/") {
		// Globs match files, never directories: "dir/" would match nothing.
		return fmt.Errorf("invalid glob %q: trailing \"/\" matches no file (use %q)", g, g+"**")
	}
	for _, seg := range strings.Split(n, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("invalid glob %q: %q path segment not allowed", g, seg)
		}
	}
	if !doublestar.ValidatePattern(n) {
		return fmt.Errorf("invalid glob %q", g)
	}
	return nil
}

// LoadBanned parses a banned-text rule file.
func LoadBanned(b []byte) ([]BannedRule, error) {
	var raw []bannedJSON
	if err := requireArray(b); err != nil {
		return nil, fmt.Errorf("banned rules: %w", err)
	}
	if err := decodeStrict(b, &raw); err != nil {
		return nil, fmt.Errorf("banned rules: %w", err)
	}
	out := make([]BannedRule, 0, len(raw))
	for i, r := range raw {
		if r.Text == "" {
			return nil, fmt.Errorf("banned rule %d: text is required", i)
		}
		if r.Why == "" {
			return nil, fmt.Errorf("banned rule %q: why is required", r.Text)
		}
		rule := BannedRule{Text: r.Text, Why: r.Why}
		for _, a := range r.Allow {
			for _, g := range a.Files {
				if err := checkGlob(g); err != nil {
					return nil, fmt.Errorf("banned rule %q: %w", r.Text, err)
				}
			}
			if a.Why == "" {
				return nil, fmt.Errorf("banned rule %q: allow entry needs why", r.Text)
			}
			rule.Allow = append(rule.Allow, Allow{Files: a.Files, With: a.With, Why: a.Why})
		}
		out = append(out, rule)
	}
	return out, nil
}

// DefaultBanned returns the built-in banned text list.
func DefaultBanned() []BannedRule {
	type e struct{ text, why string }
	list := []e{
		{"eslint-disable", "suppressing lint rules hides problems instead of resolving them"},
		{"@ts-expect-error", "suppressing type errors hides problems instead of resolving them"},
		{"@ts-ignore", "suppressing type errors hides problems instead of resolving them"},
		{"# type: ignore", "suppressing type errors hides problems instead of resolving them"},
		{"//nolint", "suppressing linters hides problems instead of resolving them"},
		{"--no-verify", "skipping git hooks bypasses required checks"},
		{"t.Skip(", "skipping tests hides failures instead of fixing them"},
		{"t.Skipf(", "skipping tests hides failures instead of fixing them"},
		{"t.SkipNow(", "skipping tests hides failures instead of fixing them"},
		{"pytest.mark.skip", "skipping tests hides failures instead of fixing them"},
		{"it.skip(", "skipping tests hides failures instead of fixing them"},
		{"describe.skip(", "skipping tests hides failures instead of fixing them"},
	}
	out := make([]BannedRule, len(list))
	for i, x := range list {
		out[i] = BannedRule{Text: x.text, Why: x.why}
	}
	return out
}

func globMatchAny(globs []string, path string) bool {
	for _, g := range globs {
		if ok, err := doublestar.Match(stripRoot(g), path); err == nil && ok {
			return true
		}
	}
	return false
}

func allowed(r BannedRule, path, line string) bool {
	for _, a := range r.Allow {
		if globMatchAny(a.Files, path) && (a.With == "" || strings.Contains(line, a.With)) {
			return true
		}
	}
	return false
}

// CheckBanned scans added lines outside the frame for banned text.
func CheckBanned(ch []gitdiff.Change, f *Frame, rules []BannedRule) []Violation {
	var out []Violation
	for _, c := range ch {
		if f != nil && f.Contains(c.Path) {
			continue
		}
		for _, l := range c.Added {
			text := strings.TrimSuffix(l.Text, "\r")
			lower := strings.ToLower(text)
			for _, r := range rules {
				if r.Text == "" || !strings.Contains(lower, strings.ToLower(r.Text)) || allowed(r, c.Path, text) {
					continue
				}
				out = append(out, Violation{
					Rule: r.Text, Path: c.Path, Line: l.N,
					Message: fmt.Sprintf("%s:%d: banned text \"%s\": %s; %s", c.Path, l.N, r.Text, r.Why, fixHint),
				})
			}
		}
	}
	return out
}

// LoadPins parses a JSON pin file. A "value" of null means the key must be
// absent; a missing "value" is an error.
func LoadPins(b []byte) ([]Pin, error) {
	var raw []pinJSON
	if err := requireArray(b); err != nil {
		return nil, fmt.Errorf("pins: %w", err)
	}
	if err := decodeStrict(b, &raw); err != nil {
		return nil, fmt.Errorf("pins: %w", err)
	}
	out := make([]Pin, 0, len(raw))
	for i, r := range raw {
		if err := checkGlob(r.Files); err != nil {
			return nil, fmt.Errorf("pin %d: files: %w", i, err)
		}
		if r.Why == "" {
			return nil, fmt.Errorf("pin %d (%s): why is required", i, r.Key)
		}
		if r.Key == "" {
			return nil, fmt.Errorf("pin %d: key is required", i)
		}
		if len(r.Value) == 0 {
			return nil, fmt.Errorf("pin %d (%s): pin needs a value (use null to require the key be absent)", i, r.Key)
		}
		var v any
		if err := json.Unmarshal(r.Value, &v); err != nil {
			return nil, fmt.Errorf("pin %d (%s): %w", i, r.Key, err)
		}
		out = append(out, Pin{Files: r.Files, Key: r.Key, Value: v, Why: r.Why})
	}
	return out, nil
}

func lookup(doc any, key string) (any, bool) {
	cur := doc
	for _, part := range strings.Split(key, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// normalizeJSON round-trips through JSON so Go-typed pin values compare
// semantically with decoded file content.
func normalizeJSON(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(b, &out)
	return out, err
}

// CheckPins verifies pinned JSON keys in files matching each pin's glob.
func CheckPins(repo fs.FS, pins []Pin) []Violation {
	type k struct{ file, key string }
	winner := map[k]Pin{}
	var out []Violation
	for _, p := range pins {
		// LoadPins validates globs too; a pin built another way that slipped
		// past it must still fail loudly, not match nothing.
		if err := checkGlob(p.Files); err != nil {
			out = append(out, pinViolation(p, p.Files, err.Error()))
			continue
		}
		files, err := doublestar.Glob(repo, stripRoot(p.Files), doublestar.WithFilesOnly(), doublestar.WithFailOnIOErrors())
		if err != nil {
			out = append(out, pinViolation(p, p.Files, fmt.Sprintf("cannot evaluate glob: %v", err)))
			continue
		}
		for _, file := range files {
			winner[k{file, p.Key}] = p
		}
	}
	keys := make([]k, 0, len(winner))
	for x := range winner {
		keys = append(keys, x)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].file != keys[j].file {
			return keys[i].file < keys[j].file
		}
		return keys[i].key < keys[j].key
	})
	docs := map[string]any{}
	bad := map[string]string{}
	for _, x := range keys {
		p := winner[x]
		if reason, seen := bad[x.file]; seen {
			out = append(out, pinViolation(p, x.file, reason))
			continue
		}
		doc, ok := docs[x.file]
		if !ok {
			data, err := fs.ReadFile(repo, x.file)
			if err == nil {
				err = json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc)
			}
			if err != nil {
				bad[x.file] = fmt.Sprintf("cannot read as JSON: %v", err)
				out = append(out, pinViolation(p, x.file, bad[x.file]))
				continue
			}
			docs[x.file] = doc
		}
		got, present := lookup(doc, x.key)
		if p.Value == nil {
			if present {
				out = append(out, pinViolation(p, x.file, "key must be absent but is set"))
			}
			continue
		}
		want, err := normalizeJSON(p.Value)
		if err != nil {
			out = append(out, pinViolation(p, x.file, fmt.Sprintf("pinned value is not valid JSON: %v", err)))
			continue
		}
		if !present {
			out = append(out, pinViolation(p, x.file, fmt.Sprintf("key is missing, want %s", show(want))))
		} else if !reflect.DeepEqual(got, want) {
			out = append(out, pinViolation(p, x.file, fmt.Sprintf("key is %s, want %s", show(got), show(want))))
		}
	}
	return out
}

func show(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func pinViolation(p Pin, path, detail string) Violation {
	return Violation{
		Rule: "pin:" + p.Key, Path: path,
		Message: fmt.Sprintf("%s: pinned key %q: %s: %s; %s", path, p.Key, detail, p.Why, fixHint),
	}
}
