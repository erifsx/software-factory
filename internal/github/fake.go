package github

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/erifsx/software-factory/internal/gitdiff"
)

// CheckRunCall records one CreateCheckRun call.
type CheckRunCall struct{ Repo, SHA, Name, Conclusion, Title, Summary string }

// IssueCall records one OpenIssue call.
type IssueCall struct {
	Repo, Title, Body string
	Labels            []string
}

// CreatePRCall records one CreatePR call.
type CreatePRCall struct {
	Repo, Head, Base, Title, Body string
	Draft                         bool
}

// Fake is an in-memory Client for tests. Maps are keyed by Key(repo, n) for
// PR data, by repo+"@"+base+"..."+head for comparisons and by
// repo+"@"+ref+":"+path for file contents and modes.
type Fake struct {
	PRs        map[string]PR
	Diffs      map[string][]gitdiff.Change
	Contents   map[string][]byte
	Modes      map[string]string // "<mode> <type>"; default "100644 blob"
	PRComments map[string][]Comment
	Login      string // author of comments posted through Comment; UserLogin's and AuthenticatedLogin's answer
	Labels     map[string][]string
	Teams      map[string][]string
	Commits    map[string][]string // compare key -> commit SHAs
	CommitPRs  map[string][]PR     // repo@sha -> merged PRs containing it
	DefaultBr  map[string]string   // repo -> default branch; "main" if unset
	Required   map[string][]string // repo@branch -> required status check contexts
	CheckRuns  []CheckRunCall
	Issues     []IssueCall
	IssueData  map[string]Issue  // Key(repo, n) -> issue, for Issue
	Perms      map[string]string // repo+"@"+user -> permission; "none" if unset
	CreatedPRs []CreatePRCall
	Posted     []string // bodies posted through Comment
	Updated    []string // bodies set through UpdateComment
	nextID     int64
	Calls      []string // method names, in call order
	Err        map[string]error
	// Hook, when set, runs at the start of every method with its name.
	Hook func(method string)
}

// NewFake returns an empty Fake.
func NewFake() *Fake {
	return &Fake{
		PRs:        map[string]PR{},
		Diffs:      map[string][]gitdiff.Change{},
		Contents:   map[string][]byte{},
		Modes:      map[string]string{},
		PRComments: map[string][]Comment{},
		Labels:     map[string][]string{},
		Teams:      map[string][]string{},
		Commits:    map[string][]string{},
		CommitPRs:  map[string][]PR{},
		Required:   map[string][]string{},
		DefaultBr:  map[string]string{},
		IssueData:  map[string]Issue{},
		Perms:      map[string]string{},
		Err:        map[string]error{},
	}
}

// Key identifies a PR in the Fake's maps.
func Key(repo string, n int) string { return fmt.Sprintf("%s#%d", repo, n) }

func contentKey(repo, ref, path string) string { return repo + "@" + ref + ":" + path }

func compareKey(repo, base, head string) string { return repo + "@" + base + "..." + head }

// AddPR sets (or replaces) a PR and the files changed between its base and head SHAs.
func (f *Fake) AddPR(repo string, pr PR, changes ...gitdiff.Change) {
	f.PRs[Key(repo, pr.Number)] = pr
	f.Diffs[compareKey(repo, pr.BaseSHA, pr.HeadSHA)] = changes
}

// AddRange sets the commits and changed files between before and after.
func (f *Fake) AddRange(repo, before, after string, commits []string, changes ...gitdiff.Change) {
	f.Commits[compareKey(repo, before, after)] = commits
	f.Diffs[compareKey(repo, before, after)] = changes
}

// AddCommitPRs sets the merged PRs PRsForCommit returns for sha.
func (f *Fake) AddCommitPRs(repo, sha string, prs ...PR) {
	f.CommitPRs[repo+"@"+sha] = prs
}

// SetFile sets the content of path at ref as a regular file.
func (f *Fake) SetFile(repo, ref, path, content string) {
	f.SetEntry(repo, ref, path, "100644 blob", content)
}

