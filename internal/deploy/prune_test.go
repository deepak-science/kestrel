package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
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
	claimed := ref("v1", "ConfigMap", "one", "a")
	gone := ref("v1", "ConfigMap", "web", "gone")
	widget := ref("example.com/v1", "Widget", "web", "w")
	foreign := ref("v1", "Secret", "web", "foreign")
	dying := ref("v1", "ConfigMap", "web", "dying")
	// The Deployment as it was listed under an API group the cluster no longer prefers: the files still hold it, so it is left alone and forgotten.
	oldGroup := ObjectRef{APIVersion: "extensions/v1beta1", Kind: "Deployment", Namespace: "web", Name: "web", UID: dep.UID}

	cfg, f := pruneFixture(t, dep, svc, kept, helmKept, oldNS, claimed, gone, widget, foreign, dying, oldGroup)
	f.live["ConfigMap/web/kept"] = liveJSON(kept.UID, keepAnnotation, "keep")
	f.live["ConfigMap/web/helm-kept"] = liveJSON(helmKept.UID, helmKeepAnnotation, "keep")
	f.live["Secret/web/foreign"] = liveJSON("someone-elses")
	f.live["ConfigMap/web/dying"] = `{"metadata":{"uid":"uid-ConfigMap-dying","deletionTimestamp":"2026-01-15T10:04:05Z"}}`
	delete(f.live, "ConfigMap/web/gone")

	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "Service/web/web" {
		t.Errorf("deleted %q, want only the service", got)
	}
	// What is held is looked at again next time; the rest is forgotten.
	if got := refNames(keep); got != "Deployment/web ConfigMap/helm-kept ConfigMap/kept Secret/foreign Namespace/old" {
		t.Errorf("inventory to keep = %q", got)
	}
	for _, want := range []string{
		"service/web in web pruned\n",
		"configmap/kept in web kept: kest/resource-policy: keep\n",
		"configmap/helm-kept in web kept: helm.sh/resource-policy: keep\n",
		"namespace/old protected: a Namespace is deleted only with prune_protected: [Namespace]\n",
		`configmap/a in one left: deploy "two" applies it` + "\n",
		"secret/foreign in web left: it isn't the object this deploy applied",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, silent := range []string{"gone", "widget", "dying", "extensions"} {
		if strings.Contains(out.String(), silent) {
			t.Errorf("output mentions %s, which is already gone:\n%s", silent, out.String())
		}
	}
	// Cluster-scoped objects go last.
	if ns, service := strings.Index(out.String(), "namespace/old"), strings.Index(out.String(), "service/web"); ns < service {
		t.Errorf("a cluster-scoped object came before a namespaced one:\n%s", out.String())
	}
	if err := r.Finish(true, keep); err != nil {
		t.Fatal(err)
	}
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web ConfigMap/helm-kept ConfigMap/kept Namespace/old Secret/foreign" {
		t.Errorf("inventory written = %q", got)
	}
}

func TestPrune_ProtectedKindOptedIn(t *testing.T) {
	dep, oldNS, claim := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old"), ref("v1", "PersistentVolumeClaim", "web", "data")
	cfg, f := pruneFixture(t, dep, oldNS, claim)
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, d, []ObjectRef{dep}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "Namespace//old" {
		t.Errorf("deleted %q, want the namespace and not the claim", got)
	}
	if got := refNames(keep); got != "Deployment/web PersistentVolumeClaim/data" {
		t.Errorf("inventory to keep = %q", got)
	}
}

