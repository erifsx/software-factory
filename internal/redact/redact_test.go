package redact

import (
	"bytes"
	"strings"
	"testing"
)

func TestRedactString(t *testing.T) {
	r := New()
	r.Add("s3cr3t-token")
	r.Add("abc")
	if got := r.String("x s3cr3t-token y"); got != "x [REDACTED] y" {
		t.Fatalf("got %q", got)
	}
	if got := r.String("abc"); got != "abc" {
		t.Fatalf("short secret must be ignored, got %q", got)
	}
}

func TestRedactLongestFirst(t *testing.T) {
	r := New()
	r.Add("tokenA")
	r.Add("tokenA-extended")
	if got := r.String("v=tokenA-extended"); got != "v=[REDACTED]" {
		t.Fatalf("got %q", got)
	}
}

func TestRedactWriterSplitWrites(t *testing.T) {
	r := New()
	r.Add("s3cr3t-token")
	var buf bytes.Buffer
	w := r.Writer(&buf)
	_, _ = w.Write([]byte("key=s3cr3"))
	_, _ = w.Write([]byte("t-token done\nnext"))
	if strings.Contains(buf.String(), "s3cr3") {
		t.Fatalf("leak: %q", buf.String())
	}
	if buf.String() != "key=[REDACTED] done\n" {
		t.Fatalf("got %q", buf.String())
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "key=[REDACTED] done\nnext" {
		t.Fatalf("got %q", buf.String())
	}
}

const pem = "-----BEGIN KEY-----\nAAAABBBBCCCC\nDDDDEEEEFFFF\n-----END KEY-----"

func TestRedactMultilineWriter(t *testing.T) {
	r := New()
	r.Add(pem)
	var buf bytes.Buffer
	w := r.Writer(&buf)
	_, _ = w.Write([]byte("x\nAAAABBBBCCCC\nDDDDEEEEFFFF\ny\n"))
	_ = w.Close()
	if strings.Contains(buf.String(), "AAAABBBB") || strings.Contains(buf.String(), "DDDDEEEE") {
		t.Fatalf("leak %q", buf.String())
	}
}

func TestRedactMultilineJSONEscaped(t *testing.T) {
	r := New()
	r.Add(pem)
	in := `{"key":"` + strings.ReplaceAll(pem, "\n", `\n`) + `"}`
	if got := r.String(in); strings.Contains(got, "AAAABBBB") || strings.Contains(got, "DDDDEEEE") {
		t.Fatalf("leak %q", got)
	}
}

func TestRedactOverlap(t *testing.T) {
	r := New()
	r.Add("abcdefgh")
	r.Add("efghijkl")
	if got := r.String("abcdefghijkl"); got != "[REDACTED]" {
		t.Fatalf("got %q", got)
	}
}

func TestWriterCapStraddle(t *testing.T) {
	r := New()
	secret := "SECRETVALUE-123456"
	r.Add(secret)
	var buf bytes.Buffer
	w := r.Writer(&buf)
	// secret straddles the 64 KiB cap
	pre := strings.Repeat("a", maxHold-5)
	_, _ = w.Write([]byte(pre + secret[:9]))
	_, _ = w.Write([]byte(secret[9:] + strings.Repeat("b", 10)))
	_ = w.Close()
	out := buf.String()
	if strings.Contains(out, "SECRET") || strings.Contains(out, "123456") {
		t.Fatalf("leak")
	}
	if out != pre+"[REDACTED]"+strings.Repeat("b", 10) {
		t.Fatalf("unexpected output len %d", len(out))
	}
}

func TestWriterEmitsAtCap(t *testing.T) {
	r := New()
	r.Add("SECRETVALUE")
	var buf bytes.Buffer
	w := r.Writer(&buf)
	_, _ = w.Write([]byte(strings.Repeat("a", maxHold*2)))
	if buf.Len() == 0 {
		t.Fatal("expected partial emit at cap")
	}
}

func TestContains(t *testing.T) {
	r := New()
	if r.Contains("anything") {
		t.Fatal("empty redactor matched")
	}
	r.Add("tok\"en-1234")
	r.Add("line-one-aaaa\nline-two-bbbb")
	for _, s := range []string{"x tok\"en-1234 y", `{"k":"tok\"en-1234"}`, "only line-two-bbbb here"} {
		if !r.Contains(s) {
			t.Errorf("missed %q", s)
		}
	}
	for _, s := range []string{"", "tok", "token-1234", "[REDACTED]"} {
		if r.Contains(s) {
			t.Errorf("false hit %q", s)
		}
	}
}
