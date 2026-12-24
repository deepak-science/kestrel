package activator

import (
	"bytes"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"version"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if got, want := out.String(), "{\"protocol\":1,\"features\":[\"switch-boot\",\"switch-generation\",\"save\"]}\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"version", "extra"}, {"switch"}, {"switch", "a", "b"}, {"switch", "--boot"}, {"switch", "--generation", "x", "a"}, {"switch", "--generation", "0", "a"}, {"switch", "a", "--generation"}, {"confirm"}, {"confirm", "a", "b"}, {"record", "x"}} {
		var out, errOut bytes.Buffer
		if code := Run(args, nil, &out, &errOut); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Errorf("%q: stdout %q, want empty", args, out.String())
		}
		if !strings.Contains(errOut.String(), "usage:") {
			t.Errorf("%q: stderr %q, want usage", args, errOut.String())
		}
	}
}