// Deleting a namespace deletes what is in it, so one that holds something pruning leaves is left too.
func TestPrune_NamespaceHoldingSomethingIsLeft(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	// Holds a claim the deploy hasn't opted in, the deploy's own record, another deploy's objects, and nothing at all.
	withClaim, withRecord, withOthers, empty := ref("v1", "Namespace", "", "data"), ref("v1", "Namespace", "", "web"), ref("v1", "Namespace", "", "one"), ref("v1", "Namespace", "", "empty")
	claim := ref("v1", "PersistentVolumeClaim", "data", "data")
	inEmpty := ref("v1", "ConfigMap", "empty", "settings")
	cfg, f := pruneFixture(t, dep, withClaim, withRecord, withOthers, empty, claim, inEmpty)
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, d, []ObjectRef{dep}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "ConfigMap/empty/settings Namespace//empty" {
		t.Errorf("deleted %q", got)
	}
	if got := refNames(keep); got != "Deployment/web PersistentVolumeClaim/data Namespace/data Namespace/one Namespace/web" {
		t.Errorf("inventory to keep = %q", got)
	}
	for _, want := range []string{
		"namespace/data protected: deleting it would delete what is in it, and persistentvolumeclaim/data in data is being left",
		"namespace/web protected: deleting it would delete what is in it, and it holds this deploy's record",
		`namespace/one protected: deleting it would delete what is in it, and deploy "two" applies objects in it`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// What blocks a namespace's deletion has to go on blocking it: forgotten after one deploy, it would be deleted with the namespace by the next.
func TestPrune_NamespaceBlockerOutlastsTheDeploy(t *testing.T) {
	dep, ns, kept := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old"), ref("v1", "PersistentVolumeClaim", "old", "data")
	cfg, f := pruneFixture(t, dep, ns, kept)
	f.live["PersistentVolumeClaim/old/data"] = liveJSON(kept.UID, keepAnnotation, "keep")
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace", "PersistentVolumeClaim"}
	cfg.Deploys["web"] = d
	for deploy := 1; deploy <= 2; deploy++ {
		var out bytes.Buffer
		r, err := startManifest(cfg, f, "web", &out)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(cfg, d, &ExecResult{Applied: []ObjectRef{dep}}, nil, 0); err != nil {
			t.Fatal(err)
		}
		if len(f.deleted) != 0 {
			t.Fatalf("deploy %d deleted %v", deploy, f.deleted)
		}
		if got := refNames(f.inventory("web", "web")); got != "Deployment/web Namespace/old PersistentVolumeClaim/data" {
			t.Errorf("deploy %d: inventory = %q", deploy, got)
		}
		if !strings.Contains(out.String(), "namespace/old protected: deleting it would delete what is in it, and persistentvolumeclaim/data in old is being left") {
			t.Errorf("deploy %d output:\n%s", deploy, out.String())
		}
	}
}

// A kept object in a namespace that isn't opted in yet must still be listed when the namespace is opted in later.
func TestPrune_BlockerOfAProtectedNamespaceSurvivesTheOptIn(t *testing.T) {
	dep, ns, kept := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old"), ref("v1", "ConfigMap", "old", "kept")
	cfg, f := pruneFixture(t, dep, ns, kept)
	f.live["ConfigMap/old/kept"] = liveJSON(kept.UID, keepAnnotation, "keep")
	d := cfg.Deploys["web"]
	for _, optedIn := range [][]string{nil, {"Namespace"}} {
		d.PruneProtected = optedIn
		cfg.Deploys["web"] = d
		r, err := startManifest(cfg, f, "web", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(cfg, d, &ExecResult{Applied: []ObjectRef{dep}}, nil, 0); err != nil {
			t.Fatal(err)
		}
		if got := refNames(f.inventory("web", "web")); len(f.deleted) != 0 || got != "Deployment/web ConfigMap/kept Namespace/old" {
			t.Fatalf("opted in %v: deleted = %v, inventory = %q", optedIn, f.deleted, got)
		}
	}
}

// A kept object dropped while its namespace is still applied has to be remembered: the namespace may be dropped by a later deploy.
func TestPrune_KeptObjectBlocksItsNamespaceInALaterDeploy(t *testing.T) {
	dep, ns, kept := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old"), ref("v1", "ConfigMap", "old", "kept")
	cfg, f := pruneFixture(t, dep, ns, kept)
	f.live["ConfigMap/old/kept"] = liveJSON(kept.UID, keepAnnotation, "keep")
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	// First the ConfigMap is dropped, then the Namespace.
	for _, applied := range [][]ObjectRef{{dep, ns}, {dep}} {
		r, err := startManifest(cfg, f, "web", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(cfg, d, &ExecResult{Applied: applied}, nil, 0); err != nil {
			t.Fatal(err)
		}
		if got := refNames(f.inventory("web", "web")); len(f.deleted) != 0 || got != "Deployment/web ConfigMap/kept Namespace/old" {
			t.Fatalf("applied %s: deleted = %v, inventory = %q", refNames(applied), f.deleted, got)
		}
	}
}

// Deleting an owner has the cluster delete what it owns, so an owner of something being left stays.
func TestPrune_OwnerOfAKeptObjectIsLeft(t *testing.T) {
	dep, set, claim := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "owner"), ref("v1", "PersistentVolumeClaim", "web", "data")
	cfg, f := pruneFixture(t, dep, set, claim)
	f.live["PersistentVolumeClaim/web/data"] = `{"metadata":{"uid":"` + claim.UID + `","ownerReferences":[{"uid":"` + set.UID + `"}]}}`
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
	if err != nil || len(f.deleted) != 0 || refNames(keep) != "Deployment/web PersistentVolumeClaim/data Service/owner" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
	}
	if !strings.Contains(out.String(), "service/owner in web protected: deleting it would delete persistentvolumeclaim/data in web, which it owns and is being left") {
		t.Errorf("output:\n%s", out.String())
	}
}

// Ownership chains: a owns b owns c. Whatever order they are listed in, holding c holds b, and that holds a.
func TestPrune_OwnershipChains(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	a, b, c := ref("v1", "ConfigMap", "web", "a"), ref("v1", "ConfigMap", "web", "b"), ref("v1", "ConfigMap", "web", "c")
	owned := func(o, owner ObjectRef, annotations string) string {
		return `{"metadata":{"uid":"` + o.UID + `","annotations":{` + annotations + `},"ownerReferences":[{"uid":"` + owner.UID + `"}]}}`
	}
	t.Run("a kept leaf holds the whole chain", func(t *testing.T) {
		cfg, f := pruneFixture(t, dep, a, b, c)
		f.live["ConfigMap/web/b"] = owned(b, a, "")
		f.live["ConfigMap/web/c"] = owned(c, b, `"kest/resource-policy":"keep"`)
		r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
		keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
		if err != nil || len(f.deleted) != 0 || len(keep) != 4 {
			t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
		}
	})
	t.Run("dependents are deleted before their owners", func(t *testing.T) {
		cfg, f := pruneFixture(t, dep, a, b, c)
		f.live["ConfigMap/web/b"] = owned(b, a, "")
		f.live["ConfigMap/web/c"] = owned(c, b, "")
		r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
		if _, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0); err != nil || strings.Join(f.deleted, " ") != "ConfigMap/web/c ConfigMap/web/b ConfigMap/web/a" {
			t.Errorf("err = %v, deleted = %v", err, f.deleted)
		}
	})
	t.Run("a dependent that fails to delete keeps its owners", func(t *testing.T) {
		cfg, f := pruneFixture(t, dep, a, b, c)
		f.live["ConfigMap/web/b"] = owned(b, a, "")
		f.live["ConfigMap/web/c"] = owned(c, b, "")
		r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
		f.deny = "configmaps/c"
		keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
		if err == nil || len(f.deleted) != 0 || len(keep) != 4 {
			t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
		}
	})
	t.Run("an owner of something the deploy still applies stays", func(t *testing.T) {
		cfg, f := pruneFixture(t, dep, a)
		var out bytes.Buffer
		r, _ := startManifest(cfg, f, "web", &out)
		err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep}, AppliedOwners: []string{a.UID}}, nil, 0)
		if err != nil || len(f.deleted) != 0 || !strings.Contains(out.String(), "configmap/a in web protected: deleting it would delete an object the deploy still applies, which it owns") {
			t.Errorf("err = %v, deleted = %v\n%s", err, f.deleted, out.String())
		}
	})
	t.Run("an owner of something another deploy now applies stays", func(t *testing.T) {
		// ConfigMap a in namespace one is in deploy two's files.
		moved := ref("v1", "ConfigMap", "one", "a")
		cfg, f := pruneFixture(t, dep, a, moved)
		f.live["ConfigMap/one/a"] = owned(moved, a, "")
		r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
		if _, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0); err != nil || len(f.deleted) != 0 {
			t.Errorf("err = %v, deleted = %v", err, f.deleted)
		}
	})
	t.Run("a claimed object that can't be read stops every delete", func(t *testing.T) {
		moved := ref("v1", "ConfigMap", "one", "a")
		cfg, f := pruneFixture(t, dep, a, moved)
		r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
		f.deny = "get ConfigMap a --namespace one"
		if _, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0); err == nil || len(f.deleted) != 0 {
			t.Errorf("err = %v, deleted = %v", err, f.deleted)
		}
	})
}

