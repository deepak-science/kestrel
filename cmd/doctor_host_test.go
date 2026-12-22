package cmd

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

type fakeReply struct {
	out  string
	code int
}

// fakeHost answers the probes for one destination; a probe left unset succeeds.
type fakeHost struct {
	machineID, store, version, record *fakeReply
}

type fakeHostRunner struct {
	mu      sync.Mutex
	hosts   map[string]fakeHost
	ignored *fakeReply
	calls   []string
}

func (f *fakeHostRunner) Run(_ context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c.Name+" "+strings.Join(c.Args, " "))
	reply := func(r *fakeReply, def string) (nixhost.Output, error) {
		if r == nil {
			r = &fakeReply{out: def}
		}
		if r.code != 0 {
			return nixhost.Output{Stdout: r.out, Stderr: r.out, ExitCode: r.code}, fmt.Errorf("exit status %d", r.code)
		}
		return nixhost.Output{Stdout: r.out}, nil
	}
	switch c.Name {
	case "git":
		return reply(f.ignored, "")
	case "nix":
		dest := strings.TrimPrefix(c.Args[len(c.Args)-1], "ssh-ng://")
		return reply(f.hosts[dest].store, `{"trusted":1,"url":"ssh-ng://`+dest+`","version":"2.31.2"}`)
	case "ssh":
		dest, remote := c.Args[len(c.Args)-2], c.Args[len(c.Args)-1]
		h := f.hosts[dest]
		switch {
		case remote == "cat /etc/machine-id":
			return reply(h.machineID, dest+"-id\n")
		case strings.HasSuffix(remote, "kest-activate version"):
			return reply(h.version, `{"protocol":1}`)
		case strings.HasSuffix(remote, "record --read"):
			return reply(h.record, `{"content":"","hash":""}`)
		}
	}
	return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s %q", c.Name, c.Args)
}

func useFakeHosts(t *testing.T, f *fakeHostRunner) {
	t.Helper()
	prev := doctorHostRunner
	doctorHostRunner = f
	t.Cleanup(func() { doctorHostRunner = prev })
}

func recordReply(content string) *fakeReply {
	return &fakeReply{out: fmt.Sprintf(`{"content":%q,"hash":"sha256:%064d"}`, base64.StdEncoding.EncodeToString([]byte(content)), 0)}
}

// hostDoctorFixture is a project with one host target and its nixos: deploy, whose flake.nix exists.
func hostDoctorFixture(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "nixos", "flake.nix"))
	return &config.Config{
		Project: "myproject",
		Sources: config.Sources{Project: filepath.Join(root, ".kestconfig")},
		Targets: map[string]config.TargetConfig{"app-vm": {Host: "myapp-vm"}, "dev": {Cluster: "my-cluster"}},
		Deploys: map[string]config.Deploy{
			"myapp":       {Nixos: "nixos#myapp-vm", Target: "app-vm"},
			"myapp-route": {Manifests: "k8s/myapp", Target: "dev"},
		},
	}
}

func checkByLabel(t *testing.T, s checkSection, label string) checkResult {
	t.Helper()
	for _, c := range s.checks {
		if c.label == label {
			return c
		}
	}
	t.Fatalf("section %q has no %q check: %+v", s.name, label, s.checks)
	return checkResult{}
}

func oneHostSection(t *testing.T, c *config.Config) checkSection {
	t.Helper()
	sections := checkDoctorHosts(c)
	if len(sections) != 1 {
		t.Fatalf("got %d host sections, want 1 (cluster targets get none)", len(sections))
	}
	return sections[0]
}

func TestDoctorHost_AllPass(t *testing.T) {
	useFakeHosts(t, &fakeHostRunner{})
	s := oneHostSection(t, hostDoctorFixture(t))
	if s.name != "Host app-vm (myapp-vm)" {
		t.Errorf("section name %q", s.name)
	}
	var labels []string
	for _, c := range s.checks {
		labels = append(labels, c.label)
		if c.status != statusPass {
			t.Errorf("%s: status %d, detail %q", c.label, c.status, c.detail)
		}
	}
	if got, want := strings.Join(labels, ","), "SSH,Nix trust,kest-activate,Record owner,Flake"; got != want {
		t.Errorf("checks %s, want %s in that order", got, want)
	}
	if d := checkByLabel(t, s, "kest-activate").detail; d != "protocol 1" {
		t.Errorf("activator detail %q", d)
	}
}

