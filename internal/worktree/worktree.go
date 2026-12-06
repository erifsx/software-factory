// Package worktree manages per-issue git worktrees. Branch and folder names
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

// Create adds a worktree at path on a new branch cut from base. It refuses a
// relative path, a path that already exists (file, directory or symlink), a
// branch name git rejects, and a base that looks like an option.
func Create(repoDir, path, branch, base string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("worktree: path %q is not absolute", path)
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
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("worktree: path %s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("worktree: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	return runGit(repoDir, "worktree", "add", "-b", branch, "--", path, base)
}

// Remove force-removes the worktree at path and prunes stale entries.
func Remove(repoDir, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("worktree: path %q is not absolute", path)
	}
	if err := runGit(repoDir, "worktree", "remove", "--force", "--", path); err != nil {
		return err
	}
	return runGit(repoDir, "worktree", "prune")
}