// A dependent now applied by another deploy protects its owner on every later deploy too, not just the first.
func TestPrune_ClaimedDependentKeepsProtectingItsOwner(t *testing.T) {
	dep, owner := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "ConfigMap", "web", "owner")
	moved := ref("v1", "ConfigMap", "one", "a")
	cfg, f := pruneFixture(t, dep, owner, moved)
	f.live["ConfigMap/one/a"] = `{"metadata":{"uid":"` + moved.UID + `","ownerReferences":[{"uid":"` + owner.UID + `"}]}}`
	for deploy := 1; deploy <= 2; deploy++ {
		r, err := startManifest(cfg, f, "web", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep}}, nil, 0); err != nil {
			t.Fatal(err)
		}
		if got := refNames(f.inventory("web", "web")); len(f.deleted) != 0 || got != "Deployment/web ConfigMap/a ConfigMap/owner" {
			t.Fatalf("deploy %d: deleted = %v, inventory = %q", deploy, f.deleted, got)
		}
	}
}

// A namespace waits for everything in it to have had its own delete, an owner held up by its dependent included.
func TestPrune_NamespaceWaitsForADeferredOwner(t *testing.T) {
	dep, ns := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old")
	owner, dependent := ref("v1", "ConfigMap", "old", "a"), ref("v1", "ConfigMap", "old", "z")
	cfg, f := pruneFixture(t, dep, ns, owner, dependent)
	f.live["ConfigMap/old/z"] = `{"metadata":{"uid":"` + dependent.UID + `","ownerReferences":[{"uid":"` + owner.UID + `"}]}}`
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	// The owner's delete, which comes after its dependent's, is refused.
	f.deny = "configmaps/a"
	keep, err := r.Prune(cfg, d, []ObjectRef{dep}, 0)
	if err == nil || strings.Join(f.deleted, " ") != "ConfigMap/old/z" || refNames(keep) != "Deployment/web ConfigMap/a Namespace/old" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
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
	if err := r.Close(cfg, d, &ExecResult{Applied: applied}, nil, 0); err == nil || !strings.Contains(err.Error(), "its inventory can't be read") {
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
	if err := slow.Close(cfg, d, &ExecResult{Applied: []ObjectRef{kept}}, nil, 0); err == nil || !strings.Contains(err.Error(), "a record appeared in namespace records") {
		t.Errorf("err = %v", err)
	}
	if rec := f.record("records", "two"); rec.Result != ResultOK || rec.Fingerprint != "v1-newer" || refNames(f.inventory("records", "two")) != "ConfigMap/a ConfigMap/old" || len(f.deleted) != 0 {
		t.Errorf("the newer record: %+v, inventory %q, deleted %v", rec, refNames(f.inventory("records", "two")), f.deleted)
	}
}

// A chart's objects are in no manifest files, so the namespace a helm deploy releases into stands for them.
func TestPrune_NamespaceAHelmDeployUsesIsLeft(t *testing.T) {
	dep, used, maybe := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "monitoring"), ref("v1", "Namespace", "", "other")
	cfg, f := pruneFixture(t, dep, used, maybe)
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	cfg.Deploys["grafana"] = config.Deploy{Target: "dev", Chart: "grafana", Namespace: "monitoring"}
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, d, []ObjectRef{dep}, 0); err != nil || strings.Join(f.deleted, " ") != "Namespace//other" || !strings.Contains(out.String(), `helm deploy "grafana" releases into it`) {
		t.Errorf("err = %v, deleted = %v\n%s", err, f.deleted, out.String())
	}

	// One that sets no namespace could be using any.
	cfg, f = pruneFixture(t, dep, maybe)
	cfg.Deploys["web"] = d
	cfg.Deploys["loose"] = config.Deploy{Target: "dev", Chart: "loose"}
	out.Reset()
	r, _ = startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, d, []ObjectRef{dep}, 0); err != nil || len(f.deleted) != 0 || !strings.Contains(out.String(), `helm deploy "loose" sets no namespace, and could release into it`) {
		t.Errorf("no namespace: err = %v, deleted = %v\n%s", err, f.deleted, out.String())
	}
}

