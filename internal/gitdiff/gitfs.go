package gitdiff

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing/fstest"
)

// TopLevel resolves the repository root for any directory inside the work tree.
func TopLevel(repoDir string) (string, error) { return topLevel(repoDir) }

// HasHead reports whether the repository has at least one commit.
func HasHead(repoDir string) bool {
	top, err := topLevel(repoDir)
	if err != nil {
		return false
	}
	return hasHead(top)
}

// ResolveCommit resolves ref to a full commit id.
func ResolveCommit(repoDir, ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("gitdiff: invalid ref %q", ref)
	}
	top, err := topLevel(repoDir)
	if err != nil {
		return "", err
	}
	out, err := git(top, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("gitdiff: cannot resolve %q to a commit: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// MergeBase returns the merge-base commit of a and b.
func MergeBase(repoDir, a, b string) (string, error) {
	for _, r := range []string{a, b} {
		if r == "" || strings.HasPrefix(r, "-") {
			return "", fmt.Errorf("gitdiff: invalid ref %q", r)
		}
	}
	top, err := topLevel(repoDir)
	if err != nil {
		return "", err
	}
	out, err := git(top, "merge-base", a, b)
	if err != nil {
		return "", fmt.Errorf("gitdiff: no merge-base for %q and %q: %w", a, b, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// WorktreeFS is an fs.FS over the working tree rooted at the repository top
// level. Symlinks are refused (Open fails) so a pinned file cannot be
// satisfied by a link that points elsewhere.
func WorktreeFS(repoDir string) (fs.FS, error) {
	top, err := topLevel(repoDir)
	if err != nil {
		return nil, err
	}
	return noSymlinkFS{root: top, FS: os.DirFS(top)}, nil
}

type noSymlinkFS struct {
	root string
	fs.FS
}

func (n noSymlinkFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name != "." {
		if fi, err := os.Lstat(filepath.Join(n.root, filepath.FromSlash(name))); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fmt.Errorf("symlinks are not followed")}
		}
	}
	return n.FS.Open(name)
}

// TreeFS is a read-only fs.FS over the files of a tree-ish (a commit, or ""
// for the index), built from `git ls-tree -r` / `git ls-files -s`. The
// directory structure is read eagerly; blob contents are read lazily with
// `git cat-file`. Symlink entries appear as regular files whose content is
// the link target; submodules are omitted.
func TreeFS(repoDir, ref string) (fs.FS, error) {
	top, err := topLevel(repoDir)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(ref, "-") {
		return nil, fmt.Errorf("gitdiff: invalid ref %q", ref)
	}
	var out []byte
	if ref == "" {
		out, err = git(top, "ls-files", "-s", "-z")
	} else {
		out, err = git(top, "ls-tree", "-r", "-z", "--full-tree", ref)
	}
	if err != nil {
		return nil, err
	}
	m := fstest.MapFS{}
	blobs := map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) < 3 {
			return nil, fmt.Errorf("gitdiff: unexpected tree output %q", rec)
		}
		mode, hash := f[0], ""
		if ref == "" { // "<mode> <hash> <stage>"
			hash = f[1]
		} else { // "<mode> <type> <hash>"
			if f[1] != "blob" {
				continue
			}
			hash = f[2]
		}
		if mode == "160000" {
			continue
		}
		m[path] = &fstest.MapFile{Mode: 0o644}
		blobs[path] = hash
	}
	return &treeFS{top: top, m: m, blobs: blobs}, nil
}

type treeFS struct {
	top   string
	m     fstest.MapFS
	blobs map[string]string
}

func (t *treeFS) Open(name string) (fs.File, error) {
	hash, isFile := t.blobs[name]
	if !isFile {
		return t.m.Open(name) // directory or not-exist
	}
	data, err := git(t.top, "cat-file", "blob", hash)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	cp := fstest.MapFS{name: &fstest.MapFile{Data: data, Mode: 0o644}}
	return cp.Open(name)
}

func (t *treeFS) ReadDir(name string) ([]fs.DirEntry, error) { return t.m.ReadDir(name) }
func (t *treeFS) Stat(name string) (fs.FileInfo, error)      { return t.m.Stat(name) }
