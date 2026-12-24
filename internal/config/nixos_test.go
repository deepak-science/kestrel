package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNixosDeploy_Kind(t *testing.T) {
	d := Deploy{Nixos: "nixos#myapp-vm", Target: "app-vm"}
	if got := d.Kind(); got != DeployNixos {
		t.Errorf("kind = %q", got)
	}
	if err := d.Validate("myapp"); err != nil {
		t.Errorf("nixos deploy: %v", err)
	}
	// records: false counts as unset to the key check, so records: true is what reaches the accept-list.
	for _, on := range []bool{true, false} {
		if err := (Deploy{Nixos: "nixos#myapp-vm", Target: "app-vm", Records: new(on)}).Validate("myapp"); err != nil {
			t.Errorf("records: %v on a nixos deploy: %v", on, err)
		}
	}
	if err := (Deploy{Nixos: "nixos#myapp-vm", Target: "app-vm", DeployScripts: &[]string{"scripts/secrets.sh"}, PostDeployScripts: []string{"scripts/notify.sh"}}).Validate("myapp"); err != nil {
		t.Errorf("scripts on a nixos deploy: %v", err)
	}
	for want, d := range map[string]Deploy{
		`set only one of chart:, manifests: or nixos:, not manifests, nixos`:                 {Manifests: "k8s", Nixos: "nixos#h", Target: "app-vm"},
		`is not <flake path>#<name>`:                                                         {Nixos: "nixos", Target: "app-vm"},
		`nixos "#h" is not`:                                                                  {Nixos: "#h", Target: "app-vm"},
		`namespace does not apply to a nixos deploy; a host has no namespaces`:               {Nixos: "nixos#h", Target: "app-vm", Namespace: "apps"},
		`version does not apply to a nixos deploy; pinning NixOS inputs is flake.lock's job`: {Nixos: "nixos#h", Target: "app-vm", Version: "1"},
		`snapshot_on_deploy does not apply to a nixos deploy; a host backs up`:               {Nixos: "nixos#h", Target: "app-vm", SnapshotOnDeploy: new(true)},
	} {
		if err := d.Validate("myapp"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

func TestNixosDeploy_FlakeRef(t *testing.T) {
	for _, ref := range []string{"nixos#myapp-vm", ".#myapp-vm", "./nixos#h", "hosts/../nixos#h", "nixos/hosts#app_vm"} {
		if err := (Deploy{Nixos: ref, Target: "app-vm"}).Validate("myapp"); err != nil {
			t.Errorf("%s: %v", ref, err)
		}
	}
	for ref, want := range map[string]string{
		"nixos":                       `nixos "nixos" is not <flake path>#<name>`,
		"nixos#":                      `is not <flake path>#<name>`,
		"nixos#a#b":                   `has more than one #`,
		"github:me/infra#h":           `is a URL or scheme ref`,
		"path:./nixos#h":              `is a URL or scheme ref`,
		"git+https://example.com/r#h": `is a URL or scheme ref`,
		"/etc/nixos#h":                `has an absolute flake path`,
		"../infra/nixos#h":            `outside the project root`,
		"nixos/../..#h":               `outside the project root`,
		"..#h":                        `outside the project root`,
		"nixos#nixosConfigurations.x": `give just the host name`,
		"nixos#a.b":                   `give just the host name`,
		"nixos#my vm":                 `has whitespace in the name`,
		"nixos#h\t":                   `has whitespace in the name`,
		"nixos?dir=x#h":               `has a query in the flake path`,
		"./nixos?submodules=1#h":      `has a query in the flake path`,
		"nix os#h":                    `has whitespace in the flake path`,
	} {
		err := (Deploy{Nixos: ref, Target: "app-vm"}).Validate("myapp")
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), `deploy "myapp": `) || !strings.HasSuffix(err.Error(), "such as nixos#myapp-vm") {
			t.Errorf("%s: got %v, want %q", ref, err, want)
		}
	}
}

func TestNixosDeploy_Flags(t *testing.T) {
	nixos, _ := DeployAccepts(DeployNixos)
	if !nixos.TakesFlag("take-over") || !nixos.TakesFlag("rollback") || !nixos.TakesFlag("boot") || !nixos.TakesFlag("save") || !nixos.TakesFlag("saved") {
		t.Error("nixos deploy refuses a host-only mode (--take-over, --rollback, --boot, --save, --saved)")
	}
	if !nixos.TakesFlag("wait") {
		t.Error("--wait (true) is a nixos deploy's default and does nothing")
	}
	for _, f := range []string{NoWaitFlag, "wait-timeout", "wait-all", "force-conflicts", "snapshot", "only", ArgsFlag} {
		if nixos.TakesFlag(f) {
			t.Errorf("nixos deploy takes --%s", f)
		}
	}
	err := nixos.FlagRefusal("myapp", "wait-timeout", DeployNixos)
	if want := "myapp: --wait-timeout does not apply to a nixos deploy; the checks and their timeout are the host's (kest.checks in its config) (accepted: --wait, --take-over, --rollback, --boot, --save, --saved)"; err.Error() != want {
		t.Errorf("refusal = %q", err)
	}
	if nixos.TakesRef("drift.ignore") || nixos.TakesRef("removed") {
		t.Error("drift.ignore and removed: name no nixos deploy")
	}
}

// Project-wide cluster defaults don't reach a nixos deploy.
func TestNixosDeploy_Defaults(t *testing.T) {
	cfg := &Config{Helm: HelmConfig{DeployScripts: []string{"scripts/migrate.sh"}}, Snapshot: SnapshotConfig{OnDeploy: true, Keep: 3}}
	nixos := Deploy{Nixos: "nixos#h", Target: "app-vm"}
	if got := cfg.EffectiveDeployScriptsForDeploy(nixos); got != nil {
		t.Errorf("nixos deploy inherits helm.deploy_scripts: %v", got)
	}
	if cfg.SnapshotOnDeploy(nixos) || cfg.EffectiveSnapshotKeep(nixos) != 0 {
		t.Error("nixos deploy inherits snapshot:")
	}
	own := []string{"scripts/secrets.sh"}
	nixos.DeployScripts = &own
	if got := cfg.EffectiveDeployScriptsForDeploy(nixos); len(got) != 1 {
		t.Errorf("own scripts = %v", got)
	}
	manifest := Deploy{Manifests: "k8s", Target: "dev"}
	if len(cfg.EffectiveDeployScriptsForDeploy(manifest)) != 1 || !cfg.SnapshotOnDeploy(manifest) || cfg.EffectiveSnapshotKeep(manifest) != 3 {
		t.Error("a manifest deploy still inherits the defaults")
	}
}

func TestHostTarget(t *testing.T) {
	on := true
	cfg := &Config{Targets: map[string]TargetConfig{
		"app-vm": {Host: "myapp-vm", AWSAccount: "111122223333", Region: "us-east-1", Records: &on},
	}}
	if err := cfg.validateTargets(); err != nil {
		t.Error(err)
	}
	if !cfg.Targets["app-vm"].IsHost() || cfg.Targets["app-vm"].Kind() != TargetHost {
		t.Error("not a host target")
	}
	for want, tc := range map[string]TargetConfig{
		"targets.x: set cluster: or host:, not both":                                        {Host: "h", Cluster: "my-cluster"},
		"targets.x: kubeconfig does not apply to a host target; a host is reached over SSH": {Host: "h", Kubeconfig: "iac-live/cluster/kubeconfig"},
		"targets.x: record_namespace does not apply to a host target":                       {Host: "h", RecordNamespace: "kest"},
		"targets.x: snapshot does not apply to a host target":                               {Host: "h", Snapshot: TargetSnapshotConfig{SkipStorageClasses: []string{"local"}}},
	} {
		c := &Config{Targets: map[string]TargetConfig{"x": tc}}
		if err := c.validateTargets(); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}

	_, err := cfg.ResolveTarget("app-vm")
	if !IsHostTarget(err) || err.Error() != "target app-vm is a host: target, and this needs a cluster" {
		t.Errorf("ResolveTarget on a host target: %v", err)
	}
}

func TestValidateDeployTargets(t *testing.T) {
	targets := map[string]TargetConfig{"dev": {Cluster: "my-cluster"}, "prd": {Cluster: "eks-dev"}, "app-vm": {Host: "myapp-vm"}, "db-vm": {Host: "db-vm"}, "off-vm": {Host: "off-vm"}}
	ok := &Config{Targets: targets, Deploys: map[string]Deploy{
		"myapp":       {Nixos: "nixos#myapp-vm", Target: "app-vm"},
		"db":          {Nixos: "nixos#db-vm", Target: "db-vm"},
		"myapp-route": {Manifests: "k8s/myapp", Target: "dev"},
		"elsewhere":   {Manifests: "k8s/x", Target: "not-configured"},
		"grafana":     {Chart: "grafana", Target: "dev"},
		"off":         {Nixos: "nixos#off-vm", Target: "off-vm", Records: new(false)},
	}, Removed: []Removed{{Deploy: "old", Target: "dev"}, {Deploy: "grafana", Target: "prd"}, {Deploy: "myapp-route", Target: "prd"}}}
	if err := ok.validateDeployTargets(); err != nil {
		t.Errorf("valid config: %v", err)
	}
	for want, c := range map[string]*Config{
		`deploy "myapp": a nixos deploy needs a host: target, and dev is a cluster target`:    {Deploys: map[string]Deploy{"myapp": {Nixos: "nixos#h", Target: "dev"}}},
		`deploy "web": a manifest deploy needs a cluster target, and app-vm is a host target`: {Deploys: map[string]Deploy{"web": {Manifests: "k8s", Target: "app-vm"}}},
		`deploy "b": host target app-vm already has nixos deploy "a"`: {Deploys: map[string]Deploy{
			"a": {Nixos: "nixos#h", Target: "app-vm"}, "b": {Nixos: "nixos#h2", Target: "app-vm"},
		}},
		`removed[0]: removed "myapp": does not apply to a nixos deploy; removing a host's config deletes nothing`: {
			Deploys: map[string]Deploy{"myapp": {Nixos: "nixos#h", Target: "app-vm"}},
			Removed: []Removed{{Deploy: "myapp", Target: "dev"}},
		},
		`removed[0]: target app-vm is a host: target; removing a host's config deletes nothing`: {Removed: []Removed{{Deploy: "old", Target: "app-vm"}}},
	} {
		c.Targets = targets
		if err := c.validateDeployTargets(); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

func loadProject(t *testing.T, kestconfig string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(kestconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	SetGlobalConfigPath(filepath.Join(dir, "missing.yaml"))
	t.Cleanup(func() { SetGlobalConfigPath("") })
	return Load()
}

func TestLoad_Nixos(t *testing.T) {
	cfg, err := loadProject(t, `
targets:
  app-vm:
    host: myapp-vm
  my-cluster:
    cluster: my-cluster
deploys:
  myapp:
    nixos: nixos#myapp-vm
    target: app-vm
  myapp-route:
    manifests: k8s-manifests/myapp
    target: my-cluster
drift:
  exclude_deploys:
    - name: myapp
      reason: drift of a host is not checked yet
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Deploys["myapp"].Kind() != DeployNixos || cfg.Targets["app-vm"].Host != "myapp-vm" {
		t.Errorf("loaded %+v", cfg.Deploys["myapp"])
	}

	for want, kestconfig := range map[string]string{
		"a nixos deploy needs a host: target": `
targets:
  dev: {cluster: my-cluster}
deploys:
  myapp: {nixos: "nixos#h", target: dev}
`,
		"a root binds to a cluster": `
targets:
  app-vm: {host: myapp-vm}
roots:
  vm: {target: app-vm}
`,
	} {
		if _, err := loadProject(t, kestconfig); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}
