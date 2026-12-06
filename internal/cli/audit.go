package cli

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/ratify"
)

const (
	auditLabel     = "factory:frame-audit"
	breakGlassDoc  = "docs/factory/break-glass.md"
	signersPrefix  = "[signers] "
	shortSHALength = 7
)

// fallbackFramePrefixes are treated as frame when the CODEOWNERS at --before
// cannot be used.
var fallbackFramePrefixes = []string{".github/", ".factory/", ".claude/"}

func isZeroSHA(s string) bool { return s != "" && strings.Trim(s, "0") == "" }

// framePathsAt returns the touched paths that are frame according to the
// CODEOWNERS at ref. When it is missing or invalid there, every touched path
// under a fallback prefix counts, and warn is set.
func framePathsAt(c github.Client, repo, ref string, touched []string) (paths []string, warn string, err error) {
	co, ok, err := readRegular(c, repo, ref, frame.CodeownersPath)
	var fr *frame.Frame
	switch {
	case errors.Is(err, errNotRegular):
		warn = fmt.Sprintf("%s at %s is not a regular file", frame.CodeownersPath, ref)
	case err != nil:
		return nil, "", err
	case !ok:
		warn = fmt.Sprintf("%s not found at %s", frame.CodeownersPath, ref)
	default:
		if fr, err = frame.ParseFrame(co); err != nil {
			fr, warn = nil, fmt.Sprintf("%s at %s is invalid: %v", frame.CodeownersPath, ref, err)
		}
	}
	for _, p := range touched {
		if fr != nil {
			if fr.Contains(p) {
				paths = append(paths, p)
			}
			continue
		}
		for _, pre := range fallbackFramePrefixes {
			if strings.HasPrefix(p, pre) {
				paths = append(paths, p)
				break
			}
		}
	}
	if warn != "" {
		warn += "; treating every touched path under .github/, .factory/ and .claude/ as frame"
	}
	return paths, warn, nil
}

func shortSHA(s string) string {
	if len(s) > shortSHALength {
		return s[:shortSHALength]
	}
	return s
}

func pathList(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&b, "- `%s`\n", display(p))
	}
	return b.String()
}

// openAuditIssue reports unsigned frame paths. pr is 0 for a direct push.
func openAuditIssue(c github.Client, host ghhost.Host, repo, branch, after string, pr int, paths, notes []string) error {
	title := "Unsigned frame change landed: " + shortSHA(after)
	if pr != 0 {
		title += fmt.Sprintf(" (PR #%d)", pr)
	}
	for _, p := range paths {
		if p == allowedSignersPath {
			title = signersPrefix + title
			break
		}
	}
	var b strings.Builder
	b.WriteString("A change to the guardrail frame landed on `" + branch + "` without a valid owner signature.\n\n")
	if pr == 0 {
		b.WriteString("It was pushed directly (no pull request).\n\n")
	} else {
		fmt.Fprintf(&b, "It landed through pull request #%d: %s\n\n", pr, host.WebURL("%s/pull/%d", repo, pr))
	}
	b.WriteString("Frame paths without a valid signature:\n\n")
	b.WriteString(pathList(paths))
	for _, n := range notes {
		fmt.Fprintf(&b, "\n%s\n", n)
	}
	fmt.Fprintf(&b, "\nCommit: %s\n", host.WebURL("%s/commit/%s", repo, after))
	fmt.Fprintf(&b, "Break-glass procedure: %s\n", host.WebURL("%s/blob/%s/%s", repo, after, breakGlassDoc))
	return c.OpenIssue(repo, title, b.String(), auditLabel)
}

func newFrameAuditCmd() *cobra.Command {
	var repoFlag, before, after, branch string
	c := &cobra.Command{
		Use:   "audit --before <sha> --after <sha>",
		Short: "Open an issue if a frame change landed without a valid signature (CI, post-merge)",
		Long: "Check a pushed commit range for frame changes (frame as of --before) and open a\n" +
			"factory:frame-audit issue for each one that is a direct push or whose merged pull\n" +
			"request lacks a valid owner signature. Exits 0 after reporting; 3 on internal errors.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr(cmd, fmt.Errorf("unexpected arguments: %v", args))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if before == "" || after == "" {
				return usageErr(cmd, errors.New("--before and --after are required"))
			}
			if isZeroSHA(before) {
				fmt.Fprintln(cmd.OutOrStdout(), "no previous commit; skipping audit")
				return nil
			}
			tg, err := resolveTarget(cmd, repoFlag, "")
			if err != nil {
				return usageErr(cmd, err)
			}
			repo := tg.repo
			client, err := newGitHubClient(tg.host)
			if err != nil {
				return fail(cmd, err)
			}
			if branch == "" {
				if branch, err = client.DefaultBranch(repo); err != nil {
					return auditFailed(cmd, client, tg.host, repo, after, err)
				}
			}
			n, err := runAudit(cmd, client, tg.host, repo, branch, before, after)
			if err != nil {
				return auditFailed(cmd, client, tg.host, repo, after, err)
			}
			if n > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "opened %d audit issue(s)\n", n)
			}
			return nil
		},
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	c.Flags().StringVar(&before, "before", "", "commit before the push (github.event.before)")
	c.Flags().StringVar(&after, "after", "", "commit after the push (github.event.after)")
	c.Flags().StringVar(&branch, "branch", os.Getenv("GITHUB_REF_NAME"), "branch that was pushed (default: $GITHUB_REF_NAME, else the repo's default branch)")
	c.Flags().StringVar(&repoFlag, "repo", "", "repository as owner/name (default: $GITHUB_REPOSITORY or the origin remote)")
	return c
}

