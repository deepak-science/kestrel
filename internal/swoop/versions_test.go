package swoop

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testLock = `# This file is maintained automatically by "tofu init".
# Manual edits may be lost in future updates.

provider "registry.opentofu.org/hashicorp/aws" {
  version     = "6.2.0"
  constraints = "~> 6.0"
  hashes = [
    "h1:abc=",
    "zh:def",
  ]
}

provider "registry.opentofu.org/hashicorp/random" {
  version = "3.7.1"
  hashes = [
    "h1:ghi=",
  ]
}
`

func TestParseLock(t *testing.T) {
	got := ParseLock(strings.NewReader(testLock))
	want := []LockedProvider{
		{Source: "registry.opentofu.org/hashicorp/aws", Version: "6.2.0"},
		{Source: "registry.opentofu.org/hashicorp/random", Version: "3.7.1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseLock = %v, want %v", got, want)
	}
}

func versionRoot(t *testing.T, base, path string, files map[string]string) Root {
	t.Helper()
	dir := filepath.Join(base, path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return Root{Path: path, AbsPath: dir}
}

func lockWith(source, version string) string {
	return "provider \"" + source + "\" {\n  version = \"" + version + "\"\n}\n"
}

func TestVersions(t *testing.T) {
	base := t.TempDir()
	roots := []Root{
		versionRoot(t, base, "dev/vpc", map[string]string{
			".opentofu-version": "1.10.2\n",
			lockFile:            lockWith("registry.opentofu.org/hashicorp/aws", "6.2.0"),
		}),
		versionRoot(t, base, "dev/eks", map[string]string{
			".opentofu-version": "1.10.2\n",
			lockFile:            lockWith("registry.terraform.io/hashicorp/aws", "6.10.0") + lockWith("example.com/acme/thing", "1.0.0"),
		}),
		versionRoot(t, base, "prd/vpc", map[string]string{
			".opentofu-version": "1.9.0\n",
			lockFile:            lockWith("registry.opentofu.org/hashicorp/aws", "6.2.0"),
		}),
		versionRoot(t, base, "legacy", map[string]string{".terraform-version": "1.5.7\n"}),
		versionRoot(t, base, "bare", nil),
	}

	report, err := Versions(roots)
	if err != nil {
		t.Fatal(err)
	}
	want := []VersionEntry{
		{Kind: "tool", Name: "terraform", Versions: []VersionUse{{"1.5.7", []string{"legacy"}}}},
		{Kind: "tool", Name: "tofu", Skew: true, Versions: []VersionUse{{"1.10.2", []string{"dev/eks", "dev/vpc"}}, {"1.9.0", []string{"prd/vpc"}}}},
		{Kind: "provider", Name: "example.com/acme/thing", Versions: []VersionUse{{"1.0.0", []string{"dev/eks"}}}},
		{Kind: "provider", Name: "hashicorp/aws", Skew: true, Versions: []VersionUse{{"6.10.0", []string{"dev/eks"}}, {"6.2.0", []string{"dev/vpc", "prd/vpc"}}}},
	}
	if !reflect.DeepEqual(report.Entries, want) {
		t.Errorf("entries:\n got %+v\nwant %+v", report.Entries, want)
	}
	if !reflect.DeepEqual(report.Unpinned, []string{"bare"}) {
		t.Errorf("unpinned = %v", report.Unpinned)
	}
	if !reflect.DeepEqual(report.Unlocked, []string{"bare", "legacy"}) {
		t.Errorf("unlocked = %v", report.Unlocked)
	}
	if got := len(report.Skewed()); got != 2 {
		t.Errorf("skewed = %d, want 2", got)
	}

	var table bytes.Buffer
	PrintVersions(&table, report)
	out := table.String()
	// The row off the most common version names its roots; the common row does not.
	for _, line := range []string{"tool      tofu                    1.9.0    1      prd/vpc", "provider  hashicorp/aws           6.10.0   1      dev/eks"} {
		if !strings.Contains(out, line) {
			t.Errorf("table missing %q:\n%s", line, out)
		}
	}
	if strings.Contains(out, "dev/vpc") {
		t.Errorf("table names roots on the common version:\n%s", out)
	}
	for _, fields := range [][]string{{"tool", "-", "no", "pin", "1", "bare"}, {"provider", "-", "no", "lock", "2", "bare,", "legacy"}} {
		found := false
		for _, line := range strings.Split(out, "\n") {
			found = found || reflect.DeepEqual(strings.Fields(line), fields)
		}
		if !found {
			t.Errorf("table missing row %v:\n%s", fields, out)
		}
	}

	notes := strings.Join(VersionNotes(report), "\n")
	for _, s := range []string{"skew: tofu, hashicorp/aws", "missing: 1 root(s) with no version pin", "missing: 2 root(s) with no .terraform.lock.hcl"} {
		if !strings.Contains(notes, s) {
			t.Errorf("notes missing %q:\n%s", s, notes)
		}
	}
}

func TestVersionReport_Failed(t *testing.T) {
	report := VersionReport{
		Entries:  []VersionEntry{{Name: "tofu", Skew: true}, {Name: "hashicorp/aws"}},
		Unpinned: []string{"a", "b"},
	}
	tests := []struct {
		checks []string
		want   []string
	}{
		{nil, []string{"1 version(s) skew across roots"}},
		{[]string{"pin"}, []string{"2 root(s) with no version pin"}},
		{[]string{"lock"}, nil},
		{[]string{"skew", "pin", "lock"}, []string{"1 version(s) skew across roots", "2 root(s) with no version pin"}},
	}
	for _, tt := range tests {
		got, err := report.Failed(tt.checks)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Failed(%v) = %v, %v; want %v", tt.checks, got, err, tt.want)
		}
	}
	if _, err := report.Failed([]string{"locks"}); err == nil {
		t.Error("unknown check name was accepted")
	}
}

func TestNameRoots(t *testing.T) {
	if got := nameRoots([]string{"a", "b"}); got != "a, b" {
		t.Errorf("got %q", got)
	}
	if got := nameRoots([]string{"a", "b", "c", "d", "e", "f", "g"}); got != "a, b, c, d, e, +2 more" {
		t.Errorf("got %q", got)
	}
}

func TestPrintVersionsJSON_Empty(t *testing.T) {
	report, err := Versions(nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := PrintVersionsJSON(&buf, report); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["schema"] != float64(VersionsSchema) {
		t.Errorf("schema = %v", doc["schema"])
	}
	// Arrays, not null, so a consumer can iterate without a guard.
	for _, k := range []string{"entries", "unpinned", "unlocked"} {
		if _, ok := doc[k].([]any); !ok {
			t.Errorf("%s = %v, want an array", k, doc[k])
		}
	}
}