// An object replaced between the plan and its delete has owners nobody read, so every delete after it is called off.
func TestPrune_AReplacedObjectStopsTheDeletesAfterIt(t *testing.T) {
	dep, first, second := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "ConfigMap", "web", "a"), ref("v1", "ConfigMap", "web", "z")
	cfg, f := pruneFixture(t, dep, first, second)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	f.beforeDelete = func() {
		f.beforeDelete = nil
		f.live["ConfigMap/web/a"] = liveJSON("someone-elses")
	}
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
	if err == nil || len(f.deleted) != 0 || refNames(keep) != "Deployment/web ConfigMap/a ConfigMap/z" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
	}
	if !strings.Contains(out.String(), "configmap/z in web not pruned: not deleted, since configmap/a in web was replaced while this ran") {
		t.Errorf("output:\n%s", out.String())
	}
}

// A preview of a deploy that dropped nothing reads no objects, and one with no inventory reads no other deploy's files.
func TestPrunePlan_AsksNoMoreThanItNeeds(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	cfg, f := pruneFixture(t, dep)
	r := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "web", Project: cfg.Project}}
	calls := len(f.calls)
	if items, err := prunePlan(cfg, "web", cfg.Deploys["web"], r); err != nil || len(items) != 0 {
		t.Fatalf("items = %v, err = %v", items, err)
	}
	for _, call := range f.calls[calls:] {
		if !strings.HasPrefix(call, "get configmap kest-record-web") {
			t.Errorf("a preview with nothing dropped ran: kubectl %s", call)
		}
	}
	// Nothing listed yet, and another deploy on the target whose files can't be read.
	f.maps["web/kest-record-web"].Data = map[string]string{recordKey: f.maps["web/kest-record-web"].Data[recordKey]}
	cfg.Deploys["broken"] = config.Deploy{Target: "dev", Manifests: "k8s/missing"}
	if items, err := prunePlan(cfg, "web", cfg.Deploys["web"], r); err != nil || len(items) != 0 {
		t.Errorf("no inventory: items = %v, err = %v", items, err)
	}
}

