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
	Name     string            // container name (docker only); used for --name and docker kill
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
type Runner interface {
	Run(ctx context.Context, s Spec) (Result, error)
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
type HostRunner struct{}

// Run implements Runner.
func (HostRunner) Run(ctx context.Context, s Spec) (Result, error) {
	if len(s.Cmd) == 0 {
		return Result{ExitCode: -1}, errors.New("sandbox: empty command")
	}
	if err := CheckMounts(s); err != nil {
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
	env = append(env, "HOME="+s.Scratch)

	cmd := exec.Command(s.Cmd[0], s.Cmd[1:]...)
	cmd.Dir = s.Worktree
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = s.Stdout, s.Stderr
	return runCmd(ctx, cmd, s.Timeout, nil)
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

// runCmd starts cmd in its own process group and waits for it. When the
// timeout expires or ctx is cancelled, it calls stop (if any) and then kills
// the whole process group. Leftover members of the group are killed after
// the command exits, too.
func runCmd(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, stop func()) (Result, error) {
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
			if stop != nil {
				stop()
			}
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	wg.Wait()
	_ = syscall.Kill(-pgid, syscall.SIGKILL)

	res := Result{ExitCode: -1, Duration: time.Since(start)}
	if killed {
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

// CheckMounts rejects a Worktree or Scratch that is empty, relative, contains
// ':' (docker -v syntax), is "/" or $HOME or an ancestor of $HOME, or whose
// path contains ".ssh", the 1Password group container or "docker.sock".
// Symlinks are resolved where the path exists, so a link to $HOME is caught.
func CheckMounts(s Spec) error {
	homes := []string{}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		homes = append(homes, filepath.Clean(h))
		if r, err := filepath.EvalSymlinks(h); err == nil {
			homes = append(homes, filepath.Clean(r))
		}
	}
	for _, m := range []struct{ label, path string }{{"worktree", s.Worktree}, {"scratch", s.Scratch}} {
		if err := checkMount(m.label, m.path, homes); err != nil {
			return err
		}
	}
	return nil
}

var bannedMountParts = []string{".ssh", "Group Containers/2BUA8C4S2C.com.1password", "docker.sock"}

func checkMount(label, p string, homes []string) error {
	if p == "" {
		return fmt.Errorf("sandbox: %s mount is empty", label)
	}
	if !filepath.IsAbs(p) {
		return fmt.Errorf("sandbox: %s mount %q is not absolute", label, p)
	}
	if strings.Contains(p, ":") {
		return fmt.Errorf("sandbox: %s mount %q contains ':'", label, p)
	}
	cands := []string{filepath.Clean(p)}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		cands = append(cands, filepath.Clean(r))
	}
	for _, c := range cands {
		if c == "/" {
			return fmt.Errorf("sandbox: %s mount %q is the filesystem root", label, p)
		}
		for _, h := range homes {
			if c == h || strings.HasPrefix(h, c+"/") {
				return fmt.Errorf("sandbox: %s mount %q exposes $HOME", label, p)
			}
		}
		for _, bad := range bannedMountParts {
			if strings.Contains(c, bad) {
				return fmt.Errorf("sandbox: %s mount %q contains %q", label, p, bad)
			}
		}
	}
	return nil
}
