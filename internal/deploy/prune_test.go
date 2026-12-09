package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func ref(apiVersion, kind, namespace, name string) ObjectRef {
	return ObjectRef{APIVersion: apiVersion, Kind: kind, Namespace: namespace, Name: name, UID: "uid-" + kind + "-" + name}
}

// liveJSON is an object as the cluster returns it.
func liveJSON(uid string, annotations ...string) string {
	var pairs []string
	for i := 0; i+1 < len(annotations); i += 2 {
		pairs = append(pairs, fmt.Sprintf("%q:%q", annotations[i], annotations[i+1]))
	}
	return fmt.Sprintf(`{"metadata":{"uid":%q,"annotations":{%s}}}`, uid, strings.Join(pairs, ","))
}

func actions(items []PruneItem) string {
	var out []string
	for _, i := range items {
		out = append(out, i.Object.Kind+"/"+i.Object.Name+"="+i.Action)
	}
	return strings.Join(out, " ")
}

// refSet is refNames in an order that doesn't depend on how the list was put together.
func refSet(objects []ObjectRef) string {
	names := strings.Fields(refNames(objects))
	sort.Strings(names)
	return strings.Join(names, " ")
}

func TestMissingFromAndClaims(t *testing.T) {
	a, b := ref("v1", "ConfigMap", "web", "a"), ref("v1", "ConfigMap", "web", "b")
	// The same object at another version of its API isn't missing.
	beta := ref("apps/v1beta2", "Deployment", "web", "web")
	if got := missingFrom([]ObjectRef{a, b, beta}, []ObjectRef{a, webDeployment}); len(got) != 1 || got[0] != b {
		t.Errorf("missing = %+v", got)
	}

	claims := []claim{
		{kind: "ConfigMap", namespace: "web", name: "a", deploy: "web"},
		// A namespace the files don't settle.
		{kind: "ConfigMap", name: "loose", deploy: "other"},
		{kind: "ClusterIssuer", namespace: "cert", name: "ca", deploy: "certs"},
	}
	for _, tc := range []struct {
		o    ObjectRef
		want string
	}{
		{a, "web"},
		{ref("v1", "ConfigMap", "elsewhere", "a"), ""},
		{ref("v1", "ConfigMap", "anywhere", "loose"), "other"},
		// Cluster-scoped on the cluster, whatever namespace the file gave it.
		{ref("cert-manager.io/v1", "ClusterIssuer", "", "ca"), "certs"},
		{ref("v1", "Secret", "web", "a"), ""},
	} {
		if got := claimedBy(tc.o, claims); got != tc.want {
			t.Errorf("claimedBy(%s) = %q, want %q", tc.o.ref(), got, tc.want)
		}
	}
}

func TestObjectRefNames(t *testing.T) {
	for _, tc := range []struct {
		o             ObjectRef
		ref, resource string
	}{
		{webDeployment, "deployment.apps/web in web", "Deployment.apps"},
		{webNamespace, "namespace/web", "Namespace"},
		{ref("example.com/v1", "Widget", "web", "w"), "widget.example.com/w in web", "Widget.example.com"},
	} {
		if tc.o.ref() != tc.ref || tc.o.resource() != tc.resource {
			t.Errorf("%+v: ref %q, resource %q", tc.o, tc.o.ref(), tc.o.resource())
		}
	}
}

func TestShellJoin(t *testing.T) {
	if got := shellJoin([]string{"delete", "Service", "it's", "--kubeconfig", "my dir/config"}); got != `delete Service 'it'\''s' --kubeconfig 'my dir/config'` {
		t.Errorf("shellJoin = %s", got)
	}
}

