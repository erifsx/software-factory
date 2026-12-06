package frame

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/erifsx/software-factory/internal/gitdiff"
)

func addChange(path, text string) []gitdiff.Change {
	return []gitdiff.Change{{Path: path, Status: 'M', Added: []gitdiff.Line{{N: 3, Text: text}}}}
}

func testFrame(t *testing.T) *Frame {
	t.Helper()
	f, err := ParseFrame([]byte("# factory:frame-begin\n/eslint.config.js @o\n# factory:frame-end\n"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestBannedCaseInsensitiveOutsideFrame(t *testing.T) {
	f := testFrame(t)
	rules := DefaultBanned()
	v := CheckBanned(addChange("src/a.ts", "// ESLint-Disable next-line"), f, rules)
	if len(v) != 1 || v[0].Path != "src/a.ts" || v[0].Line != 3 || v[0].Rule != "eslint-disable" {
		t.Fatalf("got %+v", v)
	}
	if v := CheckBanned(addChange("eslint.config.js", "// ESLint-Disable next-line"), f, rules); len(v) != 0 {
		t.Fatalf("frame file scanned: %+v", v)
	}
	if v := CheckBanned(addChange("src/a.ts", "// eslint-disable"), nil, rules); len(v) != 1 {
		t.Fatalf("nil frame: %+v", v)
	}
}

func TestBannedAllowWith(t *testing.T) {
	rules := []BannedRule{{Text: "eslint-disable", Why: "w", Allow: []Allow{{Files: []string{"scripts/**"}, With: "-- generated", Why: "gen"}}}}
	if v := CheckBanned(addChange("scripts/x.js", "// eslint-disable -- generated"), nil, rules); len(v) != 0 {
		t.Fatalf("should allow: %+v", v)
	}
	if v := CheckBanned(addChange("scripts/x.js", "// eslint-disable"), nil, rules); len(v) != 1 {
		t.Fatalf("bare should fail: %+v", v)
	}
	if v := CheckBanned(addChange("src/x.js", "// eslint-disable -- generated"), nil, rules); len(v) != 1 {
		t.Fatalf("outside glob should fail: %+v", v)
	}
	rules[0].Allow[0].With = ""
	if v := CheckBanned(addChange("scripts/x.js", "// eslint-disable"), nil, rules); len(v) != 0 {
		t.Fatalf("empty with should allow: %+v", v)
	}
}

func TestBannedMessage(t *testing.T) {
	rules := []BannedRule{{Text: "eslint-disable", Why: "lint is not optional"}}
	v := CheckBanned(addChange("a.ts", "x eslint-disable"), nil, rules)
	if len(v) != 1 {
		t.Fatal(v)
	}
	for _, s := range []string{"eslint-disable", "lint is not optional", "fix the code, not the rule"} {
		if !strings.Contains(v[0].Message, s) {
			t.Errorf("message %q lacks %q", v[0].Message, s)
		}
	}
	if strings.Contains(strings.ToLower(v[0].Message), "edit the frame") {
		t.Error("suggests editing frame")
	}
}

func TestBannedCRLF(t *testing.T) {
	if v := CheckBanned(addChange("a.go", "x //nolint\r"), nil, DefaultBanned()); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
}

func TestBannedOneViolationPerRulePathLine(t *testing.T) {
	rules := []BannedRule{{Text: "a", Why: "w"}, {Text: "b", Why: "w"}}
	v := CheckBanned(addChange("f", "a a b"), nil, rules)
	if len(v) != 2 {
		t.Fatalf("%+v", v)
	}
}

func TestLoadBanned(t *testing.T) {
	rules, err := LoadBanned([]byte("\xef\xbb\xbf[{\"text\":\"x\",\"why\":\"y\",\"allow\":[{\"files\":[\"a/**\"],\"with\":\"w\",\"why\":\"z\"}]}]\r\n"))
	if err != nil || len(rules) != 1 || rules[0].Allow[0].With != "w" {
		t.Fatalf("%v %+v", err, rules)
	}
	for _, bad := range []string{`{`, `[{"why":"y"}]`, `[{"text":"x","bogus":1}]`, `[{"text":"x","allow":[{"files":["["]}]}]`,
		`[{"text":"x","why":"y"}] garbage`, `null`, `{}`, `[{"text":"x"}]`,
		`[{"text":"x","why":"y","allow":[{"files":["a"]}]}]`,
		`[{"text":"x","why":"y","allow":[{"files":["../a"],"why":"z"}]}]`,
		`[{"text":"x","why":"y","allow":[{"files":["scripts/"],"why":"z"}]}]`} {
		if _, err := LoadBanned([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

func TestDefaultBanned(t *testing.T) {
	want := []string{"eslint-disable", "@ts-expect-error", "@ts-ignore", "# type: ignore", "//nolint", "--no-verify", "t.Skip(", "t.Skipf(", "t.SkipNow(", "pytest.mark.skip", "it.skip(", "describe.skip("}
	got := DefaultBanned()
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for i, w := range want {
		if got[i].Text != w || got[i].Why == "" {
			t.Errorf("%d: %+v", i, got[i])
		}
	}
}

func pkg(s string) fstest.MapFS { return fstest.MapFS{"package.json": {Data: []byte(s)}} }

func TestPins(t *testing.T) {
	pins := []Pin{{Files: "package.json", Key: "scripts.lint", Value: "eslint .", Why: "lint must run"}}
	v := CheckPins(pkg(`{"scripts":{"lint":"echo ok"}}`), pins)
	if len(v) != 1 || v[0].Rule != "pin:scripts.lint" || v[0].Path != "package.json" {
		t.Fatalf("%+v", v)
	}
	for _, s := range []string{"scripts.lint", "lint must run", "fix the code, not the rule"} {
		if !strings.Contains(v[0].Message, s) {
			t.Errorf("message lacks %q: %s", s, v[0].Message)
		}
	}
	if v := CheckPins(pkg(`{"scripts":{"lint":"eslint ."}}`), pins); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
	// missing key fails
	if v := CheckPins(pkg(`{"scripts":{}}`), pins); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
	// non-object traversal = absent
	if v := CheckPins(pkg(`{"scripts":"x"}`), pins); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
	// invalid JSON fails closed
	if v := CheckPins(pkg(`{nope`), pins); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
	// no matching file: ok
	if v := CheckPins(fstest.MapFS{}, pins); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
}

func TestPinsDeepEqualAndNull(t *testing.T) {
	pins := []Pin{{Files: "package.json", Key: "a", Value: map[string]any{"x": []any{1.0, "y"}}, Why: "w"}}
	if v := CheckPins(pkg(`{"a":{"x":[1,"y"]}}`), pins); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
	if v := CheckPins(pkg(`{"a":{"x":[2,"y"]}}`), pins); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
	null := []Pin{{Files: "package.json", Key: "scripts.postinstall", Value: nil, Why: "w"}}
	if v := CheckPins(pkg(`{"scripts":{"postinstall":"x"}}`), null); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
	if v := CheckPins(pkg(`{"scripts":{"postinstall":null}}`), null); len(v) != 1 {
		t.Fatalf("present null counts as present: %+v", v)
	}
	if v := CheckPins(pkg(`{"scripts":{}}`), null); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
}

func TestPinsLastWins(t *testing.T) {
	pins := []Pin{
		{Files: "package.json", Key: "scripts.lint", Value: "old", Why: "w"},
		{Files: "**/package.json", Key: "scripts.lint", Value: "eslint .", Why: "w"},
	}
	if v := CheckPins(pkg(`{"scripts":{"lint":"eslint ."}}`), pins); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
	if v := CheckPins(pkg(`{"scripts":{"lint":"old"}}`), pins); len(v) != 1 {
		t.Fatalf("%+v", v)
	}
}

func TestLoadPins(t *testing.T) {
	pins, err := LoadPins([]byte(`[{"files":"package.json","key":"a.b","value":"v","why":"w"},{"files":"p","key":"k","value":null,"why":"w"}]`))
	if err != nil || len(pins) != 2 || pins[0].Value != "v" || pins[1].Value != nil {
		t.Fatalf("%v %+v", err, pins)
	}
	_, err = LoadPins([]byte(`[{"files":"p","key":"k","why":"w"}]`))
	if err == nil || !strings.Contains(err.Error(), "pin needs a value") {
		t.Fatalf("got %v", err)
	}
	for _, bad := range []string{`[{"key":"k","value":1}]`, `[{"files":"p","value":1}]`, `[{"files":"[","key":"k","value":1}]`, `x`,
		`[{"files":"p","key":"k","value":1,"why":"w"}] garbage`, `null`, `{}`, `[{"files":"p","key":"k","value":1}]`,
		`[{"files":"../x.json","key":"k","value":1,"why":"w"}]`, `[{"files":"a/./b.json","key":"k","value":1,"why":"w"}]`,
		`[{"files":"//a.json","key":"k","value":1,"why":"w"}]`, `[{"files":"config/","key":"k","value":1,"why":"w"}]`,
		`[{"files":"/","key":"k","value":1,"why":"w"}]`} {
		if _, err := LoadPins([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

type errFS struct{ fs.FS }

func (errFS) ReadDir(string) ([]fs.DirEntry, error) { return nil, errors.New("boom") }
func (e errFS) Open(n string) (fs.File, error) {
	if n == "." {
		return nil, errors.New("boom")
	}
	return e.FS.Open(n)
}

func TestPinsRootAnchorAndIOError(t *testing.T) {
	pins := []Pin{{Files: "/package.json", Key: "a", Value: "x", Why: "w"}}
	if v := CheckPins(pkg(`{"a":"y"}`), pins); len(v) != 1 {
		t.Fatalf("anchored pin not enforced: %+v", v)
	}
	if v := CheckPins(pkg(`{"a":"x"}`), pins); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
	glob := []Pin{{Files: "*.json", Key: "a", Value: "x", Why: "w"}}
	if v := CheckPins(errFS{pkg(`{"a":"x"}`)}, glob); len(v) != 1 {
		t.Fatalf("I/O error must be a violation: %+v", v)
	}
}

// CheckPins re-validates globs (defence in depth): an invalid glob in a pin
// that bypassed LoadPins is a violation, not a pin that silently matches nothing.
func TestCheckPinsInvalidGlobIsViolation(t *testing.T) {
	for _, g := range []string{"config/", "../package.json", "["} {
		v := CheckPins(pkg(`{"a":"x"}`), []Pin{{Files: g, Key: "a", Value: "x", Why: "w"}})
		if len(v) != 1 || v[0].Rule != "pin:a" || !strings.Contains(v[0].Message, "invalid glob") {
			t.Errorf("%q: %+v", g, v)
		}
	}
}

func TestBannedAllowRootAnchored(t *testing.T) {
	rules := []BannedRule{{Text: "x", Why: "w", Allow: []Allow{{Files: []string{"/scripts/**"}, Why: "g"}}}}
	if v := CheckBanned(addChange("scripts/a.js", "x"), nil, rules); len(v) != 0 {
		t.Fatalf("%+v", v)
	}
}
