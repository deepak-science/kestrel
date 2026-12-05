package deploy

import (
	"bytes"
	"encoding/json"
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

// The record's namespace goes only when the record has nothing left to list, wherever what it lists is.
func TestRemove_RecordNamespaceStaysWhileTheRecordIsNeeded(t *testing.T) {
	namespace := ref("v1", "Namespace", "", "docs")
	volume := ref("v1", "PersistentVolume", "", "docs-data")
	cfg, _, f, cluster := removeFixture(t, namespace, volume)
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(rm.Items); got != "PersistentVolume/docs-data=protected Namespace/docs=protected" || !strings.Contains(rm.Items[1].Why, "it holds the record, which still lists persistentvolume/docs-data") {
		t.Errorf("plan = %q, why %q", got, rm.Items[1].Why)
	}
	if err := rm.Run(&bytes.Buffer{}); err == nil || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
}

// The record's namespace is deleted last, so a delete that fails anywhere before it keeps it, and the record.
func TestRemove_RecordNamespaceWaitsOnEveryOtherDelete(t *testing.T) {
	namespace := ref("v1", "Namespace", "", "docs")
	volume := ref("v1", "PersistentVolume", "", "docs-data")
	cfg, _, f, cluster := removeFixture(t, namespace, volume)
	// PersistentVolumes aren't a kind this cluster lists, so that delete fails.
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace", "PersistentVolume"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(rm.Items); got != "PersistentVolume/docs-data=pruned Namespace/docs=pruned" {
		t.Fatalf("plan = %q", got)
	}
	if err := rm.Run(&bytes.Buffer{}); err == nil || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
	if got := refNames(f.inventory("docs", "docs")); got != "Namespace/docs PersistentVolume/docs-data" {
		t.Errorf("the record lists %q", got)
	}
}

// A kept object in a namespace that is held stays listed, so a second run can't delete the namespace over it.
func TestRemove_KeptChildStillBlocksOnARetry(t *testing.T) {
	namespace := ref("v1", "Namespace", "", "docs")
	claim := ref("v1", "PersistentVolumeClaim", "docs", "data")
	cfg, c, f, cluster := removeFixture(t, namespace, claim)
	f.live["PersistentVolumeClaim/docs/data"] = liveJSON(claim.UID, keepAnnotation, "keep")
	for attempt := 1; attempt <= 2; attempt++ {
		rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace", "PersistentVolumeClaim"}, cluster)
		if err != nil {
			t.Fatal(err)
		}
		if err := rm.Run(&bytes.Buffer{}); err == nil || len(f.deleted) != 0 {
			t.Fatalf("attempt %d: err = %v, deleted = %v", attempt, err, f.deleted)
		}
		if got := refNames(f.inventory("docs", "docs")); got != "Namespace/docs PersistentVolumeClaim/data" {
			t.Fatalf("attempt %d: the record lists %q", attempt, got)
		}
		// The next attempt reads the record as the first one left it.
		cm := *f.maps["docs/kest-record-docs"]
		cm.Metadata.Name, cm.Metadata.Namespace = "kest-record-docs", "docs"
		rec := f.record("docs", "docs")
		rec.Target = "dev"
		body, _ := json.Marshal(rec)
		cm.Data = map[string]string{recordKey: string(body), inventoryKey: cm.Data[inventoryKey]}
		c.records["docs"] = []recordConfigMap{cm}
	}
}

// A deploy that rewrites the record while objects are being deleted keeps the record, and so the namespace it is in.
func TestRemove_RecordNamespaceKeptWhenTheRecordChanges(t *testing.T) {
	namespace, svc := ref("v1", "Namespace", "", "docs"), ref("v1", "Service", "docs", "docs")
	cfg, _, f, cluster := removeFixture(t, namespace, svc)
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	f.beforeDelete = func() {
		f.beforeDelete = nil
		f.put("docs", Record{Project: cfg.Project, Deploy: "docs", Result: ResultOK})
	}
	var out bytes.Buffer
	if err := rm.Run(&out); err == nil {
		t.Error("no error")
	}
	if got := strings.Join(f.deleted, " "); got != "Service/docs/docs" {
		t.Errorf("deleted = %q, want the service and not the namespace", got)
	}
	if !strings.Contains(out.String(), "namespace/docs not pruned: not deleted, since the record in it changed while this ran") {
		t.Errorf("output:\n%s", out.String())
	}
	// The newer record is the other deploy's, and isn't written over with what this removal still holds.
	if rec, objects := f.record("docs", "docs"), f.maps["docs/kest-record-docs"].Data[inventoryKey]; rec.Result != ResultOK || objects != "" {
		t.Errorf("the newer record was overwritten: %+v, inventory %q", rec, objects)
	}
}

// A namespace can hold the record of a deploy that is still in config, whose own objects are elsewhere.
func TestRemove_NamespaceHoldingACurrentDeploysRecordIsLeft(t *testing.T) {
	namespace := ref("v1", "Namespace", "", "docs")
	cfg, _, f, cluster := removeFixture(t, namespace)
	cfg.Deploys["web"] = withRecordNamespace(cfg.Deploys["web"], "docs")
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(rm.Items); got != "Namespace/docs=protected" || !strings.Contains(rm.Items[0].Why, `it holds the record of deploy "web"`) {
		t.Errorf("plan = %q, why %q", got, rm.Items[0].Why)
	}
	if err := rm.Run(&bytes.Buffer{}); err == nil || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
}

