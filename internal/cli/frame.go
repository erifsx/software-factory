package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/gitdiff"
	"github.com/erifsx/software-factory/internal/github"
	"github.com/erifsx/software-factory/internal/ratify"
	"github.com/erifsx/software-factory/internal/userconfig"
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
	c.AddCommand(newFrameCheckCmd(), newFrameRatifyCmd(), newFrameVerifyCmd(), newFrameAuditCmd())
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
	checkName          = "factory/frame"
	unsignedLabel      = "factory:frame-unsigned"
	allowedSignersPath = ".factory/allowed_signers"
	maxDescription     = 140   // keeps the check run title to one readable line
	maxSummary         = 60000 // under GitHub's 65535-character check run summary limit
)

var (
	errBaseCodeowners = errors.New("base CODEOWNERS missing or invalid")
	errPRChanged      = errors.New("PR changed during check; re-run")
	errBaseMissing    = errors.New("base frame missing required entries")
	errNotRegular     = errors.New("not a regular file")
)

// prFrame is a PR's frame changes as judged by the frame on its base.
type prFrame struct {
	pr          github.PR
	payload     ratify.Payload
	base        *frame.Frame
	newlyFramed []string // touched paths framed only by the head CODEOWNERS
}

// readRegular reads path at ref, which must be a regular file if it exists.
func readRegular(c github.Client, repo, ref, path string) ([]byte, bool, error) {
	id, ok, err := c.Entry(repo, ref, path)
	if err != nil || !ok {
		return nil, false, err
	}
	if !strings.HasPrefix(id, "100644 blob ") && !strings.HasPrefix(id, "100755 blob ") {
		return nil, false, fmt.Errorf("%s at %s is %q: %w", path, ref, id, errNotRegular)
	}
	b, ok, err := c.FileAt(repo, ref, path)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, fmt.Errorf("%s at %s: listed in the tree but not readable", path, ref)
	}
	return b, true, nil
}

// recheckPR fails if the PR's base or head moved away from pr.
func recheckPR(c github.Client, repo string, pr github.PR) error {
	now, err := c.PR(repo, pr.Number)
	if err != nil {
		return err
	}
	if now.HeadSHA != pr.HeadSHA || now.BaseSHA != pr.BaseSHA {
		return errPRChanged
	}
	return nil
}

// buildPayload derives the ratification payload of PR n. Every read is pinned
// to the base and head SHAs fetched once at the start, and the PR is
// re-fetched at the end to make sure neither moved. Frame membership and owners
// come from CODEOWNERS at the base SHA only. On error, the returned prFrame
// still carries the PR when it could be fetched.
func buildPayload(c github.Client, repo string, n int) (prFrame, error) {
	pr, err := c.PR(repo, n)
	if err != nil {
		return prFrame{}, err
	}
	pr.Number = n
	pf := prFrame{pr: pr}
	co, ok, err := readRegular(c, repo, pr.BaseSHA, frame.CodeownersPath)
	if errors.Is(err, errNotRegular) {
		return pf, fmt.Errorf("%w: %v", errBaseCodeowners, err)
	}
	if err != nil {
		return pf, err
	}
	if !ok {
		return pf, fmt.Errorf("%w: %s not found at %s", errBaseCodeowners, frame.CodeownersPath, pr.BaseSHA)
	}
	base, err := frame.ParseFrame(co)
	if err != nil {
		return pf, fmt.Errorf("%w: %v", errBaseCodeowners, err)
	}
	changes, err := c.Compare(repo, pr.BaseSHA, pr.HeadSHA)
	if err != nil {
		return pf, err
	}
	if len(changes) < pr.ChangedFiles {
		return pf, fmt.Errorf("PR changes %d files but the comparison listed only %d; refusing to evaluate a partial diff", pr.ChangedFiles, len(changes))
	}
	paths := touchedPaths(changes)
	var head *frame.Frame
	if b, ok, err := c.FileAt(repo, pr.HeadSHA, frame.CodeownersPath); err != nil {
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
		before, _, err := c.Entry(repo, pr.BaseSHA, p) // "" when absent
		if err != nil {
			return pf, err
		}
		after, _, err := c.Entry(repo, pr.HeadSHA, p)
		if err != nil {
			return pf, err
		}
		payload.Files = append(payload.Files, ratify.FileHash{Path: p, Before: before, After: after})
	}
	if _, err := payload.Canonical(); err != nil {
		return pf, err
	}
	if err := recheckPR(c, repo, pr); err != nil {
		return pf, err
	}
	pf.base, pf.payload = base, payload
	return pf, nil
}

