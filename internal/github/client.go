// Package github is the factory's narrow view of the GitHub REST API.
package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/cli/go-gh/v2/pkg/api"

	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/gitdiff"
)

// ErrProtectionUnknown means branch protection could not be read (HTTP 403:
// no permission, or not available on this plan).
var ErrProtectionUnknown = errors.New("branch protection unknown")

// PR is the subset of a pull request the factory needs. ChangedFiles is
// GitHub's count of files changed by the PR.
type PR struct {
	Number                    int
	BaseRef, BaseSHA, HeadSHA string
	Private                   bool
	ChangedFiles              int
	// Merged is set by PRsForCommit, which returns only merged PRs; PR leaves
	// it false.
	Merged bool
}

// Comment is a PR (issue) comment. Author is the login of the user who
// posted it, as GitHub reports it: unlike anything in Body, it cannot be forged.
// ID identifies the comment for UpdateComment.
type Comment struct {
	ID           int64
	Author, Body string
}

// Issue is the subset of an issue the factory needs. Author is the login of
// the user who opened it. State is "open" or "closed".
type Issue struct {
	Number                     int
	Title, Body, Author, State string
}

// ActionsBot is the login GitHub shows as the author of comments posted with
// the GitHub Actions token (GITHUB_TOKEN).
const ActionsBot = "github-actions[bot]"

// Client is the GitHub API surface used by the factory. Repos are "owner/name".
type Client interface {
	PR(repo string, n int) (PR, error)
	// Compare lists every file changed between merge-base(base, head) and
	// head (path, old path, status; no lines). It errors rather than return a
	// possibly truncated list.
	Compare(repo, base, head string) ([]gitdiff.Change, error)
	// CompareCommits lists the SHAs of the commits in base..head, oldest first.
	CompareCommits(repo, base, head string) ([]string, error)
	// PRsForCommit lists the merged PRs that contain commit sha. The PRs carry
	// Number, BaseRef, BaseSHA, HeadSHA and Merged only; use PR for the rest.
	PRsForCommit(repo, sha string) ([]PR, error)
	// DefaultBranch returns the repository's default branch name.
	DefaultBranch(repo string) (string, error)
	// RequiredChecks lists the status check contexts branch requires, from
	// its rulesets and its classic branch protection (sorted, deduplicated).
	// A 404 from an endpoint means it requires none. A 403 from either
	// endpoint returns an error wrapping ErrProtectionUnknown.
	RequiredChecks(repo, branch string) ([]string, error)
	// Entry returns the git identity "<mode> <type> <oid>" of path at the
	// commit ref; ok is false if no such entry exists.
	Entry(repo, ref, path string) (id string, ok bool, err error)
	// FileAt returns the content of path at ref; ok is false if it does not exist.
	FileAt(repo, ref, path string) ([]byte, bool, error)
	// Comments lists the PR's issue comments, oldest first, with their authors.
	Comments(repo string, n int) ([]Comment, error)
	Comment(repo string, n int, body string) error
	// UpdateComment replaces the body of the issue comment commentID.
	UpdateComment(repo string, commentID int64, body string) error
	// UserLogin returns the login of the token's user (GET /user), with no
	// fallback: for commands a person runs.
	UserLogin() (string, error)
	// AuthenticatedLogin returns the login comments posted by this client are
	// attributed to: UserLogin, or ActionsBot when /user is forbidden inside
	// GitHub Actions (the Actions token cannot read it).
	AuthenticatedLogin() (string, error)
	// CreateCheckRun creates a completed check run on sha. conclusion is
	// success or failure. Only GitHub Apps (such as Actions' GITHUB_TOKEN) can
	// create check runs, so personal tokens cannot forge one.
	CreateCheckRun(repo, sha, name, conclusion, title, summary string) error
	AddLabels(repo string, n int, labels ...string) error
	// RemoveLabel removes label from the PR; a label that is not present is not an error.
	RemoveLabel(repo string, n int, label string) error
	OpenIssue(repo, title, body string, labels ...string) error
	TeamMembers(team string) ([]string, error) // team is "org/slug"
	// Issue returns issue n. A pull request is an error.
	Issue(repo string, n int) (Issue, error)
	// Permission returns user's permission on repo, as the legacy
	// "permission" field of GitHub's collaborators/{user}/permission reports
	// it: only "admin", "write", "read" or "none" (maintain maps to write,
	// triage to read; role_name has the fine-grained role). A 404 (not a
	// collaborator, or no such user) is "none".
	Permission(repo, user string) (string, error)
	// CreatePR opens a pull request from head into base and returns its number.
	CreatePR(repo, head, base, title, body string, draft bool) (int, error)
}

