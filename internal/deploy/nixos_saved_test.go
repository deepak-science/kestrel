package deploy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testMachineID = "0123456789abcdef0123456789abcdef"

var saveActivator = &nixReply{out: `{"protocol":1,"features":["switch-boot","switch-generation","save"]}`}

func runNixosDiffSave(t *testing.T, f *fakeNix, file string) (string, error) {
	t.Helper()
	useFakeNix(t, f, true)
	cfg := hostProject(t, "")
	var out bytes.Buffer
	_, err := NixosDiffSave(cfg, "myapp", cfg.Deploys["myapp"], Policy{Out: &out, Stdout: &bytes.Buffer{}}, file)
	return out.String(), err
}

func TestNixosDiffSave(t *testing.T) {
	useFakeNix(t, nil, true)
	cfg := hostProject(t, "")
	f := &fakeNix{version: saveActivator}
	NixosRunner = f
	var out bytes.Buffer
	if _, err := NixosDiffSave(cfg, "myapp", cfg.Deploys["myapp"], Policy{Out: &out, Stdout: &bytes.Buffer{}}, SavedDefault); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if want := "version,version,record,build,system,copy,closures,activate,machine-id,save"; strings.Join(f.steps, ",") != want {
		t.Errorf("steps\n got %s\nwant %s", strings.Join(f.steps, ","), want)
	}
	path := filepath.Join(cfg.ProjectDir(), ".kest", "saved", "myapp.json")
	if !strings.Contains(out.String(), "saved "+builtSys+" to "+path) || !strings.Contains(out.String(), "kest deploy myapp --saved") {
		t.Errorf("output:\n%s", out.String())
	}
	fp, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := LoadSaved(cfg, "myapp", cfg.Deploys["myapp"], SavedDefault)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Deploy != "myapp" || saved.Target != "app-vm" || saved.StorePath != builtSys || saved.Fingerprint != fp || saved.MachineID != testMachineID || saved.SavedAt == "" {
		t.Errorf("saved %+v", saved)
	}

	elsewhere := filepath.Join(t.TempDir(), "plan", "myapp.json")
	out.Reset()
	if _, err := NixosDiffSave(cfg, "myapp", cfg.Deploys["myapp"], Policy{Out: &out, Stdout: &bytes.Buffer{}}, elsewhere); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(elsewhere); err != nil || !strings.Contains(out.String(), "kest deploy myapp --saved="+elsewhere) {
		t.Errorf("--save=<file>: %v\n%q", err, out.String())
	}
}

func TestNixosDiffSave_Refused(t *testing.T) {
	for name, tc := range map[string]struct {
		f     *fakeNix
		want  string
		steps string
	}{
		"old activator": {&fakeNix{}, "from before diff --save", "version"},
		"root fails":    {&fakeNix{version: saveActivator, save: &nixReply{out: "kest-activate: system does not import kest.nixosModules.host", code: 1}}, "rooting " + builtSys, "version,version,record,build,system,copy,closures,activate,machine-id,save"},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "myapp.json")
			_, err := runNixosDiffSave(t, tc.f, file)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
			if got := strings.Join(tc.f.steps, ","); got != tc.steps {
				t.Errorf("steps\n got %s\nwant %s", got, tc.steps)
			}
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Errorf("wrote the saved diff anyway: %v", err)
			}
		})
	}
}

