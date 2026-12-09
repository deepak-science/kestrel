package deploy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/testutil"
)

const ignoreChart = `apiVersion: v1
kind: Secret
metadata:
  name: grafana
data:
  admin-password: bmV3
  admin-user: YWRtaW4=
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: grafana
spec:
  template:
    metadata:
      annotations:
        checksum/secret: bbb
---
apiVersion: v1
kind: Secret
metadata:
  name: grafana-tls
data:
  tls.crt: bmV3
`

const ignoreLive = `{"kind":"List","items":[
  {"apiVersion":"v1","kind":"Secret","metadata":{"name":"grafana","namespace":"mon"},"data":{"admin-password":"b2xk","admin-user":"YWRtaW4="}},
  {"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"grafana","namespace":"mon"},"spec":{"template":{"metadata":{"annotations":{"checksum/secret":"aaa"}}}}}
]}`

func mustRules(t *testing.T, entries ...config.DriftIgnore) []ignoreRule {
	t.Helper()
	rules, err := parseIgnores(entries, "mon")
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func TestApplyIgnores(t *testing.T) {
	rules := mustRules(t,
		config.DriftIgnore{Deploy: "grafana", Kind: "Secret", Name: "grafana", Fields: []string{"data.admin-password"}, Reason: "r"},
		config.DriftIgnore{Deploy: "grafana", Kind: "deployment", Fields: []string{`spec.template.metadata.annotations["checksum/secret"]`}, Reason: "r"},
		config.DriftIgnore{Deploy: "grafana", Kind: "Secret", Name: "*-tls", Reason: "r"},
		config.DriftIgnore{Deploy: "grafana", Kind: "ConfigMap", Reason: "r"},
	)
	var asked []string
	live := func(src manifestSource) ([]map[string]any, error) {
		asked = append(asked, src.namespace+": "+string(src.stdin))
		return parseLiveList([]byte(ignoreLive))
	}
	res, err := applyIgnores(splitManifest(ignoreChart), rules, "mon", live)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.docs) != 2 {
		t.Fatalf("docs = %d, want the tls Secret dropped", len(res.docs))
	}
	if len(asked) != 1 || strings.Contains(asked[0], "grafana-tls") {
		t.Errorf("live reads = %q, want one, without the dropped object", asked)
	}
	if !strings.Contains(res.docs[0].raw, "admin-password: b2xk") || !strings.Contains(res.docs[0].raw, "admin-user: YWRtaW4=") {
		t.Errorf("secret not patched to live:\n%s", res.docs[0].raw)
	}
	if !strings.Contains(res.docs[1].raw, "checksum/secret: aaa") {
		t.Errorf("annotation not patched to live:\n%s", res.docs[1].raw)
	}
	want := []string{
		"Secret/grafana: data.admin-password",
		`Deployment/grafana: spec.template.metadata.annotations["checksum/secret"]`,
		"Secret/grafana-tls",
	}
	if !slices.Equal(res.applied, want) {
		t.Errorf("applied = %q, want %q", res.applied, want)
	}
	if !slices.Equal(res.unmatched, []string{"grafana: ConfigMap/*"}) {
		t.Errorf("unmatched = %q", res.unmatched)
	}
}

