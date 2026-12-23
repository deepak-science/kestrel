package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/activator"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// readHost is a host as a read of its record sees it: the record file and the system profile.
type readHost struct {
	record      []byte
	profile     string
	unreachable bool
	steps       []string
}

func (f *readHost) Run(_ context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	if f.unreachable {
		return nixhost.Output{ExitCode: 255, Stderr: "ssh: connect to host myapp-vm port 22: No route to host"}, fmt.Errorf("exit status 255")
	}
	reply := func(step, out string) (nixhost.Output, error) {
		f.steps = append(f.steps, step)
		return nixhost.Output{Stdout: out}, nil
	}
	switch {
	case strings.Contains(line, "kest-activate version"):
		return reply("version", `{"protocol":1}`)
	case strings.Contains(line, "record --read"):
		read := activator.RecordRead{}
		if f.record != nil {
			read = activator.RecordRead{Content: f.record, Hash: activator.HashRecord(f.record)}
		}
		b, _ := json.Marshal(read)
		return reply("read", string(b))
	case strings.Contains(line, "readlink"):
		return reply("system", liveSys+"\n"+f.profile+"\nsystem-7-link\n")
	}
	return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s", line)
}

func useReadHost(t *testing.T, f *readHost) {
	t.Helper()
	prev := NixosRunner
	NixosRunner = f
	t.Cleanup(func() { NixosRunner = prev })
}

// hostRecordJSON is a record this deploy wrote, with the tree's fingerprint unless one is given.
func hostRecordJSON(t *testing.T, cfg *config.Config, mutate func(*Record)) []byte {
	t.Helper()
	fp, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	rec := Record{Schema: RecordSchema, Project: "shop", Deploy: "myapp", Target: "app-vm", Result: ResultOK, Fingerprint: fp, StorePath: builtSys, At: "2026-12-20T10:00:00Z", By: "kest"}
	if mutate != nil {
		mutate(&rec)
	}
	b, _ := json.Marshal(rec)
	return b
}

func TestFingerprint_NixosFlake(t *testing.T) {
	cfg := hostProject(t, "")
	fp := func() string {
		t.Helper()
		got, err := nixosFingerprint(cfg, "myapp")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := fp()
	writeScript(t, cfg, "nixos/hosts/app.nix", "{ }\n")
	afterAdd := fp()
	if afterAdd == before {
		t.Error("a file added to the flake left the fingerprint alone")
	}
	writeScript(t, cfg, "nixos/hosts/app.nix", "{ services.nginx.enable = true; }\n")
	edited := fp()
	if edited == afterAdd {
		t.Error("a flake file's edit left the fingerprint alone")
	}
	writeScript(t, cfg, "other/readme.md", "x\n")
	if fp() != edited {
		t.Error("a file outside the flake changed the fingerprint")
	}
}

// In a git work tree the flake is what git tracks: an untracked file isn't copied by Nix, so it doesn't count, and flake.lock does.
func TestFingerprint_NixosFlakeGitTracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := hostProject(t, "")
	dir := cfg.ProjectDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	writeScript(t, cfg, "nixos/flake.lock", `{"nodes":{}}`+"\n")
	git("add", ".")
	git("commit", "-q", "-m", "init")

	fp := func() string {
		t.Helper()
		got, err := nixosFingerprint(cfg, "myapp")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	base := fp()
	writeScript(t, cfg, "nixos/scratch.nix", "{ }\n")
	if fp() != base {
		t.Error("an untracked file in the flake changed the fingerprint")
	}
	git("add", "nixos/scratch.nix")
	staged := fp()
	if staged == base {
		t.Error("a staged file in the flake left the fingerprint alone")
	}
	writeScript(t, cfg, "nixos/flake.lock", `{"nodes":{"nixpkgs":{}}}`+"\n")
	if fp() == staged {
		t.Error("a flake.lock bump left the fingerprint alone")
	}
	// A tracked file deleted from the work tree isn't in what Nix copies.
	if err := os.Remove(filepath.Join(dir, "nixos", "scratch.nix")); err != nil {
		t.Fatal(err)
	}
	if _, err := nixosFingerprint(cfg, "myapp"); err != nil {
		t.Errorf("deleted tracked file: %v", err)
	}
}

// A symlink in the flake counts by its target, as Nix copies it, so one to a directory doesn't fail.
func TestFingerprint_NixosFlakeSymlink(t *testing.T) {
	cfg := hostProject(t, "")
	link := filepath.Join(cfg.ProjectDir(), "nixos", "modules")
	if err := os.Symlink("../shared", link); err != nil {
		t.Fatal(err)
	}
	a, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", link); err != nil {
		t.Fatal(err)
	}
	if b, err := nixosFingerprint(cfg, "myapp"); err != nil || b == a {
		t.Errorf("retargeted symlink: %v, same fingerprint %v", err, b == a)
	}
}

