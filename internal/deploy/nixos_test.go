package deploy

import (
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func nixosFixture() *config.Config {
	return &config.Config{
		Targets: map[string]config.TargetConfig{"app-vm": {Host: "myapp-vm"}, "dev": {Cluster: "my-cluster"}},
		Deploys: map[string]config.Deploy{
			"myapp":       {Nixos: "nixos#myapp-vm", Target: "app-vm"},
			"myapp-route": {Manifests: "k8s/myapp", Target: "dev"},
		},
	}
}

// Nothing reaches kubectl or helm for a host target: an empty kube context would act on whichever one is current.
func TestNixos_NoClusterPath(t *testing.T) {
	cfg := nixosFixture()
	if _, err := Resolve(cfg, "app-vm"); !config.IsHostTarget(err) {
		t.Errorf("Resolve on a host target: %v", err)
	}
	d := cfg.Deploys["myapp"]
	if _, err := Execute(cfg, "myapp", d, Resolution{}, ActionApply, Policy{}, nil); err == nil || !strings.Contains(err.Error(), "applied by NixosDeploy") {
		t.Errorf("Execute: %v", err)
	}
	if _, err := Drift(cfg, "myapp", d, Resolution{}, Policy{}); err == nil || !strings.Contains(err.Error(), "not implemented yet") {
		t.Errorf("Drift: %v", err)
	}
	if err := Snapshot(cfg, "myapp", d, Resolution{}, Policy{}, 0); err == nil || !strings.Contains(err.Error(), "kest snapshot does not apply to a nixos deploy") {
		t.Errorf("Snapshot: %v", err)
	}
}

func TestNixos_Flags(t *testing.T) {
	cfg := nixosFixture()
	if notes, err := CheckFlags(cfg, []string{"myapp"}, false, []string{"wait"}); err != nil || notes != nil {
		t.Errorf("--wait on a nixos deploy: %v %v", notes, err)
	}
	for flag, want := range map[string]string{
		"wait-timeout":    "myapp: --wait-timeout does not apply to a nixos deploy; the checks and their timeout are the host's",
		config.NoWaitFlag: "myapp: --wait=false does not apply to a nixos deploy; the checks and any rollback are the host's",
		"only":            "myapp: --only does not apply to a nixos deploy; a system can't be partly switched",
		config.ArgsFlag:   "myapp: -- <args> does not apply to a nixos deploy",
		"snapshot":        "myapp: --snapshot does not apply to a nixos deploy; a host backs up",
	} {
		if _, err := CheckFlags(cfg, []string{"myapp"}, false, []string{flag}); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("--%s: %v", flag, err)
		}
	}
	// An appliance pairs a nixos deploy with a manifest route; a batch over both keeps a tuning flag for the route.
	notes, err := CheckFlags(cfg, []string{"myapp", "myapp-route"}, true, []string{"wait", config.NoWaitFlag, "wait-timeout"})
	if err != nil || !slices.Equal(notes, []string{"note: --wait=false ignored by myapp (nixos)", "note: --wait-timeout ignored by myapp (nixos)"}) {
		t.Errorf("mixed batch: %v %v", notes, err)
	}
	if _, err := CheckFlags(cfg, []string{"myapp"}, true, []string{"wait-timeout"}); err == nil || !strings.Contains(err.Error(), "applies to none of the selected deploys: myapp (nixos)") {
		t.Errorf("batch of nixos deploys: %v", err)
	}
}

func TestNixos_Records(t *testing.T) {
	cfg := nixosFixture()
	place, err := PlaceRecord(cfg, "myapp")
	if err != nil || !place.Host || place.Unplaced() || place.String() != "host" {
		t.Errorf("place = %+v, %v", place, err)
	}
	off := false
	d := cfg.Deploys["myapp"]
	d.Records = &off
	cfg.Deploys["myapp"] = d
	if place, _ := PlaceRecord(cfg, "myapp"); !place.Off {
		t.Errorf("records: false = %+v", place)
	}
}

func TestNixos_Versions(t *testing.T) {
	cfg := nixosFixture()
	report, err := Versions(cfg, []string{"myapp"})
	if err != nil || !slices.Equal(report.Nixos, []string{"myapp"}) || len(report.Entries) != 0 {
		t.Errorf("report = %+v, %v", report, err)
	}
}

// kest snapshot skips a nixos deploy in a batch, and the skip leaves out the name RunBatch prints.
func TestNixos_SnapshotSkip(t *testing.T) {
	if err := SkipNoSnapshot(); !IsSkip(err) || strings.HasPrefix(err.Error(), "myapp") {
		t.Errorf("snapshot skip: %v", err)
	}
}

// --take-over is a single-deploy mode only a nixos deploy takes.
func TestNixos_TakeOverFlag(t *testing.T) {
	cfg := nixosFixture()
	set := []string{"take-over"}
	if notes, err := CheckFlags(cfg, []string{"myapp"}, false, set); err != nil || notes != nil {
		t.Errorf("one nixos deploy: %v %v", notes, err)
	}
	if _, err := CheckFlags(cfg, []string{"myapp"}, true, set); err == nil || !strings.Contains(err.Error(), "--take-over needs one named deploy") {
		t.Errorf("batch: %v", err)
	}
	if err := CheckModes(set, true, "", false); err == nil || !strings.Contains(err.Error(), "--take-over needs one named deploy") {
		t.Errorf("--all: %v", err)
	}
	if _, err := CheckFlags(cfg, []string{"myapp-route"}, false, set); err == nil || !strings.HasPrefix(err.Error(), "myapp-route: --take-over does not apply to a manifest deploy; it replaces the owner") {
		t.Errorf("manifest deploy: %v", err)
	}
}

// --rollback and --boot are single-deploy modes only a nixos deploy takes.
func TestNixos_RollbackBootFlags(t *testing.T) {
	cfg := nixosFixture()
	for _, f := range []string{"rollback", "boot"} {
		set := []string{f}
		if notes, err := CheckFlags(cfg, []string{"myapp"}, false, set); err != nil || notes != nil {
			t.Errorf("--%s on one nixos deploy: %v %v", f, notes, err)
		}
		if _, err := CheckFlags(cfg, []string{"myapp"}, true, set); err == nil || !strings.Contains(err.Error(), "--"+f+" needs one named deploy") {
			t.Errorf("--%s in a batch: %v", f, err)
		}
		for _, run := range []struct {
			all     bool
			changed string
			list    bool
		}{{true, "", false}, {false, "HEAD", false}, {false, "", true}} {
			if err := CheckModes(set, run.all, run.changed, run.list); err == nil || !strings.Contains(err.Error(), "--"+f+" needs one named deploy") {
				t.Errorf("--%s with %+v: %v", f, run, err)
			}
		}
		if _, err := CheckFlags(cfg, []string{"myapp-route"}, false, set); err == nil || !strings.HasPrefix(err.Error(), "myapp-route: --"+f+" does not apply to a manifest deploy") {
			t.Errorf("--%s on a manifest deploy: %v", f, err)
		}
	}
	if notes, err := CheckFlags(cfg, []string{"myapp"}, false, []string{"rollback", "boot", "take-over"}); err != nil || notes != nil {
		t.Errorf("modes together on one nixos deploy: %v %v", notes, err)
	}
}
