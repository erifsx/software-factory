package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/erifsx/software-factory/internal/ghhost"
	"github.com/erifsx/software-factory/internal/gitdiff"
)

// toServer sends every request to srv, whatever host it names.
type toServer struct{ srv *httptest.Server }

func (t toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme = "http"
	r.URL.Host = strings.TrimPrefix(t.srv.URL, "http://")
	return http.DefaultTransport.RoundTrip(r)
}

func testClient(t *testing.T, h http.HandlerFunc) *restClient {
	t.Helper()
	return testClientAt(t, ghhost.ForHost("github.com"), h)
}

func testClientAt(t *testing.T, host ghhost.Host, h http.HandlerFunc) *restClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := newClient(host, "tok", "", toServer{srv})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const prBody = `{"number":7,"changed_files":4,"base":{"ref":"main","sha":"b1","repo":{"private":true}},"head":{"sha":"h1"}}`

// compareHandler serves PR 7 and a comparison b1...h1 listing n files.
func compareHandler(t *testing.T, n int) http.HandlerFunc {
	statuses := []string{"added", "removed", "modified", "renamed", "copied", "changed"}
	return func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "token tok" {
			t.Errorf("authorization %q", got)
		}
		switch r.URL.Path {
		case "/repos/acme/widgets/pulls/7":
			fmt.Fprint(w, prBody)
		case "/repos/acme/widgets/compare/b1...h1":
			var items []string
			for i := 0; i < n; i++ {
				items = append(items, fmt.Sprintf(`{"filename":"f%d","status":%q,"previous_filename":"old%d"}`, i, statuses[i%len(statuses)], i))
			}
			fmt.Fprintf(w, `{"files":[%s]}`, strings.Join(items, ","))
		default:
			http.NotFound(w, r)
		}
	}
}

func TestCompareMapsStatus(t *testing.T) {
	c := testClient(t, compareHandler(t, 6))
	got, err := c.Compare("acme/widgets", "b1", "h1")
	if err != nil {
		t.Fatal(err)
	}
	want := []gitdiff.Change{
		{Path: "f0", Status: 'A'}, {Path: "f1", Status: 'D'}, {Path: "f2", Status: 'M'},
		{Path: "f3", OldPath: "old3", Status: 'R'}, {Path: "f4", Status: 'A'}, {Path: "f5", Status: 'M'},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	pr, err := c.PR("acme/widgets", 7)
	if err != nil || pr != (PR{Number: 7, BaseRef: "main", BaseSHA: "b1", HeadSHA: "h1", Private: true, ChangedFiles: 4}) {
		t.Fatalf("pr %+v err %v", pr, err)
	}
}

func TestCompareFailsClosedAtAPICap(t *testing.T) {
	c := testClient(t, compareHandler(t, 300))
	if _, err := c.Compare("acme/widgets", "b1", "h1"); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("want truncation error, got %v", err)
	}
}

func TestEntryWalksTrees(t *testing.T) {
	trees := map[string]string{
		"root": `{"tree":[{"path":".factory","mode":"040000","type":"tree","sha":"t1"},{"path":"link","mode":"120000","type":"blob","sha":"l1"}]}`,
		"t1":   `{"tree":[{"path":"a b.json","mode":"100755","type":"blob","sha":"o1"},{"path":"sub","mode":"160000","type":"commit","sha":"c1"}]}`,
		"big":  `{"tree":[],"truncated":true}`,
	}
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/widgets/git/commits/h1":
			fmt.Fprint(w, `{"tree":{"sha":"root"}}`)
		case r.URL.Path == "/repos/acme/widgets/git/commits/h2":
			fmt.Fprint(w, `{"tree":{"sha":"big"}}`)
		case strings.HasPrefix(r.URL.Path, "/repos/acme/widgets/git/trees/"):
			if b, ok := trees[strings.TrimPrefix(r.URL.Path, "/repos/acme/widgets/git/trees/")]; ok {
				fmt.Fprint(w, b)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	for path, want := range map[string]string{
		".factory/a b.json": "100755 blob o1",
		".factory/sub":      "160000 commit c1",
		"link":              "120000 blob l1",
		".factory":          "040000 tree t1",
		"link/x":            "",
		".factory/nope":     "",
		"nope/x":            "",
	} {
		got, ok, err := c.Entry("acme/widgets", "h1", path)
		if err != nil || got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v %v, want %q", path, got, ok, err, want)
		}
	}
	if _, _, err := c.Entry("acme/widgets", "h2", "x"); err == nil {
		t.Error("truncated tree: want error")
	}
}