// Two removed deploys kept their records in one namespace: removing the first must not take the second's record.
func TestRemove_NamespaceHoldingAnotherOrphansRecordIsLeft(t *testing.T) {
	namespace := ref("v1", "Namespace", "", "docs")
	cfg, c, f, cluster := removeFixture(t, namespace)
	c.put("docs", Record{Project: cfg.Project, Deploy: "wiki", Target: "dev", Result: ResultOK}, ref("v1", "Service", "wiki", "wiki"))
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(rm.Items); got != "Namespace/docs=protected" || !strings.Contains(rm.Items[0].Why, `it holds the record of deploy "wiki"`) {
		t.Errorf("plan = %q, why %q", got, rm.Items[0].Why)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted = %v", f.deleted)
	}
}

// An object elsewhere that was replaced after the plan stays listed, so the record, and its namespace, stay.
func TestRemove_RecordNamespaceKeptWhenAnObjectElsewhereWasReplaced(t *testing.T) {
	namespace, svc := ref("v1", "Namespace", "", "docs"), ref("v1", "Service", "web", "docs")
	cfg, _, f, cluster := removeFixture(t, namespace, svc)
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	f.beforeDelete = func() {
		f.beforeDelete = nil
		f.live["Service/web/docs"] = liveJSON("someone-elses")
	}
	if err := rm.Run(&bytes.Buffer{}); err == nil || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
	if got := refNames(f.inventory("docs", "docs")); got != "Namespace/docs Service/docs" {
		t.Errorf("the record lists %q", got)
	}
}

// A namespace a current helm deploy releases into holds that chart's workloads and release history.
func TestRemove_NamespaceACurrentHelmDeployUsesIsLeft(t *testing.T) {
	namespace := ref("v1", "Namespace", "", "monitoring")
	cfg, _, f, cluster := removeFixture(t, namespace)
	rm, err := planRemove(cfg, "docs", "dev", []string{"Namespace"}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(rm.Items); got != "Namespace/monitoring=protected" || !strings.Contains(rm.Items[0].Why, `helm deploy "grafana" releases into it`) || len(f.deleted) != 0 {
		t.Errorf("plan = %q, why %q, deleted %v", got, rm.Items[0].Why, f.deleted)
	}
}

// A helm deploy renamed in config still uses the release it always did: there is nothing of the old name to remove.
func TestRemove_ReleaseOfARenamedHelmDeployIsNotAnOrphan(t *testing.T) {
	cfg, c, _, cluster := removeFixture(t)
	c.releases["monitoring"] = []map[string]string{{
		"owner": "helm", "name": "graf", "version": "7", "status": "deployed",
		"kest/project": shortHash(cfg.Project, 16), "kest/deploy": "dashboards", "kest/deploy-id": shortHash("dashboards", 16),
	}}
	if _, err := planRemove(cfg, "dashboards", "dev", nil, cluster); err == nil || !strings.Contains(err.Error(), "nothing of a deploy named dashboards was found") {
		t.Errorf("err = %v", err)
	}
}

func TestRemove_RecordMidDeployIsRefused(t *testing.T) {
	svc := ref("v1", "Service", "docs", "docs")
	cfg, c, _, cluster := removeFixture(t)
	c.put("busy", Record{Project: cfg.Project, Deploy: "busy", Target: "dev", Result: ResultAttempting}, svc)
	if _, err := planRemove(cfg, "busy", "dev", nil, cluster); err == nil || !strings.Contains(err.Error(), "the record of busy says a deploy of it is under way") {
		t.Errorf("err = %v", err)
	}
}

func TestRemove_HelmReleaseChangedSinceThePlan(t *testing.T) {
	cfg, c, _, cluster := removeFixture(t)
	labels := map[string]string{
		"owner": "helm", "name": "loki", "version": "3", "status": "deployed",
		"kest/project": shortHash(cfg.Project, 16), "kest/deploy": "loki", "kest/deploy-id": shortHash("loki", 16),
	}
	c.releases["monitoring"] = []map[string]string{labels}
	rm, err := planRemove(cfg, "loki", "dev", nil, cluster)
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	rm.helm = func(...string) error {
		ran = true
		return nil
	}
	// Upgraded while the prompt was open.
	labels["version"] = "4"
	if err := rm.Run(&bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "helm release loki changed since this plan was made (revision 3 then, 4 now)") || ran {
		t.Errorf("err = %v, helm ran = %v", err, ran)
	}
	// An operation started on it, the revision unmoved.
	labels["version"], labels["status"] = "3", "pending-upgrade"
	if err := rm.Run(&bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "helm release loki is pending-upgrade") || ran {
		t.Errorf("err = %v, helm ran = %v", err, ran)
	}
	// A plan isn't made for one either.
	if _, err := planRemove(cfg, "loki", "dev", nil, cluster); err == nil || !strings.Contains(err.Error(), "helm release loki is pending-upgrade") {
		t.Errorf("plan for a pending release: %v", err)
	}
	// Uninstalled by someone else.
	c.releases["monitoring"] = nil
	if err := rm.Run(&bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "revision 3 then, none now") || ran {
		t.Errorf("err = %v, helm ran = %v", err, ran)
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
