package swoop

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/resolve"
)

func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestBuildEnv_Unbound(t *testing.T) {
	env, err := buildEnv(Resolution{Effective: "dev"}, false, lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 1 || env["AWS_PROFILE"] != "dev" {
		t.Errorf("env = %v, want only AWS_PROFILE", env)
	}
}

func TestBuildEnv_AmbientKeepsKube(t *testing.T) {
	res := Resolution{Effective: "dev", Target: "dev", Kube: resolve.Kube{Context: "my-cluster", Kubeconfig: "/p/kubeconfig"}}
	env, err := buildEnv(res, true, lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := env["AWS_PROFILE"]; ok {
		t.Error("AWS_PROFILE set under ambient credentials")
	}
	if env[envKubeCtx] != "my-cluster" || env[envKubeConfigPath] != "/p/kubeconfig" || env[envKubeconfig] != "/p/kubeconfig" {
		t.Errorf("env = %v, want KUBE_CTX, KUBE_CONFIG_PATH and KUBECONFIG", env)
	}
}

func TestBuildEnv_AmbientKubeconfig(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	res := Resolution{Target: "dev", Kube: resolve.Kube{Context: "my-cluster"}}

	t.Setenv("KUBECONFIG", a)
	env, _ := buildEnv(res, false, lookupFrom(nil))
	if env[envKubeConfigPath] != a || env[envKubeconfig] != a {
		t.Errorf("single KUBECONFIG: env = %v, want KUBE_CONFIG_PATH and KUBECONFIG = %s", env, a)
	}

	both := a + string(filepath.ListSeparator) + b
	t.Setenv("KUBECONFIG", both)
	env, _ = buildEnv(res, false, lookupFrom(nil))
	if _, ok := env[envKubeConfigPath]; ok || env[envKubeConfigPaths] != both || env[envKubeconfig] != both {
		t.Errorf("multi KUBECONFIG: env = %v, want KUBE_CONFIG_PATHS and KUBECONFIG, no KUBE_CONFIG_PATH", env)
	}

	env, _ = buildEnv(res, false, lookupFrom(map[string]string{envKubeConfigPaths: "/elsewhere"}))
	if _, ok := env[envKubeConfigPath]; ok {
		t.Errorf("caller's KUBE_CONFIG_PATHS overridden: env = %v", env)
	}
	if _, ok := env[envKubeconfig]; ok {
		t.Errorf("caller's KUBECONFIG overridden alongside their KUBE_CONFIG_PATHS: env = %v", env)
	}
}

func TestBuildEnv_Conflicts(t *testing.T) {
	res := Resolution{Target: "dev", Kube: resolve.Kube{Context: "my-cluster", Kubeconfig: "/p/kubeconfig"}}
	for name, caller := range map[string]map[string]string{
		"ctx":        {envKubeCtx: "eks-dev"},
		"path":       {envKubeConfigPath: "/other"},
		"paths":      {envKubeConfigPaths: "/other"},
		"kubeconfig": {envKubeconfig: "/other"},
	} {
		_, err := buildEnv(res, false, lookupFrom(caller))
		if err == nil || !strings.Contains(err.Error(), `bound to target "dev"`) {
			t.Errorf("%s: err = %v, want binding conflict", name, err)
		}
	}
	same := map[string]string{envKubeCtx: "my-cluster", envKubeConfigPath: "/p/kubeconfig", envKubeconfig: "/p/kubeconfig"}
	if _, err := buildEnv(res, false, lookupFrom(same)); err != nil {
		t.Errorf("matching caller values rejected: %v", err)
	}
}

func TestEffectiveProfiles_Bound(t *testing.T) {
	cfg := cfgWithAccount("111122223333", "dev-admin")
	cfg.Targets = map[string]config.TargetConfig{
		"dev":  {Cluster: "my-cluster", AWSAccount: "111122223333", Kubeconfig: "/abs/kubeconfig"},
		"prod": {Cluster: "eks-prod"},
	}
	cfg.Kubernetes.Contexts = map[string]string{"my-cluster": "admin@my-cluster"}
	cfg.Roots = map[string]config.RootConfig{"k8s": {Target: "dev"}}

	res := EffectiveProfiles(cfg, writeRoot(t, "k8s/apps", "terraform {}\n"), "prod")
	if res.Target != "dev" || res.Kube.Context != "admin@my-cluster" || res.Kube.Kubeconfig != "/abs/kubeconfig" {
		t.Errorf("bound root: %+v", res)
	}
	if res.Effective != "dev-admin" {
		t.Errorf("Effective = %q, want the bound target's profile over -e", res.Effective)
	}

	res = EffectiveProfiles(cfg, writeRoot(t, "network", "terraform {}\n"), "prod")
	if res.Target != "" || res.Kube.Context != "" {
		t.Errorf("unbound root picked up kube from -e: %+v", res)
	}
}

func TestBuildEnv_RelativeKubeconfigMadeAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("KUBECONFIG", "kubeconfig")
	env, err := buildEnv(Resolution{Target: "dev", Kube: resolve.Kube{Context: "my-cluster"}}, false, lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "kubeconfig")
	if env[envKubeConfigPath] != want || env[envKubeconfig] != want {
		t.Errorf("KUBE_CONFIG_PATH = %q, KUBECONFIG = %q, want %q (terraform runs from the root dir)", env[envKubeConfigPath], env[envKubeconfig], want)
	}
}

// A bound target's account must resolve without a kubernetes.contexts entry, as deploys do.
func TestEffectiveProfiles_BoundUnmappedCluster(t *testing.T) {
	cfg := cfgWithAccount("111122223333", "dev-admin")
	cfg.Targets = map[string]config.TargetConfig{"dev": {Cluster: "eks-dev", AWSAccount: "111122223333"}}
	cfg.Roots = map[string]config.RootConfig{"k8s": {Target: "dev"}}

	res := EffectiveProfiles(cfg, writeRoot(t, "k8s", "terraform {}\n"), "")
	if res.Kube.Context != "eks-dev" || res.Effective != "dev-admin" || res.AccountID != "111122223333" {
		t.Errorf("got context %q, profile %q, account %q; want eks-dev, dev-admin, 111122223333", res.Kube.Context, res.Effective, res.AccountID)
	}
}
