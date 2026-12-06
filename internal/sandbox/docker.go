package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// envFileGrace is how long Run keeps the env file after starting docker if
// the container has produced no output yet. The docker CLI reads the file
// while parsing flags, before it creates the container.
const envFileGrace = 2 * time.Second

// killTimeout bounds each `docker kill` / `docker rm -f` issued on timeout or cancel.
const killTimeout = 10 * time.Second

// DockerRunner runs the command in a container with exactly two mounts,
// all capabilities dropped, no-new-privileges and the given UID:GID. Env
// values are passed through a 0600 env file in a 0700 temp dir, never on the
// command line.
type DockerRunner struct {
	Docker       string // docker binary; "docker" when empty
	UID, GID     int
	TmpRoot      string   // parent of the env-file dir; os.TempDir() when empty
	AllowedRoots []string // Worktree and Scratch must lie strictly inside one of these
}

// NewDockerRunner returns a DockerRunner for the current user whose mounts
// must lie inside allowedRoots (normally the factory state dir).
func NewDockerRunner(allowedRoots ...string) DockerRunner {
	return DockerRunner{Docker: "docker", UID: os.Getuid(), GID: os.Getgid(), AllowedRoots: allowedRoots}
}

var containerNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Args returns the full `docker run ...` argv (without the binary). It is
// pure and contains no Env values.
func (d DockerRunner) Args(s Spec, envFile string) []string {
	a := []string{"run", "--rm", "--init"}
	if s.Name != "" {
		a = append(a, "--name", s.Name)
	}
	a = append(a,
		"--pull=never", // the image is built locally by EnsureImage, never pulled
		"--pids-limit", "4096",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--user", strconv.Itoa(d.UID)+":"+strconv.Itoa(d.GID),
		"--env-file", envFile,
		"-v", s.Worktree+":/work",
		"-v", s.Scratch+":/scratch",
		"-w", "/work",
		"-e", "HOME=/scratch",
		s.Image,
	)
	return append(a, s.Cmd...)
}

// Isolated implements Runner: the container is the sandbox.
func (DockerRunner) Isolated() bool { return true }

// Run implements Runner. The env file is deleted once the container writes
// its first byte or after a short grace period, and always before Run
// returns. On timeout or cancel the container is killed with `docker kill`,
// the docker client's process group is killed, and the container is then
// removed with `docker rm -f`.
//
// Mounts are checked with CheckMounts against AllowedRoots (TmpRoot is also
// denied), and the resolved paths are what docker receives.
//
// Failures of the docker client itself (daemon down, image missing, invalid
// option, command not found or not executable in the container) are not
// returned as an error: `docker run` reports them as exit codes 125, 126
// and 127 in Result.ExitCode, indistinguishable from the agent exiting with
// those codes.
func (d DockerRunner) Run(ctx context.Context, s Spec) (Result, error) {
	fail := Result{ExitCode: -1}
	if s.Image == "" || strings.HasPrefix(s.Image, "-") {
		return fail, fmt.Errorf("sandbox: invalid image %q", s.Image)
	}
	if len(s.Cmd) == 0 {
		return fail, errors.New("sandbox: empty command")
	}
	var deny []string
	if d.TmpRoot != "" {
		deny = append(deny, d.TmpRoot)
	}
	wt, scr, err := resolveMounts(s, d.AllowedRoots, deny)
	if err != nil {
		return fail, err
	}
	s.Worktree, s.Scratch = wt, scr
	if s.Name != "" && !containerNameRE.MatchString(s.Name) {
		return fail, fmt.Errorf("sandbox: invalid container name %q", s.Name)
	}
	content, err := envFileContent(s.Env)
	if err != nil {
		return fail, err
	}
	if s.Name == "" {
		s.Name, err = containerName()
		if err != nil {
			return fail, err
		}
	}

	dir, err := os.MkdirTemp(d.TmpRoot, "factory-env-")
	if err != nil {
		return fail, fmt.Errorf("sandbox: env dir: %w", err)
	}
	var once sync.Once
	cleanup := func() { once.Do(func() { _ = os.RemoveAll(dir) }) }
	defer cleanup()
	if err := os.Chmod(dir, 0o700); err != nil {
		return fail, fmt.Errorf("sandbox: env dir: %w", err)
	}
	envFile := filepath.Join(dir, "env")
	if err := writeEnvFile(envFile, content); err != nil {
		return fail, err
	}

	bin := d.Docker
	if bin == "" {
		bin = "docker"
	}
	cmd := exec.Command(bin, d.Args(s, envFile)...)
	cmd.Stdout = &firstByte{w: orDiscard(s.Stdout), fire: cleanup}
	if sameWriter(s.Stdout, s.Stderr) {
		cmd.Stderr = cmd.Stdout
	} else {
		cmd.Stderr = &firstByte{w: orDiscard(s.Stderr), fire: cleanup}
	}

	timer := time.AfterFunc(envFileGrace, cleanup)
	defer timer.Stop()
	docker := func(args ...string) func() {
		return func() {
			kctx, cancel := context.WithTimeout(context.Background(), killTimeout)
			defer cancel()
			_ = exec.CommandContext(kctx, bin, args...).Run()
		}
	}
	return runCmd(ctx, cmd, s.Timeout, killHooks{
		before: docker("kill", s.Name),
		after:  docker("rm", "-f", s.Name),
	})
}

// envFileContent renders env as sorted KEY=VALUE lines. Values containing a
// newline or carriage return cannot be carried by a docker env file and are
// rejected; the error names the key only.
func envFileContent(env map[string]string) ([]byte, error) {
	keys, err := envKeys(env)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, k := range keys {
		v := env[k]
		if strings.ContainsAny(v, "\n\r\x00") {
			return nil, fmt.Errorf("sandbox: env %s: value contains a newline or NUL, which a docker env file cannot carry", k)
		}
		b.WriteString(k + "=" + v + "\n")
	}
	return []byte(b.String()), nil
}

func writeEnvFile(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("sandbox: env file: %w", err)
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return errors.New("sandbox: env file: write failed")
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("sandbox: env file: %w", err)
	}
	return nil
}

func containerName() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("sandbox: container name: %w", err)
	}
	return "factory-" + hex.EncodeToString(b), nil
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// firstByte calls fire before forwarding the first non-empty write.
type firstByte struct {
	w    io.Writer
	fire func()
	once sync.Once
}

func (f *firstByte) Write(p []byte) (int, error) {
	if len(p) > 0 {
		f.once.Do(f.fire)
	}
	return f.w.Write(p)
}
