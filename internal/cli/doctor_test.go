package cli

import (
	"bytes"
	"errors"
	"testing"
)

func TestDoctorOutsideRepoFails(t *testing.T) {
	var out bytes.Buffer
	root := NewRoot(&out)
	root.SetArgs([]string{"doctor", "--repo-dir", t.TempDir()})
	err := root.Execute()
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("run inside a factory-enabled git repo")) {
		t.Fatalf("%s", out.String())
	}
}