// SetEntry sets path at ref with a mode and type such as "120000 blob" (the
// content is then the link target) or "160000 commit" (the content is the oid).
func (f *Fake) SetEntry(repo, ref, path, modeType, content string) {
	f.Contents[contentKey(repo, ref, path)] = []byte(content)
	f.Modes[contentKey(repo, ref, path)] = modeType
}

func (f *Fake) call(name string) error {
	f.Calls = append(f.Calls, name)
	if f.Hook != nil {
		f.Hook(name)
	}
	return f.Err[name]
}

func (f *Fake) PR(repo string, n int) (PR, error) {
	if err := f.call("PR"); err != nil {
		return PR{}, err
	}
	pr, ok := f.PRs[Key(repo, n)]
	if !ok {
		return PR{}, fmt.Errorf("PR %s not found", Key(repo, n))
	}
	return pr, nil
}

func (f *Fake) Compare(repo, base, head string) ([]gitdiff.Change, error) {
	if err := f.call("Compare"); err != nil {
		return nil, err
	}
	d, ok := f.Diffs[compareKey(repo, base, head)]
	if !ok {
		return nil, fmt.Errorf("no comparison %s", compareKey(repo, base, head))
	}
	return slices.Clone(d), nil
}

func (f *Fake) Entry(repo, ref, path string) (string, bool, error) {
	if err := f.call("Entry"); err != nil {
		return "", false, err
	}
	k := contentKey(repo, ref, path)
	b, ok := f.Contents[k]
	if !ok {
		return "", false, nil
	}
	mt := f.Modes[k]
	if mt == "" {
		mt = "100644 blob"
	}
	if mt == "160000 commit" {
		return mt + " " + string(b), true, nil
	}
	sum := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(b), b)))
	return mt + " " + hex.EncodeToString(sum[:]), true, nil
}

func (f *Fake) FileAt(repo, ref, path string) ([]byte, bool, error) {
	if err := f.call("FileAt"); err != nil {
		return nil, false, err
	}
	b, ok := f.Contents[contentKey(repo, ref, path)]
	return slices.Clone(b), ok, nil
}

// AddComment adds a comment by author to PR n without recording a call and
// returns its ID.
func (f *Fake) AddComment(repo string, n int, author, body string) int64 {
	f.nextID++
	f.PRComments[Key(repo, n)] = append(f.PRComments[Key(repo, n)], Comment{ID: f.nextID, Author: author, Body: body})
	return f.nextID
}

func (f *Fake) Comments(repo string, n int) ([]Comment, error) {
	if err := f.call("Comments"); err != nil {
		return nil, err
	}
	return slices.Clone(f.PRComments[Key(repo, n)]), nil
}

func (f *Fake) Comment(repo string, n int, body string) error {
	if err := f.call("Comment"); err != nil {
		return err
	}
	f.Posted = append(f.Posted, body)
	f.AddComment(repo, n, f.Login, body)
	return nil
}

func (f *Fake) UpdateComment(repo string, commentID int64, body string) error {
	if err := f.call("UpdateComment"); err != nil {
		return err
	}
	for k, cs := range f.PRComments {
		if !strings.HasPrefix(k, repo+"#") {
			continue
		}
		for i := range cs {
			if cs[i].ID == commentID {
				cs[i].Body = body
				f.Updated = append(f.Updated, body)
				return nil
			}
		}
	}
	return fmt.Errorf("comment %d not found in %s", commentID, repo)
}

func (f *Fake) UserLogin() (string, error) {
	if err := f.call("UserLogin"); err != nil {
		return "", err
	}
	if f.Login == "" {
		return "", errors.New("fake: no Login set")
	}
	return f.Login, nil
}

func (f *Fake) AuthenticatedLogin() (string, error) {
	if err := f.call("AuthenticatedLogin"); err != nil {
		return "", err
	}
	if f.Login == "" {
		return "", errors.New("fake: no Login set")
	}
	return f.Login, nil
}