func TestGetAllRefusesForeignNextLink(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://evil.example/orgs/acme/teams/platform/members?page=2>; rel="next"`)
		fmt.Fprint(w, `[{"login":"alice"}]`)
	})
	if _, err := c.TeamMembers("acme/platform"); err == nil || !strings.Contains(err.Error(), "next-page link") {
		t.Fatalf("want refusal, got %v", err)
	}
}

func TestGHESNextLinks(t *testing.T) {
	ghes := ghhost.ForHost("ghes.corp")
	for next, ok := range map[string]bool{
		"https://ghes.corp/api/v3/orgs/acme/teams/platform/members?page=2":            true,
		"https://GHES.corp/api/v3/orgs/acme/teams/platform/members?page=2":            true,
		"https://evil/api/v3/orgs/acme/teams/platform/members?page=2":                 false,
		"https://ghes.corp/other/orgs/acme/teams/platform/members?page=2":             false,
		"https://ghes.corp/api/v3/../../other/x?page=2":                               false,
		"http://ghes.corp/api/v3/orgs/acme/teams/platform/members?page=2":             false,
		"https://ghes.corp:8443/api/v3/orgs/acme/teams/platform/members?page=2":       false,
		"https://u@ghes.corp/api/v3/orgs/acme/teams/platform/members?page=2":          false,
		"https://api.github.com/orgs/acme/teams/platform/members?per_page=100&page=2": false,
	} {
		var paths []string
		c := testClientAt(t, ghes, func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", "<"+next+`>; rel="next"`)
				fmt.Fprint(w, `[{"login":"alice"}]`)
				return
			}
			fmt.Fprint(w, `[{"login":"bob"}]`)
		})
		got, err := c.TeamMembers("acme/platform")
		if paths[0] != "/api/v3/orgs/acme/teams/platform/members" {
			t.Errorf("first request path %q", paths[0])
		}
		if ok && (err != nil || strings.Join(got, ",") != "alice,bob") {
			t.Errorf("%s: got %v %v", next, got, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "next-page link")) {
			t.Errorf("%s: want refusal, got %v %v", next, got, err)
		}
	}
}