func TestDoctorHost_SSHFails(t *testing.T) {
	useFakeHosts(t, &fakeHostRunner{hosts: map[string]fakeHost{"myapp-vm": {machineID: &fakeReply{out: "ssh: Could not resolve hostname myapp-vm", code: 255}}}})
	s := oneHostSection(t, hostDoctorFixture(t))
	if c := checkByLabel(t, s, "SSH"); c.status != statusFail || !strings.Contains(c.detail, "Could not resolve") {
		t.Errorf("SSH: %+v", c)
	}
	for _, l := range []string{"Nix trust", "kest-activate", "Record owner"} {
		if c := checkByLabel(t, s, l); c.status != statusSkip {
			t.Errorf("%s after a failed SSH: %+v", l, c)
		}
	}
	if c := checkByLabel(t, s, "Flake"); c.status != statusPass {
		t.Errorf("Flake needs no SSH: %+v", c)
	}
}

func TestDoctorHost_NixTrust(t *testing.T) {
	for name, tc := range map[string]struct {
		store *fakeReply
		want  checkStatus
		in    string
	}{
		"untrusted":      {&fakeReply{out: `{"trusted":0,"url":"ssh-ng://myapp-vm"}`}, statusFail, "not a Nix trusted user"},
		"unreported":     {&fakeReply{out: `{"url":"ssh-ng://myapp-vm"}`}, statusWarn, "doesn't report trust"},
		"ping fails":     {&fakeReply{out: "error: cannot connect to 'myapp-vm'", code: 1}, statusFail, "cannot connect"},
		"unreadable out": {&fakeReply{out: "not json"}, statusFail, "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeHosts(t, &fakeHostRunner{hosts: map[string]fakeHost{"myapp-vm": {store: tc.store}}})
			c := checkByLabel(t, oneHostSection(t, hostDoctorFixture(t)), "Nix trust")
			if c.status != tc.want || !strings.Contains(c.detail, tc.in) {
				t.Errorf("got %+v, want status %d with %q", c, tc.want, tc.in)
			}
		})
	}
}

func TestDoctorHost_Activator(t *testing.T) {
	for name, tc := range map[string]struct {
		version *fakeReply
		in      string
	}{
		"no module":        {&fakeReply{out: "sh: /run/current-system/sw/bin/kest-activate: not found", code: 127}, "import kest.nixosModules.host"},
		"unknown protocol": {&fakeReply{out: `{"protocol":2}`}, "protocol 2, and this kest speaks 1"},
		"fails":            {&fakeReply{out: "kest-activate: boom", code: 1}, "boom"},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeHosts(t, &fakeHostRunner{hosts: map[string]fakeHost{"myapp-vm": {version: tc.version}}})
			s := oneHostSection(t, hostDoctorFixture(t))
			if c := checkByLabel(t, s, "kest-activate"); c.status != statusFail || !strings.Contains(c.detail, tc.in) {
				t.Errorf("got %+v, want a failure with %q", c, tc.in)
			}
			if c := checkByLabel(t, s, "Record owner"); c.status != statusSkip {
				t.Errorf("record read without a known activator: %+v", c)
			}
		})
	}
}

func TestDoctorHost_RecordOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		record *fakeReply
		want   checkStatus
		in     string
	}{
		"ours":            {recordReply(`{"project":"myproject","deploy":"myapp"}`), statusPass, "myapp"},
		"no project side": {recordReply(`{"deploy":"myapp"}`), statusPass, "myapp"},
		"other project":   {recordReply(`{"project":"other","deploy":"myapp"}`), statusWarn, "host app-vm is deployed by other/myapp"},
		"other deploy":    {recordReply(`{"project":"myproject","deploy":"old-name"}`), statusWarn, "deployed by myproject/old-name"},
		"unreadable":      {recordReply(`not json`), statusWarn, "unreadable record"},
		"sudo refused":    {&fakeReply{out: "sudo: a password is required", code: 1}, statusWarn, "could not read the record"},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeHosts(t, &fakeHostRunner{hosts: map[string]fakeHost{"myapp-vm": {record: tc.record}}})
			c := checkByLabel(t, oneHostSection(t, hostDoctorFixture(t)), "Record owner")
			if c.status != tc.want || !strings.Contains(c.detail, tc.in) {
				t.Errorf("got %+v, want status %d with %q", c, tc.want, tc.in)
			}
		})
	}
}

