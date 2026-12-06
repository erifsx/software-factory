// Package frame parses the guardrail "frame" listed between marker lines in
// .github/CODEOWNERS and answers path-membership and ownership questions.
package frame

import (
	"fmt"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

const (
	beginMarker = "# factory:frame-begin"
	endMarker   = "# factory:frame-end"
)

var requiredEntries = []string{
	"/.github/CODEOWNERS",
	"/.github/workflows/",
	"/.factory/",
	"/.claude/settings.json",
	"/.claude/hooks/",
	"/AGENTS.md",
	"/Makefile",
}

// Owner is a GitHub user (Login) or team (Team, "org/team").
type Owner struct {
	Login string
	Team  string
}

type entry struct {
	raw     string // pattern as written
	glob    string // doublestar pattern, no leading slash, no trailing slash
	dirOnly bool
	owners  []Owner
}

// Frame is the ordered list of entries between the frame markers.
type Frame struct {
	entries []entry
}

// ParseFrame extracts the frame block from CODEOWNERS content.
func ParseFrame(codeowners []byte) (*Frame, error) {
	text := strings.ReplaceAll(string(codeowners), "\r\n", "\n")
	f := &Frame{}
	state := 0 // 0 before begin, 1 inside, 2 after end
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch state {
		case 0:
			if line == beginMarker {
				state = 1
			}
		case 1:
			if line == endMarker {
				state = 2
				continue
			}
			if e, ok := parseEntry(line); ok {
				f.entries = append(f.entries, e)
			}
		}
	}
	switch state {
	case 0:
		return nil, fmt.Errorf("CODEOWNERS is missing the %q marker", "factory:frame-begin")
	case 1:
		return nil, fmt.Errorf("CODEOWNERS has %q but is missing the %q marker", "factory:frame-begin", "factory:frame-end")
	}
	return f, nil
}

func parseEntry(line string) (entry, bool) {
	if line == "" || strings.HasPrefix(line, "#") {
		return entry{}, false
	}
	fields := strings.Fields(line)
	e := entry{raw: fields[0]}
	for _, tok := range fields[1:] {
		if strings.HasPrefix(tok, "#") {
			break
		}
		if o, ok := parseOwner(tok); ok {
			e.owners = append(e.owners, o)
		}
	}
	p := e.raw
	if strings.HasSuffix(p, "/") {
		e.dirOnly = true
		p = strings.TrimRight(p, "/")
	}
	if p == "" {
		return entry{}, false
	}
	// A slash at the start or in the middle anchors the pattern to the root.
	if strings.Contains(p, "/") {
		p = strings.TrimPrefix(p, "/")
	} else {
		p = "**/" + p
	}
	e.glob = p
	return e, true
}

func parseOwner(tok string) (Owner, bool) {
	if !strings.HasPrefix(tok, "@") || len(tok) < 2 {
		return Owner{}, false // emails and junk are not supported
	}
	name := tok[1:]
	if strings.Contains(name, "/") {
		return Owner{Team: name}, true
	}
	return Owner{Login: name}, true
}

func normalize(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	for {
		switch {
		case strings.HasPrefix(path, "./"):
			path = path[2:]
		case strings.HasPrefix(path, "/"):
			path = path[1:]
		default:
			return path
		}
	}
}

// matches reports whether the entry covers path: either the path itself (as a
// file) or any ancestor directory of it.
func (e entry) matches(path string) bool {
	if path == "" {
		return false
	}
	for i := 0; i < len(path); i++ {
		if path[i] != '/' || i == 0 {
			continue
		}
		if ok, _ := doublestar.Match(e.glob, path[:i]); ok {
			return true
		}
	}
	if e.dirOnly {
		return false
	}
	ok, _ := doublestar.Match(e.glob, path)
	return ok
}

// Contains reports whether path (repo-relative, forward slashes) is in the frame.
func (f *Frame) Contains(path string) bool {
	path = normalize(path)
	for _, e := range f.entries {
		if e.matches(path) {
			return true
		}
	}
	return false
}

// Owners returns the owners of the last entry matching path, or nil.
func (f *Frame) Owners(path string) []Owner {
	path = normalize(path)
	for i := len(f.entries) - 1; i >= 0; i-- {
		if f.entries[i].matches(path) {
			if len(f.entries[i].owners) == 0 {
				return nil
			}
			return append([]Owner(nil), f.entries[i].owners...)
		}
	}
	return nil
}

// MissingRequired lists required frame entries not present as written.
func (f *Frame) MissingRequired() []string {
	have := map[string]bool{}
	for _, e := range f.entries {
		have[e.raw] = true
	}
	var missing []string
	for _, r := range requiredEntries {
		if !have[r] {
			missing = append(missing, r)
		}
	}
	return missing
}

// Patterns returns the entry patterns as written, in order.
func (f *Frame) Patterns() []string {
	out := make([]string, len(f.entries))
	for i, e := range f.entries {
		out[i] = e.raw
	}
	return out
}