func TestGHESRequestsUseAPIBase(t *testing.T) {
	c := testClientAt(t, ghhost.ForHost("ghes.corp:8443"), func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "ghes.corp:8443" || r.URL.Path != "/api/v3/repos/acme/widgets" {
			t.Errorf("request %s %s", r.Host, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "token tok" {
			t.Errorf("authorization %q", got)
		}
		fmt.Fprint(w, `{"default_branch":"trunk"}`)
	})
	if b, err := c.DefaultBranch("acme/widgets"); err != nil || b != "trunk" {
		t.Fatalf("got %v %v", b, err)
	}
}

func TestToken(t *testing.T) {
	actions := map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_TOKEN": "a", "GH_ENTERPRISE_TOKEN": "e"}
	for name, tc := range map[string]struct {
		host    ghhost.Host
		env     map[string]string
		gh      string
		want    string
		wantArg string
	}{
		"github token":         {ghhost.ForHost("github.com"), map[string]string{"GITHUB_TOKEN": "a", "GH_TOKEN": "b"}, "c", "a", ""},
		"gh token":             {ghhost.ForHost("github.com"), map[string]string{"GH_TOKEN": "b", "GH_ENTERPRISE_TOKEN": "e"}, "c", "b", ""},
		"enterprise ignored":   {ghhost.ForHost("github.com"), map[string]string{"GH_ENTERPRISE_TOKEN": "e"}, "c", "c", "github.com"},
		"ghe.com github token": {ghhost.ForHost("acme.ghe.com"), map[string]string{"GITHUB_TOKEN": "a"}, "c", "a", ""},
		"ghe.com no ent vars":  {ghhost.ForHost("acme.ghe.com"), map[string]string{"GH_ENTERPRISE_TOKEN": "e"}, "c", "c", "acme.ghe.com"},
		"ghes ignores github token": {ghhost.ForHost("ghes.corp"), map[string]string{"GITHUB_TOKEN": "a", "GH_TOKEN": "b", "GH_ENTERPRISE_TOKEN": "e"},
			"c", "e", ""},
		"ghes github token only via gh": {ghhost.ForHost("ghes.corp"), map[string]string{"GITHUB_TOKEN": "a", "GH_TOKEN": "b"}, "c", "c", "ghes.corp"},
		"github enterprise":             {ghhost.ForHost("ghes.corp"), map[string]string{"GITHUB_ENTERPRISE_TOKEN": "f"}, "c", "f", ""},
		"gh auth for ghes":              {ghhost.ForHost("ghes.corp:8443"), nil, "c\n", "c", "ghes.corp:8443"},
		"none":                          {ghhost.ForHost("ghes.corp"), map[string]string{"GITHUB_TOKEN": "a"}, "", "", "ghes.corp"},
		"actions server url":            {ghhost.Host{Web: "ghes.corp", APIBase: "https://ghes.corp/api/v3/", Source: ghhost.SourceServerURL}, actions, "c", "a", ""},
		"actions but host from origin": {ghhost.Host{Web: "ghes.corp", APIBase: "https://ghes.corp/api/v3/", Source: ghhost.SourceOrigin},
			map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_TOKEN": "a"}, "", "", "ghes.corp"},
		"gitlab origin": {ghhost.Host{Web: "gitlab.com", APIBase: "https://gitlab.com/api/v3/", Source: ghhost.SourceOrigin},
			map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_TOKEN": "a", "GH_TOKEN": "b"}, "", "", "gitlab.com"},
	} {
		var hostArg string
		got, err := token(tc.host, func(k string) string { return tc.env[k] }, func(h string) (string, error) {
			hostArg = h
			if tc.gh == "" {
				return "", errors.New("not logged in")
			}
			return tc.gh, nil
		})
		if got != tc.want || hostArg != tc.wantArg || (tc.want == "") != (err != nil) {
			t.Errorf("%s: got %q %v (gh --hostname %q)", name, got, err, hostArg)
		}
	}
}

func TestOrgTokenScoping(t *testing.T) {
	inActions := map[string]string{"GITHUB_ACTIONS": "true", "FACTORY_ORG_TOKEN": "o"}
	srv := ghhost.Host{Web: "ghes.corp", APIBase: "https://ghes.corp/api/v3/", Source: ghhost.SourceServerURL}
	for name, tc := range map[string]struct {
		host ghhost.Host
		env  map[string]string
		want string
	}{
		"github.com":          {ghhost.ForHost("github.com"), map[string]string{"FACTORY_ORG_TOKEN": "o"}, "o"},
		"ghes outside":        {ghhost.ForHost("ghes.corp"), map[string]string{"FACTORY_ORG_TOKEN": "o"}, ""},
		"ghes actions":        {srv, inActions, "o"},
		"ghes actions origin": {ghhost.Host{Web: "ghes.corp", Source: ghhost.SourceOrigin}, inActions, ""},
	} {
		if got := orgToken(tc.host, func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

func TestFileAtRawAndMissing(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() == "/repos/acme/widgets/contents/dir/a%20b.txt" && r.URL.Query().Get("ref") == "h1" {
			if !strings.Contains(r.Header.Get("Accept"), "raw") {
				t.Errorf("accept %q", r.Header.Get("Accept"))
			}
			w.Write([]byte("content"))
			return
		}
		http.NotFound(w, r)
	})
	b, ok, err := c.FileAt("acme/widgets", "h1", "dir/a b.txt")
	if err != nil || !ok || string(b) != "content" {
		t.Fatalf("got %q %v %v", b, ok, err)
	}
	if b, ok, err := c.FileAt("acme/widgets", "h1", "nope"); err != nil || ok || b != nil {
		t.Fatalf("missing: got %q %v %v", b, ok, err)
	}
}

func TestFileAtServerErrorIsError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) })
	if _, _, err := c.FileAt("acme/widgets", "h1", "x"); err == nil {
		t.Fatal("want error")
	}
}