// pruneFixture is a deploy of web with prune on that applied these objects last time.
func pruneFixture(t *testing.T, prior ...ObjectRef) (*config.Config, *fakeCluster) {
	t.Helper()
	cfg, f := recordFixture(t)
	d := cfg.Deploys["web"]
	d.Prune = true
	cfg.Deploys["web"] = d
	f.live = map[string]string{}
	r, err := startManifest(cfg, f, "web", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Finish(true, prior); err != nil {
		t.Fatal(err)
	}
	for _, o := range prior {
		f.live[o.resource()+"/"+o.Namespace+"/"+o.Name] = liveJSON(o.UID)
	}
	return cfg, f
}

func TestPrune(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	svc := ref("v1", "Service", "web", "web")
	kept := ref("v1", "ConfigMap", "web", "kept")
	helmKept := ref("v1", "ConfigMap", "web", "helm-kept")
	oldNS := ref("v1", "Namespace", "", "old")
	crd := ref("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "gadgets.example.com")
	data := ref("v1", "PersistentVolumeClaim", "web", "data")
	claimed := ref("v1", "ConfigMap", "one", "a")
	gone := ref("v1", "ConfigMap", "web", "gone")
	widget := ref("example.com/v1", "Widget", "web", "w")
	dying := ref("v1", "ConfigMap", "web", "dying")
	// The Deployment as it was listed under an API group the cluster no longer prefers: the files still hold it, so it is left alone and forgotten.
	oldGroup := ObjectRef{APIVersion: "extensions/v1beta1", Kind: "Deployment", Namespace: "web", Name: "web", UID: dep.UID}

	cfg, f := pruneFixture(t, dep, svc, kept, helmKept, oldNS, crd, data, claimed, gone, widget, dying, oldGroup)
	f.live["ConfigMap/web/kept"] = liveJSON(kept.UID, keepAnnotation, "keep")
	f.live["ConfigMap/web/helm-kept"] = liveJSON(helmKept.UID, helmKeepAnnotation, "keep")
	// A kind that is never deleted needs no proof of whose it is, so another's namespace of the same name holds nothing back.
	f.live["Namespace//old"] = liveJSON("someone-elses")
	f.live["ConfigMap/web/dying"] = `{"metadata":{"uid":"uid-ConfigMap-dying","deletionTimestamp":"2026-01-15T10:04:05Z"}}`
	delete(f.live, "ConfigMap/web/gone")

	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "Service/web/web" {
		t.Errorf("deleted %q, want only the service", got)
	}
	// What is held is looked at again next time; the rest, the kept objects included, is forgotten.
	if got := refSet(keep); got != "CustomResourceDefinition/gadgets.example.com Deployment/web Namespace/old PersistentVolumeClaim/data" {
		t.Errorf("inventory to keep = %q", got)
	}
	for _, want := range []string{
		"service/web in web pruned\n",
		"configmap/kept in web kept, and no longer tracked: kest/resource-policy: keep\n",
		"configmap/helm-kept in web kept, and no longer tracked: helm.sh/resource-policy: keep\n",
		"namespace/old left: a Namespace is never pruned, since deleting one deletes everything in it, whoever put it there\n" +
			"    once nothing else needs it: kubectl delete Namespace old --context eks-dev\n" +
			"    to keep it: kubectl annotate Namespace old kest/resource-policy=keep --context eks-dev\n",
		"customresourcedefinition.apiextensions.k8s.io/gadgets.example.com left: a CustomResourceDefinition is never pruned, since deleting one deletes every object of its kind, whoever applied it\n",
		"persistentvolumeclaim/data in web left: a PersistentVolumeClaim is pruned only with prune_protected: [PersistentVolumeClaim] on the deploy\n" +
			"    to keep it: kubectl annotate PersistentVolumeClaim data --namespace web kest/resource-policy=keep --context eks-dev\n",
		`configmap/a in one left: deploy "two" applies it` + "\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, silent := range []string{"gone", "widget", "dying", "deployment", "warning"} {
		if strings.Contains(out.String(), silent) {
			t.Errorf("output mentions %s:\n%s", silent, out.String())
		}
	}
}

func TestPrune_ProtectedKindOptedIn(t *testing.T) {
	dep, volume, claim := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "PersistentVolume", "", "disk"), ref("v1", "PersistentVolumeClaim", "web", "data")
	cfg, f := pruneFixture(t, dep, volume, claim)
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"PersistentVolumeClaim"}
	cfg.Deploys["web"] = d
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	keep, err := r.Prune(cfg, d, []ObjectRef{dep})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "PersistentVolumeClaim/web/data" {
		t.Errorf("deleted %q, want the claim and not the volume", got)
	}
	if got := refSet(keep); got != "Deployment/web PersistentVolume/disk" {
		t.Errorf("inventory to keep = %q", got)
	}
}

