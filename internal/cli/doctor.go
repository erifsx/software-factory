package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/erifsx/software-factory/internal/config"
	"github.com/erifsx/software-factory/internal/doctor"
	"github.com/erifsx/software-factory/internal/sandbox"
	"github.com/erifsx/software-factory/internal/userconfig"
)

func newDoctorCmd() *cobra.Command {
	var repoFlag, repoDir string
	var buildImages bool
	c := &cobra.Command{
		Use:   "doctor [--repo owner/name] [--repo-dir dir] [--build-images]",
		Short: "Check this machine and repo are ready, and print the fix for each problem",
		Long: "Check tools, 1Password, signers, config, frame and enforcement mode.\n" +
			"It prints the exact fix for each problem and never installs anything.\n" +
			"Exit code 1 if any check fails, otherwise 0.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr(cmd, fmt.Errorf("unexpected arguments: %v", args))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if buildImages {
				fmt.Fprintf(cmd.ErrOrStderr(), "building %s (this can take a few minutes)\n", sandbox.ImageTag)
				if err := sandbox.EnsureImage(cmd.Context(), "docker", true); err != nil {
					return &ExitError{Code: 1, Msg: err.Error()}
				}
			}
			dir := repoDir
			if dir == "" {
				dir = "."
			}
			env := doctor.Env{
				LookPath: exec.LookPath,
				Run: func(name string, args ...string) (string, error) {
					out, err := exec.Command(name, args...).CombinedOutput()
					return string(out), err
				},
				Stat:   os.Stat,
				Getenv: os.Getenv,
			}
			env.User, env.UserErr = userconfig.Load()
			if root, err := git(dir, "rev-parse", "--show-toplevel"); err == nil {
				env.Root = root
			}
			var cfg *config.Config
			if env.Root == "" {
				env.ConfigErr = errors.New("not in a git repo")
			} else if cfg, env.ConfigErr = config.Load(env.Root); env.ConfigErr != nil {
				cfg = nil
			}
			origin := lazyOrigin(dir)
			if env.Host, env.HostErr = resolveHost(cmd, origin); env.HostErr == nil {
				if repo, err := resolveRepo(repoFlag, origin); err == nil {
					env.Repo = repo
					if gh, err := newGitHubClient(env.Host); err == nil {
						env.GH = gh
					}
				}
			}
			rs := doctor.Run(env, cfg)
			doctor.Print(cmd.OutOrStdout(), rs)
			if doctor.Failed(rs) {
				return &ExitError{Code: 1, Msg: "some checks failed"}
			}
			return nil
		},
	}
	c.Flags().StringVar(&repoFlag, "repo", "", "repository owner/name (default: $GITHUB_REPOSITORY or the origin remote of --repo-dir)")
	c.Flags().StringVar(&repoDir, "repo-dir", "", "repository directory (default: current directory)")
	c.Flags().BoolVar(&buildImages, "build-images", false, "build the "+sandbox.ImageTag+" agent image before checking")
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	return c
}
