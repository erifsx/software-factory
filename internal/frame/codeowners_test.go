package frame

import (
	"reflect"
	"strings"
	"testing"
)

const sample = "# top\n/ignored-outside @nobody\n# factory:frame-begin\n/.github/ @alice\n/.github/workflows/ @org/platform\n# comment\n\n/Makefile @bob # inline\neslint.config.* @alice\n/.factory/ @a\n# factory:frame-end\n/after @nobody\n"

func TestParseFrameMarkers(t *testing.T) {
	for _, in := range []string{
		"# factory:frame-end\n",
		"# factory:frame-begin\n/a @x\n",
		"/a @x\n",
	} {
		if _, err := ParseFrame([]byte(in)); err == nil || !strings.Contains(err.Error(), "factory:frame-begin") {
			t.Errorf("input %q: want marker error, got %v", in, err)
		}
	}
	f, err := ParseFrame([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/.github/", "/.github/workflows/", "/Makefile", "eslint.config.*", "/.factory/"}
	if !reflect.DeepEqual(f.Patterns(), want) {
		t.Errorf("patterns = %v, want %v", f.Patterns(), want)
	}
	if f.Contains("ignored-outside") || f.Contains("after") {
		t.Error("lines outside markers must be ignored")
	}
}

func TestOwnersLastMatchWins(t *testing.T) {
	f, err := ParseFrame([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	got := f.Owners(".github/workflows/ci.yml")
	if want := []Owner{{Team: "org/platform"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if got := f.Owners(".github/CODEOWNERS"); !reflect.DeepEqual(got, []Owner{{Login: "alice"}}) {
		t.Errorf("got %v", got)
	}
	if got := f.Owners("Makefile"); !reflect.DeepEqual(got, []Owner{{Login: "bob"}}) {
		t.Errorf("inline comment not stripped: %v", got)
	}
	if f.Owners("src/x.go") != nil {
		t.Error("expected no owners")
	}
}

func TestPatternSemantics(t *testing.T) {
	in := "# factory:frame-begin\n/Makefile @a\neslint.config.* @a\n/.factory/ @a\n/.claude/hooks/ @a\n/.github/workflows/ @a\ndocs/build @a\n/.claude/settings.json @a\nbuild/ @a\n# factory:frame-end\n"
	f, err := ParseFrame([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"Makefile":                true,
		"sub/Makefile":            false,
		"./Makefile":              true,
		"/Makefile":               true,
		"eslint.config.mjs":       true,
		"web/eslint.config.js":    true,
		".factory/x/y.json":       true,
		".factory":                true,
		".claude/hooks":           true,
		".github/workflows":       true,
		"docs/build":              true,
		"docs/build/out.txt":      true,
		"x/docs/build":            true, // unanchored build/
		".claude/settings.json":   true,
		".claude/settings.json.x": false,
		"a/build/b.txt":           true,
		"build":                   true,
		"src/main.go":             false,
	}
	for p, want := range cases {
		if got := f.Contains(p); got != want {
			t.Errorf("Contains(%q) = %v, want %v", p, got, want)
		}
	}
	// A pattern with an inner slash is anchored at the root even without a
	// leading slash.
	d, err := ParseFrame([]byte("# factory:frame-begin\ndocs/build @a\n# factory:frame-end\n"))
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"docs/build": true, "docs/build/out.txt": true, "x/docs/build": false, "x/docs/build/out.txt": false} {
		if got := d.Contains(p); got != want {
			t.Errorf("docs/build only: Contains(%q) = %v, want %v", p, got, want)
		}
	}
	g, _ := ParseFrame([]byte("# factory:frame-begin\n* @a\n# factory:frame-end\n"))
	if !g.Contains("any/thing.txt") {
		t.Error("* must match everything")
	}
}

func TestCRLF(t *testing.T) {
	a, err := ParseFrame([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseFrame([]byte(strings.ReplaceAll(sample, "\n", "\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("CRLF differs: %+v vs %+v", a, b)
	}
}

func TestMissingRequired(t *testing.T) {
	f, err := ParseFrame([]byte("# factory:frame-begin\n/.factory/ @a\n# factory:frame-end\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/.github/CODEOWNERS", "/.github/workflows/", "/.claude/settings.json", "/.claude/hooks/", "/AGENTS.md", "/Makefile"}
	if got := f.MissingRequired(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestInvalidPatterns(t *testing.T) {
	for _, p := range []string{"/.factory[", "/", "//foo"} {
		_, err := ParseFrame([]byte("# factory:frame-begin\n" + p + " @a\n# factory:frame-end\n"))
		if err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("pattern %q: want line-numbered error, got %v", p, err)
		}
	}
}

func TestUnanchoredOwners(t *testing.T) {
	f, err := ParseFrame([]byte("# factory:frame-begin\neslint.config.* @org/web\n# factory:frame-end\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Owners("web/eslint.config.js"); !reflect.DeepEqual(got, []Owner{{Team: "org/web"}}) {
		t.Errorf("got %v", got)
	}
}