// Anything that leaves it unclear whether an object is the deploy's to delete holds the whole run back: nothing is deleted, the deploy doesn't fail, and the output says how to settle it.
func TestPrune_AnUnsureObjectHoldsTheRun(t *testing.T) {
	dep, svc, odd := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "Secret", "web", "odd")
	for _, tc := range []struct {
		name  string
		setup func(f *fakeCluster)
		odd   ObjectRef
		why   string
	}{
		{"made again by something else", func(f *fakeCluster) { f.live["Secret/web/odd"] = liveJSON("someone-elses") }, odd, "secret/odd in web left: it isn't the object this deploy applied"},
		{"listed with no UID", func(*fakeCluster) {}, ObjectRef{APIVersion: "v1", Kind: "Secret", Namespace: "web", Name: "odd"}, "secret/odd in web left: it is listed without the UID of the object this deploy applied"},
		{"unreadable", func(f *fakeCluster) { f.deny = "get Secret odd" }, odd, "secret/odd in web left: it couldn't be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, f := pruneFixture(t, dep, svc, tc.odd)
			var out bytes.Buffer
			r, _ := startManifest(cfg, f, "web", &out)
			tc.setup(f)
			keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
			if err != nil || len(f.deleted) != 0 || refSet(keep) != "Deployment/web Secret/odd Service/web" {
				t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refSet(keep))
			}
			for _, want := range []string{
				tc.why,
				"    to delete it: kubectl delete Secret odd --namespace web --context eks-dev\n    to keep it: kubectl annotate Secret odd --namespace web kest/resource-policy=keep --context eks-dev\n",
				"service/web in web would be pruned\n",
				"warning: web: nothing pruned: secret/odd in web ",
			} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output lacks %q:\n%s", want, out.String())
				}
			}
		})
	}

	// Annotated to be kept, it is handed over, and the next deploy prunes the rest.
	cfg, f := pruneFixture(t, dep, svc, odd)
	f.live["Secret/web/odd"] = liveJSON("someone-elses", keepAnnotation, "keep")
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	if keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}); err != nil || strings.Join(f.deleted, " ") != "Service/web/web" || refSet(keep) != "Deployment/web" {
		t.Errorf("handed over: err = %v, deleted = %v, keep = %q", err, f.deleted, refSet(keep))
	}
}

// With nothing to delete there is nothing to hold back, and nothing to warn about.
func TestPrune_AnUnsureObjectAloneOnlyReports(t *testing.T) {
	dep, odd := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Secret", "web", "odd")
	cfg, f := pruneFixture(t, dep, odd)
	f.live["Secret/web/odd"] = liveJSON("someone-elses")
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
	if err != nil || refSet(keep) != "Deployment/web Secret/odd" || strings.Contains(out.String(), "warning") || !strings.Contains(out.String(), "to keep it: kubectl annotate Secret odd") {
		t.Errorf("err = %v, keep = %q\n%s", err, refSet(keep), out.String())
	}
}