const (
	// maxPages bounds pagination so a misbehaving API cannot loop forever.
	maxPages = 1000
	// maxCompareFiles is the most files the compare API ever returns; a
	// comparison listing that many may be truncated.
	maxCompareFiles = 300
)

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

// rest sends every request to an API base URL. go-gh derives its base URL
// from a host name only, so the factory builds absolute URLs itself; that
// also covers a $GITHUB_API_URL with any path.
type rest struct {
	c    *api.RESTClient
	base *url.URL // with a trailing slash
}

func (r rest) Get(path string, v any) error { return r.c.Get(r.base.String()+path, v) }

func (r rest) Post(path string, body io.Reader, v any) error {
	return r.c.Post(r.base.String()+path, body, v)
}

func (r rest) Delete(path string, v any) error { return r.c.Delete(r.base.String()+path, v) }

func (r rest) Request(method, path string, body io.Reader) (*http.Response, error) {
	return r.c.Request(method, r.base.String()+path, body)
}

type restClient struct {
	api   rest // JSON
	raw   rest // raw file contents
	org   rest // team membership (read:org)
	trees map[string][]treeEntry
	env   func(string) string
}

// NewClient builds a REST client for host. Tokens are scoped to the kind of
// host, as gh does, so a token for one instance never goes to another:
//   - github.com and *.ghe.com: $GITHUB_TOKEN, else $GH_TOKEN;
//   - GitHub Enterprise Server: $GH_ENTERPRISE_TOKEN, else
//     $GITHUB_ENTERPRISE_TOKEN; $GITHUB_TOKEN first only inside GitHub Actions
//     when the host came from $GITHUB_SERVER_URL (the run's own server);
//
// else `gh auth token --hostname <host>`. $FACTORY_ORG_TOKEN, if set, is used
// only for team membership lookups (it needs read:org), so check runs are still
// created with the main token: in Actions, the GitHub App token, since
// personal tokens cannot create check runs. On Enterprise Server it is used
// only under the same Actions condition as $GITHUB_TOKEN.
func NewClient(host ghhost.Host) (Client, error) {
	tok, err := token(host, os.Getenv, func(h string) (string, error) {
		out, err := exec.Command("gh", "auth", "token", "--hostname", h).Output()
		return string(out), err
	})
	if err != nil {
		return nil, err
	}
	return newClient(host, tok, orgToken(host, os.Getenv), nil)
}

// tokenVars lists the environment variables that may hold host's token, in order.
func tokenVars(host ghhost.Host, env func(string) string) []string {
	if !host.IsServer() {
		return []string{"GITHUB_TOKEN", "GH_TOKEN"}
	}
	vars := []string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	if host.InActions(env) {
		vars = append([]string{"GITHUB_TOKEN"}, vars...)
	}
	return vars
}

// token finds the token for host; ghAuth runs `gh auth token --hostname`.
func token(host ghhost.Host, env func(string) string, ghAuth func(host string) (string, error)) (string, error) {
	vars := tokenVars(host, env)
	for _, v := range vars {
		if t := strings.TrimSpace(env(v)); t != "" {
			return t, nil
		}
	}
	out, err := ghAuth(host.Web)
	if t := strings.TrimSpace(out); err == nil && t != "" {
		return t, nil
	}
	return "", fmt.Errorf("no GitHub token for %s: set %s, or run `gh auth login --hostname %s`", host.Web, strings.Join(vars, " or "), host.Web)
}

