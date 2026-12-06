// Package gitdiff reports which files changed in a git repository (including
// renames and deletes) and which lines were added. It shells out to git with
// an argument slice, never a shell string.
package gitdiff

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// emptyTree is git's well-known empty tree object.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// Line is one added line: its 1-based number in the new file and its text.
type Line struct {
	N    int
	Text string
}

// Change is one changed file. Status is 'A', 'M', 'D' or 'R'. OldPath is set
// for renames and for copies (reported as 'A').
type Change struct {
	Path, OldPath string
	Status        byte
	Added         []Line
}

// Mode selects which diff Changes computes.
type Mode int

const (
	// Staged compares the index against HEAD.
	Staged Mode = iota
	// Worktree compares staged+unstaged state against HEAD, plus untracked files.
	Worktree
	// Range compares using a caller-supplied range spec such as "A...B".
	Range
)

// Touched returns every path a change affects: Path plus OldPath when set.
func Touched(c Change) []string {
	if c.OldPath != "" && c.OldPath != c.Path {
		return []string{c.Path, c.OldPath}
	}
	return []string{c.Path}
}

func git(repoDir string, args ...string) ([]byte, error) {
	full := append([]string{"-c", "core.quotepath=false", "-c", "color.ui=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "GIT_LITERAL_PATHSPECS=1", "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func hasHead(repoDir string) bool {
	_, err := git(repoDir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	return err == nil
}

// baseArgs returns the diff selector arguments for the mode.
func baseArgs(repoDir string, mode Mode, rangeSpec string) ([]string, error) {
	switch mode {
	case Staged:
		if hasHead(repoDir) {
			return []string{"--cached"}, nil
		}
		return []string{"--cached", emptyTree}, nil
	case Worktree:
		if hasHead(repoDir) {
			return []string{"HEAD"}, nil
		}
		return []string{emptyTree}, nil
	case Range:
		if rangeSpec == "" || strings.HasPrefix(rangeSpec, "-") {
			return nil, fmt.Errorf("gitdiff: invalid range spec %q", rangeSpec)
		}
		return []string{rangeSpec}, nil
	}
	return nil, fmt.Errorf("gitdiff: unknown mode %d", mode)
}

var diffFlags = []string{"--no-ext-diff", "--no-textconv", "--no-color"}

// Changes lists changed files for the mode, with added lines for each.
func Changes(repoDir string, mode Mode, rangeSpec string) ([]Change, error) {
	sel, err := baseArgs(repoDir, mode, rangeSpec)
	if err != nil {
		return nil, err
	}
	args := append([]string{"diff", "--name-status", "-z", "-M"}, diffFlags...)
	args = append(args, sel...)
	args = append(args, "--")
	out, err := git(repoDir, args...)
	if err != nil {
		return nil, err
	}
	changes, err := parseNameStatus(out)
	if err != nil {
		return nil, err
	}
	for i := range changes {
		c := &changes[i]
		if c.Status == 'D' {
			continue
		}
		added, err := addedLines(repoDir, sel, c)
		if err != nil {
			return nil, err
		}
		c.Added = added
	}
	if mode == Worktree {
		untracked, err := untrackedChanges(repoDir)
		if err != nil {
			return nil, err
		}
		changes = append(changes, untracked...)
	}
	return changes, nil
}

func parseNameStatus(out []byte) ([]Change, error) {
	var changes []Change
	fields := strings.Split(string(out), "\x00")
	if n := len(fields); n > 0 && fields[n-1] == "" {
		fields = fields[:n-1]
	}
	for i := 0; i < len(fields); {
		st := fields[i]
		i++
		if st == "" {
			return nil, fmt.Errorf("gitdiff: empty status in name-status output")
		}
		switch st[0] {
		case 'A', 'M', 'D', 'T':
			if i >= len(fields) {
				return nil, fmt.Errorf("gitdiff: truncated name-status output")
			}
			s := st[0]
			if s == 'T' {
				s = 'M'
			}
			changes = append(changes, Change{Path: fields[i], Status: s})
			i++
		case 'R', 'C':
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("gitdiff: truncated name-status output")
			}
			c := Change{OldPath: fields[i], Path: fields[i+1], Status: 'R'}
			if st[0] == 'C' {
				c.Status = 'A'
			}
			changes = append(changes, c)
			i += 2
		default:
			return nil, fmt.Errorf("gitdiff: unsupported status %q", st)
		}
	}
	return changes, nil
}

func addedLines(repoDir string, sel []string, c *Change) ([]Line, error) {
	args := append([]string{"diff", "-U0"}, diffFlags...)
	if c.Status == 'R' {
		args = append(args, "-M")
	} else {
		args = append(args, "--no-renames")
	}
	args = append(args, sel...)
	args = append(args, "--", c.Path)
	if c.Status == 'R' {
		args = append(args, c.OldPath)
	}
	out, err := git(repoDir, args...)
	if err != nil {
		return nil, err
	}
	return parseAdded(string(out))
}

// parseAdded extracts added lines from a -U0 diff of a single file.
func parseAdded(diff string) ([]Line, error) {
	var added []Line
	inHunk := false
	next := 0
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "@@ ") {
			start, err := hunkNewStart(l)
			if err != nil {
				return nil, err
			}
			next = start
			inHunk = true
			continue
		}
		if !inHunk || l == "" {
			continue
		}
		switch l[0] {
		case '+':
			added = append(added, Line{N: next, Text: strings.TrimSuffix(l[1:], "\r")})
			next++
		}
	}
	return added, nil
}

// hunkNewStart parses the new-file start from "@@ -a,b +c,d @@".
func hunkNewStart(h string) (int, error) {
	i := strings.Index(h, " +")
	if i < 0 {
		return 0, fmt.Errorf("gitdiff: malformed hunk header %q", h)
	}
	rest := h[i+2:]
	end := strings.IndexAny(rest, ", ")
	if end < 0 {
		return 0, fmt.Errorf("gitdiff: malformed hunk header %q", h)
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, fmt.Errorf("gitdiff: malformed hunk header %q: %w", h, err)
	}
	return n, nil
}

func untrackedChanges(repoDir string) ([]Change, error) {
	out, err := git(repoDir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		c := Change{Path: p, Status: 'A'}
		full := filepath.Join(repoDir, filepath.FromSlash(p))
		fi, err := os.Lstat(full)
		if err != nil {
			return nil, err
		}
		var data []byte
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return nil, err
			}
			data = []byte(target)
		case fi.Mode().IsRegular():
			data, err = os.ReadFile(full)
			if err != nil {
				return nil, err
			}
		}
		if !bytes.Contains(data, []byte{0}) {
			c.Added = splitLines(string(data))
		}
		changes = append(changes, c)
	}
	return changes, nil
}

func splitLines(s string) []Line {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	var lines []Line
	for i, t := range strings.Split(s, "\n") {
		lines = append(lines, Line{N: i + 1, Text: strings.TrimSuffix(t, "\r")})
	}
	return lines
}

// FileAt returns the content of path at ref. exists is false (with a nil
// error) when the path is absent, or is not a file, at that ref.
func FileAt(repoDir, ref, path string) ([]byte, bool, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return nil, false, fmt.Errorf("gitdiff: invalid ref %q", ref)
	}
	out, err := git(repoDir, "ls-tree", "-z", ref, "--", path)
	if err != nil {
		return nil, false, err
	}
	entry := strings.TrimSuffix(string(out), "\x00")
	if entry == "" {
		return nil, false, nil
	}
	meta, _, ok := strings.Cut(entry, "\t")
	f := strings.Fields(meta)
	if !ok || len(f) != 3 {
		return nil, false, fmt.Errorf("gitdiff: unexpected ls-tree output %q", entry)
	}
	if f[1] != "blob" {
		return nil, false, nil
	}
	content, err := git(repoDir, "cat-file", "blob", f[2])
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}