func TestRemoveLabelIgnoresNotFound(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.EscapedPath() != "/repos/acme/widgets/issues/7/labels/factory:frame-unsigned" {
			t.Errorf("%s %s", r.Method, r.URL.EscapedPath())
		}
		http.NotFound(w, r)
	})
	if err := c.RemoveLabel("acme/widgets", 7, "factory:frame-unsigned"); err != nil {
		t.Fatal(err)
	}
}

func TestTeamMembersPaginates(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/orgs/acme/teams/platform/members" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<https://api.github.com/orgs/acme/teams/platform/members?per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[{"login":"alice"}]`)
			return
		}
		fmt.Fprint(w, `[{"login":"bob"}]`)
	})
	got, err := c.TeamMembers("acme/platform")
	if err != nil || strings.Join(got, ",") != "alice,bob" {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestCreateCheckRun(t *testing.T) {
	var got map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/acme/widgets/check-runs" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":1}`)
	})
	if err := c.CreateCheckRun("acme/widgets", "h1", "factory/frame", "failure", "unsigned: a", "- `a`"); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"name": "factory/frame", "head_sha": "h1", "status": "completed", "conclusion": "failure",
		"output": map[string]any{"title": "unsigned: a", "summary": "- `a`"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body %v", got)
	}
	if err := c.CreateCheckRun("acme/widgets", "h1", "factory/frame", "pending", "t", "s"); err == nil {
		t.Fatal("accepted conclusion pending")
	}
}

func TestOrgTokenOnlyForTeams(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/orgs/acme/teams/platform/members":
			if auth != "token orgtok" {
				t.Errorf("team lookup used %q", auth)
			}
			fmt.Fprint(w, `[{"login":"alice"}]`)
		case "/repos/acme/widgets/check-runs":
			if auth != "token tok" {
				t.Errorf("check run used %q", auth)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := newClient(ghhost.ForHost("github.com"), "tok", "orgtok", toServer{srv})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.TeamMembers("acme/platform"); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateCheckRun("acme/widgets", "h1", "factory/frame", "success", "t", "s"); err != nil {
		t.Fatal(err)
	}
}

func protectionServer(t *testing.T, rules, classic string, classicStatus int) *restClient {
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/widgets/rules/branches/main":
			if rules == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, rules)
		case "/repos/acme/widgets/branches/main/protection":
			if classicStatus != 200 {
				w.WriteHeader(classicStatus)
				fmt.Fprint(w, `{"message":"x"}`)
				return
			}
			fmt.Fprint(w, classic)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestRequiredChecks(t *testing.T) {
	const rsc = `{"type":"required_status_checks","parameters":{"strict_required_status_checks_policy":true,` +
		`"required_status_checks":[{"context":"factory/frame","integration_id":15368},{"context":"ci"}]}}`
	for name, tc := range map[string]struct {
		rules, classic string
		status         int
		want           []string
		wantErr        bool
		unknown        bool
	}{
		"ruleset":        {rules: `[{"type":"pull_request"},` + rsc + `]`, status: 404, want: []string{"ci", "factory/frame"}},
		"ruleset no rsc": {rules: `[{"type":"pull_request"}]`, status: 404},
		"classic contexts": {classic: `{"required_status_checks":{"contexts":["factory/frame"]}}`, status: 200,
			want: []string{"factory/frame"}},
		"classic checks": {classic: `{"required_status_checks":{"contexts":[],"checks":[{"context":"ci","app_id":15368}]}}`, status: 200,
			want: []string{"ci"}},
		"both merged": {rules: `[` + rsc + `]`, classic: `{"required_status_checks":{"contexts":["ci","ci-frame-tripwire"]}}`, status: 200,
			want: []string{"ci", "ci-frame-tripwire", "factory/frame"}},
		"classic no rsc": {classic: `{"required_pull_request_reviews":{}}`, status: 200},
		"classic null":   {classic: `{"required_status_checks":null}`, status: 200},
		"both 404":       {status: 404},
		"classic 500":    {status: 500, wantErr: true},
		"classic 403":    {status: 403, wantErr: true, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := protectionServer(t, tc.rules, tc.classic, tc.status).RequiredChecks("acme/widgets", "main")
			if (err != nil) != tc.wantErr || !reflect.DeepEqual(got, tc.want) && len(got)+len(tc.want) > 0 {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
			if errors.Is(err, ErrProtectionUnknown) != tc.unknown {
				t.Fatalf("ErrProtectionUnknown = %v, want %v (%v)", !tc.unknown, tc.unknown, err)
			}
		})
	}
}

// Rules are paginated: a required check on a later page still counts.
func TestRequiredChecksPaginatesRules(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/widgets/rules/branches/main" && r.URL.Query().Get("page") == "":
			w.Header().Set("Link", `<https://api.github.com/repos/acme/widgets/rules/branches/main?per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[{"type":"pull_request"}]`)
		case r.URL.Path == "/repos/acme/widgets/rules/branches/main":
			fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"factory/frame"}]}}]`)
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.RequiredChecks("acme/widgets", "main")
	if err != nil || !reflect.DeepEqual(got, []string{"factory/frame"}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestRequiredChecksRulesForbidden(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, `{"message":"x"}`)
	})
	if _, err := c.RequiredChecks("acme/widgets", "main"); !errors.Is(err, ErrProtectionUnknown) {
		t.Fatalf("got %v", err)
	}
}

func TestDefaultBranch(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widgets" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"default_branch":"trunk"}`)
	})
	if b, err := c.DefaultBranch("acme/widgets"); err != nil || b != "trunk" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestPRsForCommitKeepsMerged(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widgets/commits/abc/pulls" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"number":1,"merged_at":null,"base":{"ref":"main","sha":"b"},"head":{"sha":"h"}},`+
			`{"number":2,"merged_at":"2026-01-01T00:00:00Z","base":{"ref":"main","sha":"b2"},"head":{"sha":"h2"}}]`)
	})
	got, err := c.PRsForCommit("acme/widgets", "abc")
	want := []PR{{Number: 2, BaseRef: "main", BaseSHA: "b2", HeadSHA: "h2", Merged: true}}
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestCompareCommitsPaginates(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widgets/compare/b...h" {
			http.NotFound(w, r)
			return
		}
		n := 100
		if r.URL.Query().Get("page") == "2" {
			n = 5
		}
		var items []string
		for i := 0; i < n; i++ {
			items = append(items, fmt.Sprintf(`{"sha":"p%s-%d"}`, r.URL.Query().Get("page"), i))
		}
		fmt.Fprintf(w, `{"total_commits":105,"commits":[%s]}`, strings.Join(items, ","))
	})
	got, err := c.CompareCommits("acme/widgets", "b", "h")
	if err != nil || len(got) != 105 || got[0] != "p1-0" || got[104] != "p2-4" {
		t.Fatalf("len %d err %v", len(got), err)
	}
}

