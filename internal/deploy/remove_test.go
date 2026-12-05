package deploy

import (
	"bytes"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

// removeFixture is a target holding the record of a deploy, docs, that .kestconfig no longer has, with what it applied still live.
func removeFixture(t *testing.T, objects ...ObjectRef) (*config.Config, *orphanCluster, *fakeCluster, targetCluster) {
	t.Helper()
	cfg, c := orphanFixture(t)
	_, f := recordFixture(t)
	f.live = map[string]string{}
	c.put("docs", Record{Project: cfg.Project, Deploy: "docs", Target: "dev", Result: ResultOK, Commit: "3f2a9c1e5b7d", At: "2026-01-15T10:04:05Z", By: "kestci"}, objects...)
	for _, o := range objects {
		f.live[o.resource()+"/"+o.Namespace+"/"+o.Name] = liveJSON(o.UID)
	}
	// Lists go to the record store, everything else to the cluster of live objects.
	kubectl := func(args []string, stdin []byte) (string, string, error) {
		if args[0] == "get" && (args[1] == "configmaps" || args[1] == "secrets") {
			return c.kubectl(args, stdin)
		}
		return f.kubectl(args, stdin)
	}
	return cfg, c, f, targetCluster{kubectl: kubectl, args: []string{"--context", "eks-dev"}}
}

func TestRemove_Manifest(t *testing.T) {
	svc := ref("v1", "Service", "docs", "docs")
	settings := ref("v1", "ConfigMap", "docs", "settings")
	namespace := ref("v1", "Namespace", "", "docs")
	// A deploy still in config applies this one now.
	shared := ref("apps/v1", "Deployment", "web", "web")

	cfg, _, f, cluster := removeFixture(t, svc, settings, namespace, shared)
	rm, err := planRemove(cfg, "docs", "dev", nil, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(rm.Items); got != "Deployment/web=claimed ConfigMap/settings=pruned Service/docs=pruned Namespace/docs=protected" || !strings.HasSuffix(rm.Items[3].Why, "only with --prune-protected Namespace") {
		t.Errorf("plan = %q", got)
	}
	var out bytes.Buffer
	rm.Print(&out)
	if len(f.deleted) != 0 || strings.Contains(out.String(), "its record") || !strings.Contains(out.String(), "service/docs in docs would be pruned") {
		t.Errorf("deleted = %v, printed:\n%s", f.deleted, out.String())
	}

	// The namespace is protected, so it stays, and the record with it.
	out.Reset()
	err = rm.Run(&out)
	if err == nil || !strings.Contains(err.Error(), "1 object(s) of docs are left on target dev; its record stays and lists them") {
		t.Errorf("err = %v", err)
	}
	if got := strings.Join(f.deleted, " "); got != "ConfigMap/docs/settings Service/docs/docs" {
		t.Errorf("deleted = %q", got)
	}
	if got := refNames(f.inventory("docs", "docs")); got != "Namespace/docs" {
		t.Errorf("the record now lists %q", got)
	}
}

func TestRemove_ManifestWithProtectedKindsOptedIn(t *testing.T) {
	svc, namespace := ref("v1", "Service", "docs", "docs"), ref("v1", "Namespace", "", "docs")
	cfg, _, f, cluster := removeFixture(t, svc, namespace)
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rm.Print(&out)
	if !strings.Contains(out.String(), "its record, ConfigMap kest-record-docs in namespace docs, would be deleted") {
		t.Errorf("printed:\n%s", out.String())
	}
	if err := rm.Run(&out); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "Service/docs/docs Namespace//docs record docs/kest-record-docs" {
		t.Errorf("deleted = %q", got)
	}
	if !strings.Contains(out.String(), "record of docs deleted") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRemove_Refusals(t *testing.T) {
	svc := ref("v1", "Service", "docs", "docs")
	cfg, c, _, cluster := removeFixture(t, svc)
	c.put("bare", Record{Project: cfg.Project, Deploy: "bare", Target: "dev", Result: ResultOK})
	c.put("one", Record{Project: cfg.Project, Deploy: "twice", Target: "dev", Result: ResultOK}, svc)
	c.put("two", Record{Project: cfg.Project, Deploy: "twice", Target: "dev", Result: ResultOK}, svc)
	for _, tc := range []struct {
		name      string
		protected []string
		want      string
	}{
		{"web", nil, "web is still a deploy on target dev in .kestconfig"},
		{"never", nil, "nothing of a deploy named never was found on target dev"},
		{"bare", nil, "bare kept no inventory, so kest can't tell which objects were its own; delete them by hand, then its record: kubectl delete configmap kest-record-bare --namespace bare --context eks-dev"},
		{"twice", nil, "twice left more than one record on target dev, in namespaces one, two"},
		{"docs", []string{"Deployment"}, `"Deployment" is not a protected kind`},
	} {
		if _, err := planRemove(cfg, tc.name, "dev", tc.protected, cluster); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}

	// A sweep that couldn't see every namespace says so when it finds nothing.
	c.fail = map[string]string{"--all-namespaces": "Error from server (Forbidden): forbidden"}
	if _, err := planRemove(cfg, "docs", "dev", nil, cluster); err == nil || !strings.Contains(err.Error(), "only in the namespaces current deploys record in") {
		t.Errorf("partial sweep: %v", err)
	}
}

// A plan can sit at the prompt while the app is deployed again from another checkout.
func TestRemove_StalePlanDeletesNothing(t *testing.T) {
	svc := ref("v1", "Service", "docs", "docs")
	cfg, _, f, cluster := removeFixture(t, svc)
	rm, err := planRemove(cfg, "docs", "dev", nil, cluster)
	if err != nil {
		t.Fatal(err)
	}
	// The record the plan read is not the one on the cluster any more.
	rm.Orphan.resourceVersion = "41"
	var out bytes.Buffer
	if err := rm.Run(&out); err == nil || !strings.Contains(err.Error(), "nothing removed: the record of docs changed since this plan was made") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted = %v", f.deleted)
	}
}

// A record a deploy wrote while the objects were being deleted is that deploy's, and stays.
func TestRemove_RecordRewrittenMeanwhileIsKept(t *testing.T) {
	svc := ref("v1", "Service", "docs", "docs")
	cfg, _, f, cluster := removeFixture(t, svc)
	rm, err := planRemove(cfg, "docs", "dev", nil, cluster)
	if err != nil {
		t.Fatal(err)
	}
	f.beforeDelete = func() { f.put("docs", Record{Project: cfg.Project, Deploy: "docs", Result: ResultOK}) }
	var out bytes.Buffer
	if err := rm.Run(&out); err == nil || !strings.Contains(err.Error(), "its record wasn't deleted") {
		t.Errorf("err = %v", err)
	}
	if f.maps["docs/kest-record-docs"] == nil {
		t.Error("the newer record was deleted")
	}
}

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"kubectl", "delete", "configmap", "kest-record-web", "--kubeconfig", "/home/me/my clusters/it's.yaml", "--context", "eks-dev"})
	if want := `kubectl delete configmap kest-record-web --kubeconfig '/home/me/my clusters/it'\''s.yaml' --context eks-dev`; got != want {
		t.Errorf("shellJoin = %s\nwant        %s", got, want)
	}
}

func TestRemove_HelmRelease(t *testing.T) {
	cfg, c, f, cluster := removeFixture(t)
	c.releases["monitoring"] = []map[string]string{{
		"owner": "helm", "name": "loki", "version": "3", "status": "deployed",
		"kest/project": shortHash(cfg.Project, 16), "kest/deploy": "loki", "kest/deploy-id": shortHash("loki", 16),
	}}
	rm, err := planRemove(cfg, "loki", "dev", nil, cluster)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rm.Print(&out)
	if out.String() != "helm release loki in namespace monitoring would be uninstalled\n" || len(rm.Items) != 0 {
		t.Errorf("printed %q, items %v", out.String(), rm.Items)
	}
	var ran []string
	rm.helm = func(args ...string) error {
		ran = args
		return nil
	}
	if err := rm.Run(&out); err != nil || strings.Join(ran, " ") != "uninstall loki --namespace monitoring" {
		t.Errorf("err = %v, helm %v", err, ran)
	}
	if len(f.deleted) != 0 {
		t.Errorf("kubectl deleted %v for a helm release", f.deleted)
	}
}
