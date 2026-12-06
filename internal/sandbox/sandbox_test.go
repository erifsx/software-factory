package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	secretA = "s3cr3t-token-value-AAAA"
	secretB = "another-very-secret-BBBB"
)

func TestDockerArgsExact(t *testing.T) {
	d := DockerRunner{Docker: "docker", UID: 501, GID: 20}
	s := Spec{
		Image:    "factory-agent:1",
		Worktree: "/wt",
		Scratch:  "/scr",
		Env:      map[string]string{"TOKEN": secretA, "FACTORY_RUN": "1"},
		Cmd:      []string{"claude", "-p", "hello"},
	}
	got := d.Args(s, "/tmp/envdir/env")
	want := []string{
		"run", "--rm", "--init", "--pull=never", "--pids-limit", "4096", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "501:20",
		"--env-file", "/tmp/envdir/env", "-v", "/wt:/work", "-v", "/scr:/scratch", "-w", "/work",
		"-e", "HOME=/scratch", "factory-agent:1", "claude", "-p", "hello",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Args mismatch\n got: %q\nwant: %q", got, want)
	}

	s.Name = "factory-20261206T000000Z-7-abcdef"
	got = d.Args(s, "/tmp/envdir/env")
	want = append([]string{"run", "--rm", "--init", "--name", s.Name}, want[3:]...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Args with name mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestDockerArgsNoSecrets(t *testing.T) {
	d := DockerRunner{Docker: "docker", UID: 501, GID: 20}
	s := Spec{
		Image: "img", Worktree: "/wt", Scratch: "/scr", Name: "factory-x",
		Env: map[string]string{"A": secretA, "B": secretB},
		Cmd: []string{"agent"},
	}
	for _, a := range d.Args(s, "/tmp/e/env") {
		for k, v := range s.Env {
			if strings.Contains(a, v) {
				t.Fatalf("argv element %q contains value of %s", a, k)
			}
		}
	}
}

// mustDir creates dir (and parents) and returns it.
func mustDir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func resolved(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCheckMounts(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	root := t.TempDir()
	wt := mustDir(t, filepath.Join(root, "worktrees", "o-r", "7"))
	scr := mustDir(t, filepath.Join(root, "runs", "x", "scratch"))
	outside := t.TempDir()
	file := filepath.Join(root, "afile")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(root, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	sshDir := filepath.Join(root, "ssh-agent")
	mustDir(t, filepath.Join(sshDir, "sub"))
	if err := os.WriteFile(filepath.Join(sshDir, "agent.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(sshDir, "agent.sock"))
	intoSock := filepath.Join(root, "into-sock")
	if err := os.Symlink(filepath.Join(sshDir, "sub"), intoSock); err != nil {
		t.Fatal(err)
	}
	intoVarRun := filepath.Join(root, "into-var-run")
	if err := os.Symlink("/var/run", intoVarRun); err != nil {
		t.Fatal(err)
	}
	strict := []string{root}
	// everywhere allows any path, so only the denylist can reject.
	everywhere := []string{"/"}

	cases := []struct {
		name     string
		wt, scr  string
		roots    []string
		wantFail bool
	}{
		{"inside allowed root", wt, scr, strict, false},
		{"root via symlinked path", wt, scr, []string{root + "/./"}, false},
		{"no roots", wt, scr, nil, true},
		{"equals allowed root", root, scr, strict, true},
		{"outside allowed roots", outside, scr, strict, true},
		{"symlink escaping root", escape, scr, strict, true},
		{"non-existent", filepath.Join(root, "nope"), scr, strict, true},
		{"file not dir", wt, file, strict, true},
		{"relative", "wt", scr, everywhere, true},
		{"empty worktree", "", scr, everywhere, true},
		{"empty scratch", wt, "", everywhere, true},
		{"colon", wt + ":/etc", scr, everywhere, true},
		{"filesystem root", "/", scr, everywhere, true},
		{"home", home, scr, everywhere, true},
		{"home trailing slash", home + "/", scr, everywhere, true},
		{"home upper case", strings.ToUpper(home), scr, everywhere, true},
		{"parent of home", filepath.Dir(home), scr, everywhere, true},
		{"var run", "/var/run", scr, everywhere, true},
		{"tmp", "/tmp", scr, everywhere, true},
		{"os tempdir", os.TempDir(), scr, everywhere, true},
		{"ssh agent dir", sshDir, scr, everywhere, true},
		{"symlink into ssh agent dir", intoSock, scr, everywhere, true},
		{"symlink to var run", intoVarRun, scr, everywhere, true},
		{"ssh name", mustDir(t, filepath.Join(root, "x", ".SSH", "k")), scr, everywhere, true},
		{"docker sock name", mustDir(t, filepath.Join(root, "Docker.Sock")), scr, everywhere, true},
		{"1password name", mustDir(t, filepath.Join(root, "Group Containers", "2BUA8C4S2C.com.1password")), scr, everywhere, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckMounts(Spec{Worktree: c.wt, Scratch: c.scr}, c.roots)
			if c.wantFail && err == nil {
				t.Fatalf("CheckMounts(%q, %q) = nil, want error", c.wt, c.scr)
			}
			if !c.wantFail && err != nil {
				t.Fatalf("CheckMounts(%q, %q) = %v, want nil", c.wt, c.scr, err)
			}
		})
	}
}

func TestCheckMountsSymlinkToHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	root := t.TempDir()
	link := filepath.Join(root, "h")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckMounts(Spec{Worktree: link, Scratch: mustDir(t, filepath.Join(root, "s"))}, []string{"/"}); err == nil {
		t.Fatal("symlink to $HOME accepted")
	}
}

// fakeDocker installs a fake `docker` script in a fresh PATH dir and returns
// the path to the log it writes. On `run` it records the env-file's state,
// then sleeps $FAKE_SLEEP seconds and exits with $FAKE_EXIT. On `kill` it
// records the container name.
func fakeDocker(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	script := `#!/bin/sh
log="` + log + `"
if [ "$1" = kill ]; then
  echo "kill $2" >> "$log"
  exit 0
fi
if [ "$1" = rm ]; then
  echo "rm $2 $3" >> "$log"
  exit 0
fi
env=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--env-file" ]; then env="$a"; fi
  prev="$a"
done
if [ -f "$env" ]; then
  echo "exists-at-start yes" >> "$log"
  echo "fileperm $(stat -f %Lp "$env" 2>/dev/null || stat -c %a "$env")" >> "$log"
  echo "dirperm $(stat -f %Lp "$(dirname "$env")" 2>/dev/null || stat -c %a "$(dirname "$env")")" >> "$log"
  echo "content $(cat "$env" | tr '\n' ';')" >> "$log"
else
  echo "exists-at-start no" >> "$log"
fi
echo "envfile $env" >> "$log"
echo "argv $*" >> "$log"
[ -n "$FAKE_QUIET" ] || echo started
sleep "${FAKE_SLEEP:-0.3}"
if [ -f "$env" ]; then echo "exists-later yes" >> "$log"; else echo "exists-later no" >> "$log"; fi
exit "${FAKE_EXIT:-0}"
`
	bin = filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func readLog(t *testing.T, log string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read fake docker log: %v", err)
	}
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		k, v, _ := strings.Cut(line, " ")
		m[k] = v
	}
	return m
}

// mountDirs returns an allowed root with a worktree and a scratch dir in it.
func mountDirs(t *testing.T) (roots []string, wt, scr string) {
	t.Helper()
	root := t.TempDir()
	return []string{root}, mustDir(t, filepath.Join(root, "wt")), mustDir(t, filepath.Join(root, "scratch"))
}

func TestDockerEnvFileRemoved(t *testing.T) {
	cases := []struct {
		name      string
		sleep     string
		exit      string
		quiet     bool
		timeout   time.Duration
		wantExit  int
		wantTimed bool
	}{
		{"success", "0.3", "0", false, 5 * time.Second, 0, false},
		{"nonzero", "0.3", "3", false, 5 * time.Second, 3, false},
		// No output: the 2s grace timer must remove the file mid-run.
		{"silent past grace", "2.6", "0", true, 10 * time.Second, 0, false},
		{"timeout", "30", "0", false, 500 * time.Millisecond, -1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin, log := fakeDocker(t)
			t.Setenv("FAKE_SLEEP", c.sleep)
			t.Setenv("FAKE_EXIT", c.exit)
			if c.quiet {
				t.Setenv("FAKE_QUIET", "1")
			}
			tmpRoot := t.TempDir()
			roots, wt, scr := mountDirs(t)
			var out bytes.Buffer
			d := DockerRunner{Docker: bin, UID: 501, GID: 20, TmpRoot: tmpRoot, AllowedRoots: roots}
			res, err := d.Run(context.Background(), Spec{
				Image: "img", Worktree: wt, Scratch: scr, Name: "factory-test-1",
				Env:     map[string]string{"TOKEN": secretA, "FACTORY_RUN": "1"},
				Cmd:     []string{"agent"},
				Timeout: c.timeout,
				Stdout:  &out, Stderr: &out,
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.ExitCode != c.wantExit || res.TimedOut != c.wantTimed {
				t.Fatalf("Result = %+v, want exit %d timedOut %v", res, c.wantExit, c.wantTimed)
			}
			m := readLog(t, log)
			if m["exists-at-start"] != "yes" {
				t.Fatalf("env file missing while docker ran: %v", m)
			}
			if m["fileperm"] != "600" || m["dirperm"] != "700" {
				t.Fatalf("env file perms = %s in dir %s, want 600 in 700", m["fileperm"], m["dirperm"])
			}
			if m["content"] != "FACTORY_RUN=1;TOKEN="+secretA+";" {
				t.Fatalf("env file content = %q", m["content"])
			}
			if strings.Contains(m["argv"], secretA) {
				t.Fatalf("secret on docker argv: %s", m["argv"])
			}
			if !strings.Contains(m["argv"], "-v "+resolved(t, wt)+":/work -v "+resolved(t, scr)+":/scratch") {
				t.Fatalf("docker not given resolved mounts: %s", m["argv"])
			}
			if !c.wantTimed && m["exists-later"] != "no" {
				t.Fatalf("env file still present while container ran: %v", m)
			}
			env := m["envfile"]
			if !strings.HasPrefix(env, tmpRoot) {
				t.Fatalf("env file %s not under TmpRoot %s", env, tmpRoot)
			}
			if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("env file still present after Run: %v", err)
			}
			if _, err := os.Stat(filepath.Dir(env)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("env dir still present after Run: %v", err)
			}
			entries, _ := os.ReadDir(tmpRoot)
			if len(entries) != 0 {
				t.Fatalf("TmpRoot not empty: %v", entries)
			}
			if c.wantTimed && (m["kill"] != "factory-test-1" || m["rm"] != "-f factory-test-1") {
				t.Fatalf("docker kill / rm -f not run on timeout: %v", m)
			}
			if !c.wantTimed && (m["kill"] != "" || m["rm"] != "") {
				t.Fatalf("docker kill / rm run without timeout: %v", m)
			}
		})
	}
}

func TestDockerEnvFileRemovedOnStartFailure(t *testing.T) {
	tmpRoot := t.TempDir()
	roots, wt, scr := mountDirs(t)
	d := DockerRunner{Docker: filepath.Join(t.TempDir(), "no-such-docker"), UID: 1, GID: 1, TmpRoot: tmpRoot, AllowedRoots: roots}
	_, err := d.Run(context.Background(), Spec{
		Image: "img", Worktree: wt, Scratch: scr,
		Env: map[string]string{"TOKEN": secretA}, Cmd: []string{"agent"},
	})
	if err == nil {
		t.Fatal("Run with missing docker succeeded")
	}
	if strings.Contains(err.Error(), secretA) {
		t.Fatalf("error leaks secret: %v", err)
	}
	if entries, _ := os.ReadDir(tmpRoot); len(entries) != 0 {
		t.Fatalf("TmpRoot not empty after start failure: %v", entries)
	}
}

func TestDockerEnvValidation(t *testing.T) {
	bin, _ := fakeDocker(t)
	tmpRoot := t.TempDir()
	roots, wt, scr := mountDirs(t)
	d := DockerRunner{Docker: bin, UID: 1, GID: 1, TmpRoot: tmpRoot, AllowedRoots: roots}
	cases := []struct {
		name    string
		env     map[string]string
		wantKey string
	}{
		{"newline value", map[string]string{"PEM_KEY": "line1-" + secretA + "\nline2"}, "PEM_KEY"},
		{"cr value", map[string]string{"CR_KEY": secretA + "\r"}, "CR_KEY"},
		{"bad key", map[string]string{"BAD-KEY": secretA}, "BAD-KEY"},
		{"key with equals", map[string]string{"A=B": secretA}, "A=B"},
		{"digit key", map[string]string{"1A": secretA}, "1A"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := d.Run(context.Background(), Spec{
				Image: "img", Worktree: wt, Scratch: scr, Env: c.env, Cmd: []string{"agent"},
			})
			if err == nil {
				t.Fatal("Run accepted invalid env")
			}
			if !strings.Contains(err.Error(), c.wantKey) {
				t.Fatalf("error %q does not name key %s", err, c.wantKey)
			}
			if strings.Contains(err.Error(), secretA) || strings.Contains(err.Error(), "line1") {
				t.Fatalf("error leaks value: %v", err)
			}
			if entries, _ := os.ReadDir(tmpRoot); len(entries) != 0 {
				t.Fatalf("TmpRoot not empty: %v", entries)
			}
		})
	}
}

func TestDockerRunRejectsBadMounts(t *testing.T) {
	bin, log := fakeDocker(t)
	roots, wt, scr := mountDirs(t)
	tmpRoot := mustDir(t, filepath.Join(roots[0], "envtmp"))
	cases := map[string]DockerRunner{
		"no allowed roots":     {Docker: bin, UID: 1, GID: 1, TmpRoot: t.TempDir()},
		"mount equals TmpRoot": {Docker: bin, UID: 1, GID: 1, TmpRoot: wt, AllowedRoots: roots},
		"mount holds TmpRoot":  {Docker: bin, UID: 1, GID: 1, TmpRoot: mustDir(t, filepath.Join(scr, "t")), AllowedRoots: roots},
		"TmpRoot holds mount":  {Docker: bin, UID: 1, GID: 1, TmpRoot: tmpRoot, AllowedRoots: roots},
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			s := Spec{Image: "img", Worktree: wt, Scratch: scr, Cmd: []string{"x"}}
			if name == "TmpRoot holds mount" {
				s.Scratch = mustDir(t, filepath.Join(tmpRoot, "s"))
			}
			if _, err := d.Run(context.Background(), s); err == nil {
				t.Fatal("Run accepted a bad mount")
			}
			if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("docker was invoked despite bad mount")
			}
		})
	}
}

