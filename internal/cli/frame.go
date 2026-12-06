package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"software-factory/internal/frame"
	"software-factory/internal/gitdiff"
	"software-factory/internal/github"
	"software-factory/internal/ratify"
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
	fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", cmd.CommandPath(), err)
	return &ExitError{Code: exitConfig, Msg: err.Error()}
}

func newFrameCmd() *cobra.Command {
	c := &cobra.Command{Use: "frame", Short: "Guardrail frame commands"}
	c.AddCommand(newFrameCheckCmd(), newFrameRatifyCmd(), newFrameVerifyCmd())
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

// newGitHubClient builds the GitHub client; tests replace it with github.Fake.
var newGitHubClient = github.NewClient

const (
	statusContext      = "factory/frame"
	unsignedLabel      = "factory:frame-unsigned"
	codeownersPath     = ".github/CODEOWNERS"
	allowedSignersPath = ".factory/allowed_signers"
	maxDescription     = 140 // GitHub's limit on status descriptions
)

var errBaseCodeowners = errors.New("base CODEOWNERS missing or invalid")

// prFrame is a PR's frame changes as judged by the frame on its base.
type prFrame struct {
	pr          github.PR
	payload     ratify.Payload
	base        *frame.Frame
	newlyFramed []string // touched paths framed only by the head CODEOWNERS
}

// buildPayload derives the ratification payload of PR n. Frame membership and
// owners come from CODEOWNERS at the base SHA only. On error, the returned
// prFrame still carries the PR when it could be fetched.
func buildPayload(c github.Client, repo string, n int) (prFrame, error) {
	pr, err := c.PR(repo, n)
	if err != nil {
		return prFrame{}, err
	}
	pf := prFrame{pr: pr}
	co, ok, err := c.FileAt(repo, pr.BaseSHA, codeownersPath)
	if err != nil {
		return pf, err
	}
	if !ok {
		return pf, fmt.Errorf("%w: %s not found at %s", errBaseCodeowners, codeownersPath, pr.BaseSHA)
	}
	base, err := frame.ParseFrame(co)
	if err != nil {
		return pf, fmt.Errorf("%w: %v", errBaseCodeowners, err)
	}
	changes, err := c.PRFiles(repo, n)
	if err != nil {
		return pf, err
	}
	seen := map[string]bool{}
	var paths []string
	for _, ch := range changes {
		for _, p := range gitdiff.Touched(ch) {
			if !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	sort.Strings(paths)
	var head *frame.Frame
	if b, ok, err := c.FileAt(repo, pr.HeadSHA, codeownersPath); err != nil {
		return pf, err
	} else if ok {
		head, _ = frame.ParseFrame(b) // informational only; nil if unparseable
	}
	payload := ratify.Payload{Repo: repo, PR: n, BaseSHA: pr.BaseSHA}
	for _, p := range paths {
		if !base.Contains(p) {
			if head != nil && head.Contains(p) {
				pf.newlyFramed = append(pf.newlyFramed, p)
			}
			continue
		}
		before, err := hashAt(c, repo, pr.BaseSHA, p)
		if err != nil {
			return pf, err
		}
		after, err := hashAt(c, repo, pr.HeadSHA, p)
		if err != nil {
			return pf, err
		}
		payload.Files = append(payload.Files, ratify.FileHash{Path: p, Before: before, After: after})
	}
	if _, err := payload.Canonical(); err != nil {
		return pf, err
	}
	pf.base, pf.payload = base, payload
	return pf, nil
}

// hashAt is the hex sha256 of path at ref, or "" when it does not exist.
func hashAt(c github.Client, repo, ref, path string) (string, error) {
	b, ok, err := c.FileAt(repo, ref, path)
	if err != nil || !ok {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

var repoRE = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9._-]+$`)

// normalizeRepo lowercases and validates "owner/name".
func normalizeRepo(s string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(s))
	if !repoRE.MatchString(r) || strings.HasSuffix(r, "/.") || strings.HasSuffix(r, "/..") {
		return "", fmt.Errorf("invalid repo %q: want owner/name", s)
	}
	return r, nil
}

// parseRemoteRepo extracts "owner/name" from a github.com remote URL.
func parseRemoteRepo(remote string) (string, error) {
	remote = strings.TrimSpace(remote)
	bad := fmt.Errorf("remote %q is not a github.com repository URL", remote)
	var path string
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" {
		switch u.Scheme {
		case "https", "http", "ssh", "git+ssh":
		default:
			return "", bad
		}
		if u.Hostname() != "github.com" || u.RawQuery != "" || u.Fragment != "" {
			return "", bad
		}
		path = strings.TrimPrefix(u.Path, "/")
	} else if at := strings.Index(remote, "@github.com:"); at > 0 && !strings.ContainsAny(remote[:at], "/:") {
		path = remote[at+len("@github.com:"):]
	} else {
		return "", bad
	}
	r, err := normalizeRepo(strings.TrimSuffix(path, ".git"))
	if err != nil {
		return "", bad
	}
	return r, nil
}

// resolveRepo picks the repo from --repo, $GITHUB_REPOSITORY, or the origin remote.
func resolveRepo(flag string) (string, error) {
	if flag != "" {
		return normalizeRepo(flag)
	}
	if env := os.Getenv("GITHUB_REPOSITORY"); env != "" {
		return normalizeRepo(env)
	}
	out, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return "", errors.New("cannot determine the repository: pass --repo owner/name")
	}
	return parseRemoteRepo(string(out))
}

func parsePRNumber(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid PR number %q", s)
	}
	return n, nil
}

func parseSigner(spec, pubkey string) (ratify.Signer, error) {
	switch {
	case spec == "1password" || spec == "mac":
		if pubkey == "" {
			return nil, fmt.Errorf("--signer %s needs --pubkey <path to the public key>", spec)
		}
		sock := ratify.OnePasswordSocket()
		if spec == "mac" {
			sock = ratify.SecretiveSocket()
		}
		if sock == "" {
			return nil, errors.New("cannot locate the SSH agent socket: home directory unknown")
		}
		return ratify.AgentSigner{Socket: sock, PubKeyPath: pubkey}, nil
	case strings.HasPrefix(spec, "file:") && len(spec) > len("file:"):
		return ratify.FileSigner{KeyPath: strings.TrimPrefix(spec, "file:")}, nil
	}
	return nil, fmt.Errorf("invalid --signer %q: want 1password, mac or file:<path>", spec)
}

// fail reports a runtime error on stderr and exits 3.
func fail(cmd *cobra.Command, err error) error {
	fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", cmd.CommandPath(), err)
	return &ExitError{Code: exitConfig, Msg: err.Error()}
}

// display quotes paths containing control or format characters so a crafted
// file name cannot forge output lines.
func display(p string) string {
	if strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(p)
	}
	return p
}

func formatOwners(owners []frame.Owner) string {
	if len(owners) == 0 {
		return "(none: cannot be ratified)"
	}
	var parts []string
	for _, o := range owners {
		if o.Team != "" {
			parts = append(parts, "@"+o.Team)
		} else {
			parts = append(parts, "@"+o.Login)
		}
	}
	return strings.Join(parts, " ")
}

func newFrameRatifyCmd() *cobra.Command {
	var repoFlag, sign, signerSpec, as, pubkey string
	c := &cobra.Command{
		Use:   "ratify <pr>",
		Short: "List a PR's frame changes and their code, or sign them with --sign",
		Long: "List a PR's frame changes, their owners and the ratification code.\n" +
			"With --sign <code> --signer 1password|mac|file:<path> --as <login>, sign the\n" +
			"changes and post the signature as a PR comment. Exit 3 on errors.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageErr(cmd, errors.New("want exactly one PR number"))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := parsePRNumber(args[0])
			if err != nil {
				return usageErr(cmd, err)
			}
			signing := sign != "" || signerSpec != "" || as != "" || pubkey != ""
			var signer ratify.Signer
			if signing {
				if sign == "" || signerSpec == "" || as == "" {
					return usageErr(cmd, errors.New("--sign, --signer and --as are required together"))
				}
				if signer, err = parseSigner(signerSpec, pubkey); err != nil {
					return usageErr(cmd, err)
				}
			}
			repo, err := resolveRepo(repoFlag)
			if err != nil {
				return usageErr(cmd, err)
			}
			client, err := newGitHubClient()
			if err != nil {
				return fail(cmd, err)
			}
			pf, err := buildPayload(client, repo, n)
			if err != nil {
				return fail(cmd, err)
			}
			code, err := pf.payload.Code()
			if err != nil {
				return fail(cmd, err)
			}
			out := cmd.OutOrStdout()
			if !signing {
				if len(pf.payload.Files) == 0 {
					fmt.Fprintln(out, "no frame changes")
					return nil
				}
				link := fmt.Sprintf("https://github.com/%s/pull/%d/files", repo, n)
				for _, f := range pf.payload.Files {
					fmt.Fprintf(out, "%s  owners: %s\n  %s\n", display(f.Path), formatOwners(pf.base.Owners(f.Path)), link)
				}
				for _, p := range pf.newlyFramed {
					fmt.Fprintf(out, "newly framed (covered by the CODEOWNERS signature): %s\n", display(p))
				}
				fmt.Fprintf(out, "code: %s\n", code)
				return nil
			}
			if len(pf.payload.Files) == 0 {
				return fail(cmd, errors.New("no frame changes to ratify"))
			}
			if code != sign {
				return fail(cmd, errors.New("frame changed since listing; re-run without --sign"))
			}
			canon, err := pf.payload.Canonical()
			if err != nil {
				return fail(cmd, err)
			}
			sig, err := signer.Sign(canon)
			if err != nil {
				return fail(cmd, err)
			}
			allowed, ok, err := client.FileAt(repo, pf.pr.BaseSHA, allowedSignersPath)
			if err != nil {
				return fail(cmd, err)
			}
			if !ok {
				return fail(cmd, fmt.Errorf("%s not found at base %s; nothing posted", allowedSignersPath, pf.pr.BaseSHA))
			}
			if err := ratify.Verify(canon, sig, allowed, as); err != nil {
				return fail(cmd, fmt.Errorf("signature for %s does not verify against %s at base %s (wrong key, or key not enrolled on the base branch); nothing posted: %v", as, allowedSignersPath, pf.pr.BaseSHA, err))
			}
			body, err := ratify.FormatComment(ratify.Ratification{Principal: as, Payload: pf.payload, Sig: sig})
			if err != nil {
				return fail(cmd, err)
			}
			if err := client.Comment(repo, n, body); err != nil {
				return fail(cmd, err)
			}
			fmt.Fprintf(out, "posted ratification by %s for code %s on %s#%d\n", as, code, repo, n)
			return nil
		},
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	c.Flags().StringVar(&repoFlag, "repo", "", "repository as owner/name (default: $GITHUB_REPOSITORY or the origin remote)")
	c.Flags().StringVar(&sign, "sign", "", "sign the changes whose listed code is this")
	c.Flags().StringVar(&signerSpec, "signer", "", "1password, mac or file:<private key path>")
	c.Flags().StringVar(&as, "as", "", "your GitHub login, as enrolled in .factory/allowed_signers")
	c.Flags().StringVar(&pubkey, "pubkey", "", "public key path (required for the 1password and mac signers)")
	return c
}

// teamResolver adapts a github.Client to ratify.TeamResolver.
type teamResolver struct{ c github.Client }

func (t teamResolver) Members(team string) ([]string, error) { return t.c.TeamMembers(team) }

// unsignedDescription lists unsigned paths within GitHub's description limit.
func unsignedDescription(paths []string) string {
	s := "unsigned: " + strings.Join(paths, ", ")
	if r := []rune(s); len(r) > maxDescription {
		return string(r[:maxDescription-3]) + "..."
	}
	return s
}

// verdict evaluates pf against the base allowed_signers and the PR's comments.
func verdict(c github.Client, repo string, n int, pf prFrame) (state, desc string, err error) {
	if len(pf.payload.Files) == 0 {
		return "success", "no frame changes", nil
	}
	allowed, _, err := c.FileAt(repo, pf.pr.BaseSHA, allowedSignersPath) // missing: nobody is enrolled
	if err != nil {
		return "", "", err
	}
	bodies, err := c.Comments(repo, n)
	if err != nil {
		return "", "", err
	}
	st, err := ratify.Evaluate(pf.base, pf.payload, ratify.ParseComments(bodies), allowed, teamResolver{c})
	if err != nil {
		return "", "", err
	}
	if st.Ratified {
		return "success", "frame changes ratified", nil
	}
	return "failure", unsignedDescription(st.Unsigned), nil
}

func newFrameVerifyCmd() *cobra.Command {
	var repoFlag string
	var n int
	c := &cobra.Command{
		Use:   "verify --pr <n>",
		Short: "Set the factory/frame status of a PR from its ratification comments (CI)",
		Long: "Evaluate a PR's frame changes against owner signatures, using CODEOWNERS and\n" +
			".factory/allowed_signers from the base SHA. Sets the factory/frame status on the\n" +
			"head SHA and the factory:frame-unsigned label. Exits 0 whatever the verdict;\n" +
			"exit 3 on internal errors.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr(cmd, fmt.Errorf("unexpected arguments: %v", args))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if n <= 0 {
				return usageErr(cmd, errors.New("--pr <n> is required"))
			}
			repo, err := resolveRepo(repoFlag)
			if err != nil {
				return usageErr(cmd, err)
			}
			client, err := newGitHubClient()
			if err != nil {
				return fail(cmd, err)
			}
			pf, err := buildPayload(client, repo, n)
			internal := func(err error) error {
				desc := "frame verification error; see CI logs"
				if errors.Is(err, errBaseCodeowners) {
					desc = errBaseCodeowners.Error()
				}
				if pf.pr.HeadSHA != "" {
					if serr := client.SetStatus(repo, pf.pr.HeadSHA, statusContext, "failure", desc); serr != nil {
						err = fmt.Errorf("%w (and setting the failure status failed: %v)", err, serr)
					}
				}
				return fail(cmd, err)
			}
			if err != nil {
				return internal(err)
			}
			state, desc, err := verdict(client, repo, n, pf)
			if err != nil {
				return internal(err)
			}
			if state == "failure" {
				err = client.AddLabels(repo, n, unsignedLabel)
			} else {
				err = client.RemoveLabel(repo, n, unsignedLabel)
			}
			if err != nil {
				return internal(err)
			}
			if err := client.SetStatus(repo, pf.pr.HeadSHA, statusContext, state, desc); err != nil {
				return fail(cmd, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", state, desc)
			return nil
		},
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	c.Flags().IntVar(&n, "pr", 0, "pull request number")
	c.Flags().StringVar(&repoFlag, "repo", "", "repository as owner/name (default: $GITHUB_REPOSITORY or the origin remote)")
	return c
}
