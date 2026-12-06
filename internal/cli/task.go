package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/erifsx/software-factory/internal/agent"
	"github.com/erifsx/software-factory/internal/creds"
	"github.com/erifsx/software-factory/internal/redact"
	"github.com/erifsx/software-factory/internal/sandbox"
	"github.com/erifsx/software-factory/internal/task"
)

const exitBlocked = 2

// Seams replaced by tests.
var (
	taskRun     = task.Run
	ensureImage = sandbox.EnsureImage
)

const hostSandboxWarning = "warning: --sandbox host gives the agent no filesystem isolation"

func newTaskCmd() *cobra.Command {
	var agentName, sandboxKind, repoFlag, repoDir string
	c := &cobra.Command{
		Use:   "task <issue> [--agent claude|codex|opencode|bob] [--sandbox container|host] [--repo owner/name] [--repo-dir dir]",
		Short: "Run one GitHub issue through a coding agent and open a draft pull request",
		Long: "Plan and implement an issue in a sandboxed worktree, verify it, push the branch\n" +
			"from this machine and open a draft pull request. The agent never sees GitHub\n" +
			"credentials. --sandbox defaults to container. --sandbox host is for development\n" +
			"only: it has no filesystem isolation, the agent runs with your environment's\n" +
			"access, and its tools are limited (claude: edits, git and make only).\n" +
			"Exit code 0 when a PR is created, 2 when the agent is blocked, 3 on refusal or error.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageErr(cmd, errors.New("want exactly one argument: the issue number"))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.Atoi(args[0])
			if err != nil || n <= 0 {
				return usageErr(cmd, fmt.Errorf("invalid issue number %q", args[0]))
			}
			if agentName != "" && !contains(agent.Names, agentName) {
				return usageErr(cmd, fmt.Errorf("unknown agent %q (want one of %s)", agentName, strings.Join(agent.Names, ", ")))
			}
			if agentName == "bob" {
				return usageErr(cmd, errors.New(task.BobUnavailable))
			}
			if sandboxKind != "container" && sandboxKind != "host" {
				return usageErr(cmd, fmt.Errorf("unknown sandbox %q (want container or host)", sandboxKind))
			}
			dir := repoDir
			if dir == "" {
				dir = "."
			}
			if dir, err = filepath.Abs(dir); err != nil {
				return usageErr(cmd, err)
			}
			tg, err := resolveTarget(cmd, repoFlag, dir)
			if err != nil {
				return usageErr(cmd, err)
			}
			if err := originMatches(dir, tg); err != nil {
				return usageErr(cmd, err)
			}
			state, err := stateDir()
			if err != nil {
				return usageErr(cmd, err)
			}
			gh, err := newGitHubClient(tg.host)
			if err != nil {
				return usageErr(cmd, err)
			}

			root := filepath.Join(state, "factory")
			var runner sandbox.Runner
			if sandboxKind == "host" {
				fmt.Fprintln(cmd.ErrOrStderr(), hostSandboxWarning)
				runner = sandbox.HostRunner{AllowedRoots: []string{root}}
			} else {
				if err := ensureImage(cmd.Context(), "docker", false); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: docker is not reachable or the %s image is not available: %v\n"+
						"  fix: start Rancher Desktop, then run `factory doctor --build-images`\n", cmd.CommandPath(), sandbox.ImageTag, err)
					return &ExitError{Code: exitConfig, Msg: "docker unavailable"}
				}
				runner = sandbox.NewDockerRunner(root)
			}

			red := redact.New()
			out, err := taskRun(cmd.Context(), task.Options{
				Repo:     tg.repo,
				RepoDir:  dir,
				Issue:    n,
				Agent:    agentName,
				Sandbox:  sandboxKind,
				StateDir: state,
			}, task.Deps{
				GH:     gh,
				Runner: runner,
				Creds:  creds.NewResolver(red),
				Red:    red,
				Push:   hostPush,
			})
			stderr := cmd.ErrOrStderr()
			for _, w := range out.Warnings {
				fmt.Fprintf(stderr, "warning: %s\n", task.StripControl(w))
			}
			stdout := cmd.OutOrStdout()
			if err != nil {
				if out.RunID != "" {
					fmt.Fprintf(stdout, "run: %s\n", out.RunID)
				}
				if out.Worktree != "" {
					fmt.Fprintf(stdout, "worktree: %s\n", out.Worktree)
				}
				msg := task.StripControl(err.Error())
				fmt.Fprintf(stderr, "%s: %s\n", cmd.CommandPath(), msg)
				return &ExitError{Code: exitConfig, Msg: msg}
			}
			fmt.Fprintf(stdout, "run: %s\nworktree: %s\n", out.RunID, out.Worktree)
			if out.Blocked != "" {
				fmt.Fprintf(stdout, "blocked: %s\n", task.StripControl(out.Blocked))
				return &ExitError{Code: exitBlocked, Msg: "blocked"}
			}
			fmt.Fprintf(stdout, "pr: https://%s/%s/pull/%d\n", tg.host.Web, tg.repo, out.PR)
			return nil
		},
	}
	c.Flags().StringVar(&agentName, "agent", "", "agent to use: "+strings.Join(agent.Names, ", ")+" (default: agents.implementer.default)")
	c.Flags().StringVar(&sandboxKind, "sandbox", "container", "sandbox: container, or host (development only: no filesystem isolation, limited tools)")
	c.Flags().StringVar(&repoFlag, "repo", "", "repository owner/name (default: $GITHUB_REPOSITORY or the origin remote of --repo-dir)")
	c.Flags().StringVar(&repoDir, "repo-dir", "", "local clone of the repository (default: current directory)")
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	return c
}

