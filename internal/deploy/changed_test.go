package deploy

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func changedCfg(dir string) *config.Config {
	scripts := []string{"scripts/migrate.sh"}
	return &config.Config{
		Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")},
		Helm:    config.HelmConfig{DeployScripts: []string{"scripts/shared.sh"}},
		Deploys: map[string]config.Deploy{
			"web":    {Target: "dev", Manifests: "k8s/web"},
			"local":  {Target: "dev", Chart: "charts/app", Values: []string{"deploys/local.yaml"}, DeployScripts: &scripts},
			"remote": {Target: "dev", Chart: "charts/app", Repo: "https://charts.example.com", Version: "1.0.0"},
			"oci":    {Target: "dev", Chart: "oci://registry.example.com/charts/app"},
		},
		ProjectTargets: map[string]config.TargetConfig{"dev": {Cluster: "eks-dev"}},
	}
}

func TestChangedDeploys_Files(t *testing.T) {
	dir := t.TempDir()
	cfg := changedCfg(dir)
	names := cfg.DeployNames()
	for _, tc := range []struct{ file, want string }{
		{"k8s/web/10-deployment.yaml", "web"},
		{"k8s/web/config.json", "web"},
		// kubectl apply -f <dir> reads neither of these.
		{"k8s/web/README.md", ""},
		{"k8s/web/extra/patch.yaml", ""},
		{"k8s/webhook/10-deployment.yaml", ""},
		// A chart with a repo, or an OCI ref, isn't the directory of the same name.
		{"charts/app/templates/deployment.yaml", "local"},
		{"deploys/local.yaml", "local"},
		{"scripts/migrate.sh", "local"},
		// Inherited helm.deploy_scripts; local overrides them.
		{"scripts/shared.sh", "oci,remote,web"},
		{"docs/notes.md", ""},
	} {
		got := changedDeploys(cfg, nil, false, names, []string{filepath.Join(dir, tc.file)})
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s selected %v, want %q", tc.file, got, tc.want)
		}
	}
}

func TestChangedDeploys_Config(t *testing.T) {
	dir := t.TempDir()
	keep := 3
	for _, tc := range []struct {
		name   string
		mutate func(old *config.Config)
		want   string
	}{
		{"unchanged", func(*config.Config) {}, ""},
		{"no config at the ref", nil, "local,oci,remote,web"},
		{"new deploy", func(old *config.Config) { delete(old.Deploys, "web") }, "web"},
		{"chart version", func(old *config.Config) {
			d := old.Deploys["remote"]
			d.Version = "0.9.0"
			old.Deploys["remote"] = d
		}, "remote"},
		{"snapshot settings change no object", func(old *config.Config) {
			d := old.Deploys["web"]
			d.SnapshotKeep, d.SnapshotSkip = &keep, []string{"cache"}
			old.Deploys["web"] = d
		}, ""},
		{"target's cluster", func(old *config.Config) { old.Targets["dev"] = config.TargetConfig{Cluster: "eks-old"} }, "local,oci,remote,web"},
		{"target's snapshot settings", func(old *config.Config) {
			old.Targets["dev"] = config.TargetConfig{Cluster: "eks-dev", Snapshot: config.TargetSnapshotConfig{SkipStorageClasses: []string{"nfs"}}}
		}, ""},
		{"inherited deploy scripts", func(old *config.Config) { old.Helm.DeployScripts = nil }, "oci,remote,web"},
	} {
		cfg := changedCfg(dir)
		var old *config.Config
		if tc.mutate != nil {
			old = changedCfg(dir)
			// A config read from git is uncomposed: its targets are under Targets.
			old.Targets, old.ProjectTargets = old.ProjectTargets, nil
			tc.mutate(old)
		}
		got := changedDeploys(cfg, old, true, cfg.DeployNames(), nil)
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s: selected %v, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSelect_Changed(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(path, content string) {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const before = `targets:
  dev: {cluster: eks-dev}
deploys:
  web: {manifests: k8s/web, target: dev}
  db: {manifests: k8s/db, target: dev}
  gone: {manifests: k8s/gone, target: dev}
  grafana: {chart: grafana, repo: https://charts.example.com, version: "7.3.0", target: dev}
`
	write(".kestconfig", before)
	write("k8s/web/10-deployment.yaml", "a: 1\n")
	write("k8s/db/10-statefulset.yaml", "a: 1\n")
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "one")

	after := strings.Replace(strings.Replace(before, `"7.3.0"`, `"8.0.0"`, 1), "  gone: {manifests: k8s/gone, target: dev}\n", "", 1)
	write(".kestconfig", after)
	write("k8s/web/10-deployment.yaml", "a: 2\n")
	git("commit", "-q", "-am", "two")

	cfg, err := config.Parse([]byte(after))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sources.Project = filepath.Join(dir, ".kestconfig")
	cfg.ProjectTargets = cfg.Targets

	sel, err := Select(cfg, Selection{Changed: "HEAD~1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sel.Names, ","); got != "grafana,web" {
		t.Errorf("changed since HEAD~1 = %q, want grafana,web", got)
	}
	if got := strings.Join(sel.Removed, ","); got != "gone" {
		t.Errorf("removed = %q, want gone", got)
	}
	if notes := strings.Join(sel.Notes(), "\n"); !strings.Contains(notes, `deploy "gone" was removed`) {
		t.Errorf("notes = %q", notes)
	}

	// On main the merge-base is HEAD, so only uncommitted changes count.
	sel, err = Select(cfg, Selection{Changed: "true"})
	if err != nil || len(sel.Names) != 0 {
		t.Errorf("changed since merge-base = %v, %v; want nothing", sel.Names, err)
	}
	if notes := strings.Join(sel.Notes(), "\n"); !strings.Contains(notes, "no deploys changed since") {
		t.Errorf("notes = %q", notes)
	}

	if _, err := Select(cfg, Selection{Changed: "no-such-ref"}); err == nil {
		t.Error("an unknown ref wasn't an error")
	}
	if _, err := Select(cfg, Selection{Target: "prod"}); err == nil {
		t.Error("a target with no deploys wasn't an error")
	}
}

func TestPrintSelection(t *testing.T) {
	var b bytes.Buffer
	if err := PrintSelection(&b, nil, true); err != nil || b.String() != "[]\n" {
		t.Errorf("empty JSON = %q, %v", b.String(), err)
	}
	b.Reset()
	if err := PrintSelection(&b, []string{"db", "web"}, true); err != nil || b.String() != "[\"db\",\"web\"]\n" {
		t.Errorf("JSON = %q, %v", b.String(), err)
	}
	b.Reset()
	if err := PrintSelection(&b, []string{"db", "web"}, false); err != nil || b.String() != "db\nweb\n" {
		t.Errorf("lines = %q, %v", b.String(), err)
	}
}

func TestCheckBatchFlags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		changed       string
		list, asJSON  bool
		nargs, atDash int
		ok            bool
	}{
		{"single app", "", false, false, 1, -1, true},
		{"--changed", "true", false, false, 0, -1, true},
		{"--changed with passthrough", "true", false, false, 1, 0, true},
		// `--changed HEAD~1` leaves the ref as an argument.
		{"--changed ref as an argument", "true", false, false, 1, -1, false},
		{"--list app", "", true, false, 1, -1, false},
		{"--json alone", "", false, true, 0, -1, false},
		{"--list --json", "", true, true, 0, -1, true},
	} {
		if err := CheckBatchFlags(tc.changed, tc.list, tc.asJSON, tc.nargs, tc.atDash); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