func TestCommentsCarryAuthor(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widgets/issues/7/comments" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"id":11,"body":"one","user":{"login":"alice"}},{"id":12,"body":"two","user":{"login":"bob"}}]`)
	})
	got, err := c.Comments("acme/widgets", 7)
	if err != nil || !reflect.DeepEqual(got, []Comment{{ID: 11, Author: "alice", Body: "one"}, {ID: 12, Author: "bob", Body: "two"}}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestUpdateCommentPatches(t *testing.T) {
	var method, path, body string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, body = r.Method, r.URL.Path, string(b)
		fmt.Fprint(w, `{}`)
	})
	if err := c.UpdateComment("acme/widgets", 42, "new body"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/repos/acme/widgets/issues/comments/42" || body != `{"body":"new body"}` {
		t.Fatalf("%s %s %s", method, path, body)
	}
	if err := c.UpdateComment("acme/widgets", 0, "x"); err == nil {
		t.Fatal("want an error for comment id 0")
	}
}

func TestUpdateCommentHTTPError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"nope"}`, http.StatusForbidden)
	})
	if err := c.UpdateComment("acme/widgets", 42, "x"); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("want 403, got %v", err)
	}
}

func TestAuthenticatedLogin(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"login":"alice"}`)
	})
	if got, err := c.AuthenticatedLogin(); err != nil || got != "alice" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAuthenticatedLoginActionsTokenFallsBackToBot(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
	})
	c.env = func(k string) string {
		if k == "GITHUB_ACTIONS" {
			return "true"
		}
		return ""
	}
	if got, err := c.AuthenticatedLogin(); err != nil || got != ActionsBot {
		t.Fatalf("got %q, %v", got, err)
	}
	// UserLogin never falls back, even inside Actions.
	if got, err := c.UserLogin(); err == nil {
		t.Fatalf("UserLogin: want an error, got %q", got)
	}
	// Outside Actions a 403 is an error, not a guess.
	c.env = func(string) string { return "" }
	if got, err := c.AuthenticatedLogin(); err == nil {
		t.Fatalf("want an error outside Actions, got %q", got)
	}
}

