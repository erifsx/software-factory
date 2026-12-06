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
	if err := w.(interface{ Flush() error }).Flush(); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "key=[REDACTED] done\nnext" {
		t.Fatalf("got %q", buf.String())
	}
}
