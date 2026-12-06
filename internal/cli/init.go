package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/erifsx/software-factory/internal/kit"
	"github.com/erifsx/software-factory/internal/ratify"
)

// git runs git in dir and returns its trimmed stdout.
func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func newInitCmd() *cobra.Command {
	var profile, owner, repoDir, comment string
	var force, bootstrap bool
	var signers []string
	c := &cobra.Command{
		Use:   "init --owner <login> [--profile ts-web] [--force] [--bootstrap [--signer 1password|mac|op[:op://<vault>/<item>]|file:<pubkey> ...]]",
		Short: "Write the factory repo kit and frame",
		Long: "Write the factory repo kit: AGENTS.md, the CODEOWNERS frame, rule files, workflows and hooks.\n" +
			"Existing files are skipped unless --force; the CODEOWNERS frame block is always merged.\n" +
			"A repo without .factory/allowed_signers needs --bootstrap: it enrolls your signing keys and\n" +
			"creates a local bootstrap commit for you to push. Re-running is idempotent.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr(cmd, fmt.Errorf("unexpected arguments: %v", args))
			}
			if !ratify.ValidPrincipal(owner) {
				return usageErr(cmd, fmt.Errorf("--owner must be a GitHub login, got %q", owner))
			}
			dir := repoDir
			if dir == "" {
				dir = "."
			}
			root, err := git(dir, "rev-parse", "--show-toplevel")
			if err != nil {
				return usageErr(cmd, errors.New("not in a git repository (use --repo-dir)"))
			}
			// Bootstrapped means allowed_signers is committed, not merely on disk:
			// a failed bootstrap must stay retryable.
			bootstrapped := inHead(root, allowedSignersPath)
			switch {
			case !bootstrapped && !bootstrap:
				return usageErr(cmd, fmt.Errorf("%s is not committed: run with --bootstrap to enroll your signing keys and create the bootstrap commit", allowedSignersPath))
			case bootstrapped && bootstrap:
				return usageErr(cmd, fmt.Errorf("already bootstrapped: %s is committed; enroll more keys with `factory keys add`", allowedSignersPath))
			}

			res, err := kit.Apply(root, kit.Options{Profile: profile, Owner: owner, Force: force})
			if err != nil {
				return fail(cmd, err)
			}
			out := cmd.OutOrStdout()
			for _, p := range res.Created {
				fmt.Fprintf(out, "created %s\n", p)
			}
			for _, p := range res.Updated {
				fmt.Fprintf(out, "updated %s\n", p)
			}
			for _, p := range res.Skipped {
				fmt.Fprintf(out, "skipped %s\n", p)
			}
			if hp, _ := git(root, "config", "--get", "core.hooksPath"); hp != ".githooks" {
				if _, err := git(root, "config", "core.hooksPath", ".githooks"); err != nil {
					return fail(cmd, err)
				}
				fmt.Fprintln(out, "set git core.hooksPath to .githooks")
			}
			if !bootstrap {
				return nil
			}
			// Commit what init wrote, plus skipped kit files git does not track
			// yet (left by a failed bootstrap); never a tracked file's local edits.
			paths := append(append([]string(nil), res.Created...), res.Updated...)
			for _, p := range res.Skipped {
				if !inHead(root, p) {
					paths = append(paths, p)
				}
			}
			if !cmd.Flags().Changed("signer") {
				s, err := configSigner(true)
				if err != nil {
					return usageErr(cmd, err)
				}
				if s != "" {
					signers = []string{s}
				}
			}
			return runBootstrap(cmd, root, owner, comment, signers, paths)
		},
	}
	c.Flags().StringVar(&owner, "owner", "", "GitHub login that owns the frame (required)")
	c.Flags().StringVar(&profile, "profile", "", "stack profile: ts-web")
	c.Flags().BoolVar(&force, "force", false, "overwrite existing kit files")
	c.Flags().BoolVar(&bootstrap, "bootstrap", false, "enroll signing keys and create the bootstrap commit")
	c.Flags().StringArrayVar(&signers, "signer", []string{"1password", "mac"}, "signer to enroll with --bootstrap (repeatable): "+signerHelp+", else 1password and mac")
	c.Flags().StringVar(&comment, "key-comment", "", "select the agent key whose comment contains this text")
	c.Flags().StringVar(&repoDir, "repo-dir", "", "repository directory (default: git top-level of cwd)")
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	return c
}