// A placement move can leave more than one list. If one can't be read, none is pruned by, written over or cleared.
func TestPrune_UnreadableListAmongSeveralStopsEverything(t *testing.T) {
	cfg, f := recordFixture(t)
	f.live = map[string]string{}
	d := cfg.Deploys["two"]
	d.Prune, d.RecordNamespace = true, "records"
	cfg.Deploys["two"] = d
	good, _ := encodeInventory([]ObjectRef{ref("v1", "ConfigMap", "one", "old")})
	f.put("one", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["one/kest-record-two"].Data[inventoryKey] = good
	f.put("two", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["two/kest-record-two"].Data[inventoryKey] = "not json"

	r, err := startManifest(cfg, f, "two", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	applied := []ObjectRef{ref("v1", "ConfigMap", "one", "a")}
	if err := r.Close(cfg, d, &ExecResult{Applied: applied}, nil); err == nil || !strings.Contains(err.Error(), "its inventory can't be read") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 || f.maps["one/kest-record-two"].Data[inventoryKey] != good || f.maps["two/kest-record-two"].Data[inventoryKey] != "not json" {
		t.Errorf("deleted = %v, lists left: %q and %q", f.deleted, f.maps["one/kest-record-two"].Data[inventoryKey], f.maps["two/kest-record-two"].Data[inventoryKey])
	}
	if got := f.maps["records/kest-record-two"].Data[inventoryKey]; got != "not json" {
		t.Errorf("the new placement holds %q", got)
	}
}

// A List inside a List still claims its objects.
func TestParseManifestObjects_NestedLists(t *testing.T) {
	const nested = "kind: List\nitems:\n- kind: List\n  items:\n  - kind: ConfigMapList\n    items:\n    - metadata: {name: deep, namespace: web}\n- kind: Service\n  metadata: {name: web}\n"
	objects, err := parseManifestObjects("nested.yaml", []byte(nested))
	if err != nil || len(objects) != 2 || objects[0].kind != "ConfigMap" || objects[0].name != "deep" || !objects[0].inList || objects[1].kind != "Service" {
		t.Errorf("objects = %+v, err = %v", objects, err)
	}
}

// A run that another deploy overtook writes nothing over that deploy's record, even when it started with none at the new placement.
func TestClose_OvertakenRunLeavesTheNewerRecord(t *testing.T) {
	cfg, f := recordFixture(t)
	f.live = map[string]string{}
	d := cfg.Deploys["two"]
	d.Prune, d.RecordNamespace = true, "records"
	cfg.Deploys["two"] = d
	old, kept := ref("v1", "ConfigMap", "one", "old"), ref("v1", "ConfigMap", "one", "a")
	stored, _ := encodeInventory([]ObjectRef{old, kept})
	f.put("one", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["one/kest-record-two"].Data[inventoryKey] = stored
	f.live["ConfigMap/one/old"] = liveJSON(old.UID)

	slow, _ := startManifest(cfg, f, "two", &bytes.Buffer{})
	fast, _ := startManifest(cfg, f, "two", &bytes.Buffer{})
	fast.rec.Fingerprint = "v1-newer"
	if err := fast.Finish(true, []ObjectRef{old, kept}); err != nil {
		t.Fatal(err)
	}
	if err := slow.Close(cfg, d, &ExecResult{Applied: []ObjectRef{kept}}, nil); err == nil || !strings.Contains(err.Error(), "a record appeared in namespace records") {
		t.Errorf("err = %v", err)
	}
	if rec := f.record("records", "two"); rec.Result != ResultOK || rec.Fingerprint != "v1-newer" || refNames(f.inventory("records", "two")) != "ConfigMap/a ConfigMap/old" || len(f.deleted) != 0 {
		t.Errorf("the newer record: %+v, inventory %q, deleted %v", rec, refNames(f.inventory("records", "two")), f.deleted)
	}
}

// A preview of a deploy that dropped nothing reads no objects, and one with no inventory reads no other deploy's files.
func TestPrunePlan_AsksNoMoreThanItNeeds(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	cfg, f := pruneFixture(t, dep)
	r := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "web", Project: cfg.Project}}
	calls := len(f.calls)
	if plan, err := prunePlan(cfg, "web", cfg.Deploys["web"], r); err != nil || len(plan.Items) != 0 {
		t.Fatalf("plan = %+v, err = %v", plan, err)
	}
	for _, call := range f.calls[calls:] {
		if !strings.HasPrefix(call, "get configmap kest-record-web") {
			t.Errorf("a preview with nothing dropped ran: kubectl %s", call)
		}
	}
	// Nothing listed yet, and another deploy on the target whose files can't be read.
	f.maps["web/kest-record-web"].Data = map[string]string{recordKey: f.maps["web/kest-record-web"].Data[recordKey]}
	cfg.Deploys["broken"] = config.Deploy{Target: "dev", Manifests: "k8s/missing"}
	if plan, err := prunePlan(cfg, "web", cfg.Deploys["web"], r); err != nil || len(plan.Items) != 0 {
		t.Errorf("no inventory: plan = %+v, err = %v", plan, err)
	}
}

// A list that can't be read is left for someone to look at, not written over.
func TestClose_UnreadableInventoryIsKept(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	cfg, f := pruneFixture(t, dep)
	f.maps["web/kest-record-web"].Data[inventoryKey] = "not json"
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep}}, nil); err == nil || !strings.Contains(err.Error(), "its inventory can't be read") {
		t.Errorf("err = %v", err)
	}
	if got := f.maps["web/kest-record-web"].Data[inventoryKey]; got != "not json" {
		t.Errorf("inventory = %q", got)
	}
}