// auditFailed reports a run-level error: it opens a best-effort
// factory:frame-audit issue saying the audit could not run, then exits 3
// whether or not the issue could be opened.
func auditFailed(cmd *cobra.Command, c github.Client, host ghhost.Host, repo, after string, err error) error {
	title := "Frame audit could not run: " + shortSHA(after)
	body := "The post-merge frame audit could not run, so frame changes in this push are unchecked.\n\n" +
		"Error: " + display(err.Error()) + "\n\n" +
		"Commit: " + host.WebURL("%s/commit/%s", repo, after) + "\n\n" +
		"Re-run the frame-audit workflow once the cause is fixed.\n"
	if ierr := c.OpenIssue(repo, title, body, auditLabel); ierr != nil {
		err = fmt.Errorf("%w (and opening the audit-error issue failed: %v)", err, ierr)
	}
	return fail(cmd, err)
}

// runAudit returns the number of issues opened.
func runAudit(cmd *cobra.Command, c github.Client, host ghhost.Host, repo, branch, before, after string) (int, error) {
	// The bootstrap push introduces allowed_signers: there is no frame at
	// --before to audit against. If it is missing on both sides, this is not
	// the bootstrap push, so audit normally (fallback frame included).
	_, hadSigners, err := c.Entry(repo, before, allowedSignersPath)
	if err != nil {
		return 0, err
	}
	if !hadSigners {
		_, hasSigners, err := c.Entry(repo, after, allowedSignersPath)
		if err != nil {
			return 0, err
		}
		if hasSigners {
			fmt.Fprintf(cmd.OutOrStdout(), "frame not bootstrapped at %s; skipping audit\n", before)
			return 0, nil
		}
	}
	changes, err := c.Compare(repo, before, after)
	if err != nil {
		return 0, err
	}
	// Compare is three-dot (merge-base to after), so a force-push that rewinds
	// or diverges the branch hides what it dropped. The reverse comparison
	// lists those paths; no PR in before..after can cover them.
	back, err := c.Compare(repo, after, before)
	if err != nil {
		return 0, err
	}
	forward := touchedPaths(changes)
	inForward := map[string]bool{}
	for _, p := range forward {
		inForward[p] = true
	}
	touched := append([]string(nil), forward...)
	for _, p := range touchedPaths(back) {
		if !inForward[p] {
			touched = append(touched, p)
		}
	}
	framePaths, warn, err := framePathsAt(c, repo, before, touched)
	if err != nil {
		return 0, err
	}
	if warn != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warn)
	}
	if len(framePaths) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no frame changes")
		return 0, nil
	}
	commits, err := c.CompareCommits(repo, before, after)
	if err != nil {
		return 0, err
	}
	var prs []github.PR
	seen := map[int]bool{}
	for _, sha := range commits {
		ps, err := c.PRsForCommit(repo, sha)
		if err != nil {
			return 0, err
		}
		for _, p := range ps {
			if p.Merged && !seen[p.Number] {
				seen[p.Number] = true
				prs = append(prs, p)
			}
		}
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].Number < prs[j].Number })

	// Evaluate everything before opening any report issue, so an internal
	// error opens only the "could not run" issue.
	type report struct {
		pr           int
		paths, notes []string
	}
	var reports []report
	var notes []string
	covered := map[string]bool{}
	for _, p := range prs {
		if p.BaseRef != branch {
			continue // merged into another branch: covers nothing here
		}
		pf, st, err := evaluateMerged(c, repo, p.Number)
		if err != nil {
			notes = append(notes, fmt.Sprintf("could not evaluate PR #%d: %v", p.Number, err))
			continue
		}
		// A PR covers a path only if the path landed exactly as the PR's head has it.
		headErr := false
		for _, f := range pf.payload.Files {
			landed, _, err := c.Entry(repo, after, f.Path)
			if err != nil {
				return 0, err
			}
			head, _, err := c.Entry(repo, pf.pr.HeadSHA, f.Path)
			if err != nil {
				if !headErr {
					notes = append(notes, fmt.Sprintf("could not evaluate PR #%d: %v", p.Number, err))
					headErr = true
				}
				continue
			}
			if landed == head {
				covered[f.Path] = true
			}
		}
		if !st.Ratified {
			reports = append(reports, report{pr: p.Number, paths: st.Unsigned})
		}
	}
	var uncovered []string
	for _, p := range framePaths {
		if !covered[p] {
			uncovered = append(uncovered, p)
		}
	}
	var removed []string
	for _, p := range uncovered {
		if !inForward[p] {
			removed = append(removed, p)
		}
	}
	if len(removed) > 0 {
		notes = append(notes, "A force-push removed/reverted changes to these paths (they were in the previous history but not in the new one):\n\n"+pathList(removed))
	}
	if len(uncovered) > 0 {
		reports = append(reports, report{paths: uncovered, notes: notes})
	}
	for _, r := range reports {
		if err := openAuditIssue(c, host, repo, branch, after, r.pr, r.paths, r.notes); err != nil {
			return 0, fmt.Errorf("opening the audit issue: %w", err)
		}
	}
	if len(reports) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "frame changes are ratified")
	}
	return len(reports), nil
}

// evaluateMerged builds and evaluates merged PR n; any error here is
// specific to that PR.
func evaluateMerged(c github.Client, repo string, n int) (prFrame, ratify.Status, error) {
	pf, err := buildPayload(c, repo, n)
	if err != nil {
		return pf, ratify.Status{}, err
	}
	st, err := evaluatePR(c, repo, n, pf)
	return pf, st, err
}
