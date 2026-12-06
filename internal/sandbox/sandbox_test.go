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
		"run", "--rm", "--init", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "501:20",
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

func TestCheckMounts(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	ok1 := filepath.Join(t.TempDir(), "wt")
	ok2 := filepath.Join(t.TempDir(), "scratch")
	for _, d := range []string{ok1, ok2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name     string
		wt, scr  string
		wantFail bool
	}{
		{"tempdirs ok", ok1, ok2, false},
		{"home worktree", home, ok2, true},
		{"home scratch", ok1, home, true},
		{"home trailing slash", home + "/", ok2, true},
		{"parent of home", filepath.Dir(home), ok2, true},
		{"root", "/", ok2, true},
		{"ssh", filepath.Join(home, ".ssh", "x"), ok2, true},
		{"docker sock", "/var/run/docker.sock", ok2, true},
		{"docker sock dir", filepath.Join(ok1, "docker.sock"), ok2, true},
		{"1password", filepath.Join(home, "Library", "Group Containers", "2BUA8C4S2C.com.1password", "t"), ok2, true},
		{"relative", "wt", ok2, true},
		{"empty worktree", "", ok2, true},
		{"empty scratch", ok1, "", true},
		{"colon", ok1 + ":/etc", ok2, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckMounts(Spec{Worktree: c.wt, Scratch: c.scr})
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
	link := filepath.Join(t.TempDir(), "h")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckMounts(Spec{Worktree: link, Scratch: t.TempDir()}); err == nil {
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
echo started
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

func mountDirs(t *testing.T) (wt, scr string) {
	t.Helper()
	return t.TempDir(), t.TempDir()
}

func TestDockerEnvFileRemoved(t *testing.T) {
	cases := []struct {
		name      string
		sleep     string
		exit      string
		timeout   time.Duration
		wantExit  int
		wantTimed bool
	}{
		{"success", "0.3", "0", 5 * time.Second, 0, false},
		{"nonzero", "0.3", "3", 5 * time.Second, 3, false},
		{"timeout", "30", "0", 500 * time.Millisecond, -1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin, log := fakeDocker(t)
			t.Setenv("FAKE_SLEEP", c.sleep)
			t.Setenv("FAKE_EXIT", c.exit)
			tmpRoot := t.TempDir()
			wt, scr := mountDirs(t)
			var out bytes.Buffer
			d := DockerRunner{Docker: bin, UID: 501, GID: 20, TmpRoot: tmpRoot}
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
			if c.wantTimed && m["kill"] != "factory-test-1" {
				t.Fatalf("docker kill not run on timeout: %v", m)
			}
		})
	}
}

func TestDockerEnvFileRemovedOnStartFailure(t *testing.T) {
	tmpRoot := t.TempDir()
	wt, scr := mountDirs(t)
	d := DockerRunner{Docker: filepath.Join(t.TempDir(), "no-such-docker"), UID: 1, GID: 1, TmpRoot: tmpRoot}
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
	wt, scr := mountDirs(t)
	d := DockerRunner{Docker: bin, UID: 1, GID: 1, TmpRoot: tmpRoot}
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
	home, _ := os.UserHomeDir()
	d := DockerRunner{Docker: bin, UID: 1, GID: 1, TmpRoot: t.TempDir()}
	_, err := d.Run(context.Background(), Spec{Image: "img", Worktree: home, Scratch: t.TempDir(), Cmd: []string{"x"}})
	if err == nil {
		t.Fatal("Run accepted $HOME as worktree")
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("docker was invoked despite bad mount")
	}
}

func TestHostRunnerEnvMinimal(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("GH_TOKEN", "gh-parent-token")
	wt, scr := mountDirs(t)
	var out bytes.Buffer
	res, err := HostRunner{}.Run(context.Background(), Spec{
		Worktree: wt, Scratch: scr,
		Env:    map[string]string{"FACTORY_RUN": "1"},
		Cmd:    []string{"sh", "-c", "env; echo PWD_IS=$(pwd -P)"},
		Stdout: &out, Stderr: &out,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Run = %+v, %v; out=%s", res, err, out.String())
	}
	got := out.String()
	for _, want := range []string{"FACTORY_RUN=1\n", "HOME=" + scr + "\n"} {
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
	wt, scr := mountDirs(t)
	res, err := HostRunner{}.Run(context.Background(), Spec{
		Worktree: wt, Scratch: scr, Cmd: []string{"sh", "-c", "exit 7"},
	})
	if err != nil || res.ExitCode != 7 || res.TimedOut {
		t.Fatalf("Run = %+v, %v; want exit 7", res, err)
	}
}

func TestTimeoutKills(t *testing.T) {
	wt, scr := mountDirs(t)
	pidFile := filepath.Join(scr, "pid")
	start := time.Now()
	res, err := HostRunner{}.Run(context.Background(), Spec{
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
	wt, scr := mountDirs(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	res, err := HostRunner{}.Run(ctx, Spec{Worktree: wt, Scratch: scr, Cmd: []string{"sleep", "30"}})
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
	wt, scr := mountDirs(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	d := DockerRunner{Docker: bin, UID: 1, GID: 1, TmpRoot: t.TempDir()}
	_, err := d.Run(ctx, Spec{Image: "img", Worktree: wt, Scratch: scr, Cmd: []string{"agent"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	m := readLog(t, log)
	if !strings.HasPrefix(m["kill"], "factory-") {
		t.Fatalf("docker kill not run with a generated name: %v", m)
	}
	if !strings.Contains(m["argv"], "--name "+m["kill"]) {
		t.Fatalf("killed name %q not the one passed to run: %s", m["kill"], m["argv"])
	}
}