func TestPrune_DoesNothing(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	for _, tc := range []struct {
		name    string
		change  func(cfg *config.Config, r *Recorder)
		applied []ObjectRef
		note    string
	}{
		{name: "prune off", change: func(_ *config.Config, r *Recorder) { r.prune = false }, applied: []ObjectRef{dep}},
		{name: "passthrough arguments", change: func(_ *config.Config, r *Recorder) { r.rec.Flags.ExtraArgs = true }, applied: []ObjectRef{dep}, note: "nothing is pruned"},
		{name: "--only", change: func(_ *config.Config, r *Recorder) { r.rec.Flags.Only = []string{"web"} }, applied: []ObjectRef{dep}, note: "nothing is pruned, since --only applied part of it"},
		// An apply that couldn't be read back is not an apply of nothing.
		{name: "applied set unknown", change: func(*config.Config, *Recorder) {}, applied: nil},
		{name: "nothing dropped", change: func(*config.Config, *Recorder) {}, applied: []ObjectRef{svc, dep}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, f := pruneFixture(t, dep, svc)
			var out bytes.Buffer
			r, err := startManifest(cfg, f, "web", &out)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg, r)
			calls := len(f.calls)
			keep, err := r.Prune(cfg, cfg.Deploys["web"], tc.applied)
			if err != nil || len(keep) != len(tc.applied) || len(f.deleted) != 0 || len(f.calls) != calls {
				t.Errorf("keep = %v, err = %v, deleted = %v, calls = %v", keep, err, f.deleted, f.calls[calls:])
			}
			if !strings.Contains(out.String(), tc.note) {
				t.Errorf("output = %q, want %q", out.String(), tc.note)
			}
		})
	}
	var none *Recorder
	if keep, err := none.Prune(nil, config.Deploy{}, []ObjectRef{dep}); err != nil || len(keep) != 1 {
		t.Errorf("no recorder: keep = %v, err = %v", keep, err)
	}
}

// A plan over the deploy's prune_limit deletes nothing and warns; the deploy itself doesn't fail.
func TestPrune_OverTheLimitDeletesNothing(t *testing.T) {
	dep, svc, cm := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "ConfigMap", "web", "settings")
	cfg, f := pruneFixture(t, dep, svc, cm)
	limit := 1
	d := cfg.Deploys["web"]
	d.PruneLimit = &limit
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, d, []ObjectRef{dep})
	if err != nil || len(f.deleted) != 0 || refSet(keep) != "ConfigMap/settings Deployment/web Service/web" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refSet(keep))
	}
	for _, want := range []string{
		"service/web in web would be pruned\n",
		"warning: web: nothing pruned: 2 objects would be deleted, and prune_limit is 1\n    if they should all go, set prune_limit: 2 on the deploy and deploy again\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	// At the limit it goes ahead.
	limit = 2
	r, _ = startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, d, []ObjectRef{dep}); err != nil || len(f.deleted) != 2 {
		t.Errorf("at the limit: err = %v, deleted = %v", err, f.deleted)
	}
	if got := (config.Deploy{}).MaxPrune(); got != config.DefaultPruneLimit {
		t.Errorf("default limit = %d", got)
	}
}

// A delete the cluster refuses fails the deploy, and says what to do about it.
func TestPrune_ARefusedDeleteFailsTheDeploy(t *testing.T) {
	dep, svc, cm := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "ConfigMap", "web", "settings")
	cfg, f := pruneFixture(t, dep, svc, cm)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	f.deny = "services/web"
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
	if err == nil || !strings.Contains(err.Error(), "1 object(s) couldn't be pruned; what to do about each is above") {
		t.Errorf("err = %v", err)
	}
	// The other delete still went through.
	if got := strings.Join(f.deleted, " "); got != "ConfigMap/web/settings" || refSet(keep) != "Deployment/web Service/web" {
		t.Errorf("deleted = %q, keep = %q", got, refSet(keep))
	}
	want := "service/web in web not pruned: the delete was refused: Error from server (Forbidden): forbidden\n" +
		"    let the deploying identity `delete` services, or delete it by hand: kubectl delete Service web --namespace web --context eks-dev\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
}