// orgToken returns $FACTORY_ORG_TOKEN when it may be sent to host.
func orgToken(host ghhost.Host, env func(string) string) string {
	if host.IsServer() && !host.InActions(env) {
		return ""
	}
	return strings.TrimSpace(env("FACTORY_ORG_TOKEN"))
}

// newClient builds a client for host using tok, and orgTok for team lookups
// when non-empty.
func newClient(host ghhost.Host, tok, orgTok string, transport http.RoundTripper) (*restClient, error) {
	base, err := url.Parse(host.APIBase)
	if err != nil || base.Scheme != "https" || base.Host == "" || !strings.HasSuffix(base.Path, "/") {
		return nil, fmt.Errorf("invalid GitHub API base %q", host.APIBase)
	}
	mk := func(t, accept string) (rest, error) {
		// The token goes only to the API base host (Host or its subdomains).
		c, err := api.NewRESTClient(api.ClientOptions{
			Host:      base.Hostname(),
			APIHost:   base.Hostname(),
			AuthToken: t,
			Transport: transport,
			Headers:   map[string]string{"Accept": accept},
		})
		return rest{c: c, base: base}, err
	}
	j, err := mk(tok, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	r, err := mk(tok, "application/vnd.github.raw+json")
	if err != nil {
		return nil, err
	}
	o := j
	if orgTok != "" {
		if o, err = mk(orgTok, "application/vnd.github+json"); err != nil {
			return nil, err
		}
	}
	return &restClient{api: j, raw: r, org: o, trees: map[string][]treeEntry{}, env: os.Getenv}, nil
}

func repoPath(repo string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("invalid repo %q: want owner/name", repo)
	}
	return "repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

func isStatus(err error, code int) bool {
	var he *api.HTTPError
	return errors.As(err, &he) && he.StatusCode == code
}

var nextLinkRE = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// underBase reports whether link is an https URL on the API base host (same
// port) under the API base path, without dot segments or user info.
func underBase(base *url.URL, link string) bool {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, base.Host) ||
		!strings.HasPrefix(u.Path, base.Path) {
		return false
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// getAll fetches every page of a list endpoint, appending each page's items.
// It follows only next links under the API base URL.
func getAll[T any](c rest, path string) ([]T, error) {
	var all []T
	next := c.base.String() + path
	for page := 0; next != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("%s: too many pages", path)
		}
		resp, err := c.c.Request(http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		var items []T
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		all = append(all, items...)
		next = ""
		if m := nextLinkRE.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
			if !underBase(c.base, m[1]) {
				return nil, fmt.Errorf("%s: refusing next-page link %q", path, m[1])
			}
			next = m[1]
		}
	}
	return all, nil
}

