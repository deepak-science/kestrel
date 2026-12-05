package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func TestRemovedRecord(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	// The project sits below the repo root: git paths are the project's, not the repo's.
	repo := t.TempDir()
	dir := filepath.Join(repo, "apps")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	const before = `record_namespace: kest-system
targets:
  dev: {cluster: eks-dev}
  quiet: {cluster: eks-dev, records: false}
deploys:
  web: {manifests: k8s/web, target: dev}
  one-file: {manifests: k8s/single.yaml, target: dev}
  spread: {manifests: k8s/spread, target: dev}
  pinned: {manifests: k8s/spread, target: dev, record_namespace: ops}
  bare: {manifests: k8s/bare, target: dev, namespace: tools}
  silent: {manifests: k8s/web, target: quiet}
  grafana: {chart: grafana, repo: https://charts.example.com, version: "8.0.0", target: dev, namespace: monitoring, release_name: graf}
  Odd_Name: {manifests: k8s/web, target: dev}
  kept: {manifests: k8s/web, target: dev}
`
	writeTree(t, dir, map[string]string{
		".kestconfig":             before,
		"k8s/web/10-deploy.yaml":  "kind: Deployment\nmetadata:\n  name: web\n  namespace: web\n",
		"k8s/web/ns.yaml":         "kind: Namespace\nmetadata:\n  name: web\n",
		"k8s/web/README.md":       "kind: ConfigMap\nmetadata:\n  namespace: elsewhere\n",
		"k8s/web/sub/extra.yaml":  "kind: ConfigMap\nmetadata:\n  name: x\n  namespace: elsewhere\n",
		"k8s/single.yaml":         "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: single\n",
		"k8s/spread/a.yaml":       "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: one\n",
		"k8s/spread/b.yaml":       "kind: ConfigMap\nmetadata:\n  name: b\n  namespace: two\n",
		"k8s/bare/a.yaml":         "kind: ConfigMap\nmetadata:\n  name: a\n",
		"k8s/web has space/a.yml": "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: spaced\n",
	})
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "one")

	// The deploys go, and their manifests with them.
	after := "record_namespace: kest-system\ntargets:\n  dev: {cluster: eks-dev}\ndeploys:\n  kept: {manifests: k8s/kept, target: dev}\n"
	if err := os.RemoveAll(filepath.Join(dir, "k8s")); err != nil {
		t.Fatal(err)
	}
	writeTree(t, dir, map[string]string{".kestconfig": after, "k8s/kept/a.yaml": "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: kept\n"})

	config.SetGlobalConfigPath(filepath.Join(t.TempDir(), "none.yaml"))
	t.Cleanup(func() { config.SetGlobalConfigPath("") })
	cfg, err := config.Parse([]byte(after))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sources.Project = filepath.Join(dir, ".kestconfig")
	sel, err := Select(cfg, Selection{Changed: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		// One namespace, the Namespace object and the files kubectl wouldn't read aside.
		"web":      "its record is ConfigMap kest-record-web in namespace web, on target dev",
		"one-file": "its record is ConfigMap kest-record-one-file in namespace single, on target dev",
		// Two namespaces: the project's record_namespace, as it was then.
		"spread":   "its record is ConfigMap kest-record-spread in namespace kest-system, on target dev",
		"pinned":   "its record is ConfigMap kest-record-pinned in namespace ops, on target dev",
		"bare":     "its record is ConfigMap kest-record-bare in namespace tools, on target dev",
		// Off says nothing is written, not that nothing is there.
		"silent":   "records were off for it (records: false); one from before that may remain as ConfigMap kest-record-silent in namespace web, on target quiet",		"grafana":  "its record is helm release graf in namespace monitoring, on target dev",
		"Odd_Name": "its record is ConfigMap " + recordName("Odd_Name") + " in namespace web, on target dev",
	} {
		if got := sel.RemovedRecords[name]; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if _, ok := sel.RemovedRecords["kept"]; ok || len(sel.Removed) != 8 {
		t.Errorf("removed = %v", sel.Removed)
	}
	if notes := strings.Join(sel.Notes(), "\n"); !strings.Contains(notes, `deploy "web" was removed from .kestconfig since `) || !strings.Contains(notes, "still on the cluster; its record is ConfigMap kest-record-web in namespace web, on target dev") {
		t.Errorf("notes = %s", notes)
	}

	// With no record_namespace anywhere, two namespaces leave a deploy unplaced. A record from an earlier placement may still be there.
	adrift := &config.Config{Deploys: map[string]config.Deploy{"adrift": {Manifests: "k8s/spread", Target: "dev"}}}
	if got, want := removedRecord(adrift, dir, "HEAD", "adrift"), "it had nowhere to keep a record (unplaced); one from an earlier placement may remain as ConfigMap kest-record-adrift"; got != want {
		t.Errorf("unplaced: %q, want %q", got, want)
	}

	// A directory name git would quote.
	objects, err := objectsAt(dir, "HEAD", config.Deploy{Manifests: "k8s/web has space"})
	if err != nil || len(objects) != 1 || objects[0].namespace != "spaced" {
		t.Errorf("objects = %+v, err = %v", objects, err)
	}
	// An absolute path inside the project is read like a relative one.
	objects, err = objectsAt(dir, "HEAD", config.Deploy{Manifests: filepath.Join(dir, "k8s/single.yaml")})
	if err != nil || len(objects) != 1 || objects[0].namespace != "single" {
		t.Errorf("absolute path: objects = %+v, err = %v", objects, err)
	}
	for _, outside := range []string{"../outside", filepath.Join(repo, "elsewhere")} {
		if _, err := objectsAt(dir, "HEAD", config.Deploy{Manifests: outside}); err == nil {
			t.Errorf("%s, outside the project, was read", outside)
		}
	}
}