// originMatches refuses a repo dir whose origin is not the target
// repository: the branch is built from, and pushed to, that origin, while
// the issue, writer gate and PR use the target.
func originMatches(dir string, tg target) error {
	remote := originURL(dir)
	if remote == "" {
		return fmt.Errorf("repo dir %s has no origin remote; it must be a clone of %s/%s", dir, tg.host.Web, tg.repo)
	}
	host, repo, err := parseRemote(remote)
	if err != nil {
		return fmt.Errorf("repo dir %s: cannot parse its origin: %w", dir, err)
	}
	name := func(h string) string { n, _, _ := strings.Cut(h, ":"); return n }
	if !strings.EqualFold(name(host), name(tg.host.Web)) || !strings.EqualFold(repo, tg.repo) {
		return fmt.Errorf("repo dir %s: its origin is %s/%s but the target is %s/%s; use a clone of the target, or pass the matching --repo/--host",
			dir, host, repo, tg.host.Web, tg.repo)
	}
	return nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// stateDir is $XDG_STATE_HOME, else ~/.local/state.
func stateDir() (string, error) {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		if !filepath.IsAbs(d) {
			return "", fmt.Errorf("$XDG_STATE_HOME %q is not absolute", d)
		}
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state"), nil
}

// hostPush pushes branch from repoDir (never from the agent's clone) with the
// user's GitHub credentials. https origins authenticate through gh. It never
// prompts: a push that needs input fails instead of hanging.
func hostPush(ctx context.Context, repoDir, branch string) error {
	cmd := exec.CommandContext(ctx, "git", pushArgs(originURL(repoDir), repoDir, branch)...)
	cmd.Env = pushEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git push %s: %w: %s", branch, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// pushArgs is the git argv for the factory push.
//
// Repo hooks are skipped (core.hooksPath=/dev/null): the branch holds
// agent-written commits that factory already frame-checked and secret-scanned
// before this push, and CI is the binding gate. A repo pre-push hook would
// run on the host, outside the sandbox, with the user's credentials.
func pushArgs(origin, repoDir, branch string) []string {
	args := []string{"-C", repoDir, "-c", "core.hooksPath=/dev/null"}
	if strings.HasPrefix(origin, "https://") {
		args = append(args, "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential")
	}
	return append(args, "push", "-u", "origin", branch)
}

// pushEnv is env with GIT_TERMINAL_PROMPT=0, so git never asks for input.
func pushEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT=") {
			out = append(out, kv)
		}
	}
	return append(out, "GIT_TERMINAL_PROMPT=0")
}