// --changed=<ref> selects a nixos deploy on a change anywhere in its flake, and the fingerprint covers what it selects on.
func TestChangedDeploys_NixosFlake(t *testing.T) {
	cfg := hostProject(t, "")
	dir := cfg.ProjectDir()
	for file, want := range map[string]bool{
		"nixos/flake.lock":         true,
		"nixos/hosts/app/conf.nix": true,
		"nixos":                    true,
		"nixos-other/flake.nix":    false,
		"README.md":                false,
	} {
		got := changedDeploys(cfg, nil, nil, false, []string{"myapp"}, []string{filepath.Join(dir, file)})
		if (len(got) == 1) != want {
			t.Errorf("%s: selected %v, want %v", file, got, want)
		}
	}
	files, err := deployInputs(cfg, cfg.Deploys["myapp"]).files()
	if err != nil {
		t.Fatal(err)
	}
	in := deployInputs(cfg, cfg.Deploys["myapp"])
	for _, f := range files {
		if !in.has(f.path) {
			t.Errorf("fingerprinted %s, which --changed doesn't select on", f.path)
		}
	}
	if !slices.ContainsFunc(files, func(f inputFile) bool { return f.label == "flake/flake.nix" }) {
		t.Errorf("files = %+v", files)
	}
}

func TestReadRecords_Host(t *testing.T) {
	cfg := hostProject(t, "")
	cases := []struct {
		name   string
		host   readHost
		mutate func(*Record)
		noRec  bool
		reason string
		hasRec bool
	}{
		{name: "applied", host: readHost{profile: builtSys}, reason: "", hasRec: true},
		{name: "no record", noRec: true, host: readHost{profile: builtSys}, reason: "no record"},
		{name: "attempting", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Result = ResultAttempting }, reason: "didn't finish", hasRec: true},
		{name: "failed", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Result = ResultFailed }, reason: "failed", hasRec: true},
		{name: "rolled back", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Result = ResultRolledBack }, reason: "rolled back", hasRec: true},
		{name: "off", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Result = ResultOff }, reason: "records off", hasRec: true},
		{name: "fingerprint", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Fingerprint = "v1-0000" }, reason: "inputs changed", hasRec: true},
		{name: "profile moved", host: readHost{profile: liveSys}, reason: "system profile isn't the one the record names", hasRec: true},
		{name: "no profile", host: readHost{}, reason: "system profile isn't the one the record names", hasRec: true},
		{name: "other deploy", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Deploy = "other" }, reason: `record belongs to deploy "other"`},
		{name: "other project", host: readHost{profile: builtSys}, mutate: func(r *Record) { r.Project = "elsewhere" }, reason: `record written by project "elsewhere"`},
		{name: "unreachable", host: readHost{unreachable: true}, reason: "can't read host app-vm"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := c.host
			if !c.noRec {
				h.record = hostRecordJSON(t, cfg, c.mutate)
			}
			useReadHost(t, &h)
			st := ReadRecords(cfg, []string{"myapp"}, Policy{})
			if len(st) != 1 {
				t.Fatalf("status = %+v", st)
			}
			got := st[0]
			if c.reason == "" && got.Reason != "" || !strings.Contains(got.Reason, c.reason) {
				t.Errorf("reason = %q, want %q", got.Reason, c.reason)
			}
			if (got.Record != nil) != c.hasRec {
				t.Errorf("record = %+v", got.Record)
			}
			if got.Record != nil && (got.Record.StorePath != builtSys || got.Record.At == "") {
				t.Errorf("record = %+v", got.Record)
			}
		})
	}
}

// The profile is read only for a record that would otherwise say nothing changed.
func TestReadRecords_HostSkipsSystemWhenChanged(t *testing.T) {
	cfg := hostProject(t, "")
	h := &readHost{profile: builtSys}
	h.record = hostRecordJSON(t, cfg, func(r *Record) { r.Result = ResultFailed })
	useReadHost(t, h)
	ReadRecords(cfg, []string{"myapp"}, Policy{})
	if got := strings.Join(h.steps, ","); got != "version,read" {
		t.Errorf("steps = %s", got)
	}
}

func TestSelect_ChangedAppliedHost(t *testing.T) {
	cfg := hostProject(t, "")
	h := &readHost{profile: builtSys}
	h.record = hostRecordJSON(t, cfg, nil)
	useReadHost(t, h)
	sel, err := Select(cfg, Selection{Changed: ChangedApplied})
	if err != nil || len(sel.Names) != 0 || !sel.Applied {
		t.Fatalf("applied: %+v, %v", sel, err)
	}

	writeScript(t, cfg, "nixos/flake.lock", "{}\n")
	sel, err = Select(cfg, Selection{Changed: ChangedApplied})
	if err != nil || !slices.Equal(sel.Names, []string{"myapp"}) {
		t.Fatalf("flake changed: %+v, %v", sel, err)
	}
	if notes := strings.Join(sel.Notes(), "\n"); !strings.Contains(notes, "myapp: inputs changed") {
		t.Errorf("notes = %s", notes)
	}
}
