package ghhost

import "testing"

func TestParseHostAndForHost(t *testing.T) {
	for in, want := range map[string]Host{
		"github.com":              {Web: "github.com", APIBase: "https://api.github.com/"},
		" GitHub.com ":            {Web: "github.com", APIBase: "https://api.github.com/"},
		"foo.ghe.com":             {Web: "foo.ghe.com", APIBase: "https://api.foo.ghe.com/"},
		"ghes.corp.example":       {Web: "ghes.corp.example", APIBase: "https://ghes.corp.example/api/v3/"},
		"ghes.corp.example:8443":  {Web: "ghes.corp.example:8443", APIBase: "https://ghes.corp.example:8443/api/v3/"},
		"":                        {},
		"https://x":               {},
		"x/y":                     {},
		"x:y":                     {},
		"x:0":                     {},
		"x:70000":                 {},
		"github.com:443":          {},
		"foo.ghe.com:443":         {},
		"user@x":                  {},
		"x?y":                     {},
		"-x.example":              {},
		"x..example":              {},
		"[::1]":                   {},
		"ghes.corp.example:8443/": {},
	} {
		got, err := ParseHost(in)
		if want.Web == "" {
			if err == nil {
				t.Errorf("ParseHost(%q) = %q, want error", in, got)
			}
			continue
		}
		if err != nil || got != want.Web {
			t.Errorf("ParseHost(%q) = %q, %v; want %q", in, got, err, want.Web)
			continue
		}
		if h := ForHost(got); h != want {
			t.Errorf("ForHost(%q) = %+v, want %+v", got, h, want)
		}
	}
}

func TestIsServer(t *testing.T) {
	for h, want := range map[string]bool{"github.com": false, "foo.ghe.com": false, "ghes.corp.example": true} {
		if got := ForHost(h).IsServer(); got != want {
			t.Errorf("%s: IsServer %v", h, got)
		}
	}
}

func TestWebURL(t *testing.T) {
	if got := ForHost("ghes.corp.example").WebURL("%s/pull/%d/files", "acme/w", 7); got != "https://ghes.corp.example/acme/w/pull/7/files" {
		t.Fatal(got)
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func originOf(s string) func() string { return func() string { return s } }

func withSource(h Host, src string) Host { h.Source = src; return h }

func TestParseHostAliases(t *testing.T) {
	for _, in := range []string{"www.github.com", "API.github.com"} {
		if h, err := ParseHost(in); err != nil || h != "github.com" {
			t.Errorf("%q: got %q %v", in, h, err)
		}
	}
	if h, err := Resolve("api.github.com", envOf(nil), originOf("")); err != nil || h != withSource(ForHost("github.com"), SourceFlag) {
		t.Errorf("--host api.github.com: %+v %v", h, err)
	}
}

func TestResolvePrecedence(t *testing.T) {
	const remote = "git@remote.example:acme/w.git"
	all := map[string]string{
		"GH_HOST":           "envhost.example",
		"GITHUB_SERVER_URL": "https://server.example",
		"GITHUB_API_URL":    "https://server.example/custom/api",
	}
	for i, tc := range []struct {
		flag   string
		env    map[string]string
		remote string
		want   Host
	}{
		{"flag.example", all, remote, withSource(ForHost("flag.example"), SourceFlag)},
		{"", all, remote, withSource(ForHost("envhost.example"), SourceGHHost)},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://Server.example/"}, remote, withSource(ForHost("server.example"), SourceServerURL)},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://server.example", "GITHUB_API_URL": "https://server.example/custom/api"}, remote,
			Host{Web: "server.example", APIBase: "https://server.example/custom/api/", Source: SourceServerURL}},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://server.example", "GITHUB_API_URL": "https://api.server.example"}, remote,
			Host{Web: "server.example", APIBase: "https://api.server.example/", Source: SourceServerURL}},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://github.com", "GITHUB_API_URL": "https://api.github.com"}, "",
			Host{Web: "github.com", APIBase: "https://api.github.com/", Source: SourceServerURL}},
		// GITHUB_API_URL on another host is ignored.
		{"", map[string]string{"GITHUB_SERVER_URL": "https://server.example", "GITHUB_API_URL": "https://evil.example/api/v3"}, remote,
			withSource(ForHost("server.example"), SourceServerURL)},
		// GITHUB_API_URL is ignored unless the host came from GITHUB_SERVER_URL.
		{"", map[string]string{"GH_HOST": "envhost.example", "GITHUB_API_URL": "https://envhost.example/api"}, remote, withSource(ForHost("envhost.example"), SourceGHHost)},
		{"", map[string]string{"GITHUB_API_URL": "https://remote.example/api"}, remote, withSource(ForHost("remote.example"), SourceOrigin)},
		{"", nil, "https://ghes.corp.example:8443/acme/w.git", withSource(ForHost("ghes.corp.example:8443"), SourceOrigin)},
		{"", nil, "ssh://git@ghes.corp.example:2222/acme/w.git", withSource(ForHost("ghes.corp.example"), SourceOrigin)},
		{"", nil, "", withSource(ForHost("github.com"), SourceDefault)},
	} {
		got, err := Resolve(tc.flag, envOf(tc.env), originOf(tc.remote))
		if err != nil || got != tc.want {
			t.Errorf("case %d: got %+v, %v; want %+v", i, got, err, tc.want)
		}
	}
}

