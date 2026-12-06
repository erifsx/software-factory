// Package worktree manages per-issue task checkouts. Each is a standalone
// clone (its .git is a directory), so a container that mounts only the
// checkout still sees a self-contained repository. Branch and folder names
// derive from untrusted issue titles, so every name is sanitized and every git
// call uses an argument slice, -C and --.
package worktree

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const maxSlug = 40

var repoRe = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// Slug lowercases title, replaces every run of characters other than
// [a-z0-9] (non-ASCII included) with "-", trims, cuts to 40 characters and
// returns "task" if nothing is left.
func Slug(title string) string {
	var b strings.Builder
	dash := true // suppresses a leading dash
	for i := 0; i < len(title); i++ {
		c := title[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	s := b.String()
	if len(s) > maxSlug {
		s = s[:maxSlug]
	}
	s = strings.TrimRight(s, "-")
	if s == "" {
		return "task"
	}
	return s
}

// Branch returns "factory/<issue>-<slug>".
func Branch(issue int, title string) string {
	return "factory/" + strconv.Itoa(issue) + "-" + Slug(title)
}

// Path returns <stateDir>/factory/worktrees/<owner>-<name>/<issue>. repo must
// be "owner/name" with only [A-Za-z0-9._-] in each part, and issue must be
// positive.
func Path(stateDir, repo string, issue int) (string, error) {
	if stateDir == "" {
		return "", errors.New("worktree: empty state dir")
	}
	if !repoRe.MatchString(repo) {
		return "", fmt.Errorf("worktree: invalid repo %q", repo)
	}
	for _, part := range strings.Split(repo, "/") {
		if strings.Trim(part, ".") == "" {
			return "", fmt.Errorf("worktree: invalid repo %q", repo)
		}
	}
	if issue <= 0 {
		return "", fmt.Errorf("worktree: invalid issue number %d", issue)
	}
	return filepath.Join(stateDir, "factory", "worktrees",
		strings.Replace(repo, "/", "-", 1), strconv.Itoa(issue)), nil
}

func runGit(repoDir string, args ...string) error {
	full := append([]string{"-C", repoDir}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Agent identity and settings written to every clone's local config.
const (
	AgentName  = "factory-agent"
	AgentEmail = "factory-agent@users.noreply.github.com"
)

// Create makes a standalone clone of repoDir at path with a new branch cut
// from base, a branch name. When repoDir has refs/remotes/origin/<base>
// (callers fetch it first) the clone holds only that history, so unpushed
// local commits never enter it; otherwise it is cloned from repoDir's local
// <base>. The clone has no remote, hooks are disabled
// (core.hooksPath=/dev/null) and commits are authored by factory-agent.
// Create refuses a relative path, a path that already exists (file,
// directory or symlink), a branch name git rejects, and a base that looks
// like an option. On failure the clone, and a parent dir it created, are
// removed.
func Create(repoDir, path, branch, base string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("worktree: path %q is not absolute and clean", path)
	}
	if base == "" || strings.HasPrefix(base, "-") {
		return fmt.Errorf("worktree: invalid base %q", base)
	}
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("worktree: invalid branch %q", branch)
	}
	if err := runGit(repoDir, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("worktree: invalid branch %q: %w", branch, err)
	}
	if err := runGit(repoDir, "check-ref-format", "--branch", base); err != nil {
		return fmt.Errorf("worktree: invalid base %q: %w", base, err)
	}
	src, err := filepath.Abs(repoDir)
	if err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("worktree: path %s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("worktree: %w", err)
	}
	parent := filepath.Dir(path)
	_, perr := os.Lstat(parent)
	parentNew := errors.Is(perr, os.ErrNotExist)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	if err := clone(src, path, branch, base); err != nil {
		_ = os.RemoveAll(path)
		if parentNew {
			_ = os.Remove(parent) // only succeeds if empty
		}
		return err
	}
	return nil
}

// clone builds the clone at path. With refs/remotes/origin/<base> in src,
// it starts from an empty repo and fetches only that ref, so unpushed local
// commits in src never enter the clone. Otherwise it clones src's local
// <base> and drops the origin remote.
func clone(src, path, branch, base string) error {
	tracking := "refs/remotes/origin/" + base
	var steps [][]string
	if runGit(src, "show-ref", "--verify", "--quiet", tracking) == nil {
		if err := runGit(src, "init", "--quiet", "--", path); err != nil {
			return err
		}
		if err := runGit(path, "config", "--local", "core.hooksPath", "/dev/null"); err != nil {
			return err
		}
		if err := runGit(path, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
			"--", "file://"+src, "+"+tracking+":refs/factory/base"); err != nil {
			return err
		}
		steps = [][]string{
			{"checkout", "--quiet", "-b", branch, "refs/factory/base"},
			{"update-ref", "-d", "refs/factory/base"},
		}
	} else {
		if err := runGit(src, "-c", "core.hooksPath=/dev/null", "clone", "--quiet", "--no-hardlinks",
			"--single-branch", "--branch", base, "--", "file://"+src, path); err != nil {
			return err
		}
		steps = [][]string{
			{"config", "--local", "core.hooksPath", "/dev/null"},
			{"checkout", "--quiet", "-b", branch},
			{"remote", "remove", "origin"},
		}
	}
	steps = append(steps,
		[]string{"config", "--local", "core.hooksPath", "/dev/null"},
		[]string{"config", "--local", "user.name", AgentName},
		[]string{"config", "--local", "user.email", AgentEmail},
	)
	for _, args := range steps {
		if err := runGit(path, args...); err != nil {
			return err
		}
	}
	return nil
}

// inside reports whether path is strictly below root, comparing cleaned paths
// and, where they exist, symlink-resolved ones.
func inside(root, path string) bool {
	under := func(r, p string) bool {
		rel, err := filepath.Rel(r, p)
		return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if !under(root, path) {
		return false
	}
	rr, err1 := filepath.EvalSymlinks(root)
	rp, err2 := filepath.EvalSymlinks(path)
	if err1 == nil && err2 == nil {
		return under(rr, rp)
	}
	if err2 == nil { // path exists but root does not
		return false
	}
	return true
}

// Remove deletes the clone at path, which must lie inside
// <stateDir>/factory/worktrees. A missing path is not an error. repoDir is
// unused (kept for callers); branches pushed from the clone stay where they
// were imported.
func Remove(stateDir, repoDir, path string) error {
	if stateDir == "" || !filepath.IsAbs(stateDir) {
		return fmt.Errorf("worktree: state dir %q is not absolute", stateDir)
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("worktree: path %q is not absolute and clean", path)
	}
	root := filepath.Join(filepath.Clean(stateDir), "factory", "worktrees")
	if !inside(root, path) {
		return fmt.Errorf("worktree: refusing to remove %s outside %s", path, root)
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	return nil
}
