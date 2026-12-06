package cli

import (
	"bytes"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	buf := &bytes.Buffer{}
	root := NewRoot(buf)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "factory dev\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