func TestApplyIgnores_NotLive(t *testing.T) {
	rules := mustRules(t, config.DriftIgnore{Deploy: "grafana", Kind: "Secret", Name: "grafana", Fields: []string{"data.admin-password"}, Reason: "r"})
	res, err := applyIgnores(splitManifest(ignoreChart), rules, "mon", func(manifestSource) ([]map[string]any, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.docs[0].raw, "admin-password: bmV3") {
		t.Errorf("an object missing from the cluster was changed:\n%s", res.docs[0].raw)
	}
}

func TestApplyIgnores_Namespace(t *testing.T) {
	rules := mustRules(t, config.DriftIgnore{Deploy: "grafana", Kind: "Secret", Namespace: "other", Reason: "r"})
	res, err := applyIgnores(splitManifest(ignoreChart), rules, "mon", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.docs) != 3 || len(res.applied) != 0 {
		t.Errorf("a rule for another namespace matched: %+v", res)
	}
}

func TestLiveEdits_Ignored(t *testing.T) {
	rules := mustRules(t, config.DriftIgnore{
		Deploy: "web", Kind: "Deployment", Name: "web", Reason: "r",
		Fields: []string{"spec.template.spec.nodeSelector", "spec.template.spec.containers[name=web].resources"},
	})
	got, err := liveEdits([]byte(managedJSON), nil, rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("ignored live edits still reported: %v", got)
	}
	got, _ = liveEdits([]byte(managedJSON), nil, mustRules(t, config.DriftIgnore{Deploy: "web", Kind: "Service", Fields: []string{"spec"}, Reason: "r"}))
	if len(got) != 2 {
		t.Errorf("a rule for another kind hid live edits: %v", got)
	}
}

// fakeIgnoreKubectl saves what each diff was fed and answers get from $FAKE_KUBECTL_GET.
const fakeIgnoreKubectl = `case "$1" in
diff) cat >>"$FAKE_KUBECTL_FED" ;;
get) cat >/dev/null; echo "$FAKE_KUBECTL_GET" ;;
apply) cat >/dev/null; echo '{"kind":"List","items":[]}' ;;
esac
`

func TestDrift_HelmIgnore(t *testing.T) {
	testutil.FakeBin(t, "helm", fakeHelm)
	testutil.FakeBin(t, "kubectl", fakeIgnoreKubectl)
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	render, err := json.Marshal(map[string]string{"manifest": ignoreChart})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_HELM_RENDER", write("render.json", string(render)))
	t.Setenv("FAKE_HELM_STORED", write("stored.yaml", ignoreChart))
	t.Setenv("FAKE_HELM_STATUS", `{"info":{"status":"deployed"},"chart":{"metadata":{"version":"1.0.0"}}}`)
	t.Setenv("FAKE_KUBECTL_GET", ignoreLive)
	fed := filepath.Join(dir, "fed.yaml")
	t.Setenv("FAKE_KUBECTL_FED", fed)

	d := config.Deploy{Target: "dev", Chart: "grafana/grafana", Version: "1.0.0", Namespace: "mon"}
	pol := Policy{DriftIgnore: []config.DriftIgnore{
		{Deploy: "grafana", Kind: "Secret", Name: "grafana", Fields: []string{"data.admin-password"}, Reason: "r"},
		{Deploy: "grafana", Kind: "Secret", Name: "grafana-tls", Reason: "r"},
	}}
	rep, err := Drift(&config.Config{}, "grafana", d, Resolution{}, pol)
	if err != nil || rep.Drift {
		t.Fatalf("Drift = %+v, %v", rep, err)
	}
	if len(rep.Ignored) != 2 {
		t.Errorf("Ignored = %q", rep.Ignored)
	}
	got, err := os.ReadFile(fed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "grafana-tls") || !strings.Contains(string(got), "admin-password: b2xk") || !strings.Contains(string(got), "checksum/secret: bbb") {
		t.Errorf("kubectl diff was fed:\n%s", got)
	}

	pol.DriftIgnore = []config.DriftIgnore{{Deploy: "grafana", Fields: []string{"a..b"}, Reason: "r"}}
	if _, err := Drift(&config.Config{}, "grafana", d, Resolution{}, pol); err == nil {
		t.Error("a bad field path wasn't an error")
	}
}

func TestIgnoreRuleMatches(t *testing.T) {
	cases := []struct {
		rule                  config.DriftIgnore
		kind, name, namespace string
		want                  bool
	}{
		{config.DriftIgnore{Kind: "Secret"}, "Secret", "a", "mon", true},
		{config.DriftIgnore{Kind: "secret"}, "Secret", "a", "mon", true},
		{config.DriftIgnore{Kind: "Secret"}, "ConfigMap", "a", "mon", false},
		{config.DriftIgnore{Name: "grafana-*"}, "Secret", "grafana-tls", "mon", true},
		{config.DriftIgnore{Name: "grafana-*"}, "Secret", "grafana", "mon", false},
		{config.DriftIgnore{Name: "grafana"}, "Secret", "grafana-tls", "mon", false},
		{config.DriftIgnore{Name: "db-?"}, "Secret", "db-1", "mon", true},
		{config.DriftIgnore{Kind: "Secret", Namespace: "mon"}, "Secret", "a", "mon", true},
		{config.DriftIgnore{Kind: "Secret", Namespace: "mon"}, "Secret", "a", "other", false},
		{config.DriftIgnore{Kind: "Secret", Name: "a", Namespace: "mon"}, "Secret", "b", "mon", false},
	}
	for _, c := range cases {
		r := mustRules(t, c.rule)[0]
		if got := r.matches(c.kind, c.name, c.namespace); got != c.want {
			t.Errorf("%+v matches(%s, %s, %s) = %v, want %v", c.rule, c.kind, c.name, c.namespace, got, c.want)
		}
	}
}

func TestIgnoredField(t *testing.T) {
	rules := mustRules(t,
		config.DriftIgnore{Kind: "Deployment", Name: "web", Fields: []string{"spec.replicas", `spec.template.metadata.annotations["checksum/secret"]`, "spec.template.spec.containers[name=web].image"}},
	)
	cases := []struct {
		name string
		path fieldPath
		want bool
	}{
		{"web", fieldPath{"f:spec", "f:replicas"}, true},
		{"web", fieldPath{"f:spec", "f:template", "f:metadata", "f:annotations", "f:checksum/secret"}, true},
		{"web", fieldPath{"f:spec", "f:template", "f:metadata", "f:annotations", "f:other"}, false},
		{"web", fieldPath{"f:spec", "f:template", "f:spec", "f:containers", `k:{"name":"web"}`, "f:image"}, true},
		{"web", fieldPath{"f:spec", "f:template", "f:spec", "f:containers", `k:{"name":"sidecar"}`, "f:image"}, false},
		{"api", fieldPath{"f:spec", "f:replicas"}, false},
		{"web", fieldPath{"f:spec"}, false},
	}
	clusterScoped := mustRules(t, config.DriftIgnore{Kind: "ClusterRole", Namespace: "mon", Fields: []string{"rules"}})
	if !ignoredField(clusterScoped, "ClusterRole", "web", "", fieldPath{"f:rules"}) {
		t.Error("a cluster-scoped object should match a rule for the release namespace, as it does on the render side")
	}
	for _, c := range cases {
		if got := ignoredField(rules, "Deployment", c.name, "ns", c.path); got != c.want {
			t.Errorf("ignoredField(%s, %s) = %v, want %v", c.name, c.path, got, c.want)
		}
	}
}
