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
	cfg := hostProject(t, "")
	dir := cfg.ProjectDir()
	git := gitIn(t, dir)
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
		got := mustChangedDeploys(t, cfg, nil, nil, false, []string{"myapp"}, []string{filepath.Join(dir, file)})
		if (len(got) == 1) != want {
			t.Errorf("%s: selected %v, want %v", file, got, want)
		}
	}
	files := selectedCoversFingerprinted(t, cfg)
	if !slices.ContainsFunc(files, func(f inputFile) bool { return f.label == "flake/flake.nix" }) {
		t.Errorf("files = %+v", files)
	}
}

// selectedCoversFingerprinted checks that --changed selects on every file the deploy's fingerprint hashes, and returns those files.
func selectedCoversFingerprinted(t *testing.T, cfg *config.Config) []inputFile {
	t.Helper()
	in, err := deployInputs(cfg, cfg.Deploys["myapp"])
	if err != nil {
		t.Fatal(err)
	}
	files, err := in.files()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !in.has(f.path) {
			t.Errorf("fingerprinted %s, which --changed doesn't select on", f.path)
		}
	}
	return files
}

func gitIn(t *testing.T, dir string) func(args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	return func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// A flake in a subdirectory of a git work tree can import from ../, as Nix copies the whole work tree: a tracked file there counts for both the fingerprint and --changed.
func TestFingerprint_NixosFlakeGitSubdirImportsParent(t *testing.T) {
	cfg := hostProject(t, "")
	dir := cfg.ProjectDir()
	git := gitIn(t, dir)
	writeScript(t, cfg, "nixos/flake.nix", "{ outputs = _: { v = (import ../shared/common.nix).v; }; }\n")
	writeScript(t, cfg, "shared/common.nix", "{ v = 1; }\n")
	git("init", "-q")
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
	writeScript(t, cfg, "shared/common.nix", "{ v = 2; }\n")
	if fp() == base {
		t.Error("an edit to a tracked file the flake imports from ../ left the fingerprint alone")
	}
	edited := fp()
	writeScript(t, cfg, "shared/scratch.nix", "{ }\n")
	if fp() != edited {
		t.Error("an untracked file outside the flake changed the fingerprint")
	}

	for file, want := range map[string]bool{
		"shared/common.nix": true,
		"nixos/flake.nix":   true,
		".kestconfig":       true,
	} {
		got := mustChangedDeploys(t, cfg, nil, nil, false, []string{"myapp"}, []string{filepath.Join(dir, file)})
		if (len(got) == 1) != want {
			t.Errorf("%s: selected %v, want %v", file, got, want)
		}
	}
	if got := mustChangedDeploys(t, cfg, nil, nil, false, []string{"myapp"}, []string{filepath.Join(filepath.Dir(dir), "elsewhere.nix")}); len(got) != 0 {
		t.Errorf("a file outside the work tree selected %v", got)
	}

	files := selectedCoversFingerprinted(t, cfg)
	for _, label := range []string{"flake/nixos/flake.nix", "flake/shared/common.nix"} {
		if !slices.ContainsFunc(files, func(f inputFile) bool { return f.label == label }) {
			t.Errorf("no %s in %+v", label, files)
		}
	}
}

// Outside git the flake is every file under it, but a stray .git directory isn't something Nix copies.
func TestFingerprint_NixosFlakeOutsideGitSkipsDotGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := hostProject(t, "")
	writeScript(t, cfg, "nixos/.git/junk", "a\n")
	in, err := deployInputs(cfg, cfg.Deploys["myapp"])
	if err != nil {
		t.Fatal(err)
	}
	if in.flakeInGit {
		t.Fatal("a directory git doesn't recognise read as a work tree")
	}
	a, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	writeScript(t, cfg, "nixos/.git/junk", "b\n")
	if b, err := nixosFingerprint(cfg, "myapp"); err != nil || b != a {
		t.Errorf("an edit under .git: %v, fingerprint changed %v", err, b != a)
	}
}

// Only git saying the flake isn't in a repository reads as outside git; any other failure would fingerprint files Nix doesn't copy.
func TestFingerprint_NixosFlakeGitFailure(t *testing.T) {
	fakeGit := func(t *testing.T, script string) {
		t.Helper()
		bin := t.TempDir()
		if script != "" {
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", bin)
	}
	for _, tc := range []struct {
		name, script, want string
	}{
		{"git missing", "", "executable file not found"},
		{"dubious ownership", "echo \"fatal: detected dubious ownership in repository at '$PWD'\" >&2\nexit 128\n", "dubious ownership"},
		{"other exit", "echo 'fatal: index file corrupt' >&2\nexit 1\n", "index file corrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hostProject(t, "")
			fakeGit(t, tc.script)
			_, err := nixosFingerprint(cfg, "myapp")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("fingerprint error = %v, want one mentioning %q", err, tc.want)
			}
			if _, err := changedDeploys(cfg, nil, nil, false, []string{"myapp"}, nil); err == nil {
				t.Error("--changed selected with git failing")
			}
		})
	}
	t.Run("not a git repository", func(t *testing.T) {
		cfg := hostProject(t, "")
		fakeGit(t, "echo 'fatal: not a git repository (or any of the parent directories): .git' >&2\nexit 128\n")
		if _, err := nixosFingerprint(cfg, "myapp"); err != nil {
			t.Errorf("outside git: %v", err)
		}
	})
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

// git's prefix is of the resolved path, so a flake path through a symlink inside the work tree is refused rather than given the wrong root, here the repository around it.
func TestFingerprint_NixosFlakeSymlinkInsideWorkTree(t *testing.T) {
	cfg := hostProject(t, "")
	dir := cfg.ProjectDir()
	outer := filepath.Dir(dir)
	if err := os.WriteFile(filepath.Join(outer, "outer.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOuter := gitIn(t, outer)
	gitOuter("init", "-q")
	gitOuter("add", "outer.txt")
	gitOuter("commit", "-q", "-m", "outer")

	writeScript(t, cfg, "real/sub/flake.nix", "{ outputs = _: { }; }\n")
	if err := os.RemoveAll(filepath.Join(dir, "nixos")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/sub", filepath.Join(dir, "nixos")); err != nil {
		t.Fatal(err)
	}
	git := gitIn(t, dir)
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "init")

	_, err := nixosFingerprint(cfg, "myapp")
	if err == nil || !strings.Contains(err.Error(), "crosses a symlink inside its git work tree") {
		t.Errorf("fingerprint error = %v, want the symlink refused", err)
	}
	if _, err := changedDeploys(cfg, nil, nil, false, []string{"myapp"}, nil); err == nil {
		t.Error("--changed selected through a symlink inside the work tree")
	}
}

// A symlink above the work tree is fine, and the root keeps the spelling of the path given.
func TestFlakeRoot_SymlinkAboveWorkTree(t *testing.T) {
	cfg := hostProject(t, "")
	dir := cfg.ProjectDir()
	git := gitIn(t, dir)
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "init")
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(dir, via); err != nil {
		t.Fatal(err)
	}
	root, inGit, err := flakeRoot(filepath.Join(via, "nixos"))
	if err != nil || !inGit || root != via {
		t.Fatalf("flakeRoot = %q, %v, %v; want %q, true, nil", root, inGit, err, via)
	}
}
