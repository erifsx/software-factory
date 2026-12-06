// Package ratify builds the canonical payload humans sign to approve
// guardrail changes, and signs/verifies it with ssh-keygen.
package ratify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
)

// FileHash records the sha256 hex of a frame file before and after the change.
// An empty string means the file is absent on that side.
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

// Canonical returns stable JSON: sorted keys, no whitespace, files sorted by
// path. It is built by hand so it never depends on struct tag order.
func (p Payload) Canonical() []byte {
	files := append([]FileHash(nil), p.Files...)
	sort.SliceStable(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	out := []byte(`{"base_sha":` + q(p.BaseSHA) + `,"files":[`)
	for i, f := range files {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"after":`+q(f.After)+`,"before":`+q(f.Before)+`,"path":`+q(f.Path)+`}`...)
	}
	out = append(out, `],"pr":`+strconv.Itoa(p.PR)+`,"repo":`+q(p.Repo)+`}`...)
	return out
}

// Code is the first 8 lowercase hex chars of sha256(Canonical()).
func (p Payload) Code() string {
	sum := sha256.Sum256(p.Canonical())
	return hex.EncodeToString(sum[:])[:8]
}