func TestDoctorHost_NoFlakeNix(t *testing.T) {
	useFakeHosts(t, &fakeHostRunner{})
	c := hostDoctorFixture(t)
	if err := os.Remove(filepath.Join(c.ProjectDir(), "nixos", "flake.nix")); err != nil {
		t.Fatal(err)
	}
	if r := checkByLabel(t, oneHostSection(t, c), "Flake"); r.status != statusFail || r.detail != "myapp: no flake.nix in nixos" {
		t.Errorf("got %+v", r)
	}
}

func TestDoctorHost_DuplicateMachineID(t *testing.T) {
	c := hostDoctorFixture(t)
	c.Targets["db-vm"] = config.TargetConfig{Host: "db-vm"}
	c.Targets["alias-vm"] = config.TargetConfig{Host: "kest@myapp-vm"}
	same := &fakeReply{out: "0123abcd\n"}
	useFakeHosts(t, &fakeHostRunner{hosts: map[string]fakeHost{"myapp-vm": {machineID: same}, "kest@myapp-vm": {machineID: same}}})
	sections := checkDoctorHosts(c)
	if len(sections) != 3 {
		t.Fatalf("got %d sections", len(sections))
	}
	for _, s := range sections {
		var dup *checkResult
		for i := range s.checks {
			if s.checks[i].label == "Machine ID" {
				dup = &s.checks[i]
			}
		}
		switch s.name {
		case "Host app-vm (myapp-vm)", "Host alias-vm (kest@myapp-vm)":
			if dup == nil || dup.status != statusWarn {
				t.Errorf("%s: no duplicate warning: %+v", s.name, s.checks)
			}
		default:
			if dup != nil {
				t.Errorf("%s: warned without a duplicate: %+v", s.name, *dup)
			}
		}
	}
	if c := checkByLabel(t, sections[0], "Machine ID"); c.detail != "same /etc/machine-id as target app-vm — two host: targets reach one machine" {
		t.Errorf("alias-vm detail %q", c.detail)
	}
	if c := checkByLabel(t, sections[2], "Record owner"); c.status != statusSkip {
		t.Errorf("db-vm has no nixos deploy, record owner: %+v", c)
	}
}

func TestDoctorHost_ClusterOnlyRunsNothing(t *testing.T) {
	f := &fakeHostRunner{}
	useFakeHosts(t, f)
	c := &config.Config{
		Targets: map[string]config.TargetConfig{"dev": {Cluster: "my-cluster"}},
		Deploys: map[string]config.Deploy{"app": {Manifests: "k8s/app", Target: "dev"}},
	}
	if s := checkDoctorHosts(c); len(s) != 0 {
		t.Errorf("host sections for a cluster-only project: %+v", s)
	}
	if r := checkSavedIgnored(c); r != nil {
		t.Errorf("saved check without a nixos deploy: %+v", *r)
	}
	if len(f.calls) != 0 {
		t.Errorf("ran %q", f.calls)
	}
}

// The real git check-ignore, so the argv and its exit codes are the ones git gives.
func TestCheckSavedIgnored_Git(t *testing.T) {
	c := hostDoctorFixture(t)
	dir := c.ProjectDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init: %v %s", err, out)
	}
	if r := checkSavedIgnored(c); r == nil || r.status != statusWarn {
		t.Errorf("no .gitignore: got %+v", r)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".kest/saved/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := checkSavedIgnored(c); r != nil {
		t.Errorf("ignored: got %+v", *r)
	}
}

func TestCheckSavedIgnored(t *testing.T) {
	c := hostDoctorFixture(t)
	useFakeHosts(t, &fakeHostRunner{})
	if r := checkSavedIgnored(c); r != nil {
		t.Errorf("ignored: got %+v", *r)
	}
	useFakeHosts(t, &fakeHostRunner{ignored: &fakeReply{code: 1}})
	if r := checkSavedIgnored(c); r == nil || r.status != statusWarn || !strings.Contains(r.detail, filepath.Join(".kest", "saved", "myapp.json")) {
		t.Errorf("not ignored: got %+v", r)
	}
	useFakeHosts(t, &fakeHostRunner{ignored: &fakeReply{out: "fatal: not a git repository", code: 128}})
	if r := checkSavedIgnored(c); r != nil {
		t.Errorf("outside a repo: got %+v", *r)
	}
}