type prJSON struct {
	Number       int `json:"number"`
	ChangedFiles int `json:"changed_files"`
	Base         struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			Private bool `json:"private"`
		} `json:"repo"`
	} `json:"base"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (c *restClient) PR(repo string, n int) (PR, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return PR{}, err
	}
	var p prJSON
	if err := c.api.Get(fmt.Sprintf("%s/pulls/%d", rp, n), &p); err != nil {
		return PR{}, err
	}
	if p.Base.SHA == "" || p.Head.SHA == "" {
		return PR{}, fmt.Errorf("PR %d: response lacks base or head SHA", n)
	}
	return PR{Number: p.Number, BaseRef: p.Base.Ref, BaseSHA: p.Base.SHA, HeadSHA: p.Head.SHA,
		Private: p.Base.Repo.Private, ChangedFiles: p.ChangedFiles}, nil
}

type fileJSON struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	PreviousFilename string `json:"previous_filename"`
}

func (c *restClient) Compare(repo, base, head string) ([]gitdiff.Change, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	var cmp struct {
		Files []fileJSON `json:"files"`
	}
	// The file list is not paginated: it holds at most maxCompareFiles
	// entries, on the first page. per_page only limits the commit list.
	if err := c.api.Get(rp+"/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head)+"?per_page=1", &cmp); err != nil {
		return nil, err
	}
	if len(cmp.Files) >= maxCompareFiles {
		return nil, fmt.Errorf("comparison %s...%s lists %d files, the API maximum; refusing to evaluate a possibly partial diff", base, head, len(cmp.Files))
	}
	out := make([]gitdiff.Change, 0, len(cmp.Files))
	for _, f := range cmp.Files {
		if f.Filename == "" {
			return nil, fmt.Errorf("comparison %s...%s: file entry without a filename", base, head)
		}
		ch := gitdiff.Change{Path: f.Filename}
		switch f.Status {
		case "added", "copied":
			ch.Status = 'A'
		case "removed":
			ch.Status = 'D'
		case "modified", "changed":
			ch.Status = 'M'
		case "renamed":
			ch.Status = 'R'
			ch.OldPath = f.PreviousFilename
			if ch.OldPath == "" {
				return nil, fmt.Errorf("rename of %q without previous_filename", f.Filename)
			}
		default:
			return nil, fmt.Errorf("unknown file status %q for %q", f.Status, f.Filename)
		}
		out = append(out, ch)
	}
	return out, nil
}

// tree returns the entries of a tree object; trees are immutable, so they are cached.
func (c *restClient) tree(rp, sha string) ([]treeEntry, error) {
	if es, ok := c.trees[sha]; ok {
		return es, nil
	}
	var t struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	if err := c.api.Get(rp+"/git/trees/"+url.PathEscape(sha), &t); err != nil {
		return nil, err
	}
	if t.Truncated {
		return nil, fmt.Errorf("tree %s is truncated by the API", sha)
	}
	c.trees[sha] = t.Tree
	return t.Tree, nil
}

func (c *restClient) Entry(repo, ref, path string) (string, bool, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", false, err
	}
	var commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.api.Get(rp+"/git/commits/"+url.PathEscape(ref), &commit); err != nil {
		return "", false, err
	}
	if commit.Tree.SHA == "" {
		return "", false, fmt.Errorf("commit %s: response lacks a tree", ref)
	}
	sha := commit.Tree.SHA
	parts := strings.Split(path, "/")
	for i, name := range parts {
		if name == "" {
			return "", false, nil
		}
		entries, err := c.tree(rp, sha)
		if err != nil {
			return "", false, err
		}
		var found *treeEntry
		for j := range entries {
			if entries[j].Path == name {
				found = &entries[j]
				break
			}
		}
		if found == nil {
			return "", false, nil
		}
		if found.Mode == "" || found.Type == "" || found.SHA == "" {
			return "", false, fmt.Errorf("tree %s: incomplete entry for %q", sha, name)
		}
		if i == len(parts)-1 {
			return found.Mode + " " + found.Type + " " + found.SHA, true, nil
		}
		if found.Type != "tree" {
			return "", false, nil
		}
		sha = found.SHA
	}
	return "", false, nil
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (c *restClient) FileAt(repo, ref, path string) ([]byte, bool, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, false, err
	}
	resp, err := c.raw.Request(http.MethodGet, rp+"/contents/"+escapePath(path)+"?ref="+url.QueryEscape(ref), nil)
	if isStatus(err, http.StatusNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

func (c *restClient) Comments(repo string, n int) ([]Comment, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	cs, err := getAll[struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}](c.api, fmt.Sprintf("%s/issues/%d/comments?per_page=100", rp, n))
	if err != nil {
		return nil, err
	}
	out := make([]Comment, len(cs))
	for i, cm := range cs {
		out[i] = Comment{ID: cm.ID, Author: cm.User.Login, Body: cm.Body}
	}
	return out, nil
}

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v) // plain maps and strings cannot fail
	return bytes.NewReader(b)
}

func (c *restClient) Comment(repo string, n int, body string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	return c.api.Post(fmt.Sprintf("%s/issues/%d/comments", rp, n), jsonBody(map[string]string{"body": body}), nil)
}

func (c *restClient) UpdateComment(repo string, commentID int64, body string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	if commentID <= 0 {
		return fmt.Errorf("invalid comment id %d", commentID)
	}
	resp, err := c.api.Request(http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", rp, commentID), jsonBody(map[string]string{"body": body}))
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *restClient) UserLogin() (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	if err := c.api.Get("user", &u); err != nil {
		return "", err
	}
	if u.Login == "" {
		return "", errors.New("GET /user: response lacks a login")
	}
	return u.Login, nil
}

func (c *restClient) AuthenticatedLogin() (string, error) {
	login, err := c.UserLogin()
	if isStatus(err, http.StatusForbidden) && c.env("GITHUB_ACTIONS") == "true" {
		return ActionsBot, nil
	}
	return login, err
}

func (c *restClient) CreateCheckRun(repo, sha, name, conclusion, title, summary string) error {
	if conclusion != "success" && conclusion != "failure" {
		return fmt.Errorf("invalid check run conclusion %q", conclusion)
	}
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	return c.api.Post(rp+"/check-runs", jsonBody(map[string]any{
		"name": name, "head_sha": sha, "status": "completed", "conclusion": conclusion,
		"output": map[string]string{"title": title, "summary": summary},
	}), nil)
}

func (c *restClient) AddLabels(repo string, n int, labels ...string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	return c.api.Post(fmt.Sprintf("%s/issues/%d/labels", rp, n), jsonBody(map[string][]string{"labels": labels}), nil)
}

func (c *restClient) RemoveLabel(repo string, n int, label string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	err = c.api.Delete(fmt.Sprintf("%s/issues/%d/labels/%s", rp, n, url.PathEscape(label)), nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (c *restClient) OpenIssue(repo, title, body string, labels ...string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	if labels == nil {
		labels = []string{}
	}
	return c.api.Post(rp+"/issues", jsonBody(map[string]any{"title": title, "body": body, "labels": labels}), nil)
}

func (c *restClient) TeamMembers(team string) ([]string, error) {
	org, slug, ok := strings.Cut(team, "/")
	if !ok || org == "" || slug == "" || strings.Contains(slug, "/") {
		return nil, fmt.Errorf("invalid team %q: want org/slug", team)
	}
	ms, err := getAll[struct {
		Login string `json:"login"`
	}](c.org, "orgs/"+url.PathEscape(org)+"/teams/"+url.PathEscape(slug)+"/members?per_page=100")
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Login
	}
	return out, nil
}

func (c *restClient) CompareCommits(repo, base, head string) ([]string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	const perPage = 100
	var out []string
	for page := 1; page <= maxPages; page++ {
		var cmp struct {
			TotalCommits int `json:"total_commits"`
			Commits      []struct {
				SHA string `json:"sha"`
			} `json:"commits"`
		}
		u := fmt.Sprintf("%s/compare/%s...%s?per_page=%d&page=%d", rp, url.PathEscape(base), url.PathEscape(head), perPage, page)
		if err := c.api.Get(u, &cmp); err != nil {
			return nil, err
		}
		for _, cm := range cmp.Commits {
			if cm.SHA == "" {
				return nil, fmt.Errorf("comparison %s...%s: commit entry without a sha", base, head)
			}
			out = append(out, cm.SHA)
		}
		if len(cmp.Commits) < perPage || len(out) >= cmp.TotalCommits {
			if len(out) < cmp.TotalCommits {
				return nil, fmt.Errorf("comparison %s...%s lists %d of %d commits", base, head, len(out), cmp.TotalCommits)
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("comparison %s...%s: too many pages", base, head)
}

func (c *restClient) PRsForCommit(repo, sha string) ([]PR, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	items, err := getAll[struct {
		Number   int     `json:"number"`
		MergedAt *string `json:"merged_at"`
		Base     struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}](c.api, rp+"/commits/"+url.PathEscape(sha)+"/pulls?per_page=100")
	if err != nil {
		return nil, err
	}
	var out []PR
	for _, it := range items {
		if it.MergedAt == nil || *it.MergedAt == "" {
			continue
		}
		out = append(out, PR{Number: it.Number, BaseRef: it.Base.Ref, BaseSHA: it.Base.SHA, HeadSHA: it.Head.SHA, Merged: true})
	}
	return out, nil
}

func (c *restClient) RequiredChecks(repo, branch string) ([]string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	b := url.PathEscape(branch)
	set := map[string]bool{}
	rules, err := getAll[struct {
		Type       string `json:"type"`
		Parameters struct {
			RequiredStatusChecks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}](c.api, rp+"/rules/branches/"+b+"?per_page=100")
	if isStatus(err, http.StatusForbidden) {
		return nil, fmt.Errorf("%w: %v", ErrProtectionUnknown, err)
	}
	if err != nil && !isStatus(err, http.StatusNotFound) {
		return nil, err
	}
	for _, r := range rules {
		if r.Type != "required_status_checks" {
			continue
		}
		for _, rc := range r.Parameters.RequiredStatusChecks {
			set[rc.Context] = true
		}
	}
	var prot struct {
		RequiredStatusChecks *struct {
			Contexts []string `json:"contexts"`
			Checks   []struct {
				Context string `json:"context"`
			} `json:"checks"`
		} `json:"required_status_checks"`
	}
	err = c.api.Get(rp+"/branches/"+b+"/protection", &prot)
	switch {
	case isStatus(err, http.StatusForbidden):
		return nil, fmt.Errorf("%w: %v", ErrProtectionUnknown, err)
	case isStatus(err, http.StatusNotFound):
	case err != nil:
		return nil, err
	case prot.RequiredStatusChecks != nil:
		for _, ctx := range prot.RequiredStatusChecks.Contexts {
			set[ctx] = true
		}
		for _, ch := range prot.RequiredStatusChecks.Checks {
			set[ch.Context] = true
		}
	}
	delete(set, "")
	return slices.Sorted(maps.Keys(set)), nil
}

func (c *restClient) DefaultBranch(repo string) (string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.api.Get(rp, &r); err != nil {
		return "", err
	}
	if r.DefaultBranch == "" {
		return "", fmt.Errorf("repository %s: response lacks default_branch", repo)
	}
	return r.DefaultBranch, nil
}

func (c *restClient) Issue(repo string, n int) (Issue, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return Issue{}, err
	}
	if n <= 0 {
		return Issue{}, fmt.Errorf("invalid issue number %d", n)
	}
	var is struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		User   struct {
			Login string `json:"login"`
		} `json:"user"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	if err := c.api.Get(fmt.Sprintf("%s/issues/%d", rp, n), &is); err != nil {
		return Issue{}, err
	}
	if len(is.PullRequest) > 0 && string(is.PullRequest) != "null" {
		return Issue{}, fmt.Errorf("#%d is a pull request, not an issue", n)
	}
	if is.Number != n || is.User.Login == "" || is.State == "" {
		return Issue{}, fmt.Errorf("issue %d: response lacks number, author or state", n)
	}
	return Issue{Number: is.Number, Title: is.Title, Body: is.Body, Author: is.User.Login, State: is.State}, nil
}

// loginRE matches a GitHub login (bots carry a "[bot]" suffix).
var loginRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\[bot\])?$`)

func (c *restClient) Permission(repo, user string) (string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	if !loginRE.MatchString(user) {
		return "", fmt.Errorf("invalid GitHub login %q", user)
	}
	var p struct {
		Permission string `json:"permission"`
	}
	err = c.api.Get(rp+"/collaborators/"+url.PathEscape(user)+"/permission", &p)
	if isStatus(err, http.StatusNotFound) {
		return "none", nil
	}
	if err != nil {
		return "", err
	}
	if p.Permission == "" {
		return "", fmt.Errorf("permission of %s: response lacks a permission", user)
	}
	return p.Permission, nil
}

func (c *restClient) CreatePR(repo, head, base, title, body string, draft bool) (int, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return 0, err
	}
	var pr struct {
		Number int `json:"number"`
	}
	if err := c.api.Post(rp+"/pulls", jsonBody(map[string]any{
		"head": head, "base": base, "title": title, "body": body, "draft": draft,
	}), &pr); err != nil {
		return 0, err
	}
	if pr.Number <= 0 {
		return 0, errors.New("create PR: response lacks a number")
	}
	return pr.Number, nil
}
