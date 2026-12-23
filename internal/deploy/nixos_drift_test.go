package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/activator"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

const bootSys = "/nix/store/cccccccccccccccccccccccccccccccc-nixos-system-myapp-vm-26.11.20261215.0123456"

// evalHost answers the commands drift and versions run: nix eval locally, and the host's system, release and record over SSH.
type evalHost struct {
	evaluated, current, profile string
	record                      []byte
	// evalErr and sshErr fail the local eval and every SSH call.
	evalErr, sshErr, recordErr bool
	// recordErr fails record --read alone, as sudo refusing it would.
	// release and evalRelease are the host's release script output and nix eval's JSON.
	release, evalRelease string
	cmds                 []nixhost.Cmd
}

func (f *evalHost) Run(_ context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	f.cmds = append(f.cmds, c)
	line := c.Name + " " + strings.Join(c.Args, " ")
	if c.Name == "nix" && strings.Contains(line, " eval ") {
		if f.evalErr {
			return nixhost.Output{ExitCode: 1, Stderr: "error: attribute 'myapp-vm' missing"}, fmt.Errorf("exit status 1")
		}
		if strings.Contains(line, "--json") {
			return nixhost.Output{Stdout: f.evalRelease}, nil
		}
		return nixhost.Output{Stdout: f.evaluated}, nil
	}
	if c.Name != "ssh" {
		return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s", line)
	}
	if f.sshErr {
		return nixhost.Output{ExitCode: 255, Stderr: "ssh: connect to host myapp-vm port 22: No route to host"}, fmt.Errorf("exit status 255")
	}
	switch {
	case strings.Contains(line, "readlink"):
		return nixhost.Output{Stdout: f.current + "\n" + f.profile + "\nsystem-7-link\n"}, nil
	case strings.Contains(line, "os-release"):
		return nixhost.Output{Stdout: f.release}, nil
	case strings.Contains(line, "record --read"):
		if f.recordErr {
			return nixhost.Output{ExitCode: 1, Stderr: "sudo: a password is required"}, fmt.Errorf("exit status 1")
		}
		read := activator.RecordRead{}
		if f.record != nil {
			read = activator.RecordRead{Content: f.record, Hash: activator.HashRecord(f.record)}
		}
		b, _ := json.Marshal(read)
		return nixhost.Output{Stdout: string(b)}, nil
	}
	return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s", line)
}

func useEvalHost(t *testing.T, f *evalHost) *config.Config {
	t.Helper()
	prev := NixosRunner
	NixosRunner = f
	t.Cleanup(func() { NixosRunner = prev })
	return hostProject(t, "")
}

func recordFor(storePath string) []byte {
	b, _ := json.Marshal(Record{Schema: RecordSchema, Project: "shop", Deploy: "myapp", Target: "app-vm", Result: ResultOK, Commit: "0123456789abcdef", StorePath: storePath, At: "2026-12-20T10:00:00Z"})
	return b
}

func TestNixosDrift(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		evaluated, current, profile string
		record                      []byte
		recordErr                   bool
		drift, pending              bool
		details                     []string
	}{
		{name: "clean", evaluated: liveSys, current: liveSys, profile: liveSys},
		{name: "clean, no profile", evaluated: liveSys, current: liveSys},
		{name: "clean, profile boots another", evaluated: liveSys, current: liveSys, profile: bootSys,
			details: []string{"the system profile boots another system: " + bootSys}},
		{name: "reboot pending", evaluated: bootSys, current: liveSys, profile: bootSys, pending: true,
			details: []string{"the system profile boots it; the host runs " + liveSys}},
		{name: "git moved on", evaluated: builtSys, current: liveSys, profile: liveSys, record: recordFor(liveSys), drift: true,
			details: []string{"evaluated " + builtSys, "running   " + liveSys, "the running system is the one the record names (0123456 at 2026-12-20T10:00:00Z): git moved on"}},
		{name: "changed outside kest", evaluated: builtSys, current: liveSys, profile: bootSys, record: recordFor(builtSys), drift: true,
			details: []string{"evaluated " + builtSys, "running   " + liveSys, "profile   " + bootSys, "the running system is not the one the record names (" + builtSys + "): changed outside kest"}},
		{name: "no record", evaluated: builtSys, current: liveSys, profile: liveSys, drift: true,
			details: []string{"evaluated " + builtSys, "running   " + liveSys, "no record on the host: nothing says what kest deployed"}},
		// None of these fails the check: the record line only explains the drift.
		{name: "another deploy's record", evaluated: builtSys, current: liveSys, profile: liveSys, record: otherRecord(), drift: true,
			details: []string{"evaluated " + builtSys, "running   " + liveSys, "the host's record is shop/other's, not this deploy's"}},
		{name: "unreadable record", evaluated: builtSys, current: liveSys, profile: liveSys, record: []byte("{"), drift: true,
			details: []string{"evaluated " + builtSys, "running   " + liveSys, "the host's record: unreadable record: unexpected end of JSON input"}},
		{name: "record read fails", evaluated: builtSys, current: liveSys, profile: liveSys, recordErr: true, drift: true,
			details: []string{"evaluated " + builtSys, "running   " + liveSys, "can't read the host's record: sudo -n /run/current-system/sw/bin/kest-activate record --read: sudo: a password is required"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &evalHost{evaluated: tc.evaluated + "\n", current: tc.current, profile: tc.profile, record: tc.record, recordErr: tc.recordErr}
			cfg := useEvalHost(t, f)
			rep, err := Drift(cfg, "myapp", cfg.Deploys["myapp"], Resolution{}, Policy{})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Drift != tc.drift || rep.RebootPending != tc.pending || strings.Join(rep.Details, "\n") != strings.Join(tc.details, "\n") {
				t.Errorf("report = %+v", rep)
			}
		})
	}
}

