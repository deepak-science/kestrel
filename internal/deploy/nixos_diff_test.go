package deploy

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/nixhost"
)

const (
	liveSys  = "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-nixos-system-myapp-vm-26.11.20261201.abc1234"
	builtSys = "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-nixos-system-myapp-vm-26.11.20261210.def5678"
	oldSys   = "/nix/store/cccccccccccccccccccccccccccccccc-nixos-system-myapp-vm-26.11.20261120.0123456"
)

type nixReply struct {
	out  string
	code int
}

// fakeNix answers each step of a nixos diff by what the command is; a step left unset succeeds.
type fakeNix struct {
	version, record, build, system, copy, closures, activate, machineID, save *nixReply
	steps                                                                     []string
}

func (f *fakeNix) Run(_ context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	var step string
	var r *nixReply
	def := ""
	switch {
	case strings.Contains(line, "kest-activate version"):
		step, r, def = "version", f.version, `{"protocol":1}`
	case strings.Contains(line, "record --read"):
		step, r, def = "record", f.record, `{"content":"","hash":""}`
	case c.Name == "nix" && strings.Contains(line, " build "):
		step, r, def = "build", f.build, builtSys+"\n"
	case strings.Contains(line, "readlink"):
		step, r, def = "system", f.system, liveSys+"\n"+liveSys+"\nsystem-41-link\n"
	case c.Name == "nix" && strings.Contains(line, " copy "):
		step, r = "copy", f.copy
	case strings.Contains(line, "diff-closures"):
		step, r, def = "closures", f.closures, "myapp: 1.6.0 → 1.7.0\nopenssl: 3.5.1 → 3.5.2\n"
	case strings.Contains(line, "cat /etc/machine-id"):
		step, r, def = "machine-id", f.machineID, testMachineID+"\n"
	case strings.Contains(line, "kest-activate save"):
		step, r, def = "save", f.save, builtSys+"\n"
	case strings.Contains(line, "dry-activate"):
		step, r, def = "activate", f.activate, "would restart the following units: myapp.service\n"
	default:
		return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s", line)
	}
	f.steps = append(f.steps, step)
	if r == nil {
		r = &nixReply{out: def}
	}
	if r.code != 0 {
		return nixhost.Output{Stderr: r.out, ExitCode: r.code}, fmt.Errorf("exit status %d", r.code)
	}
	return nixhost.Output{Stdout: r.out}, nil
}

func useFakeNix(t *testing.T, f *fakeNix, imports bool) {
	t.Helper()
	runner, check := NixosRunner, importsHostModule
	NixosRunner, importsHostModule = f, func(string) bool { return imports }
	t.Cleanup(func() { NixosRunner, importsHostModule = runner, check })
}

func runNixosDiff(t *testing.T, f *fakeNix, imports bool) (string, string, *ExecResult, error) {
	t.Helper()
	useFakeNix(t, f, imports)
	cfg := nixosFixture()
	var out, stdout bytes.Buffer
	res, err := Execute(cfg, "myapp", cfg.Deploys["myapp"], Resolution{}, ActionDiff, Policy{PrintContext: true, Out: &out, Stdout: &stdout}, nil)
	return out.String(), stdout.String(), res, err
}

func TestNixosDiff_Changes(t *testing.T) {
	f := &fakeNix{}
	out, stdout, res, err := runNixosDiff(t, f, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.steps, ","); got != "version,record,build,system,copy,closures,activate" {
		t.Errorf("steps %s", got)
	}
	if res.Unchanged || res.StorePath != builtSys {
		t.Errorf("result %+v", res)
	}
	if out != "myapp → app-vm (myapp-vm)\n" {
		t.Errorf("context %q", out)
	}
	want := "  current  " + liveSys + "  (generation 41)\n" +
		"  new      " + builtSys + "\n\n" +
		"  myapp: 1.6.0 → 1.7.0\n  openssl: 3.5.1 → 3.5.2\n\n" +
		"  would restart the following units: myapp.service\n"
	if stdout != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", stdout, want)
	}
}

func TestNixosDiff_NoChanges(t *testing.T) {
	f := &fakeNix{build: &nixReply{out: liveSys + "\n"}}
	_, stdout, res, err := runNixosDiff(t, f, true)
	if err != nil || !res.Unchanged {
		t.Fatalf("res %+v, %v", res, err)
	}
	if got := strings.Join(f.steps, ","); got != "version,record,build,system" {
		t.Errorf("copied or activated with no changes: %s", got)
	}
	if !strings.HasSuffix(stdout, "\n  no changes\n") {
		t.Errorf("stdout %q", stdout)
	}
}

