package ratify

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const (
	beginMarker = "<!-- factory:ratify v1 -->"
	endMarker   = "<!-- /factory:ratify -->"
	sigBegin    = "-----BEGIN SSH SIGNATURE-----"
	sigEnd      = "-----END SSH SIGNATURE-----"
	fence       = "```"

	// maxBodyBytes caps the comment bodies ParseComments will look at.
	maxBodyBytes = 64 * 1024
)

// Ratification is a signed approval of a Payload by a principal. Nothing in a
// parsed Ratification is trusted until Evaluate re-derives and verifies it.
type Ratification struct {
	Principal string
	Payload   Payload
	Sig       []byte
	// Author is the GitHub login that posted the comment carrying it. Evaluate
	// counts a ratification only when Author is its Principal.
	Author string
}

// Comment is a PR comment body and the login of its author.
type Comment struct {
	Author, Body string
}

type wireFile struct {
	After  string `json:"after"`
	Before string `json:"before"`
	Path   string `json:"path"`
}

type wirePayload struct {
	BaseSHA string     `json:"base_sha"`
	Files   []wireFile `json:"files"`
	PR      int        `json:"pr"`
	Repo    string     `json:"repo"`
}

// FormatComment renders r as a PR comment body.
func FormatComment(r Ratification) (string, error) {
	if !principalRE.MatchString(r.Principal) {
		return "", fmt.Errorf("invalid principal %q", r.Principal)
	}
	c, err := r.Payload.Canonical()
	if err != nil {
		return "", err
	}
	sig := strings.TrimSpace(string(r.Sig))
	return beginMarker + "\n" +
		"principal: " + r.Principal + "\n" +
		fence + "json\n" + string(c) + "\n" + fence + "\n" +
		fence + "\n" + sig + "\n" + fence + "\n" +
		endMarker + "\n", nil
}

// ParseComments extracts ratifications from comments, each tagged with its
// comment's author. Malformed blocks and oversized bodies are skipped silently.
func ParseComments(comments []Comment) []Ratification {
	var out []Ratification
	for _, c := range comments {
		body := c.Body
		if len(body) > maxBodyBytes {
			continue
		}
		body = strings.ReplaceAll(body, "\r\n", "\n")
		for {
			i := strings.Index(body, beginMarker)
			if i < 0 {
				break
			}
			rest := body[i+len(beginMarker):]
			j := strings.Index(rest, endMarker)
			if j < 0 {
				break
			}
			inner := rest[:j]
			body = rest[j+len(endMarker):]
			if r, ok := parseBlock(inner); ok {
				r.Author = c.Author
				out = append(out, r)
			}
		}
	}
	return out
}

func parseBlock(inner string) (Ratification, bool) {
	var zero Ratification
	if strings.Contains(inner, beginMarker) {
		return zero, false
	}
	lines := strings.Split(strings.TrimSpace(inner), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	if len(lines) < 7 {
		return zero, false
	}
	principal, ok := strings.CutPrefix(lines[0], "principal: ")
	if !ok || !principalRE.MatchString(principal) {
		return zero, false
	}
	if lines[1] != fence+"json" {
		return zero, false
	}
	end := indexFrom(lines, 2, fence)
	if end < 0 || end+1 >= len(lines) || lines[end+1] != fence {
		return zero, false
	}
	payload, ok := decodePayload(strings.Join(lines[2:end], "\n"))
	if !ok {
		return zero, false
	}
	sigStart := end + 2
	sigLast := indexFrom(lines, sigStart, fence)
	if sigLast < 0 || sigLast != len(lines)-1 || sigLast == sigStart {
		return zero, false
	}
	sigLines := lines[sigStart:sigLast]
	if sigLines[0] != sigBegin || sigLines[len(sigLines)-1] != sigEnd {
		return zero, false
	}
	sig := []byte(strings.Join(sigLines, "\n") + "\n")
	return Ratification{Principal: principal, Payload: payload, Sig: sig}, true
}

func indexFrom(lines []string, from int, want string) int {
	for i := from; i < len(lines); i++ {
		if lines[i] == want {
			return i
		}
	}
	return -1
}

func decodePayload(s string) (Payload, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var w wirePayload
	if err := dec.Decode(&w); err != nil {
		return Payload{}, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return Payload{}, false
	}
	p := Payload{Repo: w.Repo, PR: w.PR, BaseSHA: w.BaseSHA}
	for _, f := range w.Files {
		p.Files = append(p.Files, FileHash{Path: f.Path, Before: f.Before, After: f.After})
	}
	return p, true
}