// inHead reports whether path is committed in HEAD.
func inHead(root, path string) bool {
	_, err := git(root, "cat-file", "-e", "HEAD:"+path)
	return err == nil
}

// runBootstrap enrolls the owner's keys and commits kitPaths and
// allowed_signers. Unavailable signers are warnings; zero keys is an error.
// If the commit fails, allowed_signers is restored to its state before the
// run, so the bootstrap can be retried.
func runBootstrap(cmd *cobra.Command, root, owner, comment string, signers, kitPaths []string) error {
	out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
	signersFile := filepath.Join(root, filepath.FromSlash(allowedSignersPath))
	before, rerr := os.ReadFile(signersFile)
	existed := rerr == nil
	if rerr != nil && !os.IsNotExist(rerr) {
		return fail(cmd, rerr)
	}
	added := 0
	for _, s := range signers {
		line, err := resolveKey(s, comment)
		if err == nil {
			err = AddKey(root, owner, line)
		}
		if err != nil {
			fmt.Fprintf(errw, "skipping %s: %v\n", s, err)
			continue
		}
		added++
		fmt.Fprintf(out, "added %s key for %s from %s\n", strings.Fields(line)[0], owner, s)
	}
	if added == 0 {
		return usageErr(cmd, errors.New("no signing key enrolled; nothing committed (fix a signer above and re-run with --bootstrap)"))
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		_, _ = git(root, "rm", "--cached", "-q", "--ignore-unmatch", "--", allowedSignersPath)
		var cerr error
		if existed {
			cerr = os.WriteFile(signersFile, before, 0o644)
		} else {
			cerr = os.Remove(signersFile)
		}
		if cerr != nil {
			fmt.Fprintf(errw, "could not restore %s: %v\n", allowedSignersPath, cerr)
		}
	}()
	paths := append(append([]string(nil), kitPaths...), allowedSignersPath)
	if _, err := git(root, append([]string{"add", "--"}, paths...)...); err != nil {
		return fail(cmd, err)
	}
	// The bootstrap commit introduces the frame, so the kit's own hooks (which
	// need a frame at the base and a factory binary) are disabled for it alone.
	// Passing the paths commits exactly them, not anything else already staged.
	commit := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false",
		"commit", "-q", "-m", "factory: bootstrap frame", "--"}, paths...)
	if _, err := git(root, commit...); err != nil {
		return fail(cmd, fmt.Errorf("bootstrap commit failed (%s not kept; re-run with --bootstrap): %w", allowedSignersPath, err))
	}
	committed = true
	sha, err := git(root, "rev-parse", "--short", "HEAD")
	if err != nil {
		return fail(cmd, err)
	}
	fmt.Fprintf(out, "bootstrap commit created: %s\n", sha)
	fmt.Fprintln(out, "push this commit yourself, then apply the branch ruleset:")
	fmt.Fprintln(out, `  1. Require status checks to pass: factory/frame, ci and ci-frame-tripwire, each with its source restricted to the "GitHub Actions" app`)
	fmt.Fprintln(out, "  2. Require branches to be up to date before merging")
	fmt.Fprintln(out, "  3. Require 1 approving review")
	fmt.Fprintln(out, "  4. Block force pushes")
	fmt.Fprintln(out, "  5. Leave the bypass list empty")
	fmt.Fprintln(out, "  6. Required for factory/frame to be meaningful: automation/agent tokens (including the factory daemon's PAT) must not have the Workflows permission, otherwise a PR can add a workflow that posts a fake factory/frame check.")
	fmt.Fprintf(out, "  7. On GitHub Team/Enterprise, add a push ruleset restricting .github/workflows/** to the owner (@%s)\n", owner)
	fmt.Fprintln(out, "  See docs/factory/break-glass.md (Residual risks).")
	return nil
}