func TestNixosDiff_BootPending(t *testing.T) {
	f := &fakeNix{system: &nixReply{out: liveSys + "\n" + builtSys + "\nsystem-42-link\n"}, closures: &nixReply{out: "\n"}}
	_, stdout, _, err := runNixosDiff(t, f, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"  current  " + liveSys + "\n", "  boot     " + builtSys + "  (the profile: a reboot runs it)\n", "  no package changes\n"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A host kest can't deploy is refused before anything is built or copied.
func TestNixosDiff_RefusedBeforeBuild(t *testing.T) {
	for name, tc := range map[string]struct {
		version *nixReply
		want    string
	}{
		"no activator":     {&nixReply{code: 127}, "has no kest-activate; import kest.nixosModules.host"},
		"unknown protocol": {&nixReply{out: `{"protocol":99}`}, "speaks protocol 99"},
		"unreachable":      {&nixReply{out: "ssh: connect to host myapp-vm port 22: Connection refused", code: 255}, "Connection refused"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNix{version: tc.version}
			_, _, _, err := runNixosDiff(t, f, true)
			if err == nil || !strings.HasPrefix(err.Error(), "host app-vm: ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
			if got := strings.Join(f.steps, ","); got != "version" {
				t.Errorf("steps %s", got)
			}
		})
	}
}

func TestNixosDiff_NoHostModule(t *testing.T) {
	f := &fakeNix{}
	_, _, _, err := runNixosDiff(t, f, false)
	if err == nil || !strings.Contains(err.Error(), "doesn't import kest.nixosModules.host") {
		t.Errorf("err = %v", err)
	}
	if got := strings.Join(f.steps, ","); got != "version,record,build" {
		t.Errorf("steps %s", got)
	}
}

// diff changes nothing that runs, so another owner, or a record it can't read, only warns.
func TestNixosDiff_OwnerWarns(t *testing.T) {
	other := base64.StdEncoding.EncodeToString([]byte(`{"project":"other","deploy":"theirs"}`))
	for name, tc := range map[string]struct {
		record *nixReply
		want   string
	}{
		"another owner": {&nixReply{out: fmt.Sprintf(`{"content":%q,"hash":"sha256:%064d"}`, other, 0)}, "warning: host app-vm is deployed by other/theirs; deploy would refuse it without --take-over\n"},
		"unreadable":    {&nixReply{out: "sudo: a password is required", code: 1}, "warning: could not read the host's record: "},
	} {
		t.Run(name, func(t *testing.T) {
			out, _, _, err := runNixosDiff(t, &fakeNix{record: tc.record}, true)
			if err != nil || !strings.Contains(out, tc.want) {
				t.Errorf("out %q, err %v", out, err)
			}
		})
	}
}

func TestNixosDiff_StepFails(t *testing.T) {
	for name, tc := range map[string]struct {
		f    *fakeNix
		want string
	}{
		"build":    {&fakeNix{build: &nixReply{out: "error: attribute 'myapp-vm' missing", code: 1}}, "nix build: error: attribute 'myapp-vm' missing"},
		"copy":     {&fakeNix{copy: &nixReply{out: "error: cannot add path: lacks a signature by a trusted key", code: 1}}, "nix copy: error: cannot add path"},
		"activate": {&fakeNix{activate: &nixReply{out: "sudo: a password is required", code: 1}}, "switch-to-configuration dry-activate: "},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := runNixosDiff(t, tc.f, true); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// The running system matches and the profile boots another: nothing to copy, but a deploy still has work to do.
func TestNixosDiff_RunningMatchesProfileDiffers(t *testing.T) {
	f := &fakeNix{build: &nixReply{out: liveSys + "\n"}, system: &nixReply{out: liveSys + "\n" + builtSys + "\nsystem-42-link\n"}}
	_, stdout, res, err := runNixosDiff(t, f, true)
	if err != nil || res.Unchanged {
		t.Fatalf("res %+v, %v", res, err)
	}
	if got := strings.Join(f.steps, ","); got != "version,record,build,system" {
		t.Errorf("steps %s", got)
	}
	if !strings.HasSuffix(stdout, "\n  running system unchanged; a deploy resets the boot profile to it\n") {
		t.Errorf("stdout %q", stdout)
	}
}

// A host with no system profile boots what it was started from, so a build equal to the running system is no changes.
func TestNixosDiff_NoProfileIsUnchanged(t *testing.T) {
	f := &fakeNix{build: &nixReply{out: liveSys + "\n"}, system: &nixReply{out: liveSys + "\n\n\n"}}
	_, _, res, err := runNixosDiff(t, f, true)
	if err != nil || !res.Unchanged {
		t.Fatalf("res %+v, %v", res, err)
	}
}