// A deploy's record lives in a namespace another deploy is pruning.
func TestPrune_NamespaceHoldingAnotherDeploysRecordIsLeft(t *testing.T) {
	dep, ns := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "records")
	cfg, f := pruneFixture(t, dep, ns)
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	cfg.Deploys["two"] = withRecordNamespace(cfg.Deploys["two"], "records")
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, d, []ObjectRef{dep}, 0); err != nil || len(f.deleted) != 0 || !strings.Contains(out.String(), `it holds the record of deploy "two"`) {
		t.Errorf("err = %v, deleted = %v\n%s", err, f.deleted, out.String())
	}
}

// A list that can't be read is left for someone to look at, not written over.
func TestClose_UnreadableInventoryIsKept(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	cfg, f := pruneFixture(t, dep)
	f.maps["web/kest-record-web"].Data[inventoryKey] = "not json"
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep}}, nil, 0); err == nil || !strings.Contains(err.Error(), "its inventory can't be read") {
		t.Errorf("err = %v", err)
	}
	if got := f.maps["web/kest-record-web"].Data[inventoryKey]; got != "not json" {
		t.Errorf("inventory = %q", got)
	}
}

// Containers are deleted after what they hold, the record's namespace last of all.
func TestPrunePlanOrder(t *testing.T) {
	p := pruner{kubectl: (&fakeCluster{t: t, live: map[string]string{}}).kubectl, recordNamespace: "records"}
	plan := p.plan([]ObjectRef{
		ref("v1", "Namespace", "", "records"),
		ref("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "gadgets.example.com"),
		ref("v1", "Namespace", "", "old"),
		ref("example.com/v1", "ClusterGadget", "", "everywhere"),
		ref("v1", "ConfigMap", "old", "settings"),
	})
	var order []string
	for _, item := range plan {
		order = append(order, item.Object.Kind+"/"+item.Object.Name)
	}
	if got := strings.Join(order, " "); got != "ConfigMap/settings ClusterGadget/everywhere CustomResourceDefinition/gadgets.example.com Namespace/old Namespace/records" {
		t.Errorf("order = %s", got)
	}
}

// A manifest with no namespace lands wherever the kube context points, which could be the namespace being pruned.
func TestPrune_NamespaceLeftWhileAnUnsettledObjectIsApplied(t *testing.T) {
	dep, ns := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old")
	cfg, f := pruneFixture(t, dep, ns)
	writeTree(t, cfg.ProjectDir(), map[string]string{
		"k8s/loose/a.yaml": "kind: ConfigMap\nmetadata:\n  name: anywhere\n",
		// A cluster-scoped kind lands in no namespace, so it doesn't count.
		"k8s/loose/b.yaml": "kind: ClusterRole\nmetadata:\n  name: reader\n",
	})
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	cfg.Deploys["cluster"] = config.Deploy{Target: "dev", Manifests: "k8s/loose/b.yaml"}
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, d, []ObjectRef{dep}, 0); err != nil || strings.Join(f.deleted, " ") != "Namespace//old" {
		t.Fatalf("with only a cluster-scoped object unsettled: err = %v, deleted = %v", err, f.deleted)
	}

	cfg, f = pruneFixture(t, dep, ns)
	writeTree(t, cfg.ProjectDir(), map[string]string{"k8s/loose/a.yaml": "kind: ConfigMap\nmetadata:\n  name: anywhere\n"})
	cfg.Deploys["web"] = d
	cfg.Deploys["loose"] = config.Deploy{Target: "dev", Manifests: "k8s/loose/a.yaml"}
	r, _ = startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, d, []ObjectRef{dep}, 0); err != nil || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
	if !strings.Contains(out.String(), `namespace/old protected: deleting it would delete what is in it, and deploy "loose" applies ConfigMap anywhere, whose namespace its files don't settle`) {
		t.Errorf("output:\n%s", out.String())
	}
}

