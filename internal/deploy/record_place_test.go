package deploy

import (
	"path/filepath"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func TestPlaceRecord(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"k8s/web/00-namespace.yaml":  "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: web\n",
		"k8s/web/10-deployment.yaml": "kind: Deployment\nmetadata:\n  name: web\n  namespace: web\n---\nkind: Service\nmetadata:\n  name: web\n  namespace: web\n",
		// kubectl apply -f <dir> reads neither of these, so neither can move the record.
		"k8s/web/notes.txt":         "kind: ConfigMap\nmetadata:\n  namespace: other\n",
		"k8s/web/extra/patch.yaml":  "kind: ConfigMap\nmetadata:\n  namespace: other\n",
		"k8s/two/a.yaml":            "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: one\n",
		"k8s/two/b.json":            `{"kind": "ConfigMap", "metadata": {"name": "b", "namespace": "two"}}`,
		"k8s/bare/a.yaml":           "kind: ConfigMap\nmetadata:\n  name: a\n",
		"k8s/mixed/a.yaml":          "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: web\n---\nkind: ConfigMap\nmetadata:\n  name: b\n",
		"k8s/list.yaml":             "kind: ConfigMapList\nitems:\n- kind: ConfigMap\n  metadata:\n    name: a\n    namespace: web\n",
		"k8s/cluster/role.yaml":     "kind: ClusterRole\nmetadata:\n  name: reader\n",
		"k8s/custom/issuer.yaml":    "kind: ClusterIssuer\nmetadata:\n  name: ca\n---\nkind: Certificate\nmetadata:\n  name: web\n  namespace: web\n",
		"charts/app/Chart.yaml":     "name: app\n",
		"k8s/single.yaml":           "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: solo\n",
		"k8s/webhook/unrelated.yml": "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: hooks\n",
	})
	off, on := false, true
	base := func() *config.Config {
		return &config.Config{
			Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")},
			Targets: map[string]config.TargetConfig{"dev": {Cluster: "eks-dev"}, "ops": {Cluster: "my-cluster", RecordNamespace: "ops-records"}, "quiet": {Cluster: "my-cluster", Records: &off}},
		}
	}

	for _, tc := range []struct {
		name   string
		d      config.Deploy
		top    string
		topOff bool
		want   string
	}{
		{name: "the one namespace its manifests name", d: config.Deploy{Target: "dev", Manifests: "k8s/web"}, want: "web"},
		{name: "a single file", d: config.Deploy{Target: "dev", Manifests: "k8s/single.yaml"}, want: "solo"},
		{name: "the deploy's own setting beats the manifests", d: config.Deploy{Target: "dev", Manifests: "k8s/web", RecordNamespace: "pinned"}, want: "pinned"},
		{name: "the manifests beat the target", d: config.Deploy{Target: "ops", Manifests: "k8s/web"}, want: "web"},
		{name: "two namespaces, nothing set", d: config.Deploy{Target: "dev", Manifests: "k8s/two"}, want: "unplaced"},
		{name: "two namespaces fall to the target", d: config.Deploy{Target: "ops", Manifests: "k8s/two"}, top: "top-records", want: "ops-records"},
		{name: "two namespaces fall to the top level", d: config.Deploy{Target: "dev", Manifests: "k8s/two"}, top: "top-records", want: "top-records"},
		{name: "no namespace anywhere lands where the context points", d: config.Deploy{Target: "dev", Manifests: "k8s/bare"}, want: "unplaced"},
		{name: "namespace: is where a bare object lands", d: config.Deploy{Target: "dev", Manifests: "k8s/bare", Namespace: "apps"}, want: "apps"},
		{name: "one object named, one bare", d: config.Deploy{Target: "dev", Manifests: "k8s/mixed"}, want: "unplaced"},
		{name: "bare object joins the named one", d: config.Deploy{Target: "dev", Manifests: "k8s/mixed", Namespace: "web"}, want: "web"},
		{name: "a List isn't read into", d: config.Deploy{Target: "dev", Manifests: "k8s/list.yaml"}, want: "unplaced"},
		{name: "only cluster-scoped objects", d: config.Deploy{Target: "dev", Manifests: "k8s/cluster"}, top: "top-records", want: "top-records"},
		{name: "an unknown cluster-scoped kind reads as bare", d: config.Deploy{Target: "dev", Manifests: "k8s/custom"}, want: "unplaced"},
		{name: "helm records on its release", d: config.Deploy{Target: "dev", Chart: "charts/app"}, top: "top-records", want: "release"},
		{name: "off for the deploy", d: config.Deploy{Target: "dev", Manifests: "k8s/web", Records: &off}, want: "off"},
		{name: "off for the target", d: config.Deploy{Target: "quiet", Manifests: "k8s/web"}, want: "off"},
		{name: "off for the project", d: config.Deploy{Target: "dev", Chart: "charts/app"}, topOff: true, want: "off"},
		{name: "the deploy turns its target's off back on", d: config.Deploy{Target: "quiet", Manifests: "k8s/web", Records: &on}, want: "web"},
		{name: "the deploy turns the project's off back on", d: config.Deploy{Target: "ops", Manifests: "k8s/two", Records: &on}, topOff: true, want: "ops-records"},
	} {
		cfg := base()
		cfg.RecordNamespace = tc.top
		if tc.topOff {
			cfg.Records = &off
		}
		cfg.Deploys = map[string]config.Deploy{"app": tc.d}
		got, err := PlaceRecord(cfg, "app")
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got.String() != tc.want {
			t.Errorf("%s: placed %q, want %q", tc.name, got, tc.want)
		}
		if got.Unplaced() != (tc.want == "unplaced") {
			t.Errorf("%s: Unplaced() = %v", tc.name, got.Unplaced())
		}
	}

	cfg := base()
	cfg.Deploys = map[string]config.Deploy{"gone": {Target: "dev", Manifests: "k8s/missing"}}
	if _, err := PlaceRecord(cfg, "gone"); err == nil {
		t.Error("missing manifests placed a record without error")
	}
}