// Another deploy whose files can't say what it applies leaves it unknown what is still claimed.
func TestPrune_UnreadableManifestsElsewhereHoldTheRun(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	cfg.Deploys["broken"] = config.Deploy{Target: "dev", Manifests: "k8s/missing"}
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
	if err != nil || len(f.deleted) != 0 || refSet(keep) != "Deployment/web Service/web" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refSet(keep))
	}
	if !strings.Contains(out.String(), "warning: web: nothing pruned: what the target's other deploys still apply couldn't be worked out: reading what deploy broken applies") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestClose(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	start := func(t *testing.T) (*config.Config, *fakeCluster, *Recorder) {
		cfg, f := pruneFixture(t, dep, svc)
		r, err := startManifest(cfg, f, "web", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		return cfg, f, r
	}
	applied := &ExecResult{Applied: []ObjectRef{dep}}

	t.Run("prunes and records", func(t *testing.T) {
		cfg, f, r := start(t)
		if err := r.Close(cfg, cfg.Deploys["web"], applied, nil); err != nil {
			t.Fatal(err)
		}
		if rec := f.record("web", "web"); len(f.deleted) != 1 || rec.Result != ResultOK || refNames(f.inventory("web", "web")) != "Deployment/web" {
			t.Errorf("deleted = %v, record = %+v, inventory = %q", f.deleted, rec, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("a failed deploy prunes nothing", func(t *testing.T) {
		cfg, f, r := start(t)
		failed := errors.New("apply failed")
		// No result: the deploy ended before the apply.
		if err := r.Close(cfg, cfg.Deploys["web"], nil, failed); !errors.Is(err, failed) {
			t.Errorf("err = %v", err)
		}
		if rec := f.record("web", "web"); len(f.deleted) != 0 || rec.Result != ResultFailed || refNames(f.inventory("web", "web")) != "Deployment/web Service/web" {
			t.Errorf("deleted = %v, record = %+v, inventory = %q", f.deleted, rec, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("an unfinished rollout prunes nothing", func(t *testing.T) {
		cfg, f, r := start(t)
		if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep}, Unready: []string{"deployment.apps/web"}}, nil); err != nil {
			t.Errorf("err = %v", err)
		}
		if len(f.deleted) != 0 || refNames(f.inventory("web", "web")) != "Deployment/web Service/web" {
			t.Errorf("deleted = %v, inventory = %q", f.deleted, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("a refused delete is a failed deploy", func(t *testing.T) {
		cfg, f, r := start(t)
		f.deny = "services/web"
		if err := r.Close(cfg, cfg.Deploys["web"], applied, nil); err == nil {
			t.Error("no error from a prune that failed")
		}
		// Recorded as failed, with the list that still names the service, so the next deploy tries again.
		if rec := f.record("web", "web"); rec.Result != ResultFailed || refNames(f.inventory("web", "web")) != "Deployment/web Service/web" {
			t.Errorf("record = %+v, inventory = %q", rec, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("a run held back is still a good deploy", func(t *testing.T) {
		cfg, f, r := start(t)
		f.live["Service/web/web"] = liveJSON("someone-elses")
		cm := ref("v1", "ConfigMap", "web", "settings")
		if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep, cm}}, nil); err != nil {
			t.Errorf("err = %v", err)
		}
		if rec := f.record("web", "web"); rec.Result != ResultOK || len(f.deleted) != 0 || refNames(f.inventory("web", "web")) != "Deployment/web ConfigMap/settings Service/web" {
			t.Errorf("record = %+v, deleted = %v, inventory = %q", rec, f.deleted, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("an inventory that can't be written is an error with prune on", func(t *testing.T) {
		cfg, f, r := start(t)
		f.deny = "apply"
		if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep, svc}}, nil); err == nil || !strings.Contains(err.Error(), "inventory wasn't written") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("no recorder", func(t *testing.T) {
		var none *Recorder
		failed := errors.New("apply failed")
		if err := none.Close(nil, config.Deploy{}, nil, failed); !errors.Is(err, failed) {
			t.Errorf("err = %v", err)
		}
		if err := none.Close(nil, config.Deploy{}, applied, nil); err != nil {
			t.Errorf("err = %v", err)
		}
	})
}

func TestPrunePlan(t *testing.T) {
	dep, svc, oldNS := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "Namespace", "", "old")
	cfg, f := pruneFixture(t, dep, svc, oldNS)
	preview := func() (Pruning, error) {
		r := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "web", Project: cfg.Project}}
		return prunePlan(cfg, "web", cfg.Deploys["web"], r)
	}
	plan, err := preview()
	if err != nil {
		t.Fatal(err)
	}
	// The Deployment is still in the files, so it isn't mentioned.
	if got := actions(plan.Items); got != "Service/web=waiting Namespace/old=manual" && got != "Namespace/old=manual Service/web=waiting" {
		t.Errorf("plan = %q", got)
	}
	if len(f.deleted) != 0 || plan.Pending() != 1 {
		t.Errorf("a preview deleted %v; pending = %d", f.deleted, plan.Pending())
	}
	var out bytes.Buffer
	PrintPrunePlan(&out, plan)
	for _, want := range []string{
		"\nno longer in the manifests:\n",
		"service/web in web would be pruned\n",
		"namespace/old left: a Namespace is never pruned, since deleting one deletes everything in it, whoever put it there\n    once nothing else needs it: kubectl delete Namespace old\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("printed %q, lacking %q", out.String(), want)
		}
	}
	out.Reset()
	PrintPrunePlan(&out, Pruning{Items: []PruneItem{{Object: svc, Action: PruneGone}}})
	if out.Len() != 0 {
		t.Errorf("a plan with nothing to do printed %q", out.String())
	}

	// A preview of a run that would be held back says so, and counts nothing as pending.
	f.live["Namespace//old"] = liveJSON(oldNS.UID)
	odd := ref("v1", "Secret", "web", "odd")
	stored, _ := encodeInventory([]ObjectRef{dep, svc, odd})
	f.maps["web/kest-record-web"].Data[inventoryKey] = stored
	f.live["Secret/web/odd"] = liveJSON("someone-elses")
	held, err := preview()
	out.Reset()
	PrintPrunePlan(&out, held)
	if err != nil || held.Pending() != 0 || !strings.Contains(out.String(), "warning: web: nothing pruned: secret/odd in web isn't the object this deploy applied") {
		t.Errorf("held: err = %v, pending = %d\n%s", err, held.Pending(), out.String())
	}

	// Another project's record at the same name is not this deploy's inventory.
	other := *cfg
	other.Project = "github.com/example/other"
	r := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "web", Project: other.Project}}
	if _, err := prunePlan(&other, "web", cfg.Deploys["web"], r); err == nil || !strings.Contains(err.Error(), "isn't this deploy's") {
		t.Errorf("another project's record: %v", err)
	}

	// No record yet: the first deploy only records.
	delete(f.maps, "web/kest-record-web")
	if plan, err := preview(); err != nil || len(plan.Items) != 0 {
		t.Errorf("no record: plan = %+v, err = %v", plan, err)
	}

	// An unplaced deploy has no inventory to go by.
	d := cfg.Deploys["two"]
	d.Prune = true
	cfg.Deploys["two"] = d
	if _, err := prunePlan(cfg, "two", d, &Recorder{kubectl: f.kubectl}); err == nil || !strings.Contains(err.Error(), "nowhere to keep its inventory") {
		t.Errorf("unplaced: %v", err)
	}
	if slices.Contains(f.deleted, "Service/web/web") {
		t.Error("a preview deleted the service")
	}
}

// The delete carries the UID the plan read, so an object replaced in between survives.
func TestPrune_ReplacedBetweenReadAndDelete(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	f.beforeDelete = func() { f.live["Service/web/web"] = liveJSON("someone-elses") }
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
	if err != nil || len(f.deleted) != 0 || refNames(keep) != "Deployment/web Service/web" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
	}
	if !strings.Contains(out.String(), "service/web in web left: it was replaced by another object of the same name while this deploy ran") {
		t.Errorf("output = %s", out.String())
	}
	if !strings.Contains(strings.Join(f.calls, "\n"), "delete --raw /api/v1/namespaces/web/services/web -f - --context eks-dev") {
		t.Errorf("calls = %v", f.calls)
	}

	// Deleted by someone else in between: gone is gone.
	f.live["Service/web/web"] = liveJSON(svc.UID)
	f.beforeDelete = func() { delete(f.live, "Service/web/web") }
	r, _ = startManifest(cfg, f, "web", &out)
	if keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}); err != nil || refNames(keep) != "Deployment/web" {
		t.Errorf("already gone: err = %v, keep = %q", err, refNames(keep))
	}
}

// A deploy that another one overtook must not prune by its older manifests.
func TestPrune_OvertakenDeployPrunesNothing(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	slow, _ := startManifest(cfg, f, "web", &out)
	// A newer deploy starts and finishes, still applying the service.
	fast, _ := startManifest(cfg, f, "web", &out)
	if err := fast.Finish(true, []ObjectRef{dep, svc}); err != nil {
		t.Fatal(err)
	}
	keep, err := slow.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep})
	if err == nil || !strings.Contains(err.Error(), "nothing pruned: its record changed while this deploy ran") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 || refNames(keep) != "Deployment/web Service/web" {
		t.Errorf("deleted = %v, keep = %q", f.deleted, refNames(keep))
	}
}

// The same holds when this run's list came from a retired record and there was none yet at the new placement.
func TestPrune_OvertakenAfterAMovePrunesNothing(t *testing.T) {
	cfg, f := recordFixture(t)
	f.live = map[string]string{}
	d := cfg.Deploys["two"]
	d.Prune, d.RecordNamespace = true, "records"
	cfg.Deploys["two"] = d
	old, kept := ref("v1", "ConfigMap", "one", "old"), ref("v1", "ConfigMap", "one", "a")
	stored, _ := encodeInventory([]ObjectRef{old, kept})
	f.put("one", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["one/kest-record-two"].Data[inventoryKey] = stored
	f.live["ConfigMap/one/old"] = liveJSON(old.UID)

	var out bytes.Buffer
	slow, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	fast, _ := startManifest(cfg, f, "two", &out)
	if err := fast.Finish(true, []ObjectRef{old, kept}); err != nil {
		t.Fatal(err)
	}
	if _, err := slow.Prune(cfg, d, []ObjectRef{kept}); err == nil || !strings.Contains(err.Error(), "a record appeared in namespace records") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted = %v", f.deleted)
	}

	// With no one else about, the run makes the record its own and prunes.
	delete(f.maps, "records/kest-record-two")
	if _, err := slow.Prune(cfg, d, []ObjectRef{kept}); err != nil || strings.Join(f.deleted, " ") != "ConfigMap/one/old" {
		t.Errorf("alone: err = %v, deleted = %v", err, f.deleted)
	}
}

// What the apply added is recorded even when the prune after it fails.
func TestClose_AFailedPruneStillRecordsWhatWasApplied(t *testing.T) {
	dep, svc, added := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "ConfigMap", "web", "added")
	cfg, f := pruneFixture(t, dep, svc)
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	f.deny = "services/web"
	if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep, added}}, nil); err == nil {
		t.Error("no error from a prune that failed")
	}
	if rec, got := f.record("web", "web"), refNames(f.inventory("web", "web")); rec.Result != ResultFailed || got != "Deployment/web ConfigMap/added Service/web" {
		t.Errorf("record result %s, inventory %q", rec.Result, got)
	}
}