// The evaluation runs locally in the project, of the toplevel's out path, and never builds.
func TestNixosDrift_EvalCommand(t *testing.T) {
	f := &evalHost{evaluated: liveSys, current: liveSys, profile: liveSys}
	cfg := useEvalHost(t, f)
	if _, err := NixosDrift(cfg, "myapp", cfg.Deploys["myapp"]); err != nil {
		t.Fatal(err)
	}
	eval := f.cmds[0]
	want := fmt.Sprintf(`eval --no-write-lock-file --raw %s#nixosConfigurations."myapp-vm".config.system.build.toplevel.outPath`, cfg.ProjectPath("nixos"))
	if eval.Name != "nix" || !strings.HasSuffix(strings.Join(eval.Args, " "), want) || eval.Dir != cfg.ProjectDir() {
		t.Errorf("eval = %+v", eval)
	}
	for _, c := range f.cmds {
		if strings.Contains(strings.Join(c.Args, " "), " build ") {
			t.Errorf("drift built: %+v", c)
		}
	}
}

func TestNixosDrift_Errors(t *testing.T) {
	f := &evalHost{evalErr: true}
	cfg := useEvalHost(t, f)
	if _, err := NixosDrift(cfg, "myapp", cfg.Deploys["myapp"]); err == nil || !strings.Contains(err.Error(), "attribute 'myapp-vm' missing") {
		t.Errorf("eval failure: %v", err)
	}
	f = &evalHost{evaluated: liveSys, sshErr: true}
	cfg = useEvalHost(t, f)
	if _, err := NixosDrift(cfg, "myapp", cfg.Deploys["myapp"]); err == nil || !strings.Contains(err.Error(), "host app-vm") {
		t.Errorf("ssh failure: %v", err)
	}
}

func TestNixosVersions(t *testing.T) {
	f := &evalHost{
		release:     "\"26.11\"\n\"26.11.20261201.abc1234\"\n{\"nixosVersion\":\"26.11.20261201.abc1234\",\"nixpkgsRevision\":\"abc1234abc1234abc1234abc1234abc1234abc12\"}\n",
		evalRelease: `{"release":"26.11","version":"26.11.20261210.def5678","revision":"def5678def5678def5678def5678def5678def56"}`,
	}
	cfg := useEvalHost(t, f)
	report, err := Versions(cfg, []string{"myapp"})
	if err != nil || len(report.Nixos) != 1 || len(report.Entries) != 0 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	v := report.Nixos[0]
	if v.Running == nil || *v.Running != (nixhost.Release{Release: "26.11", Version: "26.11.20261201.abc1234", Revision: "abc1234abc1234abc1234abc1234abc1234abc12"}) {
		t.Errorf("running = %+v", v.Running)
	}
	if v.Evaluated == nil || v.Evaluated.Revision != "def5678def5678def5678def5678def5678def56" || !v.Differs() || len(v.Errors) != 0 {
		t.Errorf("row = %+v", v)
	}
	var out bytes.Buffer
	PrintVersions(&out, report)
	want := "NIXOS  SYSTEM     RELEASE  VERSION                 NIXPKGS\n" +
		"myapp  running    26.11    26.11.20261201.abc1234  abc1234abc12\n" +
		"       evaluated  26.11    26.11.20261210.def5678  def5678def56\n"
	if out.String() != want {
		t.Errorf("table:\n%s\nwant:\n%s", out.String(), want)
	}
	if notes := VersionNotes(report); len(notes) != 1 || !strings.HasPrefix(notes[0], "differs: 1 nixos deploy(s)") {
		t.Errorf("notes = %q", notes)
	}
}

// A host without nixos-version, or one SSH can't reach, still gets its row; the note says what couldn't be read.
func TestNixosVersions_Partial(t *testing.T) {
	f := &evalHost{release: "\"26.11\"\n\"26.11.20261201.abc1234\"\n\n", evalRelease: `{"release":"26.11","version":"26.11.20261201.abc1234","revision":null}`}
	cfg := useEvalHost(t, f)
	report, err := Versions(cfg, []string{"myapp"})
	if err != nil || report.Nixos[0].Running.Revision != "" || report.Nixos[0].Differs() || len(VersionNotes(report)) != 0 {
		t.Errorf("no nixos-version: %+v %v", report.Nixos, err)
	}

	f = &evalHost{sshErr: true, evalErr: true}
	cfg = useEvalHost(t, f)
	report, err = Versions(cfg, []string{"myapp"})
	if err != nil {
		t.Fatal(err)
	}
	v := report.Nixos[0]
	if v.Running != nil || v.Evaluated != nil || len(v.Errors) != 2 || v.Differs() {
		t.Errorf("unreachable: %+v", v)
	}
	notes := VersionNotes(report)
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "unread: myapp: running: host app-vm: ssh could not reach the host") || !strings.HasPrefix(notes[1], "unread: myapp: evaluated: nix eval:") {
		t.Errorf("notes = %q", notes)
	}
	var out bytes.Buffer
	PrintVersions(&out, report)
	if !strings.Contains(out.String(), "myapp  running    unread") {
		t.Errorf("table:\n%s", out.String())
	}
}

func otherRecord() []byte {
	b, _ := json.Marshal(Record{Schema: RecordSchema, Project: "shop", Deploy: "other", Target: "app-vm", Result: ResultOK, StorePath: liveSys})
	return b
}
