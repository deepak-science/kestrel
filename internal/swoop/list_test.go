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

func TestProfileLabel(t *testing.T) {
	tests := []struct {
		name string
		res  Resolution
		want string
	}{
		{"none", Resolution{}, ""},
		{"provider", Resolution{ProviderProfile: "dev-admin", Effective: "dev-admin"}, "dev-admin"},
		{"provider with distinct backend", Resolution{ProviderProfile: "dev-admin", BackendProfile: "state-admin", Effective: "dev-admin"}, "dev-admin"},
		{"backend only", Resolution{BackendProfile: "state-admin", Effective: "state-admin"}, "state-admin (state)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ProfileLabel(tt.res); got != tt.want {
				t.Errorf("ProfileLabel(%+v) = %q, want %q", tt.res, got, tt.want)
			}
		})
	}
}

func TestPrintRootTableAWSColumn(t *testing.T) {
	cfg := cfgWithAccount("111122223333", "dev-admin")
	provider := writeRoot(t, "infra", "terraform {}\n")
	provider.AccountID = "111122223333"
	roots := []Root{
		provider,
		writeRoot(t, "cloudflare", backendAssumeRoleTF),
		writeRoot(t, "plain", "terraform {}\n"),
	}

	var buf bytes.Buffer
	PrintRootTable(&buf, cfg, roots, nil, "")

	want := map[string]string{
		"infra":      "dev-admin",
		"cloudflare": "dev-admin (state)",
		"plain":      "-",
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != len(roots)+1 {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(roots)+1, buf.String())
	}
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		if len(f) < 5 {
			t.Fatalf("short row %q", line)
		}
		got := f[3]
		if f[4] == "(state)" {
			got += " " + f[4]
		}
		if got != want[f[0]] {
			t.Errorf("%s: AWS = %q, want %q", f[0], got, want[f[0]])
		}
	}
}
