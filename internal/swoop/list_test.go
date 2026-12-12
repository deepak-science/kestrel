package swoop

import (
	"bytes"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func TestPrintRootTableTarget(t *testing.T) {
	cfg := &config.Config{
		Targets: map[string]config.TargetConfig{
			"my-cluster": {Cluster: "my-cluster"},
			"eks-dev":    {Cluster: "eks-dev", AWSAccount: "111122223333"},
		},
		Roots: map[string]config.RootConfig{
			"live":      {Target: "my-cluster"},
			"live/dev/": {Target: "eks-dev"},
		},
	}
	dir := t.TempDir()
	roots := []Root{
		{Path: "live/prd/app", AbsPath: dir, Dir: "live"},
		{Path: "live/dev/app", AbsPath: dir, Dir: "live"},
		{Path: "other/app", AbsPath: dir, Dir: "other"},
	}

	var buf bytes.Buffer
	PrintRootTable(&buf, cfg, roots, nil, "")

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4:\n%s", len(lines), buf.String())
	}
	header := strings.Fields(lines[0])
	if len(header) < 3 || header[2] != "TARGET" {
		t.Fatalf("header %q: want TARGET as the third column", lines[0])
	}

	want := map[string]string{
		"live/prd/app": "my-cluster",
		"live/dev/app": "eks-dev",
		"other/app":    "-",
	}
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		if len(f) < 3 {
			t.Fatalf("short row %q", line)
		}
		if got := f[2]; got != want[f[0]] {
			t.Errorf("%s: TARGET = %q, want %q", f[0], got, want[f[0]])
		}
	}
}

func TestPrintRootTableNilConfig(t *testing.T) {
	var buf bytes.Buffer
	PrintRootTable(&buf, nil, []Root{{Path: "dev/vpc", AbsPath: t.TempDir(), Dir: "dev"}}, nil, "")

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if f := strings.Fields(lines[1]); len(f) < 3 || f[2] != "-" {
		t.Errorf("row %q: want TARGET -", lines[1])
	}
}