func TestDockerNameValidation(t *testing.T) {
	bin, log := fakeDocker(t)
	roots, wt, scr := mountDirs(t)
	d := DockerRunner{Docker: bin, UID: 1, GID: 1, TmpRoot: t.TempDir(), AllowedRoots: roots}
	for _, name := range []string{"-rm", "--privileged", "a b", "x;y", ".hidden", "_x", "a/b"} {
		_, err := d.Run(context.Background(), Spec{Name: name, Image: "img", Worktree: wt, Scratch: scr, Cmd: []string{"x"}})
		if err == nil {
			t.Fatalf("name %q accepted", name)
		}
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("docker was invoked despite invalid name")
	}
	if _, err := d.Run(context.Background(), Spec{Name: "factory-20261206T000000Z-7-a1b2c3", Image: "img", Worktree: wt, Scratch: scr, Cmd: []string{"x"}}); err != nil {
		t.Fatalf("valid name rejected: %v", err)
	}
}

func TestHostRunnerEnvMinimal(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("GH_TOKEN", "gh-parent-token")
	roots, wt, scr := mountDirs(t)
	var out bytes.Buffer
	res, err := HostRunner{AllowedRoots: roots}.Run(context.Background(), Spec{
		Worktree: wt, Scratch: scr,
		Env:    map[string]string{"FACTORY_RUN": "1"},
		Cmd:    []string{"sh", "-c", "env; echo PWD_IS=$(pwd -P)"},
		Stdout: &out, Stderr: &out,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Run = %+v, %v; out=%s", res, err, out.String())
	}
	got := out.String()
	for _, want := range []string{"FACTORY_RUN=1\n", "HOME=" + resolved(t, scr) + "\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("child env missing %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"SSH_AUTH_SOCK", "GH_TOKEN", "gh-parent-token"} {
		if strings.Contains(got, bad) {
			t.Fatalf("child env contains %s:\n%s", bad, got)
		}
	}
	realWT, _ := filepath.EvalSymlinks(wt)
	if !strings.Contains(got, "PWD_IS="+realWT+"\n") {
		t.Fatalf("child dir is not worktree %s:\n%s", realWT, got)
	}
}

func TestHostRunnerExitCode(t *testing.T) {
	roots, wt, scr := mountDirs(t)
	res, err := HostRunner{AllowedRoots: roots}.Run(context.Background(), Spec{
		Worktree: wt, Scratch: scr, Cmd: []string{"sh", "-c", "exit 7"},
	})
	if err != nil || res.ExitCode != 7 || res.TimedOut {
		t.Fatalf("Run = %+v, %v; want exit 7", res, err)
	}
}

func TestTimeoutKills(t *testing.T) {
	roots, wt, scr := mountDirs(t)
	pidFile := filepath.Join(scr, "pid")
	start := time.Now()
	res, err := HostRunner{AllowedRoots: roots}.Run(context.Background(), Spec{
		Worktree: wt, Scratch: scr,
		// The shell forks a child sleep, so the whole process group must die.
		Cmd:     []string{"sh", "-c", "echo $$ > " + pidFile + "; sleep 30; echo done"},
		Timeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("TimedOut = false: %+v", res)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("Run took %v after a 200ms timeout", el)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		// The shell leads its own process group; signal 0 probes the group.
		if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process group %d still alive after timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHostRunnerCancel(t *testing.T) {
	roots, wt, scr := mountDirs(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	res, err := HostRunner{AllowedRoots: roots}.Run(ctx, Spec{Worktree: wt, Scratch: scr, Cmd: []string{"sleep", "30"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled (res %+v)", err, res)
	}
	if res.TimedOut {
		t.Fatal("cancel reported as timeout")
	}
}

func TestDockerCancelKillsContainer(t *testing.T) {
	bin, log := fakeDocker(t)
	t.Setenv("FAKE_SLEEP", "30")
	roots, wt, scr := mountDirs(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	d := DockerRunner{Docker: bin, UID: 1, GID: 1, TmpRoot: t.TempDir(), AllowedRoots: roots}
	_, err := d.Run(ctx, Spec{Image: "img", Worktree: wt, Scratch: scr, Cmd: []string{"agent"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	m := readLog(t, log)
	if !strings.HasPrefix(m["kill"], "factory-") {
		t.Fatalf("docker kill not run with a generated name: %v", m)
	}
	if m["rm"] != "-f "+m["kill"] {
		t.Fatalf("docker rm -f not run after cancel: %v", m)
	}
	if !strings.Contains(m["argv"], "--name "+m["kill"]) {
		t.Fatalf("killed name %q not the one passed to run: %s", m["kill"], m["argv"])
	}
}

func TestHostRunnerRequiresAllowedRoots(t *testing.T) {
	_, wt, scr := mountDirs(t)
	if _, err := (HostRunner{}).Run(context.Background(), Spec{Worktree: wt, Scratch: scr, Cmd: []string{"true"}}); err == nil {
		t.Fatal("HostRunner without AllowedRoots ran")
	}
}

func TestRunnerIsolated(t *testing.T) {
	var d, h Runner = DockerRunner{}, HostRunner{}
	if !d.Isolated() {
		t.Fatal("DockerRunner must report Isolated() == true")
	}
	if h.Isolated() {
		t.Fatal("HostRunner must report Isolated() == false")
	}
}
