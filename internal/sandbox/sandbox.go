// Package sandbox runs agent commands either on the host (for development)
// or inside a locked-down Docker container. A sandbox exposes only the task
// worktree and a per-run scratch dir, and never puts secret values on a
// command line.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Spec describes one sandboxed command.
type Spec struct {
	Name     string            // container name (docker only); used for --name and docker kill/rm
	Image    string            // docker only
	Worktree string            // host path → /work
	Scratch  string            // host path → /scratch
	Env      map[string]string // secrets + FACTORY_RUN etc.
	Cmd      []string
	Timeout  time.Duration // zero means no timeout
	// Stdout and Stderr receive the command's output. Callers pass
	// redacting writers. Nil discards the stream.
	Stdout, Stderr io.Writer
}

// Result is the outcome of a finished command. ExitCode is -1 when the
// command was killed.
type Result struct {
	ExitCode int
	Duration time.Duration
	TimedOut bool
}

// Runner runs a Spec. A non-zero exit or a timeout is reported in Result,
// not as an error. Cancelling ctx kills the command and returns ctx.Err().
//
// Isolated reports whether the command runs in an isolated sandbox (a
// container) where permission-bypass flags are safe. Callers fail closed:
// unknown runners must report false.
type Runner interface {
	Run(ctx context.Context, s Spec) (Result, error)
	Isolated() bool
}

// defaultPath is used for the child's PATH when the parent has none.
const defaultPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// waitDelay bounds how long Run waits for output pipes after the process
// exits (a stray background child may hold them open).
const waitDelay = 2 * time.Second

var envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// HostRunner runs the command directly on the host with Dir=Worktree and a
// minimal environment: PATH, HOME=Scratch and Spec.Env. Nothing else from
// the parent environment (SSH_AUTH_SOCK, GH_TOKEN, ...) is inherited.
//
// HostRunner provides NO filesystem isolation: the command can read and
// write anything the user can. It is for development only, and callers must
// require an explicit opt-in before using it. The mount checks only make
// sure Worktree and Scratch are sane directories inside AllowedRoots.
type HostRunner struct {
	AllowedRoots []string // Worktree and Scratch must lie strictly inside one of these
}

// Isolated implements Runner: the host is never isolated.
func (HostRunner) Isolated() bool { return false }

// Run implements Runner.
func (h HostRunner) Run(ctx context.Context, s Spec) (Result, error) {
	if len(s.Cmd) == 0 {
		return Result{ExitCode: -1}, errors.New("sandbox: empty command")
	}
	wt, scr, err := resolveMounts(s, h.AllowedRoots, nil)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	keys, err := envKeys(s.Env)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = defaultPath
	}
	env := []string{"PATH=" + path}
	for _, k := range keys {
		if k == "HOME" {
			continue
		}
		env = append(env, k+"="+s.Env[k])
	}
	env = append(env, "HOME="+scr)

	cmd := exec.Command(s.Cmd[0], s.Cmd[1:]...)
	cmd.Dir = wt
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = s.Stdout, s.Stderr
	return runCmd(ctx, cmd, s.Timeout, killHooks{})
}