// Deleting a CustomResourceDefinition deletes every object of its kind.
func TestPrune_CRDLeftWhileItsObjectsStay(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	crd := ref("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "gadgets.example.com")
	const crdJSON = `{"metadata":{"uid":"uid-CustomResourceDefinition-gadgets.example.com"},"spec":{"group":"example.com","names":{"kind":"Gadget"}}}`
	plan := func(t *testing.T, more map[string]string, prior ...ObjectRef) (string, []string) {
		cfg, f := pruneFixture(t, append([]ObjectRef{dep, crd}, prior...)...)
		f.live["CustomResourceDefinition.apiextensions.k8s.io//gadgets.example.com"] = crdJSON
		for key, live := range more {
			f.live[key] = live
		}
		writeTree(t, cfg.ProjectDir(), map[string]string{"k8s/gadgets/a.yaml": "apiVersion: example.com/v1\nkind: Gadget\nmetadata:\n  name: mine\n  namespace: web\n"})
		d := cfg.Deploys["web"]
		d.PruneProtected = []string{"CustomResourceDefinition"}
		cfg.Deploys["web"] = d
		if more["claim"] != "" {
			cfg.Deploys["gadgets"] = config.Deploy{Target: "dev", Manifests: "k8s/gadgets"}
		}
		var out bytes.Buffer
		r, _ := startManifest(cfg, f, "web", &out)
		if _, err := r.Prune(cfg, d, []ObjectRef{dep}, 0); err != nil {
			t.Fatal(err)
		}
		return out.String(), f.deleted
	}

	// Nothing of its kind is staying.
	if out, deleted := plan(t, nil); strings.Join(deleted, " ") != "CustomResourceDefinition.apiextensions.k8s.io//gadgets.example.com" {
		t.Errorf("deleted = %v\n%s", deleted, out)
	}
	// A deploy still applies one.
	if out, deleted := plan(t, map[string]string{"claim": "yes"}); len(deleted) != 0 || !strings.Contains(out, `deleting it would delete every object of its kind, and deploy "gadgets" applies Gadget mine`) {
		t.Errorf("claimed instance: deleted = %v\n%s", deleted, out)
	}
	// One this deploy dropped is annotated to be kept.
	gadget := ref("example.com/v1", "Gadget", "web", "old")
	out, deleted := plan(t, map[string]string{"Gadget.example.com/web/old": liveJSON(gadget.UID, keepAnnotation, "keep")}, gadget)
	if len(deleted) != 0 || !strings.Contains(out, "deleting it would delete every object of its kind, and gadget.example.com/old in web is being left") {
		t.Errorf("kept instance: deleted = %v\n%s", deleted, out)
	}
}

// An object in a namespace that turns out undeletable keeps the namespace.
func TestPrune_NamespaceKeptWhenAChildDeleteFails(t *testing.T) {
	dep, ns, inside := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Namespace", "", "old"), ref("v1", "ConfigMap", "old", "settings")
	cfg, f := pruneFixture(t, dep, ns, inside)
	d := cfg.Deploys["web"]
	d.PruneProtected = []string{"Namespace"}
	cfg.Deploys["web"] = d
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	f.deny = "configmaps/settings"
	keep, err := r.Prune(cfg, d, []ObjectRef{dep}, 0)
	if err == nil || len(f.deleted) != 0 || refNames(keep) != "Deployment/web ConfigMap/settings Namespace/old" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
	}
	if !strings.Contains(out.String(), "namespace/old not pruned: not deleted, since configmap/settings in old is still there") {
		t.Errorf("output:\n%s", out.String())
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
			keep, err := r.Prune(cfg, cfg.Deploys["web"], tc.applied, 0)
			if err != nil || len(keep) != len(tc.applied) || len(f.deleted) != 0 || len(f.calls) != calls {
				t.Errorf("keep = %v, err = %v, deleted = %v, calls = %v", keep, err, f.deleted, f.calls[calls:])
			}
			if !strings.Contains(out.String(), tc.note) {
				t.Errorf("output = %q, want %q", out.String(), tc.note)
			}
		})
	}
	var none *Recorder
	if keep, err := none.Prune(nil, config.Deploy{}, []ObjectRef{dep}, 0); err != nil || len(keep) != 1 {
		t.Errorf("no recorder: keep = %v, err = %v", keep, err)
	}
}

