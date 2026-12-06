package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"software-factory/internal/gitdiff"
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
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := newClient("tok", "", toServer{srv})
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
	c, err := newClient("tok", "orgtok", toServer{srv})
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
