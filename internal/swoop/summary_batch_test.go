package swoop

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adrg/xdg"
)

// fakeSummaryTerraform puts a terraform on PATH whose plan succeeds and whose show -json reports one create.
func fakeSummaryTerraform(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
case "$1" in
  plan) echo "Plan: 1 to add, 0 to change, 0 to destroy." ;;
  show) echo '{"resource_changes":[{"address":"null_resource.a","change":{"actions":["create"]}}]}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "terraform"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig := xdg.StateHome
	xdg.StateHome = t.TempDir()
	t.Cleanup(func() { xdg.StateHome = orig })
}

func summaryRoots(t *testing.T, paths ...string) (string, []Root) {
	base := t.TempDir()
	var roots []Root
	for _, p := range paths {
		abs := filepath.Join(base, p)
		if err := os.MkdirAll(abs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(abs, "main.tf"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, Root{Path: p, AbsPath: abs})
	}
	return base, roots
}

// A batch's summaries go to stdout headed by their root; stderr isn't needed to tell them apart.
func TestRunSummaryBatchNamesRoots(t *testing.T) {
	fakeSummaryTerraform(t)
	base, roots := summaryRoots(t, "cloudflare", "ses-smtp")
	var stdout bytes.Buffer
	r := Runner{BaseDir: base, Out: io.Discard, Policy: Policy{Ambient: true, Summary: true, Out: io.Discard, Stdout: &stdout}}
	if err := r.Run("plan", roots); err != nil {
		t.Fatal(err)
	}
	want := "━━━ cloudflare ━━━\n+   null_resource.a\n\nPlan: 1 to add, 0 to change, 0 to destroy.\n" +
		"━━━ ses-smtp ━━━\n+   null_resource.a\n\nPlan: 1 to add, 0 to change, 0 to destroy.\n"
	if got := stdout.String(); got != want {
		t.Errorf("stdout =\n%s\nwant\n%s", got, want)
	}
}

func TestRunSummarySingleRootUnheaded(t *testing.T) {
	fakeSummaryTerraform(t)
	base, roots := summaryRoots(t, "cloudflare")
	var stdout bytes.Buffer
	r := Runner{BaseDir: base, Out: io.Discard, Policy: Policy{Ambient: true, Summary: true, Out: io.Discard, Stdout: &stdout}}
	if err := r.Run("plan", roots); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); strings.Contains(got, "━━━") {
		t.Errorf("single-root summary has a header:\n%s", got)
	}
}

func TestRunSummarySummaryRootHeadsOneRoot(t *testing.T) {
	fakeSummaryTerraform(t)
	base, roots := summaryRoots(t, "cloudflare")
	var stdout bytes.Buffer
	r := Runner{BaseDir: base, Out: io.Discard, Policy: Policy{Ambient: true, Summary: true, SummaryRoot: true, Out: io.Discard, Stdout: &stdout}}
	if err := r.Run("plan", roots); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.HasPrefix(got, "━━━ cloudflare ━━━\n") {
		t.Errorf("summary lacks its root header:\n%s", got)
	}
}