func TestPrune_OverTheLimitDeletesNothing(t *testing.T) {
	dep, svc, cm := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "ConfigMap", "web", "settings")
	cfg, f := pruneFixture(t, dep, svc, cm)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 1)
	if err == nil || !strings.Contains(err.Error(), "2 objects would be deleted, and one unattended run deletes at most 1") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted %v over the limit", f.deleted)
	}
	if got := refNames(keep); got != "Deployment/web Service/web ConfigMap/settings" && got != "Deployment/web ConfigMap/settings Service/web" {
		t.Errorf("inventory to keep = %q", got)
	}
	if !strings.Contains(out.String(), "service/web in web would be pruned") {
		t.Errorf("output = %s", out.String())
	}

	// At the limit it goes ahead.
	r, _ = startManifest(cfg, f, "web", &out)
	if _, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 2); err != nil || len(f.deleted) != 2 {
		t.Errorf("at the limit: err = %v, deleted = %v", err, f.deleted)
	}
}

func TestPrune_AFailedDeleteIsHeld(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	f.deny = "services/web"
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
	if err == nil || !strings.Contains(err.Error(), "1 object(s) couldn't be pruned") {
		t.Errorf("err = %v", err)
	}
	if got := refNames(keep); got != "Deployment/web Service/web" {
		t.Errorf("inventory to keep = %q", got)
	}
	if !strings.Contains(out.String(), "service/web in web not pruned: can't delete it: Error from server (Forbidden): forbidden") {
		t.Errorf("output = %s", out.String())
	}
}

