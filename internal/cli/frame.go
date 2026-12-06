package cli

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"software-factory/internal/frame"
	"software-factory/internal/gitdiff"
)

// Exit codes of `factory frame check`.
const (
	exitViolations = 1
	exitConfig     = 3
)

// ExitError asks main to exit with Code. The command has already reported
// the reason, so Error is only a short summary.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

// usageErr reports a usage problem on stderr and maps it to exit code 3.
func usageErr(cmd *cobra.Command, err error) error {
	fmt.Fprintf(cmd.ErrOrStderr(), "factory frame check: %v\n", err)
	return &ExitError{Code: exitConfig, Msg: err.Error()}
}

func newFrameCmd() *cobra.Command {
	c := &cobra.Command{Use: "frame", Short: "Guardrail frame commands"}
	c.AddCommand(newFrameCheckCmd())
	return c
}

type jsonViolation struct {
	Rule    string `json:"rule"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

func newFrameCheckCmd() *cobra.Command {
	var staged, worktree, asJSON bool
	var rangeSpec string
	c := &cobra.Command{
		Use:   "check",
		Short: "Check changes against the frame, banned text and JSON pins",
		Long: "Check changes against the frame, banned text and JSON pins.\n" +
			"Default mode is --worktree. Exit codes: 0 clean (frame changes only warn), " +
			"1 violations, 3 config or frame errors.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr(cmd, fmt.Errorf("unexpected arguments: %v", args))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			n := 0
			for _, set := range []bool{staged, worktree, rangeSpec != ""} {
				if set {
					n++
				}
			}
			if n > 1 {
				return &ExitError{Code: exitConfig, Msg: "choose only one of --staged, --worktree, --range"}
			}
			mode := gitdiff.Worktree
			switch {
			case staged:
				mode = gitdiff.Staged
			case rangeSpec != "":
				mode = gitdiff.Range
			}
			rep, err := frame.Check(".", mode, rangeSpec)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "factory frame check: %v\n", err)
				// Config errors and git/IO errors alike fail closed with code 3.
				return &ExitError{Code: exitConfig, Msg: err.Error()}
			}
			if asJSON {
				out := struct {
					FrameChanges []string        `json:"frame_changes"`
					Violations   []jsonViolation `json:"violations"`
				}{FrameChanges: []string{}, Violations: []jsonViolation{}}
				out.FrameChanges = append(out.FrameChanges, rep.FrameChanges...)
				for _, v := range rep.Violations {
					out.Violations = append(out.Violations, jsonViolation{v.Rule, v.Path, v.Line, v.Message})
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				if err := enc.Encode(out); err != nil {
					return err
				}
			} else {
				for _, p := range rep.FrameChanges {
					fmt.Fprintf(cmd.ErrOrStderr(), "frame change: %s — needs `factory frame ratify` signature before merge\n", p)
				}
				for _, v := range rep.Violations {
					// Messages already lead with "path:line:" (or "path:").
					fmt.Fprintln(cmd.OutOrStdout(), v.Message)
				}
			}
			if rep.Failed() {
				return &ExitError{Code: exitViolations, Msg: "violations found"}
			}
			return nil
		},
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	c.Flags().BoolVar(&staged, "staged", false, "check staged changes")
	c.Flags().BoolVar(&worktree, "worktree", false, "check staged and unstaged changes (default)")
	c.Flags().StringVar(&rangeSpec, "range", "", "check a git range such as A...B")
	c.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	return c
}
