package swoop

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/adrg/xdg"
)

func TestState_RoundTrip(t *testing.T) {
	// Use a temp dir for XDG state.
	tmp := t.TempDir()
	origState := xdg.StateHome
	xdg.StateHome = tmp
	defer func() { xdg.StateHome = origState }()

	projectDir := filepath.Join(tmp, "myproject")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Load (should be empty).
	state, err := LoadState(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Entries) != 0 {
		t.Fatalf("expected empty state, got %d entries", len(state.Entries))
	}

	// Record some actions.
	state.RecordInit("dev/networking/vpc")
	state.RecordPlan("dev/networking/vpc", "0 to add, 1 to change, 0 to destroy", []string{"~   aws_vpc.main"})
	state.RecordApply("dev/data-stores/fhr-db", ApplyRecord{Commit: "c0ffee", Fingerprint: "abc"}, true)

	if err := state.Save(); err != nil {
		t.Fatal(err)
	}

	// Reload and verify.
	state2, err := LoadState(projectDir)
	if err != nil {
		t.Fatal(err)
	}

	vpc := state2.Entries["dev/networking/vpc"]
	if vpc == nil {
		t.Fatal("expected entry for dev/networking/vpc")
	}
	if vpc.LastInit == nil {
		t.Error("expected LastInit to be set")
	}
	if vpc.LastPlan == nil {
		t.Error("expected LastPlan to be set")
	}
	if vpc.PlanResult != "0 to add, 1 to change, 0 to destroy" {
		t.Errorf("PlanResult = %q", vpc.PlanResult)
	}
	if !slices.Equal(vpc.PlanResources, []string{"~   aws_vpc.main"}) {
		t.Errorf("PlanResources = %v", vpc.PlanResources)
	}

	fhr := state2.Entries["dev/data-stores/fhr-db"]
	if fhr == nil {
		t.Fatal("expected entry for dev/data-stores/fhr-db")
	}
	if fhr.LastApply == nil {
		t.Error("expected LastApply to be set")
	}
}

func TestSinceApply(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("# one\n")
	root := Root{Path: "dev/vpc", AbsPath: dir}
	fp, err := rootFingerprint(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &State{Entries: map[string]*StateEntry{}}
	check := func(when, want string) {
		t.Helper()
		if got := s.Entries[root.Path].SinceApply(root); got != want {
			t.Errorf("%s: SinceApply = %q, want %q", when, got, want)
		}
	}

	check("never applied here", SinceApplyUnknown)
	// A first apply that fails leaves nothing to compare with.
	s.RecordApply(root.Path, ApplyRecord{Commit: "c0ffee", Fingerprint: fp}, false)
	check("first apply failed", SinceApplyFailed)

	s.RecordApply(root.Path, ApplyRecord{Commit: "c0ffee", Fingerprint: fp}, true)
	check("applied", SinceApplySame)
	write("# two\n")
	check("edited", SinceApplyChanged)

	// A failed apply keeps the last good one's record.
	s.RecordApply(root.Path, ApplyRecord{Commit: "decaf", Fingerprint: "other"}, false)
	check("later apply failed", SinceApplyFailed)
	if e := s.Entries[root.Path]; e.ApplyCommit != "c0ffee" || e.ApplyFingerprint != fp {
		t.Errorf("a failed apply overwrote the last good one: %+v", e)
	}

	// An entry from before fingerprints were kept has a time and nothing to compare.
	now := time.Now()
	s.Entries[root.Path] = &StateEntry{LastApply: &now}
	check("no fingerprint", SinceApplyUnknown)
}

func TestState_RecordTimestamps(t *testing.T) {
	tmp := t.TempDir()
	origState := xdg.StateHome
	xdg.StateHome = tmp
	defer func() { xdg.StateHome = origState }()

	state, err := LoadState(tmp)
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now().UTC().Add(-time.Second)
	state.RecordPlan("test/root", "1 to add, 0 to change, 0 to destroy", []string{"+   a.b"})
	state.RecordPlan("test/root", "no changes", nil)
	after := time.Now().UTC().Add(time.Second)

	e := state.Entries["test/root"]
	if e.LastPlan == nil {
		t.Fatal("LastPlan should be set")
	}
	if e.PlanResult != "no changes" || e.PlanResources != nil {
		t.Errorf("a later plan should replace the result and resources, got %q %v", e.PlanResult, e.PlanResources)
	}
	if e.LastPlan.Before(before) || e.LastPlan.After(after) {
		t.Errorf("LastPlan %v not in expected range [%v, %v]", e.LastPlan, before, after)
	}
}

// fakeTerraform puts a terraform on PATH that exits as FAKE_APPLY_EXIT says on apply, and on show edits the root's config, as someone might while the summary renders.
func fakeTerraform(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\nshow) echo '# edited' >> main.tf; echo '{}' ;;\napply) exit \"${FAKE_APPLY_EXIT:-0}\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "terraform"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Execute checks a saved plan against the caller's kube env, so the developer's must not leak in.
	for _, name := range kubeEnvNames {
		t.Setenv(name, "")
	}
	origState := xdg.StateHome
	xdg.StateHome = t.TempDir()
	t.Cleanup(func() { xdg.StateHome = origState })
}

func TestExecute_RecordsApply(t *testing.T) {
	fakeTerraform(t)
	root := planRoot(t)
	base := filepath.Dir(filepath.Dir(root.AbsPath))
	entry := func() *StateEntry {
		t.Helper()
		state, err := LoadState(base)
		if err != nil {
			t.Fatal(err)
		}
		return state.Entries[root.Path]
	}
	fp, err := rootFingerprint(root.AbsPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("FAKE_APPLY_EXIT", "1")
	if _, err := Execute(nil, root, base, "apply", Resolution{}, Policy{}); err == nil {
		t.Fatal("a failing apply returned no error")
	}
	if e := entry(); e == nil || e.LastApply != nil || e.LastApplyFailed == nil || e.ApplyFingerprint != "" {
		t.Errorf("after a failed apply: %+v", e)
	}

	t.Setenv("FAKE_APPLY_EXIT", "0")
	if _, err := Execute(nil, root, base, "apply", Resolution{}, Policy{}); err != nil {
		t.Fatal(err)
	}
	if e := entry(); e.LastApply == nil || e.LastApplyFailed != nil || e.ApplyFingerprint != fp || e.SinceApply(root) != SinceApplySame {
		t.Errorf("after an apply: %+v", e)
	}

	// A saved plan applies what it was made from, though the config is edited before terraform runs.
	if err := os.WriteFile(filepath.Join(root.AbsPath, "main.tf"), []byte("terraform {}\n# planned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	planned, err := rootFingerprint(root.AbsPath)
	if err != nil {
		t.Fatal(err)
	}
	savePlan(t, root, Resolution{})
	var out bytes.Buffer
	if _, err := Execute(nil, root, base, "apply", Resolution{}, Policy{ApplyPlan: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	e := entry()
	if e.ApplyFingerprint != planned {
		t.Errorf("a saved-plan apply recorded the checkout's fingerprint, not the plan's")
	}
	if got := e.SinceApply(root); got != SinceApplyChanged {
		t.Errorf("SinceApply after an edit during the apply = %q", got)
	}
}