func TestIssue(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/widgets/issues/7":
			fmt.Fprint(w, `{"number":7,"title":"Add X","body":"b","state":"open","user":{"login":"alice"}}`)
		case "/repos/acme/widgets/issues/8":
			fmt.Fprint(w, `{"number":8,"title":"PR","body":"","state":"open","user":{"login":"bob"},"pull_request":{"url":"u"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.Issue("acme/widgets", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := Issue{Number: 7, Title: "Add X", Body: "b", Author: "alice", State: "open"}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if _, err := c.Issue("acme/widgets", 8); err == nil || !strings.Contains(err.Error(), "pull request") {
		t.Fatalf("PR accepted as issue: %v", err)
	}
	if _, err := c.Issue("acme/widgets", 9); err == nil {
		t.Fatal("missing issue accepted")
	}
}

func TestPermission(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/widgets/collaborators/alice/permission":
			fmt.Fprint(w, `{"permission":"write","role_name":"maintain"}`)
		case "/repos/acme/widgets/collaborators/broken/permission":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
	if p, err := c.Permission("acme/widgets", "alice"); err != nil || p != "write" {
		t.Fatalf("alice: %q, %v", p, err)
	}
	if p, err := c.Permission("acme/widgets", "stranger"); err != nil || p != "none" {
		t.Fatalf("stranger: %q, %v", p, err)
	}
	if _, err := c.Permission("acme/widgets", "broken"); err == nil {
		t.Fatal("server error accepted")
	}
	for _, bad := range []string{"", "a/b", "../x"} {
		if _, err := c.Permission("acme/widgets", bad); err == nil {
			t.Errorf("user %q accepted", bad)
		}
	}
}

func TestCreatePR(t *testing.T) {
	var got map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/acme/widgets/pulls" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"number":42}`)
	})
	n, err := c.CreatePR("acme/widgets", "factory/7-add-x", "main", "Add X", "Closes #7", true)
	if err != nil || n != 42 {
		t.Fatalf("got %d, %v", n, err)
	}
	want := map[string]any{"head": "factory/7-add-x", "base": "main", "title": "Add X", "body": "Closes #7", "draft": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body %v", got)
	}
}

func TestFakeIssuePermissionCreatePR(t *testing.T) {
	f := NewFake()
	f.AddIssue("acme/widgets", Issue{Number: 7, Title: "T", Author: "alice", State: "open"})
	f.SetPermission("acme/widgets", "alice", "admin")
	if is, err := f.Issue("acme/widgets", 7); err != nil || is.Title != "T" {
		t.Fatalf("%+v %v", is, err)
	}
	if _, err := f.Issue("acme/widgets", 8); err == nil {
		t.Fatal("missing issue")
	}
	if p, _ := f.Permission("acme/widgets", "alice"); p != "admin" {
		t.Fatalf("perm %q", p)
	}
	if p, _ := f.Permission("acme/widgets", "bob"); p != "none" {
		t.Fatalf("perm %q", p)
	}
	n, err := f.CreatePR("acme/widgets", "h", "main", "T", "B", true)
	if err != nil || n == 0 || len(f.CreatedPRs) != 1 || !f.CreatedPRs[0].Draft || f.CreatedPRs[0].Head != "h" {
		t.Fatalf("%d %v %+v", n, err, f.CreatedPRs)
	}
}