// The preview starts from the same list a deploy would, one left with a retired record included.
func TestPrunePlan_ReadsAMovedInventory(t *testing.T) {
	cfg, f := recordFixture(t)
	f.live = map[string]string{}
	d := cfg.Deploys["two"]
	d.Prune, d.RecordNamespace = true, "records"
	cfg.Deploys["two"] = d
	old := ref("v1", "ConfigMap", "one", "old")
	stored, _ := encodeInventory([]ObjectRef{old})
	f.put("one", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["one/kest-record-two"].Data[inventoryKey] = stored
	f.live["ConfigMap/one/old"] = liveJSON(old.UID)

	r := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "two", Project: cfg.Project}}
	plan, err := prunePlan(cfg, "two", d, r)
	if err != nil || actions(plan.Items) != "ConfigMap/old=waiting" {
		t.Errorf("plan = %q, err = %v", actions(plan.Items), err)
	}
	if rec := f.record("one", "two"); rec.Result != ResultOK {
		t.Errorf("a preview retired the old record: %+v", rec)
	}
}

func TestAPIResources(t *testing.T) {
	f := &fakeCluster{t: t}
	got, err := pruner{kubectl: f.kubectl}.apiResources()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key  string
		o    ObjectRef
		path string
	}{
		{"|Service", webService, "/api/v1/namespaces/web/services/web"},
		{"|Namespace", webNamespace, "/api/v1/namespaces/web"},
		// A row with no short names.
		{"|Secret", ref("v1", "Secret", "web", "tls"), "/api/v1/namespaces/web/secrets/tls"},
		// Served at the cluster's version of the API, whatever the inventory recorded.
		{"apps|Deployment", ObjectRef{APIVersion: "apps/v1beta2", Kind: "Deployment", Namespace: "web", Name: "web"}, "/apis/apps/v1/namespaces/web/deployments/web"},
	} {
		res, ok := got[tc.key]
		if !ok || res.path(tc.o) != tc.path {
			t.Errorf("%s: %+v, path %q, want %q", tc.key, res, res.path(tc.o), tc.path)
		}
	}
}