// touchedPaths lists every path (including rename sources) the changes touch,
// sorted and deduplicated.
func touchedPaths(changes []gitdiff.Change) []string {
	seen := map[string]bool{}
	var out []string
	for _, ch := range changes {
		for _, p := range gitdiff.Touched(ch) {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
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

// parseRemote splits a GitHub remote URL (https://HOST/o/r, ssh://git@HOST[:port]/o/r
// or git@HOST:o/r, each with an optional .git) into its host and "owner/name".
// Any host is accepted: it is data, not a check.
func parseRemote(remote string) (host, ownerRepo string, err error) {
	host, path, err := ghhost.SplitRemote(remote)
	if err != nil {
		return "", "", err
	}
	if ownerRepo, err = normalizeRepo(strings.TrimSuffix(path, ".git")); err != nil {
		return "", "", fmt.Errorf("remote %q is not a GitHub repository URL", strings.TrimSpace(remote))
	}
	return host, ownerRepo, nil
}

// originURL returns the origin remote URL of the repo at dir ("" for the
// current directory), or "" if there is none.
func originURL(dir string) string {
	if dir == "" {
		dir = "."
	}
	out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// target is the GitHub instance and repository a command acts on.
type target struct {
	host ghhost.Host
	repo string
}

// lazyOrigin returns a function reading the origin remote URL of dir at most once.
func lazyOrigin(dir string) func() string {
	return sync.OnceValue(func() string { return originURL(dir) })
}

// resolveHost picks the GitHub instance: see ghhost.Resolve, with the global
// --host flag.
func resolveHost(cmd *cobra.Command, origin func() string) (ghhost.Host, error) {
	flag, _ := cmd.Flags().GetString("host")
	return ghhost.Resolve(flag, os.Getenv, origin)
}

// resolveRepo picks the repo from --repo, $GITHUB_REPOSITORY, or the origin remote.
func resolveRepo(flag string, origin func() string) (string, error) {
	if flag != "" {
		return normalizeRepo(flag)
	}
	if env := os.Getenv("GITHUB_REPOSITORY"); env != "" {
		return normalizeRepo(env)
	}
	remote := origin()
	if remote == "" {
		return "", errors.New("cannot determine the repository: pass --repo owner/name")
	}
	_, repo, err := parseRemote(remote)
	return repo, err
}

// resolveTarget resolves the host and repo; dir is the repo directory whose
// origin remote is consulted ("" for the current directory).
func resolveTarget(cmd *cobra.Command, repoFlag, dir string) (target, error) {
	origin := lazyOrigin(dir)
	host, err := resolveHost(cmd, origin)
	if err != nil {
		return target{}, err
	}
	repo, err := resolveRepo(repoFlag, origin)
	if err != nil {
		return target{}, err
	}
	return target{host: host, repo: repo}, nil
}

func parsePRNumber(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid PR number %q", s)
	}
	return n, nil
}

// parseSigner builds the signer for --signer spec. For the 1password and mac
// agents the public key is pubkey when given, otherwise the agent key chosen
// as `keys add` chooses it (comment selects among several); it is written to a
// temporary file that cleanup removes. file:<path> is a private key path.
// op[:<ref>] fetches the key from a 1Password item on every signature.
func parseSigner(spec, pubkey, comment string) (s ratify.Signer, cleanup func(), err error) {
	cleanup = func() {}
	switch {
	case spec == "1password" || spec == "mac":
		sock := ratify.OnePasswordSocket()
		if spec == "mac" {
			sock = ratify.SecretiveSocket()
		}
		if sock == "" {
			return nil, cleanup, errors.New("cannot locate the SSH agent socket: home directory unknown")
		}
		if pubkey == "" {
			line, err := resolveKey(spec, comment)
			if err != nil {
				return nil, cleanup, err
			}
			f, err := os.CreateTemp("", "factory-pubkey-*.pub")
			if err != nil {
				return nil, cleanup, err
			}
			cleanup = func() { os.Remove(f.Name()) }
			_, werr := f.WriteString(line + "\n")
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				cleanup()
				return nil, func() {}, werr
			}
			pubkey = f.Name()
		}
		return ratify.AgentSigner{Socket: sock, PubKeyPath: pubkey}, cleanup, nil
	case strings.HasPrefix(spec, "file:") && len(spec) > len("file:"):
		return ratify.FileSigner{KeyPath: strings.TrimPrefix(spec, "file:")}, cleanup, nil
	case userconfig.IsOP(spec):
		s, err := opSigner(spec)
		if err != nil {
			return nil, cleanup, err
		}
		return s, cleanup, nil
	}
	return nil, cleanup, fmt.Errorf("invalid --signer %q: want 1password, mac, op[:op://<vault>/<item>] or file:<path>", spec)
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

// identity renders a payload entry identity ("<mode> <type> <oid>").
func identity(id string) string {
	if id == "" {
		return "(absent)"
	}
	return id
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
	var repoFlag, sign, signerSpec, as, pubkey, comment string
	c := &cobra.Command{
		Use:   "ratify <pr>",
		Short: "List a PR's frame changes and their code, or sign them with --sign",
		Long: "List a PR's frame changes, their owners and the ratification code.\n" +
			"With --sign <code> --signer 1password|mac|op[:op://<vault>/<item>]|file:<path>,\n" +
			"sign the changes and post the signature as a PR comment. The signature is\n" +
			"made as --as <login>, which defaults to the GitHub account that posts it (the\n" +
			"token's user). A ratification in a comment by anyone else is ignored, so an\n" +
			"--as that differs from that account is refused before anything is signed.\n" +
			"The 1password and mac signers pick the agent key as `factory keys add` does\n" +
			"(--key-comment selects among several; --pubkey overrides). Unlike in\n" +
			"`keys add`, file:<path> is the private key path. The op signer fetches the key from a 1Password item with the 1Password\n" +
			"CLI for each signature, signing out before and after, so 1Password asks every\n" +
			"time: --signer op:op://<vault>/<item>, or bare op to read the item reference\n" +
			"from $FACTORY_OP_KEY_REF or signing.op_key_ref in\n" +
			"~/.config/factory/factory.yaml.\n" +
			"The 1password (SSH agent) signer may reuse cached approvals: prefer op when\n" +
			"proof of presence matters. Without --signer, signing.signer from that file is\n" +
			"used. Exit 3 on errors.",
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
			signing := sign != "" || signerSpec != "" || as != "" || pubkey != "" || comment != ""
			var signer ratify.Signer
			if signing {
				if signerSpec == "" && sign != "" {
					if signerSpec, err = configSigner(false); err != nil {
						return usageErr(cmd, err)
					}
				}
				if sign == "" || signerSpec == "" {
					return usageErr(cmd, errors.New("--sign and --signer are required together (--signer defaults to signing.signer)"))
				}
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
			if signing {
				// Check the posting account before anything is signed, so no
				// signer prompt is wasted on a ratification that would not count.
				login, err := client.UserLogin()
				if err != nil {
					return fail(cmd, fmt.Errorf("cannot determine your GitHub login; pass --as: %v", err))
				}
				if as == "" {
					as = login
				} else if !strings.EqualFold(as, login) {
					return fail(cmd, fmt.Errorf("--as %s doesn't match the GitHub account that would post the ratification (%s); ratifications only count when posted by the signer's own account", as, login))
				}
				// The signer is built only now: the 1password and mac signers
				// talk to the SSH agent when choosing a key.
				var cleanup func()
				signer, cleanup, err = parseSigner(signerSpec, pubkey, comment)
				defer cleanup()
				if err != nil {
					return usageErr(cmd, err)
				}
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
				link := tg.host.WebURL("%s/pull/%d/files", repo, n)
				for _, f := range pf.payload.Files {
					fmt.Fprintf(out, "%s  owners: %s\n  before: %s\n  after:  %s\n  %s\n", display(f.Path),
						formatOwners(pf.base.Owners(f.Path)), identity(f.Before), identity(f.After), link)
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
			allowed, ok, err := readRegular(client, repo, pf.pr.BaseSHA, allowedSignersPath)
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
	c.Flags().StringVar(&signerSpec, "signer", "", "1password, mac, op:op://<vault>/<item>, op, or file:<private key path> (unlike keys add, where file: names a public key). "+
		"op fetches the key with the 1Password CLI, so 1Password asks on every signature; the 1password (SSH agent) signer may reuse cached approvals, "+
		"so prefer op when proof of presence matters. Default: signing.signer from ~/.config/factory/factory.yaml")
	c.Flags().StringVar(&as, "as", "", "your GitHub login, as enrolled in .factory/allowed_signers (default: the token's user, which must match)")
	c.Flags().StringVar(&pubkey, "pubkey", "", "public key path for the 1password and mac signers (default: the agent's key, as `keys add` picks it)")
	c.Flags().StringVar(&comment, "key-comment", "", "select the agent key whose comment contains this text (1password and mac signers)")
	return c
}

// teamResolver adapts a github.Client to ratify.TeamResolver.
type teamResolver struct{ c github.Client }

func (t teamResolver) Members(team string) ([]string, error) { return t.c.TeamMembers(team) }

// unsignedDescription lists unsigned paths within maxDescription runes.
func unsignedDescription(paths []string) string {
	shown := make([]string, len(paths))
	for i, p := range paths {
		shown[i] = display(p)
	}
	s := "unsigned: " + strings.Join(shown, ", ")
	if r := []rune(s); len(r) > maxDescription {
		return string(r[:maxDescription-3]) + "..."
	}
	return s
}

// evaluatePR evaluates pf against the base allowed_signers and the PR's comments.
func evaluatePR(c github.Client, repo string, n int, pf prFrame) (ratify.Status, error) {
	if len(pf.payload.Files) == 0 {
		return ratify.Status{Ratified: true}, nil
	}
	allowed, _, err := readRegular(c, repo, pf.pr.BaseSHA, allowedSignersPath) // missing: nobody is enrolled
	if err != nil {
		return ratify.Status{}, err
	}
	comments, err := c.Comments(repo, n)
	if err != nil {
		return ratify.Status{}, err
	}
	cs := make([]ratify.Comment, len(comments))
	for i, cm := range comments {
		cs[i] = ratify.Comment{Author: cm.Author, Body: cm.Body}
	}
	return ratify.Evaluate(pf.base, pf.payload, ratify.ParseComments(cs), allowed, teamResolver{c})
}

// verdict turns evaluatePR into a check run conclusion. The summary is the
// check run body; for failures it lists every unsigned path. st is the
// evaluation (zero when the PR changes no frame files).
func verdict(c github.Client, repo string, n int, pf prFrame) (conclusion, title, summary string, st ratify.Status, err error) {
	if len(pf.payload.Files) == 0 {
		return "success", "no frame changes", "This pull request changes no frame files.", st, nil
	}
	st, err = evaluatePR(c, repo, n, pf)
	if err != nil {
		return "", "", "", st, err
	}
	if st.Ratified {
		return "success", "frame changes ratified", "Every frame change carries a valid owner signature.", st, nil
	}
	return "failure", unsignedDescription(st.Unsigned), unsignedSummary(n, st.Unsigned), st, nil
}

// statusComment builds the sticky status comment for a verdict.
func statusComment(n int, pf prFrame, st ratify.Status) (statusKind, string, error) {
	if len(pf.payload.Files) == 0 {
		return statusNone, noFrameStatusBody(), nil
	}
	code, err := pf.payload.Code()
	if err != nil {
		return 0, "", err
	}
	if st.Ratified {
		return statusRatified, ratifiedStatusBody(code, st.Signers), nil
	}
	return statusUnsigned, unsignedStatusBody(n, code, pf.base, st.Unsigned), nil
}

// unsignedSummary lists unsigned paths for the check run body, within
// maxSummary runes; paths that do not fit are counted as "… N more".
func unsignedSummary(n int, paths []string) string {
	head := "Frame changes without a valid owner signature:\n\n"
	tail := fmt.Sprintf("\nAn owner ratifies them with `factory frame ratify %d`.\n"+
		"Ratifications count only when posted by the signer's own GitHub account.\n", n)
	const reserve = 32 // room for the "… N more" line
	var b strings.Builder
	b.WriteString(head)
	size := utf8.RuneCountInString(head) + utf8.RuneCountInString(tail) + reserve
	for i, p := range paths {
		line := fmt.Sprintf("- `%s`\n", display(p))
		if size += utf8.RuneCountInString(line); size > maxSummary {
			fmt.Fprintf(&b, "- … %d more\n", len(paths)-i)
			break
		}
		b.WriteString(line)
	}
	b.WriteString(tail)
	return b.String()
}

func newFrameVerifyCmd() *cobra.Command {
	var repoFlag string
	var n int
	c := &cobra.Command{
		Use:   "verify --pr <n>",
		Short: "Set the factory/frame check run of a PR from its ratification comments (CI)",
		Long: "Evaluate a PR's frame changes against owner signatures, using CODEOWNERS and\n" +
			".factory/allowed_signers from the base SHA. Creates a factory/frame check run on\n" +
			"the head SHA and the factory:frame-unsigned label, then keeps one status comment\n" +
			"on the PR up to date (created only when changes are unsigned; a comment failure\n" +
			"only warns). Exits 0 whatever the verdict;\n" +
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
			tg, err := resolveTarget(cmd, repoFlag, "")
			if err != nil {
				return usageErr(cmd, err)
			}
			repo := tg.repo
			client, err := newGitHubClient(tg.host)
			if err != nil {
				return fail(cmd, err)
			}
			pf, err := buildPayload(client, repo, n)
			internal := func(err error) error {
				desc := "frame verification error; see CI logs"
				for _, known := range []error{errBaseCodeowners, errPRChanged, errBaseMissing} {
					if errors.Is(err, known) {
						desc = known.Error()
					}
				}
				if pf.pr.HeadSHA != "" {
					if serr := client.CreateCheckRun(repo, pf.pr.HeadSHA, checkName, "failure", desc, desc+"; see the workflow logs."); serr != nil {
						err = fmt.Errorf("%w (and creating the failure check run failed: %v)", err, serr)
					}
				}
				return fail(cmd, err)
			}
			if err != nil {
				return internal(err)
			}
			// A base frame without every required entry cannot be trusted to
			// judge the PR: fail closed.
			if m := pf.base.MissingRequired(); len(m) > 0 {
				return internal(fmt.Errorf("%w: %s", errBaseMissing, strings.Join(m, ", ")))
			}
			state, desc, summary, st, err := verdict(client, repo, n, pf)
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
			if err := recheckPR(client, repo, pf.pr); err != nil {
				return internal(err)
			}
			if err := client.CreateCheckRun(repo, pf.pr.HeadSHA, checkName, state, desc, summary); err != nil {
				return fail(cmd, fmt.Errorf("creating the %s check run failed: %w", checkName, err))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", state, desc)
			// The check run is the source of truth; the status comment is a
			// courtesy, so its failures only warn.
			kind, body, err := statusComment(n, pf, st)
			if err == nil {
				err = upsertStatusComment(client, repo, n, kind, body)
			}
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: warning: updating the frame status comment failed: %v\n", cmd.CommandPath(), err)
			}
			return nil
		},
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error { return usageErr(cmd, err) })
	c.Flags().IntVar(&n, "pr", 0, "pull request number")
	c.Flags().StringVar(&repoFlag, "repo", "", "repository as owner/name (default: $GITHUB_REPOSITORY or the origin remote)")
	return c
}