// envKeys validates the env keys and returns them sorted.
func envKeys(env map[string]string) ([]string, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		if !envKeyRE.MatchString(k) {
			return nil, fmt.Errorf("sandbox: invalid env key %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

// killHooks run around the process-group kill on timeout or cancel:
// before runs before the SIGKILL, after runs once the process has been
// reaped.
type killHooks struct{ before, after func() }

// runCmd starts cmd in its own process group and waits for it. When the
// timeout expires or ctx is cancelled, it calls hooks.before, kills the
// whole process group, waits, then calls hooks.after. Leftover members of
// the group are killed after the command exits, too.
func runCmd(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, hooks killHooks) (Result, error) {
	runCtx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("sandbox: start %s: %w", filepath.Base(cmd.Path), err)
	}
	pgid := cmd.Process.Pid

	var (
		killed bool
		wg     sync.WaitGroup
	)
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-runCtx.Done():
			killed = true
			if hooks.before != nil {
				hooks.before()
			}
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	wg.Wait()
	// Kill stray members of the group, but only if the group still exists.
	if syscall.Kill(-pgid, 0) == nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}

	res := Result{ExitCode: -1, Duration: time.Since(start)}
	if killed {
		if hooks.after != nil {
			hooks.after()
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.TimedOut = true
		return res, nil
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		res.ExitCode = cmd.ProcessState.ExitCode()
	case errors.As(err, &exitErr):
		res.ExitCode = exitErr.ExitCode()
	default:
		return res, fmt.Errorf("sandbox: wait: %w", err)
	}
	return res, nil
}

// sameWriter reports whether a and b are the same writer, without panicking
// on non-comparable dynamic types.
func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}

// CheckMounts validates Worktree and Scratch. Each must be an absolute path
// without ':' to an existing directory that, after resolving symlinks, lies
// strictly inside one of allowedRoots. Comparisons use os.SameFile while
// walking up the tree, so case variants on a case-insensitive filesystem
// cannot escape. As defence in depth a mount is also rejected if:
//   - it equals or is an ancestor of $HOME, the SSH agent socket or its dir,
//     /var/run, /run, the docker socket's dir, ~/.docker, ~/.ssh, the
//     1Password group container, os.TempDir() or /tmp;
//   - it lies inside ~/.ssh, ~/.docker, the 1Password group container,
//     /var/run, /run, the docker socket's dir or the SSH agent socket's dir;
//   - its given or resolved path contains, case-insensitively, ".ssh",
//     "docker.sock" or the 1Password group container name.
func CheckMounts(s Spec, allowedRoots []string) error {
	_, _, err := resolveMounts(s, allowedRoots, nil)
	return err
}

var bannedMountParts = []string{".ssh", "group containers/2bua8c4s2c.com.1password", "docker.sock"}

const onePasswordGroup = "Library/Group Containers/2BUA8C4S2C.com.1password"

// mountPolicy holds the resolved allowlist and denylist for one check.
type mountPolicy struct {
	roots      []os.FileInfo
	noAncestor [][]os.FileInfo // per sensitive path: the path and all its ancestors
	noDescend  []os.FileInfo
}

// resolveMounts checks both mounts and returns their resolved paths.
// extraDeny paths may be neither equal to, an ancestor of, nor inside a
// mount (used for the env-file TmpRoot).
func resolveMounts(s Spec, allowedRoots, extraDeny []string) (wt, scr string, err error) {
	p := buildPolicy(allowedRoots, extraDeny)
	if len(p.roots) == 0 {
		return "", "", errors.New("sandbox: no existing allowed mount roots configured")
	}
	if wt, err = p.check("worktree", s.Worktree); err != nil {
		return "", "", err
	}
	if scr, err = p.check("scratch", s.Scratch); err != nil {
		return "", "", err
	}
	return wt, scr, nil
}

func buildPolicy(allowedRoots, extraDeny []string) mountPolicy {
	var p mountPolicy
	for _, r := range allowedRoots {
		if fi := statResolved(r); fi != nil && fi.IsDir() {
			p.roots = append(p.roots, fi)
		}
	}
	home, _ := os.UserHomeDir()
	var ancestorOnly, both []string
	if home != "" {
		ancestorOnly = append(ancestorOnly, home)
		both = append(both,
			filepath.Join(home, ".ssh"),
			filepath.Join(home, ".docker"),
			filepath.Join(home, onePasswordGroup),
		)
	}
	ancestorOnly = append(ancestorOnly, os.TempDir(), "/tmp")
	both = append(both, "/var/run", "/run", filepath.Dir(resolvedOr("/var/run/docker.sock")))
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" && filepath.IsAbs(sock) {
		rs := resolvedOr(sock)
		ancestorOnly = append(ancestorOnly, rs)
		both = append(both, filepath.Dir(rs))
	}
	both = append(both, extraDeny...)

	for _, d := range append(ancestorOnly, both...) {
		if chain := ancestry(d); len(chain) > 0 {
			p.noAncestor = append(p.noAncestor, chain)
		}
	}
	for _, d := range both {
		if fi := statResolved(d); fi != nil {
			p.noDescend = append(p.noDescend, fi)
		}
	}
	return p
}

func (p mountPolicy) check(label, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("sandbox: %s mount is empty", label)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("sandbox: %s mount %q is not absolute", label, path)
	}
	if strings.Contains(path, ":") {
		return "", fmt.Errorf("sandbox: %s mount %q contains ':'", label, path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("sandbox: %s mount %q does not exist", label, path)
	}
	resolved = filepath.Clean(resolved)
	if strings.Contains(resolved, ":") {
		return "", fmt.Errorf("sandbox: %s mount %q resolves to a path containing ':'", label, path)
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("sandbox: %s mount %q is not a directory", label, path)
	}
	for _, s := range []string{path, resolved} {
		ls := strings.ToLower(s)
		for _, bad := range bannedMountParts {
			if strings.Contains(ls, bad) {
				return "", fmt.Errorf("sandbox: %s mount %q is a sensitive path", label, path)
			}
		}
	}
	if resolved == "/" {
		return "", fmt.Errorf("sandbox: %s mount %q is the filesystem root", label, path)
	}
	// The mount must not equal or contain a sensitive path.
	for _, chain := range p.noAncestor {
		for _, a := range chain {
			if os.SameFile(a, fi) {
				return "", fmt.Errorf("sandbox: %s mount %q exposes a sensitive path", label, path)
			}
		}
	}
	// Walk up from the mount: it must not be inside a sensitive dir, and a
	// strict ancestor must be an allowed root.
	chain := ancestry(resolved)
	for _, a := range chain {
		for _, d := range p.noDescend {
			if os.SameFile(a, d) {
				return "", fmt.Errorf("sandbox: %s mount %q is inside a sensitive path", label, path)
			}
		}
	}
	for _, a := range chain[1:] {
		for _, r := range p.roots {
			if os.SameFile(a, r) {
				return resolved, nil
			}
		}
	}
	return "", fmt.Errorf("sandbox: %s mount %q is not inside an allowed root", label, path)
}

// ancestry returns FileInfos for the resolved path and each of its
// ancestors up to "/", skipping any that cannot be stat'ed. It returns nil
// if the path itself does not exist.
func ancestry(path string) []os.FileInfo {
	r, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	var out []os.FileInfo
	for cur := filepath.Clean(r); ; cur = filepath.Dir(cur) {
		if fi, err := os.Stat(cur); err == nil {
			out = append(out, fi)
		}
		if cur == filepath.Dir(cur) {
			break
		}
	}
	return out
}

func statResolved(path string) os.FileInfo {
	r, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	fi, err := os.Stat(r)
	if err != nil {
		return nil
	}
	return fi
}

func resolvedOr(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return path
}
