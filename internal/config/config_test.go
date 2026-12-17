package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadFile_YAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	if err := os.WriteFile(path, []byte(`
deploys:
  customer-25:
    chart: charts/app
    target: dev
    values:
      - deploys/dev-customer-25.yaml
  other:
    chart: charts/app
    target: dev
    values:
      - deploys/dev-other.yaml

targets:
  dev:
    cluster: eks-dev
  prod:
    cluster: eks-prd
  local:
    cluster: kind-local

aws:
  accounts:
    "111122223333":
      aws_profile: dev-sso
    "444455556666":
      aws_profile: prd-sso

kubernetes:
  contexts:
    eks-dev: arn:aws:eks:us-east-1:111122223333:cluster/eks-dev
    eks-prd: arn:aws:eks:us-east-1:444455556666:cluster/eks-prd
    kind-local: kind-local

directories:
  prd: "444455556666"
  dev: "111122223333"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadFile(path)
	if err != nil {
		t.Fatalf("loadFile: %v", err)
	}

	if len(cfg.Deploys) != 2 {
		t.Fatalf("expected 2 deploys, got %d", len(cfg.Deploys))
	}
	d := cfg.Deploys["customer-25"]
	if d.Chart != "charts/app" {
		t.Errorf("deploys[customer-25].chart = %q", d.Chart)
	}
	if d.Target != "dev" {
		t.Errorf("deploys[customer-25].target = %q", d.Target)
	}
	if len(d.Values) != 1 || d.Values[0] != "deploys/dev-customer-25.yaml" {
		t.Errorf("deploys[customer-25].values = %v", d.Values)
	}

	if len(cfg.Targets) != 3 {
		t.Fatalf("expected 3 targets, got %d", len(cfg.Targets))
	}
	if cfg.Targets["dev"].Cluster != "eks-dev" {
		t.Errorf("targets[dev].cluster = %q", cfg.Targets["dev"].Cluster)
	}

	if len(cfg.AWS.Accounts) != 2 {
		t.Fatalf("expected 2 accounts, got %d", len(cfg.AWS.Accounts))
	}
	if cfg.AWS.Accounts["111122223333"].AwsProfile != "dev-sso" {
		t.Errorf("accounts[111122223333] = %q", cfg.AWS.Accounts["111122223333"].AwsProfile)
	}

	if cfg.Kubernetes.Contexts["eks-dev"] != "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev" {
		t.Errorf("contexts[eks-dev] = %q", cfg.Kubernetes.Contexts["eks-dev"])
	}

	if cfg.Directories["prd"] != "444455556666" {
		t.Errorf("directories[prd] = %q", cfg.Directories["prd"])
	}
}

func TestLoadFile_TargetWithAccountAndRegion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	if err := os.WriteFile(path, []byte(`
targets:
  dev:
    cluster: eks-dev
    aws_account: "111122223333"
    region: us-east-1
  prod:
    cluster: eks-prod
    aws_account: "444455556666"
    region: us-east-1
  local:
    cluster: kind-local
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadFile(path)
	if err != nil {
		t.Fatalf("loadFile: %v", err)
	}

	dev := cfg.Targets["dev"]
	if dev.Cluster != "eks-dev" {
		t.Errorf("dev.Cluster = %q", dev.Cluster)
	}
	if dev.AWSAccount != "111122223333" {
		t.Errorf("dev.AWSAccount = %q", dev.AWSAccount)
	}
	if dev.Region != "us-east-1" {
		t.Errorf("dev.Region = %q", dev.Region)
	}

	local := cfg.Targets["local"]
	if local.AWSAccount != "" {
		t.Errorf("local.AWSAccount should be empty, got %q", local.AWSAccount)
	}
	if local.Region != "" {
		t.Errorf("local.Region should be empty, got %q", local.Region)
	}
}

func TestLoadFile_SwoopConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	if err := os.WriteFile(path, []byte(`
swoop:
  cd_mode: pushd
  editor: nvim
  sort_order: alpha
terraform:
  auto_install_pinned: true
  write_version: true
  default_version: "1.9.2"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadFile(path)
	if err != nil {
		t.Fatalf("loadFile: %v", err)
	}

	if cfg.Swoop.CDMode != "pushd" {
		t.Errorf("Swoop.CDMode = %q, want %q", cfg.Swoop.CDMode, "pushd")
	}
	if cfg.Swoop.Editor != "nvim" {
		t.Errorf("Swoop.Editor = %q, want %q", cfg.Swoop.Editor, "nvim")
	}
	if cfg.Swoop.SortOrder != "alpha" {
		t.Errorf("Swoop.SortOrder = %q, want %q", cfg.Swoop.SortOrder, "alpha")
	}
	if !cfg.Terraform.AutoInstallPinned {
		t.Error("Terraform.AutoInstallPinned should be true")
	}
	if !cfg.Terraform.WriteVersion {
		t.Error("Terraform.WriteVersion should be true")
	}
	if cfg.Terraform.DefaultVersion != "1.9.2" {
		t.Errorf("Terraform.DefaultVersion = %q, want %q", cfg.Terraform.DefaultVersion, "1.9.2")
	}
}

func TestCompose_SwoopFromUser(t *testing.T) {
	user := &Config{
		Swoop: SwoopConfig{
			CDMode:    "pushd",
			Editor:    "nvim",
			SortOrder: "alpha",
		},
		Terraform: TerraformConfig{
			AutoInstallPinned: true,
			WriteVersion:      true,
			DefaultVersion:    "1.9.2",
		},
	}
	project := &Config{
		Targets: map[string]TargetConfig{
			"dev": {Cluster: "eks-dev"},
		},
	}

	out := compose(user, project)

	if out.Swoop.CDMode != "pushd" {
		t.Errorf("Swoop.CDMode = %q, want %q", out.Swoop.CDMode, "pushd")
	}
	if out.Swoop.Editor != "nvim" {
		t.Errorf("Swoop.Editor = %q, want %q", out.Swoop.Editor, "nvim")
	}
	if out.Swoop.SortOrder != "alpha" {
		t.Errorf("Swoop.SortOrder = %q, want %q", out.Swoop.SortOrder, "alpha")
	}
	if !out.Terraform.AutoInstallPinned {
		t.Error("Terraform.AutoInstallPinned should be preserved from user config")
	}
	if !out.Terraform.WriteVersion {
		t.Error("Terraform.WriteVersion should be preserved from user config")
	}
	if out.Terraform.DefaultVersion != "1.9.2" {
		t.Errorf("Terraform.DefaultVersion = %q, want %q", out.Terraform.DefaultVersion, "1.9.2")
	}
}

func TestCompose_ProjectOverridesUser(t *testing.T) {
	user := &Config{
		AWS: AWSConfig{
			Accounts: map[string]AWSAccountConfig{
				"111122223333": {AwsProfile: "dev-sso"},
			},
		},
		Kubernetes: KubernetesConfig{
			Contexts: map[string]string{
				"eks-dev": "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev",
			},
		},
	}
	project := &Config{
		Helm: HelmConfig{DeployScripts: []string{"scripts/predeploy.sh"}},
		Deploys: map[string]Deploy{
			"v1": {Chart: "charts/app", Target: "dev"},
		},
		Targets: map[string]TargetConfig{
			"dev":  {Cluster: "eks-dev"},
			"prod": {Cluster: "eks-prd"},
		},
		Terraform: TerraformConfig{IACDir: "misc/iac"},
	}

	out := compose(user, project)

	// Deploy scripts from project.
	if len(out.Helm.DeployScripts) != 1 || out.Helm.DeployScripts[0] != "scripts/predeploy.sh" {
		t.Errorf("Helm.DeployScripts = %v", out.Helm.DeployScripts)
	}
	// Deploys from project.
	if len(out.Deploys) != 1 {
		t.Fatalf("expected 1 deploy, got %d", len(out.Deploys))
	}
	if out.Deploys["v1"].Chart != "charts/app" {
		t.Errorf("Deploys[v1].Chart = %q", out.Deploys["v1"].Chart)
	}
	// Targets from project.
	if len(out.Targets) != 2 {
		t.Fatalf("expected 2 targets, got %d", len(out.Targets))
	}
	// AWS accounts from user preserved.
	if out.AWS.Accounts["111122223333"].AwsProfile != "dev-sso" {
		t.Errorf("AWS.Accounts[111122223333] = %v", out.AWS.Accounts["111122223333"])
	}
	// Kubernetes contexts from user preserved.
	if out.Kubernetes.Contexts["eks-dev"] == "" {
		t.Error("Kubernetes.Contexts[eks-dev] should be preserved from user")
	}
	// ProjectTargets raw layer.
	if len(out.ProjectTargets) != 2 {
		t.Errorf("ProjectTargets should have 2 entries, got %d", len(out.ProjectTargets))
	}
}

func TestResolveTarget(t *testing.T) {
	cfg := &Config{
		Targets: map[string]TargetConfig{
			"dev":   {Cluster: "eks-dev"},
			"local": {Cluster: "kind-local"},
		},
		AWS: AWSConfig{
			Accounts: map[string]AWSAccountConfig{
				"111122223333": {AwsProfile: "dev-sso"},
			},
		},
		Kubernetes: KubernetesConfig{
			Contexts: map[string]string{
				"eks-dev":    "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev",
				"kind-local": "kind-local",
			},
		},
	}

	// dev: has EKS context → extracts account → resolves profile.
	resolved, err := cfg.ResolveTarget("dev")
	if err != nil {
		t.Fatalf("ResolveTarget(dev): %v", err)
	}
	if resolved.KubeContext != "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev" {
		t.Errorf("dev.KubeContext = %q", resolved.KubeContext)
	}
	if resolved.AwsProfile != "dev-sso" {
		t.Errorf("dev.AwsProfile = %q", resolved.AwsProfile)
	}
	if resolved.AccountID != "111122223333" {
		t.Errorf("dev.AccountID = %q, want 111122223333", resolved.AccountID)
	}
	if resolved.Cluster != "eks-dev" {
		t.Errorf("dev.Cluster = %q, want eks-dev", resolved.Cluster)
	}

	// local: kind context, no AWS.
	resolved, err = cfg.ResolveTarget("local")
	if err != nil {
		t.Fatalf("ResolveTarget(local): %v", err)
	}
	if resolved.KubeContext != "kind-local" {
		t.Errorf("local.KubeContext = %q", resolved.KubeContext)
	}
	if resolved.AwsProfile != "" {
		t.Errorf("local.AwsProfile should be empty, got %q", resolved.AwsProfile)
	}

	// nonexistent: error.
	_, err = cfg.ResolveTarget("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent target")
	}
}

func TestResolveTarget_ExplicitAccount(t *testing.T) {
	cfg := &Config{
		Targets: map[string]TargetConfig{
			"dev": {
				Cluster:    "eks-dev",
				AWSAccount: "111122223333",
				Region:     "us-east-1",
			},
			"prod": {
				Cluster:    "eks-prod",
				AWSAccount: "444455556666",
				Region:     "us-east-1",
			},
		},
		AWS: AWSConfig{
			Accounts: map[string]AWSAccountConfig{
				"111122223333": {AwsProfile: "dev-sso"},
				"444455556666": {AwsProfile: "prd-sso"},
			},
		},
		Kubernetes: KubernetesConfig{
			Contexts: map[string]string{
				"eks-dev":  "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev",
				"eks-prod": "arn:aws:eks:us-east-1:444455556666:cluster/eks-prod",
			},
		},
	}

	resolved, err := cfg.ResolveTarget("dev")
	if err != nil {
		t.Fatalf("ResolveTarget(dev): %v", err)
	}
	if resolved.AwsProfile != "dev-sso" {
		t.Errorf("dev.AwsProfile = %q, want dev-sso", resolved.AwsProfile)
	}
	if resolved.AccountID != "111122223333" {
		t.Errorf("dev.AccountID = %q, want 111122223333", resolved.AccountID)
	}
	if resolved.Region != "us-east-1" {
		t.Errorf("dev.Region = %q, want us-east-1", resolved.Region)
	}
	if resolved.Cluster != "eks-dev" {
		t.Errorf("dev.Cluster = %q, want eks-dev", resolved.Cluster)
	}

	resolved, err = cfg.ResolveTarget("prod")
	if err != nil {
		t.Fatalf("ResolveTarget(prod): %v", err)
	}
	if resolved.AwsProfile != "prd-sso" {
		t.Errorf("prod.AwsProfile = %q, want prd-sso", resolved.AwsProfile)
	}
	if resolved.AccountID != "444455556666" {
		t.Errorf("prod.AccountID = %q, want 444455556666", resolved.AccountID)
	}
}

func TestResolveTarget_AccountOnly(t *testing.T) {
	// Target with aws_account but no cluster (terraform-only target).
	cfg := &Config{
		Targets: map[string]TargetConfig{
			"prd": {
				AWSAccount: "444455556666",
				Region:     "us-east-1",
			},
		},
		AWS: AWSConfig{
			Accounts: map[string]AWSAccountConfig{
				"444455556666": {AwsProfile: "prd-sso"},
			},
		},
	}

	resolved, err := cfg.ResolveTarget("prd")
	if err != nil {
		t.Fatalf("ResolveTarget(prd): %v", err)
	}
	if resolved.KubeContext != "" {
		t.Errorf("prd.KubeContext should be empty, got %q", resolved.KubeContext)
	}
	if resolved.AwsProfile != "prd-sso" {
		t.Errorf("prd.AwsProfile = %q, want prd-sso", resolved.AwsProfile)
	}
	if resolved.AccountID != "444455556666" {
		t.Errorf("prd.AccountID = %q, want 444455556666", resolved.AccountID)
	}
	if resolved.Region != "us-east-1" {
		t.Errorf("prd.Region = %q, want us-east-1", resolved.Region)
	}
}

func TestResolveTarget_MissingContext(t *testing.T) {
	cfg := &Config{
		Targets: map[string]TargetConfig{
			"prod": {Cluster: "eks-prd"},
		},
		// No Contexts configured.
	}

	_, err := cfg.ResolveTarget("prod")
	if err == nil {
		t.Fatal("expected error when context not configured")
	}
}

func TestExtractAccountIDFromARN(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"arn:aws:eks:us-east-1:111122223333:cluster/eks-dev", "111122223333"},
		{"arn:aws:eks:us-west-2:444455556666:cluster/eks-prd", "444455556666"},
		{"kind-local", ""},
		{"", ""},
		{"arn:aws:eks:us-east-1:short:cluster/x", ""}, // account too short
	}

	for _, tt := range tests {
		got := ExtractAccountIDFromARN(tt.input)
		if got != tt.want {
			t.Errorf("ExtractAccountIDFromARN(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestResolveAccountProfile(t *testing.T) {
	cfg := &Config{
		AWS: AWSConfig{
			Accounts: map[string]AWSAccountConfig{
				"111122223333": {AwsProfile: "dev-sso"},
			},
		},
	}

	if got := cfg.ResolveAccountProfile("111122223333"); got != "dev-sso" {
		t.Errorf("got %q, want %q", got, "dev-sso")
	}
	if got := cfg.ResolveAccountProfile("999999999999"); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestResolveClusterContext(t *testing.T) {
	cfg := &Config{
		Kubernetes: KubernetesConfig{
			Contexts: map[string]string{
				"eks-dev": "arn:aws:eks:us-east-1:111122223333:cluster/eks-dev",
			},
		},
	}

	if got := cfg.ResolveClusterContext("eks-dev"); got == "" {
		t.Error("expected context for eks-dev")
	}
	if got := cfg.ResolveClusterContext("unknown"); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestTargetNames(t *testing.T) {
	cfg := &Config{
		Targets: map[string]TargetConfig{
			"prod":  {},
			"dev":   {},
			"local": {},
		},
	}

	names := cfg.TargetNames()
	if len(names) != 3 {
		t.Fatalf("expected 3, got %d", len(names))
	}
	// Should be sorted.
	if names[0] != "dev" || names[1] != "local" || names[2] != "prod" {
		t.Errorf("expected [dev local prod], got %v", names)
	}
}

func TestDeployNames(t *testing.T) {
	cfg := &Config{
		Deploys: map[string]Deploy{
			"other":       {Chart: "charts/app", Target: "dev"},
			"customer-25": {Chart: "charts/app", Target: "dev"},
			"v1":          {Manifests: "k8s/v1", Target: "local"},
		},
	}

	names := cfg.DeployNames()
	if len(names) != 3 {
		t.Fatalf("expected 3, got %d", len(names))
	}
	if names[0] != "customer-25" || names[1] != "other" || names[2] != "v1" {
		t.Errorf("expected [customer-25 other v1], got %v", names)
	}
}

func TestDeploysForTarget(t *testing.T) {
	cfg := &Config{
		Deploys: map[string]Deploy{
			"other":       {Chart: "charts/app", Target: "dev"},
			"customer-25": {Chart: "charts/app", Target: "dev"},
			"v1":          {Manifests: "k8s/v1", Target: "local"},
		},
	}

	dev := cfg.DeploysForTarget("dev")
	if len(dev) != 2 || dev[0] != "customer-25" || dev[1] != "other" {
		t.Errorf("expected [customer-25 other], got %v", dev)
	}

	local := cfg.DeploysForTarget("local")
	if len(local) != 1 || local[0] != "v1" {
		t.Errorf("expected [v1], got %v", local)
	}

	if prod := cfg.DeploysForTarget("prod"); len(prod) != 0 {
		t.Errorf("expected 0 prod deploys, got %d", len(prod))
	}
}

func TestEffectiveDeployScriptsForDeploy(t *testing.T) {
	topLevel := []string{"migrate.sh"}
	perDeploy := []string{"custom.sh"}
	empty := []string{}

	cfg := &Config{Helm: HelmConfig{DeployScripts: topLevel}}

	// nil DeployScripts → inherit from HelmConfig
	got := cfg.EffectiveDeployScriptsForDeploy(Deploy{DeployScripts: nil})
	if len(got) != 1 || got[0] != "migrate.sh" {
		t.Errorf("nil override: got %v, want %v", got, topLevel)
	}

	// explicit override
	got = cfg.EffectiveDeployScriptsForDeploy(Deploy{DeployScripts: &perDeploy})
	if len(got) != 1 || got[0] != "custom.sh" {
		t.Errorf("override: got %v, want %v", got, perDeploy)
	}

	// explicit empty → skip scripts
	got = cfg.EffectiveDeployScriptsForDeploy(Deploy{DeployScripts: &empty})
	if len(got) != 0 {
		t.Errorf("empty override: got %v, want []", got)
	}
}

func TestEffectiveSnapshotKeep(t *testing.T) {
	cfg := &Config{Snapshot: SnapshotConfig{Keep: 5}}
	two, zero, neg := 2, 0, -1

	if got := cfg.EffectiveSnapshotKeep(Deploy{}); got != 5 {
		t.Errorf("inherit: got %d, want 5", got)
	}
	if got := cfg.EffectiveSnapshotKeep(Deploy{SnapshotKeep: &two}); got != 2 {
		t.Errorf("override: got %d, want 2", got)
	}
	if got := cfg.EffectiveSnapshotKeep(Deploy{SnapshotKeep: &zero}); got != 0 {
		t.Errorf("explicit zero: got %d, want 0", got)
	}

	err := Deploy{Manifests: "k8s/app", Target: "dev", SnapshotKeep: &neg}.Validate("app")
	if err == nil || !strings.Contains(err.Error(), "snapshot_keep") {
		t.Errorf("negative snapshot_keep: got %v", err)
	}

	path := filepath.Join(t.TempDir(), "test.yaml")
	if err := os.WriteFile(path, []byte("snapshot:\n  keep: -1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadFile(path); err == nil || !strings.Contains(err.Error(), "snapshot.keep") {
		t.Errorf("negative snapshot.keep: got %v", err)
	}
}

func TestSnapshotOnDeploy(t *testing.T) {
	yes, no := true, false
	off := &Config{}
	on := &Config{Snapshot: SnapshotConfig{OnDeploy: true}}

	cases := []struct {
		name string
		cfg  *Config
		d    Deploy
		want bool
	}{
		{"default off", off, Deploy{}, false},
		{"inherit on", on, Deploy{}, true},
		{"deploy opts out", on, Deploy{SnapshotOnDeploy: &no}, false},
		{"deploy opts in", off, Deploy{SnapshotOnDeploy: &yes}, true},
	}
	for _, c := range cases {
		if got := c.cfg.SnapshotOnDeploy(c.d); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLoadFile_SnapshotSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	data := `snapshot:
  on_deploy: true
targets:
  dev:
    cluster: my-cluster
    snapshot:
      skip_storage_classes: ["", nfs]
deploys:
  app:
    manifests: k8s/app
    target: dev
    snapshot_on_deploy: false
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Snapshot.OnDeploy || cfg.SnapshotOnDeploy(cfg.Deploys["app"]) {
		t.Errorf("on_deploy: top-level %v, deploy %v", cfg.Snapshot.OnDeploy, cfg.SnapshotOnDeploy(cfg.Deploys["app"]))
	}
	if got := cfg.SnapshotSkipStorageClasses(cfg.Deploys["app"]); !reflect.DeepEqual(got, []string{"", "nfs"}) {
		t.Errorf("skip_storage_classes: got %q", got)
	}
}

func TestLoadFile_Deploys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	if err := os.WriteFile(path, []byte(`
helm:
  deploy_scripts:
    - migrate.sh

deploys:
  customer-25:
    chart: charts/app
    target: dev
    values:
      - deploys/dev-customer-25.yaml
  hello:
    manifests: k8s/hello
    target: dev
  v1:
    chart: charts/app
    target: local
    values:
      - deploys/local.yaml
    deploy_scripts: []
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadFile(path)
	if err != nil {
		t.Fatalf("loadFile: %v", err)
	}

	if len(cfg.Deploys) != 3 {
		t.Fatalf("expected 3 deploys, got %d", len(cfg.Deploys))
	}

	c25 := cfg.Deploys["customer-25"]
	if c25.Chart != "charts/app" || c25.Target != "dev" {
		t.Errorf("customer-25 = %+v", c25)
	}
	if len(c25.Values) != 1 || c25.Values[0] != "deploys/dev-customer-25.yaml" {
		t.Errorf("customer-25.values = %v", c25.Values)
	}
	if c25.DeployScripts != nil {
		t.Error("customer-25.deploy_scripts should be nil (inherit)")
	}
	if cfg.Deploys["hello"].Manifests != "k8s/hello" {
		t.Errorf("hello.manifests = %q", cfg.Deploys["hello"].Manifests)
	}

	v1 := cfg.Deploys["v1"]
	if v1.DeployScripts == nil {
		t.Fatal("v1.deploy_scripts should not be nil (explicit empty)")
	}
	if len(*v1.DeployScripts) != 0 {
		t.Errorf("v1.deploy_scripts should be empty, got %v", *v1.DeployScripts)
	}

	if len(cfg.Helm.DeployScripts) != 1 || cfg.Helm.DeployScripts[0] != "migrate.sh" {
		t.Errorf("helm.deploy_scripts = %v", cfg.Helm.DeployScripts)
	}
}

func TestTerraformCommand(t *testing.T) {
	t.Setenv("KEST_TERRAFORM_COMMAND", "")

	// Default: "terraform".
	if got := (&Config{}).TerraformCommand(); got != "terraform" {
		t.Errorf("default: got %q, want terraform", got)
	}

	// Config value.
	c := &Config{Terraform: TerraformConfig{Command: "tofu"}}
	if got := c.TerraformCommand(); got != "tofu" {
		t.Errorf("from config: got %q, want tofu", got)
	}

	// Env var overrides config.
	t.Setenv("KEST_TERRAFORM_COMMAND", "/opt/bin/tofu")
	if got := c.TerraformCommand(); got != "/opt/bin/tofu" {
		t.Errorf("env override: got %q, want /opt/bin/tofu", got)
	}

	// Nil receiver is safe (used by doctor when config load fails).
	t.Setenv("KEST_TERRAFORM_COMMAND", "")
	var nilCfg *Config
	if got := nilCfg.TerraformCommand(); got != "terraform" {
		t.Errorf("nil receiver: got %q, want terraform", got)
	}
}

// Record settings are the project's: global config can't turn records off or move them, even through entries the project inherits.
func TestCompose_RecordSettingsAreProjectOnly(t *testing.T) {
	off := false
	user := &Config{
		Records:         &off,
		RecordNamespace: "global",
		Project:         "global",
		Targets:         map[string]TargetConfig{"dev": {Cluster: "my-cluster", Records: &off, RecordNamespace: "global"}},
		Deploys:         map[string]Deploy{"web": {Target: "dev", Manifests: "k8s/web", Records: &off, RecordNamespace: "global"}},
	}
	out := compose(user, &Config{})
	if out.Records != nil || out.RecordNamespace != "" || out.Project != "" {
		t.Errorf("top-level record settings came from global config: %v %q %q", out.Records, out.RecordNamespace, out.Project)
	}
	if tgt := out.Targets["dev"]; tgt.Cluster != "my-cluster" || tgt.Records != nil || tgt.RecordNamespace != "" {
		t.Errorf("inherited target = %+v", tgt)
	}
	if d := out.Deploys["web"]; d.Manifests != "k8s/web" || d.Records != nil || d.RecordNamespace != "" {
		t.Errorf("inherited deploy = %+v", d)
	}
	if !out.RecordsOn(out.Deploys["web"]) {
		t.Error("global config turned records off")
	}
	if user.Targets["dev"].Records == nil || user.Deploys["web"].Records == nil {
		t.Error("compose changed the global config it was given")
	}

	project := &Config{
		Records: &off,
		Targets: map[string]TargetConfig{"dev": {Cluster: "eks-dev", RecordNamespace: "records"}},
		Deploys: map[string]Deploy{"web": {Target: "dev", Manifests: "k8s/web"}},
	}
	out = compose(user, project)
	if out.RecordsOn(out.Deploys["web"]) || out.Targets["dev"].RecordNamespace != "records" {
		t.Errorf("project record settings were lost: %+v", out.Targets["dev"])
	}
}

func TestInventoryOn(t *testing.T) {
	on, off := true, false
	cfg := &Config{
		Targets: map[string]TargetConfig{"dev": {Cluster: "eks-dev"}, "quiet": {Cluster: "eks-dev", Records: &off}},
		Deploys: map[string]Deploy{
			"web":     {Target: "dev", Manifests: "k8s/web"},
			"listed":  {Target: "dev", Manifests: "k8s/web", Inventory: &on},
			"grafana": {Target: "dev", Chart: "grafana"},
			"silent":  {Target: "quiet", Manifests: "k8s/web"},
		},
	}
	if cfg.InventoryOn(cfg.Deploys["web"]) || !cfg.InventoryOn(cfg.Deploys["listed"]) {
		t.Error("inventory is opt-in per deploy")
	}
	cfg.Inventory = &on
	for name, want := range map[string]bool{"web": true, "listed": true, "grafana": false, "silent": false} {
		if got := cfg.InventoryOn(cfg.Deploys[name]); got != want {
			t.Errorf("project-wide inventory: %s = %v, want %v", name, got, want)
		}
	}
	if err := cfg.validateRecords(); err != nil {
		t.Errorf("project-wide inventory over a deploy with records off: %v", err)
	}

	cfg.Deploys["silent"] = Deploy{Target: "quiet", Manifests: "k8s/web", Inventory: &on}
	if err := cfg.validateRecords(); err == nil || !strings.Contains(err.Error(), `deploy "silent": inventory: true needs records on`) {
		t.Errorf("inventory with records off: %v", err)
	}
	if err := (Deploy{Target: "dev", Chart: "grafana", Inventory: &on}).Validate("grafana"); err == nil || !strings.Contains(err.Error(), "inventory does not apply to a helm deploy; a helm release already lists its objects") {
		t.Errorf("inventory on a helm deploy: %v", err)
	}
	if err := (Deploy{Target: "dev", Chart: "grafana", Inventory: &off}).Validate("grafana"); err != nil {
		t.Errorf("inventory: false on a helm deploy: %v", err)
	}

	// A machine's global config can't turn it on.
	user := &Config{Inventory: &on, Deploys: map[string]Deploy{"web": {Target: "dev", Manifests: "k8s/web", Inventory: &on}}}
	if out := compose(user, &Config{}); out.Inventory != nil || out.Deploys["web"].Inventory != nil {
		t.Errorf("inventory came from global config: %v %v", out.Inventory, out.Deploys["web"].Inventory)
	}
}

func TestRemoved(t *testing.T) {
	zero := 0
	base := func(removed ...Removed) *Config {
		return &Config{
			Deploys: map[string]Deploy{"web": {Target: "dev", Manifests: "k8s/web"}},
			Removed: removed,
		}
	}
	if err := base(Removed{Deploy: "docs", Target: "dev", PruneProtected: []string{"PersistentVolumeClaim"}}, Removed{Deploy: "docs", Target: "prd"}, Removed{Deploy: "web", Target: "prd"}).validateRecords(); err != nil {
		t.Errorf("valid entries: %v", err)
	}
	for want, r := range map[string][]Removed{
		"needs both a deploy: and a target: key":  {{Deploy: "docs"}},
		`"docs" on target "dev" is listed twice`:  {{Deploy: "docs", Target: "dev"}, {Deploy: "docs", Target: "dev"}},
		`"web" is still under deploys: on target`: {{Deploy: "web", Target: "dev"}},
		"prune_limit must be at least 1":          {{Deploy: "docs", Target: "dev", PruneLimit: &zero}},
		`"Namespace" is not a protected kind`:     {{Deploy: "docs", Target: "dev", PruneProtected: []string{"Namespace"}}},
	} {
		if err := base(r...).validateRecords(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}

	cfg := base(Removed{Deploy: "docs", Target: "dev"}, Removed{Deploy: "docs", Target: "prd"}, Removed{Deploy: "old", Target: "dev"})
	if got := cfg.RemovedFor("docs", ""); len(got) != 2 {
		t.Errorf("by name: %+v", got)
	}
	if got := cfg.RemovedFor("", "dev"); len(got) != 2 || got[1].Deploy != "old" {
		t.Errorf("by target: %+v", got)
	}
	if got := (Removed{}).MaxPrune(); got != DefaultPruneLimit {
		t.Errorf("default limit = %d", got)
	}

	// Only the project says what gets deleted.
	if out := compose(base(Removed{Deploy: "docs", Target: "dev"}), &Config{}); len(out.Removed) != 0 {
		t.Errorf("removed came from global config: %+v", out.Removed)
	}
}

func TestPruneOn(t *testing.T) {
	on, off, zero := true, false, 0
	cfg := &Config{
		Targets: map[string]TargetConfig{"dev": {Cluster: "eks-dev"}, "quiet": {Cluster: "eks-dev", Records: &off}},
		Deploys: map[string]Deploy{
			"web":    {Target: "dev", Manifests: "k8s/web", Prune: true, PruneProtected: []string{"PersistentVolume"}},
			"silent": {Target: "quiet", Manifests: "k8s/web", Prune: true},
		},
	}
	// prune goes by the inventory, so it turns it on.
	if web := cfg.Deploys["web"]; !cfg.PruneOn(web) || !cfg.InventoryOn(web) || web.Validate("web") != nil {
		t.Errorf("prune: true: prune %v, inventory %v, %v", cfg.PruneOn(web), cfg.InventoryOn(web), web.Validate("web"))
	}
	if err := cfg.validateRecords(); err == nil || !strings.Contains(err.Error(), `deploy "silent": prune: true needs records on`) {
		t.Errorf("prune with records off: %v", err)
	}
	for want, d := range map[string]Deploy{
		"prune does not apply to a helm deploy":   {Target: "dev", Chart: "grafana", Prune: true},
		"inventory: false turns it off":           {Target: "dev", Manifests: "k8s/web", Prune: true, Inventory: &off},
		"prune_protected does nothing without":    {Target: "dev", Manifests: "k8s/web", PruneProtected: []string{"PersistentVolume"}},
		`"Deployment" is not a protected kind`:    {Target: "dev", Manifests: "k8s/web", Prune: true, PruneProtected: []string{"Deployment"}},
		`"persistentvolume" is not a protected k`: {Target: "dev", Manifests: "k8s/web", Prune: true, PruneProtected: []string{"persistentvolume"}},
		"a Namespace is never pruned":             {Target: "dev", Manifests: "k8s/web", Prune: true, PruneProtected: []string{"Namespace"}},
		"a CustomResourceDefinition is never pru": {Target: "dev", Manifests: "k8s/web", Prune: true, PruneProtected: []string{"CustomResourceDefinition"}},
		"prune_limit does nothing without":        {Target: "dev", Manifests: "k8s/web", PruneLimit: &zero},
		"prune_limit must be at least 1":          {Target: "dev", Manifests: "k8s/web", Prune: true, PruneLimit: &zero},
	} {
		if err := d.Validate("web"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if err := (Deploy{Target: "dev", Manifests: "k8s/web", Prune: true, Inventory: &on, PruneProtected: ProtectedKinds}).Validate("web"); err != nil {
		t.Errorf("every protected kind opted in: %v", err)
	}

	// A machine's global config can't turn it on.
	limit := 500
	user := &Config{Deploys: map[string]Deploy{"web": {Target: "dev", Manifests: "k8s/web", Prune: true, PruneProtected: []string{"PersistentVolume"}, PruneLimit: &limit}}}
	if d := compose(user, &Config{}).Deploys["web"]; d.Prune || d.PruneProtected != nil || d.PruneLimit != nil {
		t.Errorf("prune came from global config: %+v", d)
	}
}

func TestCompose_ProjectOverridesCommand(t *testing.T) {
	user := &Config{Terraform: TerraformConfig{Command: "terraform"}}
	project := &Config{Terraform: TerraformConfig{Command: "tofu"}}
	out := compose(user, project)
	if out.Terraform.Command != "tofu" {
		t.Errorf("project command override: got %q, want tofu", out.Terraform.Command)
	}
}

func TestCompose_ProjectVersionChecks(t *testing.T) {
	user := &Config{Terraform: TerraformConfig{VersionChecks: []string{"skew", "lock"}}}
	if out := compose(user, &Config{}); len(out.Terraform.VersionChecks) != 2 {
		t.Errorf("unset project list: got %v, want the global list", out.Terraform.VersionChecks)
	}
	// An empty list is unset, however it was written, so a config rewrite that drops it changes nothing.
	project, err := Parse([]byte("terraform:\n  version_checks: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if out := compose(user, project); len(out.Terraform.VersionChecks) != 2 {
		t.Errorf("empty project list: got %v, want the global list", out.Terraform.VersionChecks)
	}
	project = &Config{Terraform: TerraformConfig{VersionChecks: []string{"skew"}}}
	if out := compose(user, project); len(out.Terraform.VersionChecks) != 1 {
		t.Errorf("project list: got %v, want [skew]", out.Terraform.VersionChecks)
	}
}

func TestTerraformVersionManager(t *testing.T) {
	t.Setenv("KEST_TERRAFORM_VERSION_MANAGER", "")

	// Default with command=terraform → tfenv.
	if got := (&Config{}).TerraformVersionManager(); got != "tfenv" {
		t.Errorf("default: got %q, want tfenv", got)
	}

	// Command=tofu → auto-detect tofuenv.
	c := &Config{Terraform: TerraformConfig{Command: "tofu"}}
	if got := c.TerraformVersionManager(); got != "tofuenv" {
		t.Errorf("tofu auto-detect: got %q, want tofuenv", got)
	}

	// $KEST_TERRAFORM_COMMAND=tofu must also flip the auto-detect even
	// when config has no command set (and even on a nil receiver).
	t.Setenv("KEST_TERRAFORM_COMMAND", "tofu")
	if got := (&Config{}).TerraformVersionManager(); got != "tofuenv" {
		t.Errorf("env-driven tofu auto-detect: got %q, want tofuenv", got)
	}
	var nilCfg *Config
	if got := nilCfg.TerraformVersionManager(); got != "tofuenv" {
		t.Errorf("env-driven tofu auto-detect (nil receiver): got %q, want tofuenv", got)
	}
	t.Setenv("KEST_TERRAFORM_COMMAND", "")

	// Explicit config value wins over auto-detect.
	c.Terraform.VersionManager = "tfenv"
	if got := c.TerraformVersionManager(); got != "tfenv" {
		t.Errorf("explicit override: got %q, want tfenv", got)
	}

	// "off" is propagated verbatim — callers handle the sentinel.
	c.Terraform.VersionManager = "off"
	if got := c.TerraformVersionManager(); got != "off" {
		t.Errorf("off sentinel: got %q, want off", got)
	}

	// Env var overrides config.
	t.Setenv("KEST_TERRAFORM_VERSION_MANAGER", "tofuenv")
	if got := c.TerraformVersionManager(); got != "tofuenv" {
		t.Errorf("env override: got %q, want tofuenv", got)
	}

	// Nil receiver is safe.
	t.Setenv("KEST_TERRAFORM_VERSION_MANAGER", "")
	if got := nilCfg.TerraformVersionManager(); got != "tfenv" {
		t.Errorf("nil receiver: got %q, want tfenv", got)
	}
}

func TestCompose_ProjectOverridesVersionManager(t *testing.T) {
	user := &Config{Terraform: TerraformConfig{VersionManager: "tfenv"}}
	project := &Config{Terraform: TerraformConfig{VersionManager: "tofuenv"}}
	out := compose(user, project)
	if out.Terraform.VersionManager != "tofuenv" {
		t.Errorf("project manager override: got %q, want tofuenv", out.Terraform.VersionManager)
	}
}

func TestDriftExclusions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	if err := os.WriteFile(path, []byte(`
drift:
  exclude_roots:
    - path: prd
      reason: CI role can't plan prd
      only: kestci
  exclude_deploys:
    - name: grafana
      reason: chart generates a password per render
`), 0o644); err != nil {
		t.Fatal(err)
	}
	project, err := loadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A global config can't add exclusions.
	user := &Config{Drift: DriftConfig{ExcludeRoots: []RootExclusion{{Path: "dev", Reason: "r"}}}}
	d := compose(user, project).Drift
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(d.ExcludeRoots) != 1 || d.ExcludeRoots[0] != (RootExclusion{Path: "prd", Reason: "CI role can't plan prd", Only: "kestci"}) {
		t.Errorf("exclude_roots = %+v", d.ExcludeRoots)
	}
	if len(d.ExcludeDeploys) != 1 || d.ExcludeDeploys[0].Name != "grafana" {
		t.Errorf("exclude_deploys = %+v", d.ExcludeDeploys)
	}
}

func TestDriftIgnore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	if err := os.WriteFile(path, []byte(`
drift:
  ignore:
    - deploy: grafana
      kind: Secret
      name: grafana
      fields:
        - data.admin-password
        - metadata.annotations["checksum/secret"]
      reason: chart generates the admin password per render
    - deploy: grafana
      kind: Certificate
      reason: cert-manager renews it
      only: kest
`), 0o644); err != nil {
		t.Fatal(err)
	}
	project, err := loadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d := compose(&Config{}, project).Drift
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(d.Ignore) != 2 || len(d.Ignore[0].Fields) != 2 || d.Ignore[1].Only != "kest" {
		t.Fatalf("ignore = %+v", d.Ignore)
	}
	if got := d.Ignore[1].Subject(); got != "grafana: Certificate/*" {
		t.Errorf("Subject = %q", got)
	}
}

func TestDriftIgnore_Invalid(t *testing.T) {
	cases := map[string]DriftIgnore{
		"reason":       {Deploy: "grafana", Kind: "Secret"},
		"deploy":       {Kind: "Secret", Reason: "r"},
		"kind or name": {Deploy: "grafana", Reason: "r"},
		"only":         {Deploy: "grafana", Kind: "Secret", Reason: "r", Only: "ci"},
		"glob":         {Deploy: "grafana", Name: "[a", Reason: "r"},
		"field":        {Deploy: "grafana", Kind: "Secret", Fields: []string{"data[oops"}, Reason: "r"},
	}
	for name, ig := range cases {
		if err := (DriftConfig{Ignore: []DriftIgnore{ig}}).Validate(); err == nil {
			t.Errorf("%s: no error for %+v", name, ig)
		}
	}
}

func TestGuards_DefaultsOn(t *testing.T) {
	var g GuardsConfig
	if !g.CI() || !g.CleanWorktree() || !g.MainForProd() {
		t.Errorf("zero GuardsConfig should enable every guard: %+v", g)
	}
	if off := g.Disabled(); len(off) != 0 {
		t.Errorf("Disabled() = %v, want none", off)
	}
}

func TestGuards_FromGlobal(t *testing.T) {
	dir := t.TempDir()
	global := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(global, []byte(`
guards:
  require_ci: false
  require_clean_worktree: true
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	SetGlobalConfigPath(global)
	t.Cleanup(func() { SetGlobalConfigPath("") })

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Guards
	if g.CI() || !g.CleanWorktree() || !g.MainForProd() {
		t.Errorf("guards = ci:%v clean:%v main:%v, want false/true/true", g.CI(), g.CleanWorktree(), g.MainForProd())
	}
	if off := g.Disabled(); len(off) != 1 || off[0] != "require_ci" {
		t.Errorf("Disabled() = %v, want [require_ci]", off)
	}
}

func TestGuards_ProjectConfigRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(`
guards:
  require_ci: false
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	SetGlobalConfigPath(filepath.Join(dir, "missing.yaml"))
	t.Cleanup(func() { SetGlobalConfigPath("") })

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "guards can only be set in the global config") {
		t.Fatalf("Load() error = %v, want guards rejection", err)
	}
}

func TestRoots_LoadAndMatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(`
targets:
  dev:
    cluster: my-cluster
  apps:
    cluster: eks-dev
roots:
  k8s:
    target: dev
  k8s/apps/:
    target: apps
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	SetGlobalConfigPath(filepath.Join(dir, "missing.yaml"))
	t.Cleanup(func() { SetGlobalConfigPath("") })

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"k8s":            "dev",
		"k8s/platform":   "dev",
		"k8s/apps":       "apps",
		"k8s/apps/web":   "apps",
		"k8s-other":      "",
		"network/k8s":    "",
		"k8s/apps-extra": "dev",
	} {
		if got := cfg.RootTarget(path); got != want {
			t.Errorf("RootTarget(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestRoots_UnknownTargetRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(`
targets:
  dev:
    cluster: my-cluster
roots:
  k8s:
    target: prod
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	SetGlobalConfigPath(filepath.Join(dir, "missing.yaml"))
	t.Cleanup(func() { SetGlobalConfigPath("") })

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), `roots.k8s: target "prod" is not defined`) {
		t.Fatalf("Load() error = %v, want unknown-target rejection", err)
	}
}

func TestRoots_DuplicateNormalizedPathRejected(t *testing.T) {
	cfg := &Config{
		Targets: map[string]TargetConfig{"dev": {}, "prod": {}},
		Roots:   map[string]RootConfig{"k8s": {Target: "dev"}, "k8s/": {Target: "prod"}},
	}
	err := cfg.validateRoots()
	if err == nil || !strings.Contains(err.Error(), `"k8s" and "k8s/" name the same path`) {
		t.Fatalf("validateRoots() = %v, want duplicate-path rejection", err)
	}
}
