package deploy

import (
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func TestCheckModes(t *testing.T) {
	only := []string{"only"}
	if err := CheckModes(only, false, "", false); err != nil {
		t.Errorf("--only on a named deploy: %v", err)
	}
	if err := CheckModes([]string{"wait-timeout", config.ArgsFlag}, true, "true", true); err != nil {
		t.Errorf("tuning flags on a batch: %v", err)
	}
	for _, tc := range []struct {
		all     bool
		changed string
		list    bool
	}{{true, "", false}, {false, "true", false}, {false, "applied", false}, {false, "", true}} {
		if err := CheckModes(only, tc.all, tc.changed, tc.list); err == nil || !strings.Contains(err.Error(), "name the app instead") {
			t.Errorf("--only with %+v: %v", tc, err)
		}
	}
}

func flagsFixture() *config.Config {
	return &config.Config{Deploys: map[string]config.Deploy{
		"web":    {Manifests: "k8s/web", Target: "dev"},
		"api":    {Manifests: "k8s/api", Target: "dev"},
		"chart":  {Chart: "charts/x", Target: "dev"},
		"broken": {Target: "dev"},
	}}
}

func TestCheckFlags_ClusterKinds(t *testing.T) {
	cfg := flagsFixture()
	all := slices.DeleteFunc(config.ExecutorFlags(), func(f string) bool {
		return slices.Contains([]string{"take-over", "rollback", "boot", "save", "saved"}, f)
	})
	kubectlOnly := []string{"wait-timeout", "wait-all", "force-conflicts"}
	helmTuning := slices.DeleteFunc(slices.Clone(config.TuningFlags), func(f string) bool { return slices.Contains(kubectlOnly, f) })

	if notes, err := CheckFlags(cfg, []string{"web"}, false, all); err != nil || notes != nil {
		t.Errorf("every executor flag on a manifest deploy: %v %v", notes, err)
	}
	if notes, err := CheckFlags(cfg, []string{"chart"}, false, helmTuning); err != nil || notes != nil {
		t.Errorf("tuning flags on a helm deploy: %v %v", notes, err)
	}
	for _, f := range kubectlOnly {
		want := "chart: --" + f + " does not apply to a helm deploy; "
		if _, err := CheckFlags(cfg, []string{"chart"}, false, []string{f}); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("--%s on a helm deploy: got %v, want %q", f, err, want)
		}
		if _, err := CheckFlags(cfg, []string{"chart"}, true, []string{f}); err == nil || !strings.Contains(err.Error(), "applies to none of the selected deploys: chart (helm)") {
			t.Errorf("--%s on a batch of helm deploys: %v", f, err)
		}
		notes, err := CheckFlags(cfg, []string{"web", "chart"}, true, []string{f})
		if err != nil || !slices.Equal(notes, []string{"note: --" + f + " ignored by chart (helm)"}) {
			t.Errorf("--%s on a mixed batch: %v %v", f, notes, err)
		}
	}
	_, err := CheckFlags(cfg, []string{"chart"}, false, []string{"only"})
	if err == nil || !strings.HasPrefix(err.Error(), "chart: --only does not apply to a helm deploy") || !strings.Contains(err.Error(), "(accepted: --wait,") {
		t.Errorf("--only on a helm deploy: %v", err)
	}
	if notes, err := CheckFlags(cfg, []string{"web", "api", "chart"}, true, helmTuning); err != nil || notes != nil {
		t.Errorf("tuning flags on a mixed batch: %v %v", notes, err)
	}
	// A glob over several manifest deploys is a batch, even when --target leaves one.
	for _, names := range [][]string{{"web", "api"}, {"web"}} {
		if _, err := CheckFlags(cfg, names, true, []string{"only"}); err == nil || !strings.Contains(err.Error(), "--only needs one named deploy") {
			t.Errorf("--only in a batch of %v: %v", names, err)
		}
	}
	// removed: entries and invalid deploys are refused elsewhere.
	if _, err := CheckFlags(cfg, []string{"gone"}, false, []string{"only"}); err != nil {
		t.Errorf("a removed: name: %v", err)
	}
	if _, err := CheckFlags(cfg, []string{"broken"}, false, []string{"only"}); err != nil {
		t.Errorf("an invalid deploy: %v", err)
	}
}

// A tuning flag a kind doesn't take is refused for one deploy, noted in a batch, and refused when no selected deploy takes it.
func TestCheckFlags_TuningPerKind(t *testing.T) {
	cfg := flagsFixture()
	accepts := func(kind string) (config.Accepts, bool) {
		a, ok := config.DeployAccepts(kind)
		if kind == config.DeployHelm {
			a.Flags = slices.DeleteFunc(slices.Clone(a.Flags), func(f string) bool { return f == "wait-timeout" })
		}
		return a, ok
	}
	set := []string{"wait-timeout"}
	if _, err := checkFlags(cfg, []string{"chart"}, false, set, accepts); err == nil || !strings.Contains(err.Error(), "--wait-timeout does not apply to a helm deploy") {
		t.Errorf("one deploy: %v", err)
	}
	notes, err := checkFlags(cfg, []string{"web", "chart"}, true, set, accepts)
	if err != nil || !slices.Equal(notes, []string{"note: --wait-timeout ignored by chart (helm)"}) {
		t.Errorf("mixed batch: %v %v", notes, err)
	}
	if _, err := checkFlags(cfg, []string{"chart"}, true, set, accepts); err == nil || !strings.Contains(err.Error(), "applies to none of the selected deploys: chart (helm)") {
		t.Errorf("batch no deploy takes: %v", err)
	}
	if notes, err := checkFlags(cfg, []string{"web", "api"}, true, set, accepts); err != nil || notes != nil {
		t.Errorf("batch every deploy takes: %v %v", notes, err)
	}
}

func TestCheckRollback(t *testing.T) {
	if err := CheckRollback(0, false); err != nil {
		t.Errorf("--rollback: %v", err)
	}
	if err := CheckRollback(39, false); err != nil {
		t.Errorf("--rollback=39: %v", err)
	}
	if err := CheckRollback(-1, false); err == nil {
		t.Error("--rollback=-1: no error")
	}
	if err := CheckRollback(0, true); err == nil || !strings.Contains(err.Error(), "no diff to show") {
		t.Errorf("--rollback with a diff: %v", err)
	}
}

func TestCheckSaved(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		save, saved, diffOnly, diffing, rollb bool
		want                                  string
	}{
		{"diff --save", true, false, true, true, false, ""},
		{"deploy --saved", false, true, false, false, false, ""},
		{"deploy --save", true, false, false, false, false, "run kest diff <app> --save"},
		{"deploy --confirm --save", true, false, false, true, false, "run kest diff <app> --save"},
		{"diff --saved", false, true, true, true, false, "without --diff or --confirm"},
		{"--saved --rollback", false, true, false, false, true, "pass one of them"},
	} {
		err := CheckSaved(tc.save, tc.saved, tc.diffOnly, tc.diffing, tc.rollb)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
