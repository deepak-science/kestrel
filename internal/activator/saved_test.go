package activator

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withGCRoots gives the fake host a GC-root directory and returns where the saved root goes.
func withGCRoots(t *testing.T, h *fakeHost) string {
	t.Helper()
	h.GCRootDir = filepath.Join(filepath.Dir(h.CurrentSystem), "gcroots")
	if err := os.MkdirAll(h.GCRootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(h.GCRootDir, savedRoot)
}

func savedTarget(t *testing.T, link string) string {
	t.Helper()
	target, err := os.Readlink(link)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestSave(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	link := withGCRoots(t, h)
	var stdout, stderr bytes.Buffer
	if code := h.run([]string{"save", from}, nil, &stdout, &stderr); code != 0 || strings.TrimSpace(stdout.String()) != from {
		t.Fatalf("save exit %d, stdout %q; stderr:\n%s", code, stdout.String(), stderr.String())
	}
	if got := savedTarget(t, link); got != from {
		t.Errorf("saved root -> %q, want %q", got, from)
	}
	if code := h.run([]string{"save", to}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("second save exit %d", code)
	}
	if got := savedTarget(t, link); got != to {
		t.Errorf("the next save left the root at %q, want %q", got, to)
	}
	entries, _ := os.ReadDir(h.GCRootDir)
	if len(entries) != 1 {
		t.Errorf("gcroots holds %d entries, want only the saved root", len(entries))
	}

	plain := filepath.Join(h.StoreDir, "ccc-plain")
	for _, args := range [][]string{{"save", plain}, {"save", "/tmp"}, {"save"}, {"save", to, to}} {
		if code := h.run(args, nil, &bytes.Buffer{}, &bytes.Buffer{}); code == 0 {
			t.Errorf("%v: exit 0", args)
		}
	}
	if got := savedTarget(t, link); got != to {
		t.Errorf("a refused save moved the root to %q", got)
	}
}

func TestSwitchDropsSavedRoot(t *testing.T) {
	const bootSTC = "bbb-new/bin/switch-to-configuration boot"
	tests := []struct {
		name string
		// saveFrom saves the old system instead of the one switched to.
		saveFrom bool
		fail     []string
		args     []string
		kept     bool
	}{
		{"switched to the saved path", false, nil, []string{"switch", "--boot"}, false},
		{"switched to another path", true, nil, []string{"switch", "--boot"}, true},
		{"switch failed", false, []string{bootSTC}, []string{"switch", "--boot"}, true},
		{"a rollback to the saved path", false, nil, []string{"switch", "--boot", "--generation", "40"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, from, to := newFakeHost(t, hostConfig(false, "1min", "1ms"))
			withProfile(t, h, map[int]string{40: to, 41: from}, 41)
			link := withGCRoots(t, h)
			saved := to
			if tt.saveFrom {
				saved = from
			}
			if _, err := h.Save(saved); err != nil {
				t.Fatal(err)
			}
			h.fail = tt.fail
			var stderr bytes.Buffer
			h.run(append(tt.args, to), nil, &bytes.Buffer{}, &stderr)
			got := savedTarget(t, link)
			switch {
			case tt.kept && got != saved:
				t.Errorf("saved root -> %q, want it kept at %q; stderr:\n%s", got, saved, stderr.String())
			case !tt.kept && got != "":
				t.Errorf("saved root -> %q, want it dropped; stderr:\n%s", got, stderr.String())
			}
		})
	}
}