func TestLoadSaved_Refused(t *testing.T) {
	cfg := hostProject(t, "")
	d := cfg.Deploys["myapp"]
	write := func(s SavedDiff) string {
		b, _ := json.Marshal(s)
		p := filepath.Join(t.TempDir(), "saved.json")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := SavedDiff{Deploy: "myapp", Target: "app-vm", StorePath: builtSys, Fingerprint: "v1-x", MachineID: testMachineID}
	other, target, partial := good, good, good
	other.Deploy, target.Target, partial.MachineID = "web", "other-vm", ""
	garbage := filepath.Join(t.TempDir(), "garbage.json")
	_ = os.WriteFile(garbage, []byte("not json"), 0o644)
	for name, tc := range map[string]struct{ file, want string }{
		"no file":      {SavedDefault, "no saved diff at " + filepath.Join(cfg.ProjectDir(), ".kest", "saved", "myapp.json") + "; run kest diff myapp --save first"},
		"not json":     {garbage, "is not a saved diff"},
		"no id":        {write(partial), "lacks a store path, fingerprint or machine-id"},
		"other deploy": {write(other), "is the saved diff of deploy web"},
		"other target": {write(target), "was saved for target other-vm, and the deploy's target is app-vm; run kest diff myapp --save again"},
	} {
		if _, err := LoadSaved(cfg, "myapp", d, tc.file); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if s, err := LoadSaved(cfg, "myapp", d, write(good)); err != nil || *s != good {
		t.Errorf("good: %+v, %v", s, err)
	}
}

func TestNixosDeploy_Saved(t *testing.T) {
	cfg := hostProject(t, "")
	fp, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	saved := SavedDiff{Deploy: "myapp", Target: "app-vm", StorePath: builtSys, Fingerprint: fp, MachineID: testMachineID}
	f := &fakeHost{awaits: true}
	out, err := runNixosDeploy(t, f, cfg, NixosApply{Saved: &saved})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "version,poll,machine-id,has-path,read,write:attempting,poll,start,poll,poll,confirm,poll,poll,system,write:ok"
	if got := strings.Join(f.steps, ","); got != want {
		t.Errorf("steps\n got %s\nwant %s", got, want)
	}
	if final := f.writes[len(f.writes)-1]; final.StorePath != builtSys || final.Fingerprint != fp || final.Result != ResultOK {
		t.Errorf("final record %+v", final)
	}
}

func TestNixosDeploy_SavedRefused(t *testing.T) {
	cfg := hostProject(t, "")
	fp, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		f      *fakeHost
		saved  SavedDiff
		want   string
		writes string
	}{
		"another host": {&fakeHost{}, SavedDiff{StorePath: builtSys, Fingerprint: fp, MachineID: "ffffffffffffffffffffffffffffffff"}, "the saved diff is for the host with machine-id ffffffffffffffffffffffffffffffff", ""},
		"path gone":    {&fakeHost{pathGone: true}, SavedDiff{StorePath: builtSys, Fingerprint: fp, MachineID: testMachineID}, "saved path is gone from the host, run diff --save again", ""},
		"inputs moved": {&fakeHost{}, SavedDiff{StorePath: builtSys, Fingerprint: "v1-other", MachineID: testMachineID}, "its inputs changed since the diff --save, so the saved system may no longer be what they build; run kest diff myapp --save again", ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runNixosDeploy(t, tc.f, cfg, NixosApply{Saved: &tc.saved})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
			if got := results(tc.f.writes); got != tc.writes {
				t.Errorf("writes %q, want %q", got, tc.writes)
			}
			if steps := strings.Join(tc.f.steps, ","); strings.Contains(steps, "start") || strings.Contains(steps, "build") {
				t.Errorf("steps %s", steps)
			}
		})
	}
}

// A deploy script that writes into the inputs is caught after the scripts, with the record failed.
func TestNixosDeploy_SavedScriptChangesInputs(t *testing.T) {
	cfg := hostProject(t, "    deploy_scripts: [scripts/pre.sh]\n")
	writeScript(t, cfg, "scripts/pre.sh", "echo '# changed' >> nixos/flake.nix\n")
	fp, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHost{}
	_, err = runNixosDeploy(t, f, cfg, NixosApply{Saved: &SavedDiff{StorePath: builtSys, Fingerprint: fp, MachineID: testMachineID}})
	if err == nil || !strings.Contains(err.Error(), "a deploy script changed its inputs") || !strings.Contains(err.Error(), "run kest diff myapp --save again") {
		t.Errorf("err = %v", err)
	}
	if steps := strings.Join(f.steps, ","); strings.Contains(steps, "start") || results(f.writes) != "attempting,failed" {
		t.Errorf("steps %s, writes %s", steps, results(f.writes))
	}
}