func TestResolveReadsOriginOnlyWhenNeeded(t *testing.T) {
	called := false
	origin := func() string { called = true; return "" }
	if _, err := Resolve("", envOf(map[string]string{"GITHUB_SERVER_URL": "https://x.example"}), origin); err != nil || called {
		t.Fatalf("err %v, origin read %v", err, called)
	}
}

func TestResolveErrors(t *testing.T) {
	for _, tc := range []struct {
		flag   string
		env    map[string]string
		remote string
	}{
		{"https://x", nil, ""},
		{"", map[string]string{"GH_HOST": "x/y"}, ""},
		{"", map[string]string{"GITHUB_SERVER_URL": "ftp://x"}, ""},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://x/path"}, ""},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://x", "GITHUB_API_URL": "x/api"}, ""},
		{"", map[string]string{"GITHUB_SERVER_URL": "https://x", "GITHUB_API_URL": "https://x/api?q=1"}, ""},
		{"", nil, "/some/local/path"},
		{"", nil, "file:///some/local/path"},
	} {
		if got, err := Resolve(tc.flag, envOf(tc.env), originOf(tc.remote)); err == nil {
			t.Errorf("%q %v %q: want error, got %+v", tc.flag, tc.env, tc.remote, got)
		}
	}
	_, err := Resolve("", envOf(nil), originOf("/some/local/path\n"))
	if err == nil || err.Error() != `cannot determine the GitHub host from origin "/some/local/path": pass --host` {
		t.Fatalf("got %v", err)
	}
}

func TestInActions(t *testing.T) {
	srv := withSource(ForHost("ghes.corp"), SourceServerURL)
	if !srv.InActions(envOf(map[string]string{"GITHUB_ACTIONS": "true"})) {
		t.Error("server URL host in Actions")
	}
	if srv.InActions(envOf(nil)) {
		t.Error("outside Actions")
	}
	if withSource(ForHost("ghes.corp"), SourceOrigin).InActions(envOf(map[string]string{"GITHUB_ACTIONS": "true"})) {
		t.Error("origin host in Actions")
	}
}

func TestSplitRemote(t *testing.T) {
	for in, want := range map[string][2]string{
		"git@github.com:Acme/Widgets.git":             {"github.com", "Acme/Widgets.git"},
		"https://github.com/acme/widgets\n":           {"github.com", "acme/widgets"},
		"ssh://git@github.com/acme/widgets.git":       {"github.com", "acme/widgets.git"},
		"https://GHES.corp.example:8443/acme/w.git":   {"ghes.corp.example:8443", "acme/w.git"},
		"ssh://git@ghes.corp.example:2222/acme/w.git": {"ghes.corp.example", "acme/w.git"},
		"git@ghes.corp.example:acme/w":                {"ghes.corp.example", "acme/w"},
		"https://x@ghes.corp.example/acme/w":          {"ghes.corp.example", "acme/w"},
		"https://github.com/acme/widgets?x=1":         {},
		"https://github.com/acme/widgets#f":           {},
		"ftp://github.com/acme/widgets":               {},
		"git@:acme/w":                                 {},
		"a/b@x:acme/w":                                {},
		"/local/path":                                 {},
		"":                                            {},
	} {
		h, p, err := SplitRemote(in)
		if want[0] == "" {
			if err == nil {
				t.Errorf("%q: want error, got %q %q", in, h, p)
			}
			continue
		}
		if err != nil || h != want[0] || p != want[1] {
			t.Errorf("%q: got %q %q %v; want %q", in, h, p, err, want)
		}
	}
}
