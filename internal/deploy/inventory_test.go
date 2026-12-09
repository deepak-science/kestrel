package deploy

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

var (
	webDeployment = ObjectRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "web", Name: "web"}
	webService    = ObjectRef{APIVersion: "v1", Kind: "Service", Namespace: "web", Name: "web"}
	webNamespace  = ObjectRef{APIVersion: "v1", Kind: "Namespace", Name: "web"}
)

func (f *fakeCluster) inventory(namespace, deploy string) []ObjectRef {
	f.t.Helper()
	cm := f.maps[namespace+"/"+recordName(deploy)]
	if cm == nil {
		return nil
	}
	objects, err := decodeInventory(cm.Data[inventoryKey])
	if err != nil {
		f.t.Fatal(err)
	}
	return objects
}

func withRecordNamespace(d config.Deploy, namespace string) config.Deploy {
	d.RecordNamespace = namespace
	return d
}

func refNames(objects []ObjectRef) string {
	var out []string
	for _, o := range objects {
		out = append(out, o.Kind+"/"+o.Name)
	}
	return strings.Join(out, " ")
}

func TestEncodeInventory(t *testing.T) {
	// The same object at another version of its API is one object.
	beta := webDeployment
	beta.APIVersion = "apps/v1beta2"
	got, err := encodeInventory([]ObjectRef{webService, webDeployment, webNamespace, beta})
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"apiVersion":"apps/v1","kind":"Deployment","namespace":"web","name":"web"},{"apiVersion":"v1","kind":"Namespace","name":"web"},{"apiVersion":"v1","kind":"Service","namespace":"web","name":"web"}]`
	if got != want {
		t.Errorf("inventory = %s\nwant        %s", got, want)
	}
	back, err := decodeInventory(got)
	if err != nil || len(back) != 3 || back[0] != webDeployment {
		t.Errorf("decoded = %+v, err = %v", back, err)
	}
	if none, err := decodeInventory(""); none != nil || err != nil {
		t.Errorf("no inventory decoded as %+v, %v", none, err)
	}
}

func TestInventory_WrittenByASuccessfulDeploy(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	var out bytes.Buffer

	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Inventory() {
		t.Fatal("a deploy with inventory on didn't ask for its objects")
	}
	_ = r.Finish(true, []ObjectRef{webService, webDeployment})
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web Service/web" {
		t.Errorf("inventory after a first deploy = %q", got)
	}

	// While the next deploy runs, and after it fails, the list is the last good one.
	r, err = startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web Service/web" {
		t.Errorf("inventory while deploying = %q", got)
	}
	_ = r.Finish(false, []ObjectRef{webDeployment})
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web Service/web" {
		t.Errorf("inventory after a failed deploy = %q", got)
	}

	// An apply that worked and couldn't be read back.
	r, _ = startManifest(cfg, f, "web", &out)
	_ = r.Finish(true, nil)
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web Service/web" || !strings.Contains(out.String(), "inventory is left as it was") {
		t.Errorf("inventory after an unread apply = %q, output %q", got, out.String())
	}

	r, _ = startManifest(cfg, f, "web", &out)
	_ = r.Finish(true, []ObjectRef{webDeployment})
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web" {
		t.Errorf("inventory after the service went = %q", got)
	}
}

func TestInventory_OffKeepsNone(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	_ = r.Finish(true, []ObjectRef{webDeployment})

	// A list nothing keeps current would be believed again if inventory came back on.
	cfg.Inventory = nil
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	if r.Inventory() {
		t.Error("a deploy with inventory off asked for its objects")
	}
	if got := f.inventory("web", "web"); got != nil {
		t.Errorf("inventory while deploying with it off = %+v", got)
	}
	_ = r.Finish(true, []ObjectRef{webDeployment})
	if got := f.inventory("web", "web"); got != nil {
		t.Errorf("inventory with it off = %+v", got)
	}
	if rec := f.record("web", "web"); rec == nil || rec.Result != ResultOK {
		t.Errorf("record = %+v", rec)
	}
}

func TestInventory_PassthroughArgumentsLeaveIt(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	var out bytes.Buffer
	r, _ := startManifest(cfg, f, "web", &out)
	_ = r.Finish(true, []ObjectRef{webDeployment, webService})

	r, _ = startManifest(cfg, f, "web", &out)
	r.rec.Flags.ExtraArgs = true
	if r.Inventory() {
		t.Error("a deploy with passthrough arguments asked for its objects")
	}
	_ = r.Finish(true, []ObjectRef{webDeployment})
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web Service/web" {
		t.Errorf("inventory after -l app=web = %q", got)
	}

	r, _ = startManifest(cfg, f, "web", &out)
	r.rec.Flags.Only = []string{"deployment"}
	if r.Inventory() {
		t.Error("a deploy narrowed by --only asked for its objects")
	}
	_ = r.Finish(true, []ObjectRef{webDeployment})
	if got := refNames(f.inventory("web", "web")); got != "Deployment/web Service/web" {
		t.Errorf("inventory after --only = %q", got)
	}
}

func TestInventory_FollowsAMovedRecord(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	cfg.Deploys["two"] = withRecordNamespace(cfg.Deploys["two"], "one")
	var out bytes.Buffer
	a := ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "one", Name: "a"}
	b := ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "two", Name: "b"}
	r, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Finish(true, []ObjectRef{a, b})

	cfg.Deploys["two"] = withRecordNamespace(cfg.Deploys["two"], "records")
	if _, err = startManifest(cfg, f, "two", &out); err != nil {
		t.Fatal(err)
	}
	// Until the new placement holds the list, the retired record's is the only copy.
	if got, rec := refNames(f.inventory("one", "two")), f.record("one", "two"); got != "ConfigMap/a ConfigMap/b" || rec.Result != ResultOff {
		t.Errorf("the retired record while deploying: inventory %q, result %s", got, rec.Result)
	}
	// A deploy that dies here leaves it for the next one to pick up.
	r, err = startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	// The deploy fails: what the old record listed is still what is known to be applied.
	_ = r.Finish(false, nil)
	if got := refNames(f.inventory("records", "two")); got != "ConfigMap/a ConfigMap/b" {
		t.Errorf("inventory at the new placement = %q", got)
	}
	if got, rec := f.inventory("one", "two"), f.record("one", "two"); got != nil || rec.Result != ResultOff {
		t.Errorf("the retired record after the move: inventory %+v, result %s", got, rec.Result)
	}
}

func TestInventory_UnplacedWarns(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	if r.Inventory() || !strings.Contains(out.String(), "nowhere to keep it") {
		t.Errorf("unplaced: asks = %v, output %q", r.Inventory(), out.String())
	}
}

// A deploy that grows a second namespace and has no record_namespace loses its placement, not its list.
func TestInventory_BecomingUnplacedKeepsTheList(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	cfg.Deploys["two"] = withRecordNamespace(cfg.Deploys["two"], "one")
	var out bytes.Buffer
	a := ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "one", Name: "a"}
	r, _ := startManifest(cfg, f, "two", &out)
	_ = r.Finish(true, []ObjectRef{a})

	cfg.Deploys["two"] = withRecordNamespace(cfg.Deploys["two"], "")
	r, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Finish(false, nil)
	if got, rec := refNames(f.inventory("one", "two")), f.record("one", "two"); got != "ConfigMap/a" || rec.Result != ResultOff {
		t.Errorf("the record left behind: inventory %q, result %s", got, rec.Result)
	}

	// Placed again, the list is picked up from where it was left.
	cfg.RecordNamespace = "records"
	r, _ = startManifest(cfg, f, "two", &out)
	_ = r.Finish(false, nil)
	if got := refNames(f.inventory("records", "two")); got != "ConfigMap/a" {
		t.Errorf("inventory once placed again = %q", got)
	}
}

// A move whose cleanup failed leaves an old list behind. Moving back must not let it replace the newer one.
func TestInventory_MovingBackKeepsTheNewerList(t *testing.T) {
	on := true
	cfg, f := recordFixture(t)
	cfg.Inventory = &on
	// One object, as each list has it.
	a := ObjectRef{APIVersion: "example.com/v1alpha1", Kind: "ConfigMap", Namespace: "one", Name: "a"}
	fresh := ObjectRef{APIVersion: "example.com/v1", Kind: "ConfigMap", Namespace: "one", Name: "a"}
	b := ObjectRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "two", Name: "b"}
	stale, _ := encodeInventory([]ObjectRef{a})
	newer, _ := encodeInventory([]ObjectRef{fresh, b})
	retired := Record{Project: cfg.Project, Deploy: "two", Result: ResultOff}
	f.put("one", retired)
	f.maps["one/kest-record-two"].Data[inventoryKey] = stale
	f.put("two", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["two/kest-record-two"].Data[inventoryKey] = newer

	cfg.Deploys["two"] = withRecordNamespace(cfg.Deploys["two"], "one")
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Finish(false, nil)
	got := f.inventory("one", "two")
	if refNames(got) != "ConfigMap/a ConfigMap/b" || got[0] != fresh {
		t.Errorf("inventory after moving back = %+v", got)
	}
}

func TestMergeInventories(t *testing.T) {
	one, _ := encodeInventory([]ObjectRef{webDeployment})
	two, _ := encodeInventory([]ObjectRef{webService, webDeployment})
	if got := mergeInventories(nil); got != "" {
		t.Errorf("no lists = %q", got)
	}
	if got := mergeInventories([]string{"", one, ""}); got != one {
		t.Errorf("one list = %q", got)
	}
	if got := mergeInventories([]string{one, two}); got != two {
		t.Errorf("merged = %q, want %q", got, two)
	}
	// One that can't be read comes back as it is, so nothing is pruned by or written over the rest.
	if got := mergeInventories([]string{one, "not json", two}); got != "not json" {
		t.Errorf("merged with an unreadable list = %q", got)
	}
}

func TestApplied_LeavesOutInventory(t *testing.T) {
	on := true
	if !reflect.DeepEqual(applied(config.Deploy{Manifests: "k8s/web", Inventory: &on}), applied(config.Deploy{Manifests: "k8s/web"})) {
		t.Error("inventory: true changes what counts as the deploy's inputs")
	}
}