func (f *Fake) CreateCheckRun(repo, sha, name, conclusion, title, summary string) error {
	if err := f.call("CreateCheckRun"); err != nil {
		return err
	}
	f.CheckRuns = append(f.CheckRuns, CheckRunCall{repo, sha, name, conclusion, title, summary})
	return nil
}

func (f *Fake) AddLabels(repo string, n int, labels ...string) error {
	if err := f.call("AddLabels"); err != nil {
		return err
	}
	k := Key(repo, n)
	for _, l := range labels {
		if !slices.Contains(f.Labels[k], l) {
			f.Labels[k] = append(f.Labels[k], l)
		}
	}
	return nil
}

func (f *Fake) RemoveLabel(repo string, n int, label string) error {
	if err := f.call("RemoveLabel"); err != nil {
		return err
	}
	k := Key(repo, n)
	f.Labels[k] = slices.DeleteFunc(f.Labels[k], func(l string) bool { return l == label })
	return nil
}

func (f *Fake) OpenIssue(repo, title, body string, labels ...string) error {
	if err := f.call("OpenIssue"); err != nil {
		return err
	}
	f.Issues = append(f.Issues, IssueCall{repo, title, body, labels})
	return nil
}

func (f *Fake) TeamMembers(team string) ([]string, error) {
	if err := f.call("TeamMembers"); err != nil {
		return nil, err
	}
	return slices.Clone(f.Teams[team]), nil
}

func (f *Fake) CompareCommits(repo, base, head string) ([]string, error) {
	if err := f.call("CompareCommits"); err != nil {
		return nil, err
	}
	c, ok := f.Commits[compareKey(repo, base, head)]
	if !ok {
		return nil, fmt.Errorf("no comparison %s", compareKey(repo, base, head))
	}
	return slices.Clone(c), nil
}

func (f *Fake) PRsForCommit(repo, sha string) ([]PR, error) {
	if err := f.call("PRsForCommit"); err != nil {
		return nil, err
	}
	return slices.Clone(f.CommitPRs[repo+"@"+sha]), nil
}

func (f *Fake) RequiredChecks(repo, branch string) ([]string, error) {
	if err := f.call("RequiredChecks"); err != nil {
		return nil, err
	}
	return slices.Clone(f.Required[repo+"@"+branch]), nil
}

func (f *Fake) DefaultBranch(repo string) (string, error) {
	if err := f.call("DefaultBranch"); err != nil {
		return "", err
	}
	if b := f.DefaultBr[repo]; b != "" {
		return b, nil
	}
	return "main", nil
}

// AddIssue sets (or replaces) an issue returned by Issue.
func (f *Fake) AddIssue(repo string, is Issue) { f.IssueData[Key(repo, is.Number)] = is }

// SetPermission sets user's permission on repo.
func (f *Fake) SetPermission(repo, user, perm string) { f.Perms[repo+"@"+user] = perm }

func (f *Fake) Issue(repo string, n int) (Issue, error) {
	if err := f.call("Issue"); err != nil {
		return Issue{}, err
	}
	is, ok := f.IssueData[Key(repo, n)]
	if !ok {
		return Issue{}, fmt.Errorf("issue %s not found", Key(repo, n))
	}
	return is, nil
}

func (f *Fake) Permission(repo, user string) (string, error) {
	if err := f.call("Permission"); err != nil {
		return "", err
	}
	if p, ok := f.Perms[repo+"@"+user]; ok {
		return p, nil
	}
	return "none", nil
}

func (f *Fake) CreatePR(repo, head, base, title, body string, draft bool) (int, error) {
	if err := f.call("CreatePR"); err != nil {
		return 0, err
	}
	f.CreatedPRs = append(f.CreatedPRs, CreatePRCall{repo, head, base, title, body, draft})
	return 100 + len(f.CreatedPRs), nil
}
