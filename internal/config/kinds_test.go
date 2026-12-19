package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func yamlKeys(v any) []string {
	var keys []string
	typ := reflect.TypeOf(v)
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}

// A new key or flag must be declared for the kinds that take it, or every use of it is refused.
func TestKinds_Declared(t *testing.T) {
	deploys := []string{DeployHelm, DeployManifest, DeployNixos}
	for _, key := range yamlKeys(Deploy{}) {
		if !slices.ContainsFunc(deploys, func(k string) bool { return slices.Contains(deployKinds[k].Keys, key) }) {
			t.Errorf("deploy key %s is accepted by no kind", key)
		}
	}
	for _, kind := range deploys {
		for _, key := range deployKinds[kind].Keys {
			if !slices.Contains(yamlKeys(Deploy{}), key) {
				t.Errorf("%s accepts %s, which is not a deploy key", kind, key)
			}
		}
		for _, f := range deployKinds[kind].Flags {
			if !slices.Contains(ExecutorFlags(), f) {
				t.Errorf("%s accepts --%s, which is not an executor flag", kind, f)
			}
		}
	}
	for _, key := range yamlKeys(TargetConfig{}) {
		if !slices.Contains(targetKinds[TargetCluster].Keys, key) && !slices.Contains(targetKinds[TargetHost].Keys, key) {
			t.Errorf("target key %s is accepted by no kind", key)
		}
	}
	if keys := yamlKeys(TargetConfig{}); !slices.Equal(slices.DeleteFunc(keys, func(k string) bool { return k == "host" }), targetKinds[TargetCluster].Keys) {
		t.Errorf("cluster target keys = %v, want every target key but host %v", targetKinds[TargetCluster].Keys, keys)
	}
}

// A manifest deploy takes every tuning flag; a helm deploy refuses the ones only the kubectl apply reads.
func TestKinds_ClusterKinds(t *testing.T) {
	helm, _ := DeployAccepts(DeployHelm)
	manifest, _ := DeployAccepts(DeployManifest)
	for _, f := range TuningFlags {
		helmTakes := !slices.Contains([]string{"wait-timeout", "wait-all", "force-conflicts"}, f)
		if helm.TakesFlag(f) != helmTakes || !manifest.TakesFlag(f) {
			t.Errorf("--%s: helm %v, manifest %v", f, helm.TakesFlag(f), manifest.TakesFlag(f))
		}
	}
	if helm.TakesFlag("only") || !manifest.TakesFlag("only") {
		t.Error("--only is for manifest deploys only")
	}
	if !helm.TakesRef("drift.ignore") || manifest.TakesRef("drift.ignore") {
		t.Error("drift.ignore is for helm deploys only")
	}
	if _, ok := DeployAccepts(""); ok {
		t.Error("an invalid deploy has a kind")
	}
}

func TestDeployValidate_Kinds(t *testing.T) {
	on, off := true, false
	helm := Deploy{Target: "dev", Chart: "grafana", Repo: "https://charts.example.com", Version: "1.0.0", ReleaseName: "g", Set: map[string]string{"a": "b"}, Values: []string{"v.yaml"}}
	if err := helm.Validate("grafana"); err != nil {
		t.Errorf("helm keys on a helm deploy: %v", err)
	}
	for key, d := range map[string]Deploy{
		"repo":         {Target: "dev", Manifests: "k8s/web", Repo: "r"},
		"version":      {Target: "dev", Manifests: "k8s/web", Version: "1"},
		"release_name": {Target: "dev", Manifests: "k8s/web", ReleaseName: "w"},
		"set":          {Target: "dev", Manifests: "k8s/web", Set: map[string]string{"a": "b"}},
		"values":       {Target: "dev", Manifests: "k8s/web", Values: []string{"v.yaml"}},
	} {
		want := `deploy "web": ` + key + ` does not apply to a manifest deploy; it is a helm chart key`
		if err := d.Validate("web"); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s on a manifest deploy: got %v, want %q", key, err, want)
		}
	}
	// Turning off what a kind doesn't have asks for nothing.
	if err := (Deploy{Target: "dev", Chart: "grafana", ServerSide: &off, Inventory: &off}).Validate("grafana"); err != nil {
		t.Errorf("false *bool keys on a helm deploy: %v", err)
	}
	for want, d := range map[string]Deploy{
		`deploy "x": server_side does not apply to a helm deploy`:                                             {Target: "dev", Chart: "c", ServerSide: &on},
		`deploy "x": record_namespace does not apply to a helm deploy; a helm deploy's record is its release`: {Target: "dev", Chart: "c", RecordNamespace: "apps"},
		`deploy "x": prune_protected does not apply to a helm deploy`:                                         {Target: "dev", Chart: "c", PruneProtected: []string{"PersistentVolume"}},
		`deploy "x": prune_limit does not apply to a helm deploy`:                                             {Target: "dev", Chart: "c", PruneLimit: new(int)},
	} {
		if err := d.Validate("x"); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

func TestValidateTargets(t *testing.T) {
	on := true
	cfg := &Config{Targets: map[string]TargetConfig{
		"dev": {Cluster: "my-cluster", AWSAccount: "111122223333", Region: "us-east-1", Kubeconfig: "iac-live/cluster/kubeconfig",
			Snapshot: TargetSnapshotConfig{SkipStorageClasses: []string{"local"}}, Records: &on, RecordNamespace: "kest"},
		"bare": {},
	}}
	if err := cfg.validateTargets(); err != nil {
		t.Error(err)
	}
	if got := (TargetConfig{}).Kind(); got != TargetCluster {
		t.Errorf("kind = %q", got)
	}
}

func TestValidateTargets_Refuses(t *testing.T) {
	cluster := targetKinds[TargetCluster]
	t.Cleanup(func() { targetKinds[TargetCluster] = cluster })
	narrowed := cluster
	narrowed.Keys = slices.DeleteFunc(slices.Clone(cluster.Keys), func(k string) bool { return k == "aws_account" })
	targetKinds[TargetCluster] = narrowed

	const want = "targets.dev: aws_account does not apply to a cluster target"
	cfg := &Config{Targets: map[string]TargetConfig{"dev": {Cluster: "eks-dev", AWSAccount: "111122223333"}}}
	if err := cfg.validateTargets(); err == nil || err.Error() != want {
		t.Errorf("validateTargets: %v, want %q", err, want)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(`
targets:
  dev:
    cluster: eks-dev
    aws_account: "111122223333"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	SetGlobalConfigPath(filepath.Join(dir, "missing.yaml"))
	t.Cleanup(func() { SetGlobalConfigPath("") })
	if _, err := Load(); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("Load: %v, want it to end %q", err, want)
	}
}
