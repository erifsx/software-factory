// Package ratify builds the canonical payload humans sign to approve
// guardrail changes, and signs/verifies it with ssh-keygen.
package ratify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"unicode/utf8"
)

// FileHash records the identity of a frame path before and after the change:
// its git tree entry "<mode> <type> <oid>", so content, mode and type (file,
// symlink, submodule) are all bound. An empty string means the path is absent
// on that side.
type FileHash struct{ Path, Before, After string }

// Payload is what a human ratifies.
type Payload struct {
	Repo    string
	PR      int
	BaseSHA string
	Files   []FileHash
}

func q(s string) string {
	b, _ := json.Marshal(s) // marshalling a string cannot fail
	return string(b)
}

// validate rejects payloads whose encoding would not be injective: invalid
// UTF-8 (json.Marshal would map it to U+FFFD), empty or duplicate paths.
func (p Payload) validate() error {
	for name, s := range map[string]string{"repo": p.Repo, "base_sha": p.BaseSHA} {
		if !utf8.ValidString(s) {
			return fmt.Errorf("payload %s is not valid UTF-8", name)
		}
	}
	seen := map[string]bool{}
	for _, f := range p.Files {
		if f.Path == "" {
			return fmt.Errorf("payload file path is empty")
		}
		if !utf8.ValidString(f.Path) || !utf8.ValidString(f.Before) || !utf8.ValidString(f.After) {
			return fmt.Errorf("payload file %q has a field that is not valid UTF-8", f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("payload has duplicate path %q", f.Path)
		}
		seen[f.Path] = true
	}
	return nil
}

// Canonical returns stable JSON: sorted keys, no whitespace, files sorted by
// path. It is built by hand so it never depends on struct tag order.
func (p Payload) Canonical() ([]byte, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	files := append([]FileHash(nil), p.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	out := []byte(`{"base_sha":` + q(p.BaseSHA) + `,"files":[`)
	for i, f := range files {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"after":`+q(f.After)+`,"before":`+q(f.Before)+`,"path":`+q(f.Path)+`}`...)
	}
	out = append(out, `],"pr":`+strconv.Itoa(p.PR)+`,"repo":`+q(p.Repo)+`}`...)
	return out, nil
}

// Code is the first 8 lowercase hex chars of sha256(Canonical()).
func (p Payload) Code() (string, error) {
	c, err := p.Canonical()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(c)
	return hex.EncodeToString(sum[:])[:8], nil
}