func TestPrune_UnreadableManifestsElsewhereStopIt(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	// Another deploy on the target whose files can't say what it applies.
	cfg.Deploys["broken"] = config.Deploy{Target: "dev", Manifests: "k8s/missing"}
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
	if err == nil || !strings.Contains(err.Error(), "nothing pruned: reading what deploy broken applies") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 || refNames(keep) != "Deployment/web Service/web" {
		t.Errorf("deleted = %v, keep = %q", f.deleted, refNames(keep))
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
		if err := r.Close(cfg, cfg.Deploys["web"], applied, nil, 0); err != nil {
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
		if err := r.Close(cfg, cfg.Deploys["web"], nil, failed, 0); !errors.Is(err, failed) {
			t.Errorf("err = %v", err)
		}
		if rec := f.record("web", "web"); len(f.deleted) != 0 || rec.Result != ResultFailed || refNames(f.inventory("web", "web")) != "Deployment/web Service/web" {
			t.Errorf("deleted = %v, record = %+v, inventory = %q", f.deleted, rec, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("an unfinished rollout prunes nothing", func(t *testing.T) {
		cfg, f, r := start(t)
		if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep}, Unready: []string{"deployment.apps/web"}}, nil, 0); err != nil {
			t.Errorf("err = %v", err)
		}
		if len(f.deleted) != 0 || refNames(f.inventory("web", "web")) != "Deployment/web Service/web" {
			t.Errorf("deleted = %v, inventory = %q", f.deleted, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("a prune that fails is a failed deploy", func(t *testing.T) {
		cfg, f, r := start(t)
		f.deny = "services/web"
		if err := r.Close(cfg, cfg.Deploys["web"], applied, nil, 0); err == nil {
			t.Error("no error from a prune that failed")
		}
		// Recorded as failed, with the list that still names the service, so the next deploy tries again.
		if rec := f.record("web", "web"); rec.Result != ResultFailed || refNames(f.inventory("web", "web")) != "Deployment/web Service/web" {
			t.Errorf("record = %+v, inventory = %q", rec, refNames(f.inventory("web", "web")))
		}
	})
	t.Run("an inventory that can't be written is an error with prune on", func(t *testing.T) {
		cfg, f, r := start(t)
		f.deny = "apply"
		if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep, svc}}, nil, 0); err == nil || !strings.Contains(err.Error(), "inventory wasn't written") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("no recorder", func(t *testing.T) {
		var none *Recorder
		failed := errors.New("apply failed")
		if err := none.Close(nil, config.Deploy{}, nil, failed, 0); !errors.Is(err, failed) {
			t.Errorf("err = %v", err)
		}
		if err := none.Close(nil, config.Deploy{}, applied, nil, 0); err != nil {
			t.Errorf("err = %v", err)
		}
	})
}

func TestPrunePlan(t *testing.T) {
	dep, svc, oldNS := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "Namespace", "", "old")
	cfg, f := pruneFixture(t, dep, svc, oldNS)
	preview := func() ([]PruneItem, error) {
		r := &Recorder{kubectl: f.kubectl, cluster: []string{"--context", "eks-dev"}, rec: Record{Deploy: "web", Project: cfg.Project}}
		return prunePlan(cfg, "web", cfg.Deploys["web"], r)
	}
	items, err := preview()
	if err != nil {
		t.Fatal(err)
	}
	// The Deployment is still in the files, so it isn't mentioned.
	if got := actions(items); got != "Service/web=pruned Namespace/old=protected" {
		t.Errorf("plan = %q", got)
	}
	if len(f.deleted) != 0 || Deletions(items) != 1 {
		t.Errorf("a preview deleted %v; deletions = %d", f.deleted, Deletions(items))
	}
	var out bytes.Buffer
	PrintPrunePlan(&out, items)
	if want := "\nno longer in the manifests:\nservice/web in web would be pruned\nnamespace/old protected: a Namespace is deleted only with prune_protected: [Namespace]\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
	out.Reset()
	PrintPrunePlan(&out, []PruneItem{{Object: svc, Action: PruneGone}})
	if out.Len() != 0 {
		t.Errorf("a plan with nothing to do printed %q", out.String())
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
	if items, err := preview(); err != nil || len(items) != 0 {
		t.Errorf("no record: items = %v, err = %v", items, err)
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

// A name alone isn't ownership: without the UID of what was applied, nothing is deleted.
func TestPrune_NoRecordedUIDIsLeft(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	svc := ObjectRef{APIVersion: "v1", Kind: "Service", Namespace: "web", Name: "web"}
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
	if err != nil || len(f.deleted) != 0 || refNames(keep) != "Deployment/web Service/web" {
		t.Errorf("err = %v, deleted = %v, keep = %q", err, f.deleted, refNames(keep))
	}
	if !strings.Contains(out.String(), "service/web in web left: the inventory doesn't say which object of that name this deploy applied") {
		t.Errorf("output = %s", out.String())
	}
}

// The delete carries the UID the plan read, so an object replaced in between survives.
func TestPrune_ReplacedBetweenReadAndDelete(t *testing.T) {
	dep, svc := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web")
	cfg, f := pruneFixture(t, dep, svc)
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	f.beforeDelete = func() { f.live["Service/web/web"] = liveJSON("someone-elses") }
	keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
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
	if keep, err := r.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0); err != nil || refNames(keep) != "Deployment/web" {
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
	keep, err := slow.Prune(cfg, cfg.Deploys["web"], []ObjectRef{dep}, 0)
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
	if _, err := slow.Prune(cfg, d, []ObjectRef{kept}, 0); err == nil || !strings.Contains(err.Error(), "a record appeared in namespace records") {
		t.Errorf("err = %v", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted = %v", f.deleted)
	}

	// With no one else about, the run makes the record its own and prunes.
	delete(f.maps, "records/kest-record-two")
	if _, err := slow.Prune(cfg, d, []ObjectRef{kept}, 0); err != nil || strings.Join(f.deleted, " ") != "ConfigMap/one/old" {
		t.Errorf("alone: err = %v, deleted = %v", err, f.deleted)
	}
}

// What the apply added is recorded even when the prune after it fails.
func TestClose_AFailedPruneStillRecordsWhatWasApplied(t *testing.T) {
	dep, svc, added := ref("apps/v1", "Deployment", "web", "web"), ref("v1", "Service", "web", "web"), ref("v1", "ConfigMap", "web", "added")
	cfg, f := pruneFixture(t, dep, svc)
	r, _ := startManifest(cfg, f, "web", &bytes.Buffer{})
	f.deny = "services/web"
	if err := r.Close(cfg, cfg.Deploys["web"], &ExecResult{Applied: []ObjectRef{dep, added}}, nil, 0); err == nil {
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
	items, err := prunePlan(cfg, "two", d, r)
	if err != nil || actions(items) != "ConfigMap/old=pruned" {
		t.Errorf("plan = %q, err = %v", actions(items), err)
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
