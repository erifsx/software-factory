// Package github is the factory's narrow view of the GitHub REST API.
package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/cli/go-gh/v2/pkg/api"

	"software-factory/internal/gitdiff"
)

// PR is the subset of a pull request the factory needs.
type PR struct {
	Number                    int
	BaseRef, BaseSHA, HeadSHA string
	Private                   bool
}

// Client is the GitHub API surface used by the factory. Repos are "owner/name".
type Client interface {
	PR(repo string, n int) (PR, error)
	// PRFiles lists every changed file (path, old path, status; no lines).
	// It errors rather than return a truncated list.
	PRFiles(repo string, n int) ([]gitdiff.Change, error)
	// FileAt returns the content of path at ref; ok is false if it does not exist.
	FileAt(repo, ref, path string) ([]byte, bool, error)
	Comments(repo string, n int) ([]string, error)
	Comment(repo string, n int, body string) error
	SetStatus(repo, sha, context, state, description string) error // state: success|failure|pending
	AddLabels(repo string, n int, labels ...string) error
	// RemoveLabel removes label from the PR; a label that is not present is not an error.
	RemoveLabel(repo string, n int, label string) error
	OpenIssue(repo, title, body string, labels ...string) error
	TeamMembers(team string) ([]string, error) // team is "org/slug"
}

// maxPages bounds pagination so a misbehaving API cannot loop forever.
const maxPages = 1000

type restClient struct {
	api *api.RESTClient // JSON
	raw *api.RESTClient // raw file contents
}

// NewClient builds a REST client for github.com. The token comes from
// $GITHUB_TOKEN, else $GH_TOKEN, else `gh auth token`.
func NewClient() (Client, error) {
	tok, err := token()
	if err != nil {
		return nil, err
	}
	return newClient(tok, nil)
}

func token() (string, error) {
	for _, v := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if t := strings.TrimSpace(os.Getenv(v)); t != "" {
			return t, nil
		}
	}
	out, err := exec.Command("gh", "auth", "token").Output()
	if t := strings.TrimSpace(string(out)); err == nil && t != "" {
		return t, nil
	}
	return "", errors.New("no GitHub token: set GITHUB_TOKEN or GH_TOKEN, or run `gh auth login`")
}

func newClient(tok string, transport http.RoundTripper) (*restClient, error) {
	opts := func(accept string) api.ClientOptions {
		return api.ClientOptions{
			Host:      "github.com",
			AuthToken: tok,
			Transport: transport,
			Headers:   map[string]string{"Accept": accept},
		}
	}
	j, err := api.NewRESTClient(opts("application/vnd.github+json"))
	if err != nil {
		return nil, err
	}
	r, err := api.NewRESTClient(opts("application/vnd.github.raw+json"))
	if err != nil {
		return nil, err
	}
	return &restClient{api: j, raw: r}, nil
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

// getAll fetches every page of a list endpoint, appending each page's items.
func getAll[T any](c *api.RESTClient, path string) ([]T, error) {
	var all []T
	next := path
	for page := 0; next != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("%s: too many pages", path)
		}
		resp, err := c.Request(http.MethodGet, next, nil)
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

func (c *restClient) getPR(repo string, n int) (prJSON, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return prJSON{}, err
	}
	var p prJSON
	if err := c.api.Get(fmt.Sprintf("%s/pulls/%d", rp, n), &p); err != nil {
		return prJSON{}, err
	}
	if p.Base.SHA == "" || p.Head.SHA == "" {
		return prJSON{}, fmt.Errorf("PR %d: response lacks base or head SHA", n)
	}
	return p, nil
}

func (c *restClient) PR(repo string, n int) (PR, error) {
	p, err := c.getPR(repo, n)
	if err != nil {
		return PR{}, err
	}
	return PR{Number: p.Number, BaseRef: p.Base.Ref, BaseSHA: p.Base.SHA, HeadSHA: p.Head.SHA, Private: p.Base.Repo.Private}, nil
}

type fileJSON struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	PreviousFilename string `json:"previous_filename"`
}

func (c *restClient) PRFiles(repo string, n int) ([]gitdiff.Change, error) {
	p, err := c.getPR(repo, n)
	if err != nil {
		return nil, err
	}
	rp, _ := repoPath(repo)
	files, err := getAll[fileJSON](c.api, fmt.Sprintf("%s/pulls/%d/files?per_page=100", rp, n))
	if err != nil {
		return nil, err
	}
	if len(files) < p.ChangedFiles {
		return nil, fmt.Errorf("PR %d changes %d files but the API listed only %d; refusing to evaluate a partial diff", n, p.ChangedFiles, len(files))
	}
	out := make([]gitdiff.Change, 0, len(files))
	for _, f := range files {
		if f.Filename == "" {
			return nil, fmt.Errorf("PR %d: file entry without a filename", n)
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
				return nil, fmt.Errorf("PR %d: rename of %q without previous_filename", n, f.Filename)
			}
		default:
			return nil, fmt.Errorf("PR %d: unknown file status %q for %q", n, f.Status, f.Filename)
		}
		out = append(out, ch)
	}
	return out, nil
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

func (c *restClient) Comments(repo string, n int) ([]string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	cs, err := getAll[struct {
		Body string `json:"body"`
	}](c.api, fmt.Sprintf("%s/issues/%d/comments?per_page=100", rp, n))
	if err != nil {
		return nil, err
	}
	out := make([]string, len(cs))
	for i, cm := range cs {
		out[i] = cm.Body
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

func (c *restClient) SetStatus(repo, sha, context, state, description string) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	return c.api.Post(rp+"/statuses/"+url.PathEscape(sha), jsonBody(map[string]string{
		"state": state, "context": context, "description": description,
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
	}](c.api, "orgs/"+url.PathEscape(org)+"/teams/"+url.PathEscape(slug)+"/members?per_page=100")
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Login
	}
	return out, nil
}
