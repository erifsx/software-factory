package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
	c, err := newClient("tok", toServer{srv})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const prBody = `{"number":7,"changed_files":%d,"base":{"ref":"main","sha":"b1","repo":{"private":true}},"head":{"sha":"h1"}}`

// filesHandler serves PR 7 claiming `claimed` changed files and listing `listed`
// of them, two per page.
func filesHandler(t *testing.T, claimed, listed int) http.HandlerFunc {
	statuses := []string{"added", "removed", "modified", "renamed", "copied", "changed"}
	return func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "token tok" {
			t.Errorf("authorization %q", got)
		}
		switch r.URL.Path {
		case "/repos/acme/widgets/pulls/7":
			fmt.Fprintf(w, prBody, claimed)
		case "/repos/acme/widgets/pulls/7/files":
			page := 1
			fmt.Sscan(r.URL.Query().Get("page"), &page)
			var items []string
			for i := (page - 1) * 2; i < page*2 && i < listed; i++ {
				items = append(items, fmt.Sprintf(`{"filename":"f%d","status":%q,"previous_filename":"old%d"}`, i, statuses[i%len(statuses)], i))
			}
			if page*2 < listed {
				w.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/repos/acme/widgets/pulls/7/files?per_page=100&page=%d>; rel="next"`, page+1))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
		default:
			http.NotFound(w, r)
		}
	}
}

func TestPRFilesPaginatesAndMapsStatus(t *testing.T) {
	c := testClient(t, filesHandler(t, 6, 6))
	got, err := c.PRFiles("acme/widgets", 7)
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
	if err != nil || pr != (PR{Number: 7, BaseRef: "main", BaseSHA: "b1", HeadSHA: "h1", Private: true}) {
		t.Fatalf("pr %+v err %v", pr, err)
	}
}

func TestPRFilesFailsClosedWhenTruncated(t *testing.T) {
	c := testClient(t, filesHandler(t, 3001, 5))
	if _, err := c.PRFiles("acme/widgets", 7); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("want truncation error, got %v", err)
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
