package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

const rootTF = "terraform {\n  backend \"local\" {}\n}\n"

// driftRepo is a committed git repo of three roots, with a drift posture over it that has no deploys.
func driftRepo(t *testing.T, binary string) (Posture, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	for _, r := range []string{"dev/vpc", "dev/rds", "prd/vpc"} {
		if err := os.MkdirAll(filepath.Join(dir, r), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, r, "main.tf"), []byte(rootTF), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-q", "-m", "init")
	cfg := &config.Config{}
	return Posture{
		Binary:   binary,
		Config:   func() *config.Config { return cfg },
		BaseDir:  func() (string, error) { return dir, nil },
		Discover: swoop.Discover,
	}, dir
}

func TestDriftSweepChanged(t *testing.T) {
	for _, binary := range []string{Kest, KestCI} {
		p, dir := driftRepo(t, binary)

		// Nothing changed since HEAD: the normal CI case, reported as errNothingChanged so drift exits 0.
		if _, err := p.sweep(DriftFlags{Sel: Selector{Changed: "HEAD"}}); !errors.Is(err, errNothingChanged) {
			t.Fatalf("%s: clean --changed=HEAD: err = %v, want errNothingChanged", binary, err)
		}

		if err := os.WriteFile(filepath.Join(dir, "dev/rds/main.tf"), []byte(rootTF+"# edit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pk, err := p.Pick(Selector{Changed: "HEAD"}, p.Discover)
		if err != nil || rootList(pk.Roots) != "dev/rds" {
			t.Errorf("%s: --changed=HEAD picked %q, %v; want dev/rds", binary, rootList(pk.Roots), err)
		}
		// A glob narrows the changed set, and a glob missing the change leaves nothing to check.
		pk, err = p.Pick(Selector{Name: "dev/*", Changed: "HEAD"}, p.Discover)
		if err != nil || rootList(pk.Roots) != "dev/rds" {
			t.Errorf("%s: dev/* --changed=HEAD picked %q, %v; want dev/rds", binary, rootList(pk.Roots), err)
		}
		if _, err := p.sweep(DriftFlags{Sel: Selector{Name: "prd/*", Changed: "HEAD"}}); !errors.Is(err, errNothingChanged) {
			t.Errorf("%s: prd/* --changed=HEAD: err = %v, want errNothingChanged", binary, err)
		}

		// A typo is still an error under --changed, not an empty selection.
		for _, sel := range []Selector{
			{Name: "zzz/*", Changed: "HEAD"},
			{Dir: "nope", Changed: "HEAD"},
			{Target: "nowhere", Changed: "HEAD"},
		} {
			_, err := p.sweep(DriftFlags{Sel: sel})
			if err == nil || errors.Is(err, errNothingChanged) || !strings.Contains(err.Error(), "matched no") {
				t.Errorf("%s: %+v: err = %v, want a no-match error", binary, sel, err)
			}
		}
	}
}

func TestDriftSweepGlob(t *testing.T) {
	_, kestci := postures(true)
	pk, err := kestci.Pick(Selector{Name: "*/vpc"}, kestci.Discover)
	if err != nil || rootList(pk.Roots) != "dev/vpc,prd/vpc" || pk.WantDeploys {
		t.Errorf("*/vpc picked roots %q (deploys %v), %v", rootList(pk.Roots), pk.WantDeploys, err)
	}
	sel, err := sweepSelection(kestci, pk, DriftFlags{})
	if err != nil || rootList(sel.Roots) != "dev/vpc,prd/vpc" || len(sel.Deploys) != 0 {
		t.Errorf("*/vpc swept roots %q deploys %v, %v", rootList(sel.Roots), sel.Deploys, err)
	}
}

func TestDriftSweepExclusionsStaySkipped(t *testing.T) {
	kest, _ := postures(true)
	cfg := kest.Config()
	cfg.Drift.ExcludeRoots = []config.RootExclusion{{Path: "dev/rds", Reason: "manual"}}
	pk, err := kest.Pick(Selector{Name: "dev/*"}, kest.Discover)
	if err != nil {
		t.Fatal(err)
	}
	sel, err := sweepSelection(kest, pk, DriftFlags{})
	if err != nil || rootList(sel.Roots) != "dev/vpc" || len(sel.Skipped) != 1 || sel.Skipped[0].Name != "dev/rds" || sel.Skipped[0].Summary != "manual" {
		t.Errorf("dev/* with dev/rds excluded: roots %q skipped %+v, %v", rootList(sel.Roots), sel.Skipped, err)
	}
}
