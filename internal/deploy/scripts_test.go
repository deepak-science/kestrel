package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func TestScriptEnv(t *testing.T) {
	d := config.Deploy{Target: "dev"}
	res := Resolution{KubeContext: "my-cluster", Kubeconfig: "/repo/iac-live/cluster/kubeconfig", AwsProfile: "dev-admin"}

	env := scriptEnv("web", d, res, Policy{}, PhasePost)
	want := map[string]string{
		"KEST_DEPLOY":       "web",
		"KEST_TARGET":       "dev",
		"KEST_SCRIPT_PHASE": "post",
		"KUBE_CTX":          "my-cluster",
		"KUBECONFIG":        "/repo/iac-live/cluster/kubeconfig",
		"AWS_PROFILE":       "dev-admin",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}

	// Ambient credentials come from the caller, and no kubeconfig leaves the caller's KUBECONFIG alone.
	env = scriptEnv("web", d, Resolution{AwsProfile: "dev-admin"}, Policy{Ambient: true}, PhasePre)
	for _, k := range []string{"AWS_PROFILE", "KUBECONFIG"} {
		if _, ok := env[k]; ok {
			t.Errorf("ambient env sets %s=%q", k, env[k])
		}
	}
	if v, ok := env["KUBE_CTX"]; !ok || v != "" {
		t.Errorf("KUBE_CTX = %q (set %v), want empty and set", v, ok)
	}
}

func TestRunScripts(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	writeTree(t, dir, map[string]string{
		".kestconfig":       "",
		"scripts/record.sh": "echo \"$PWD $KEST_DEPLOY $KEST_SCRIPT_PHASE $KUBE_CTX\" >> " + out + "\n",
		"scripts/fail.sh":   "exit 3\n",
	})
	cfg := &config.Config{Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")}}
	d := config.Deploy{Target: "dev"}
	res := Resolution{KubeContext: "my-cluster"}

	// From another directory: scripts resolve against, and run in, the project root.
	t.Chdir(t.TempDir())
	if err := RunScripts(cfg, "web", d, res, Policy{Ambient: true}, PhasePost, []string{"scripts/record.sh", "scripts/record.sh"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	line := realDir + " web post my-cluster"
	if want := line + "\n" + line + "\n"; string(got) != want {
		t.Errorf("scripts wrote %q, want %q", got, want)
	}

	err = RunScripts(cfg, "web", d, res, Policy{Ambient: true}, PhasePost, []string{"scripts/fail.sh", "scripts/record.sh"})
	if err == nil || !strings.Contains(err.Error(), "post-deploy script scripts/fail.sh failed") {
		t.Errorf("err = %v, want the failing post-deploy script named", err)
	}
	if after, _ := os.ReadFile(out); string(after) != string(got) {
		t.Error("a script after the failing one ran")
	}
}
