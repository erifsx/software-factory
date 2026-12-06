package gitdiff

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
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
// level. Open refuses a path whose final component is a symlink, so a pinned
// file cannot be satisfied by a link; intermediate directory symlinks are
// not checked.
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
// the link target; submodules are omitted. An index with unmerged entries
// (stage != 0) is an error.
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
	t := &treeFS{top: top, blobs: map[string]string{}, dirs: map[string]map[string]bool{".": {}}}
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
			if f[2] != "0" {
				return nil, fmt.Errorf("gitdiff: index has unmerged entry %q (stage %s)", path, f[2])
			}
			hash = f[1]
		} else { // "<mode> <type> <hash>"
			if f[1] != "blob" {
				continue
			}
			hash = f[2]
		}
		if mode == "160000" || !fs.ValidPath(path) {
			continue
		}
		t.blobs[path] = hash
		// Register path in each ancestor directory (isDir=true for dirs).
		for child := path; child != "."; {
			parent := pathDir(child)
			if t.dirs[parent] == nil {
				t.dirs[parent] = map[string]bool{}
			}
			_, seen := t.dirs[parent][pathBase(child)]
			t.dirs[parent][pathBase(child)] = child != path
			if seen {
				break
			}
			child = parent
		}
	}
	return t, nil
}

func pathDir(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return "."
}

func pathBase(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

type treeFS struct {
	top   string
	blobs map[string]string          // file path -> blob hash
	dirs  map[string]map[string]bool // dir path -> child name -> isDir
}

type nodeInfo struct {
	name string
	size int64
	dir  bool
}

func (n nodeInfo) Name() string { return n.name }
func (n nodeInfo) Size() int64  { return n.size }
func (n nodeInfo) Mode() fs.FileMode {
	if n.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
func (n nodeInfo) ModTime() time.Time         { return time.Time{} }
func (n nodeInfo) IsDir() bool                { return n.dir }
func (n nodeInfo) Sys() any                   { return nil }
func (n nodeInfo) Type() fs.FileMode          { return n.Mode().Type() }
func (n nodeInfo) Info() (fs.FileInfo, error) { return n, nil }

type blobFile struct {
	*bytes.Reader
	info nodeInfo
}

func (b blobFile) Stat() (fs.FileInfo, error) { return b.info, nil }
func (b blobFile) Close() error               { return nil }

type dirFile struct {
	info    nodeInfo
	entries []fs.DirEntry
}

func (d *dirFile) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *dirFile) Close() error               { return nil }
func (d *dirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: errors.New("is a directory")}
}
func (d *dirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		out := d.entries
		d.entries = nil
		return out, nil
	}
	if len(d.entries) == 0 {
		return nil, io.EOF
	}
	if n > len(d.entries) {
		n = len(d.entries)
	}
	out := d.entries[:n]
	d.entries = d.entries[n:]
	return out, nil
}

func (t *treeFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if hash, ok := t.blobs[name]; ok {
		data, err := git(t.top, "cat-file", "blob", hash)
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: err}
		}
		return blobFile{bytes.NewReader(data), nodeInfo{name: pathBase(name), size: int64(len(data))}}, nil
	}
	kids, ok := t.dirs[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	names := make([]string, 0, len(kids))
	for k := range kids {
		names = append(names, k)
	}
	sort.Strings(names)
	d := &dirFile{info: nodeInfo{name: pathBase(name), dir: true}}
	for _, k := range names {
		d.entries = append(d.entries, nodeInfo{name: k, dir: kids[k]})
	}
	return d, nil
}
