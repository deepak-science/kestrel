package deploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func TestNormalizeRemote(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:example/platform.git":                "github.com/example/platform",
		"https://github.com/example/platform":                "github.com/example/platform",
		"https://user:token@github.com/example/platform.git": "github.com/example/platform",
		"ssh://git@git.example.com:2222/team/platform.git/":  "git.example.com/team/platform",
		"/srv/git/platform.git":                              "",
		"":                                                   "",
	} {
		if got := normalizeRemote(remote); got != want {
			t.Errorf("normalizeRemote(%q) = %q, want %q", remote, got, want)
		}
	}
}

func TestRecordName(t *testing.T) {
	long := strings.Repeat("a", 60)
	for key, want := range map[string]string{
		"web":          "kest-record-web",
		"Foo":          "kest-record-foo-" + shortHash("Foo", 8),
		"team/web_api": "kest-record-teamwebapi-" + shortHash("team/web_api", 8),
		long:           "kest-record-" + long[:42] + "-" + shortHash(long, 8),
		"___":          "kest-record-" + shortHash("___", 8),
	} {
		got := recordName(key)
		if got != want {
			t.Errorf("recordName(%q) = %q, want %q", key, got, want)
		}
		if len(got) > 63 {
			t.Errorf("recordName(%q) is %d characters", key, len(got))
		}
	}
}

func TestLabelValue(t *testing.T) {
	for in, want := range map[string]string{
		"1.6.0":                  "1.6.0",
		"(devel)":                "devel",
		"v1.0.0+dirty":           "v1.0.0_dirty",
		strings.Repeat("a", 70):  strings.Repeat("a", 63),
		"":                       "",
		"github.com/example/app": "github.com_example_app",
	} {
		if got := labelValue(in); got != want {
			t.Errorf("labelValue(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsDryRun(t *testing.T) {
	for _, tc := range []struct {
		extra []string
		want  bool
	}{
		{nil, false},
		{[]string{"--dry-run"}, true},
		{[]string{"--dry-run=server"}, true},
		{[]string{"--dry-run=client"}, true},
		// A real apply, spelled as a dry-run flag.
		{[]string{"--dry-run=none"}, false},
		{[]string{"--dry-run=false"}, false},
		// The last one wins.
		{[]string{"--dry-run=server", "--dry-run=none"}, false},
		{[]string{"--dry-run=none", "--dry-run"}, true},
		{[]string{"--set", "dry-run=true"}, false},
	} {
		if got := isDryRun(tc.extra); got != tc.want {
			t.Errorf("isDryRun(%v) = %v, want %v", tc.extra, got, tc.want)
		}
	}
}

func TestDestinationFlag(t *testing.T) {
	for _, tc := range []struct {
		extra []string
		want  string
	}{
		{nil, ""},
		{[]string{"--set", "image.tag=2", "--timeout=10m"}, ""},
		{[]string{"--context=eks-dev"}, "--context"},
		{[]string{"--kube-context", "eks-dev"}, "--kube-context"},
		{[]string{"--kubeconfig=other"}, "--kubeconfig"},
		{[]string{"--namespace", "web"}, "--namespace"},
		{[]string{"-n", "web"}, "-n"},
		{[]string{"-nweb"}, "-n"},
		{[]string{"-n=web"}, "-n"},
		{[]string{"-shttps://other.example"}, "-s"},
		{[]string{"--server=https://other.example"}, "--server"},
		{[]string{"--set-string", "a=b", "--skip-crds"}, ""},
		{[]string{"--no-hooks"}, ""},
	} {
		if got := destinationFlag(tc.extra); got != tc.want {
			t.Errorf("destinationFlag(%v) = %q, want %q", tc.extra, got, tc.want)
		}
	}
}

func TestStartRecord_RefusesADestinationOverride(t *testing.T) {
	cfg, _ := recordFixture(t)
	d := cfg.Deploys["web"]
	if _, err := StartRecord(cfg, "web", d, Resolution{}, Policy{}, []string{"--context=other"}, RecordWriter{}); err == nil || !strings.Contains(err.Error(), "--context after --") {
		t.Errorf("err = %v", err)
	}
	// A dry run writes nothing, so it may go anywhere.
	if r, err := StartRecord(cfg, "web", d, Resolution{}, Policy{}, []string{"--context=other", "--dry-run=server"}, RecordWriter{}); r != nil || err != nil {
		t.Errorf("dry run: recorder %v, err %v", r, err)
	}
}

func TestDeployObjects(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"k8s/all.yaml": "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: one\n--- # a separator with a comment\nkind: ConfigMap\nmetadata:\n  name: b\n  namespace: two\n---\n# only a comment\n---\nkind: ConfigMapList\nitems:\n- kind: ConfigMap\n  metadata:\n    name: c\n    namespace: three\n",
	})
	cfg := &config.Config{Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")}}
	d := config.Deploy{Target: "dev", Manifests: "k8s/all.yaml"}
	objects, err := deployObjects(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range objects {
		got = append(got, fmt.Sprintf("%s/%s/%s/%v", o.kind, o.namespace, o.name, o.inList))
	}
	if want := "ConfigMap/one/a/false ConfigMap/two/b/false ConfigMap/three/c/true"; strings.Join(got, " ") != want {
		t.Errorf("objects = %v, want %s", got, want)
	}
	// A List leaves the placement unsettled, and its namespaces are still ones an old record is looked for in.
	namespaces, settled, err := manifestNamespaces(cfg, d)
	if err != nil || settled || strings.Join(namespaces, ",") != "one,three,two" {
		t.Errorf("namespaces = %v, settled = %v, err = %v", namespaces, settled, err)
	}
}

func TestCheckReservedName(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"k8s/bare.yaml":      "kind: ConfigMap\nmetadata:\n  name: kest-record-app\n",
		"k8s/elsewhere.yaml": "kind: ConfigMap\nmetadata:\n  name: kest-record-app\n  namespace: other\n",
		"k8s/list.yaml":      "kind: List\nitems:\n- kind: ConfigMap\n  metadata:\n    name: kest-record-app\n    namespace: records\n",
		"k8s/typed.yaml":     "kind: ConfigMapList\nitems:\n- metadata:\n    name: kest-record-app\n    namespace: records\n",
		"k8s/late.yaml":      "kind: Service\nmetadata:\n  name: a\n  namespace: records\n--- # second\nkind: ConfigMap\nmetadata:\n  name: kest-record-app\n  namespace: records\n",
	})
	cfg := &config.Config{Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")}}
	for file, refused := range map[string]bool{
		// No namespace anywhere: it lands where the context points, which may be the record's.
		"k8s/bare.yaml":      true,
		"k8s/elsewhere.yaml": false,
		"k8s/list.yaml":      true,
		// Items of a typed list may leave their kind to the list's.
		"k8s/typed.yaml": true,
		"k8s/late.yaml":  true,
	} {
		err := checkReservedName(cfg, "app", config.Deploy{Target: "dev", Manifests: file}, "records")
		if (err != nil) != refused {
			t.Errorf("%s: err = %v, want refused = %v", file, err, refused)
		}
	}
}

// fakeCluster stands in for kubectl: ConfigMaps by namespace/name, with resourceVersions, and helm release labels.
type fakeCluster struct {
	t        *testing.T
	maps     map[string]*recordConfigMap
	version  int
	releases string
	// deny fails any call whose arguments contain it.
	deny  string
	calls []string
	// live holds other objects as JSON, by "Kind[.group]/namespace/name". deleted lists the ones a delete removed.
	live    map[string]string
	deleted []string
	// beforeDelete runs as a delete arrives, for what happens between a plan's read and its delete.
	beforeDelete func()
}

// fakeAPIResources is `kubectl api-resources --no-headers`: some rows have short names and some don't.
const fakeAPIResources = `configmaps                          cm           v1                                true         ConfigMap
namespaces                          ns           v1                                false        Namespace
persistentvolumeclaims              pvc          v1                                true         PersistentVolumeClaim
secrets                                          v1                                true         Secret
services                            svc          v1                                true         Service
deployments                         deploy       apps/v1                           true         Deployment
customresourcedefinitions           crd,crds     apiextensions.k8s.io/v1           false        CustomResourceDefinition
`

// liveKeyOfPath turns an API path into the key the fake holds the object under.
func liveKeyOfPath(path string) string {
	kinds := map[string]string{"configmaps": "ConfigMap", "namespaces": "Namespace", "persistentvolumeclaims": "PersistentVolumeClaim", "secrets": "Secret", "services": "Service", "deployments": "Deployment.apps", "customresourcedefinitions": "CustomResourceDefinition.apiextensions.k8s.io"}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	// /api/v1/… or /apis/<group>/<version>/…
	if parts[0] == "apis" {
		parts = parts[1:]
	}
	parts = parts[2:]
	namespace := ""
	if len(parts) == 4 {
		namespace, parts = parts[1], parts[2:]
	}
	return kinds[parts[0]] + "/" + namespace + "/" + parts[1]
}

// liveKey reads the object a pruning get or delete names.
func liveKey(args []string) string {
	namespace := ""
	if i := slices.Index(args, "--namespace"); i >= 0 {
		namespace = args[i+1]
	}
	return args[1] + "/" + namespace + "/" + args[2]
}

func (f *fakeCluster) kubectl(args []string, stdin []byte) (string, string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if f.deny != "" && strings.Contains(strings.Join(args, " "), f.deny) {
		return "", "Error from server (Forbidden): forbidden", errors.New("exit status 1")
	}
	switch {
	case args[0] == "get" && (args[1] == "secrets" || args[1] == "configmaps"):
		return f.releases, "", nil
	case args[0] == "get" && args[1] == "configmap":
		cm := f.maps[args[4]+"/"+args[2]]
		if cm == nil {
			return "", "", nil
		}
		out, _ := json.Marshal(cm)
		return string(out), "", nil
	case args[0] == "get" && strings.HasPrefix(args[1], "Widget"):
		return "", `error: the server doesn't have a resource type "Widget" in group "example.com"`, errors.New("exit status 1")
	case args[0] == "get":
		return f.live[liveKey(args)], "", nil
	case args[0] == "api-resources":
		return fakeAPIResources, "", nil
	case args[0] == "delete" && strings.Contains(args[2], "/configmaps/kest-record-"):
		// A record, deleted only at the resourceVersion the caller holds.
		parts := strings.Split(args[2], "/")
		key := parts[4] + "/" + parts[6]
		var opts struct {
			Preconditions struct{ ResourceVersion string }
		}
		if err := json.Unmarshal(stdin, &opts); err != nil {
			f.t.Fatal(err)
		}
		switch cm := f.maps[key]; {
		case cm == nil:
			return "", "Error from server (NotFound): configmaps not found", errors.New("exit status 1")
		case cm.Metadata.ResourceVersion != opts.Preconditions.ResourceVersion:
			return "", "Error from server (Conflict): the ResourceVersion in the precondition does not match", errors.New("exit status 1")
		}
		f.deleted = append(f.deleted, "record "+key)
		delete(f.maps, key)
		return "", "", nil
	case args[0] == "delete":
		if f.beforeDelete != nil {
			f.beforeDelete()
		}
		key := liveKeyOfPath(args[2])
		var opts struct {
			Preconditions struct{ UID string }
		}
		var live liveObject
		if err := json.Unmarshal(stdin, &opts); err != nil {
			f.t.Fatal(err)
		}
		if f.live[key] == "" {
			return "", `Error from server (NotFound): the server could not find the requested resource`, errors.New("exit status 1")
		}
		if err := json.Unmarshal([]byte(f.live[key]), &live); err != nil {
			f.t.Fatal(err)
		}
		if live.Metadata.UID != opts.Preconditions.UID {
			return "", `Error from server (Conflict): Operation cannot be fulfilled: the UID in the precondition does not match the UID in record`, errors.New("exit status 1")
		}
		f.deleted = append(f.deleted, key)
		delete(f.live, key)
		return "", "", nil
	case args[0] == "apply":
		var in struct {
			Metadata struct {
				Name, Namespace, ResourceVersion string
				Labels                           map[string]string
			}
			Data map[string]string
		}
		if err := json.Unmarshal(stdin, &in); err != nil {
			f.t.Fatal(err)
		}
		key := in.Metadata.Namespace + "/" + in.Metadata.Name
		if old := f.maps[key]; in.Metadata.ResourceVersion != "" && (old == nil || old.Metadata.ResourceVersion != in.Metadata.ResourceVersion) {
			return "", "the object has been modified", errors.New("exit status 1")
		}
		f.version++
		cm := &recordConfigMap{Data: in.Data}
		cm.Metadata.Labels, cm.Metadata.ResourceVersion = in.Metadata.Labels, strconv.Itoa(f.version)
		f.maps[key] = cm
		out, _ := json.Marshal(cm)
		return string(out), "", nil
	}
	f.t.Fatalf("unexpected kubectl %v", args)
	return "", "", nil
}

func (f *fakeCluster) record(namespace, deploy string) *Record {
	cm := f.maps[namespace+"/"+recordName(deploy)]
	if cm == nil {
		return nil
	}
	var rec Record
	if err := json.Unmarshal([]byte(cm.Data[recordKey]), &rec); err != nil {
		f.t.Fatal(err)
	}
	return &rec
}

func (f *fakeCluster) put(namespace string, rec Record) {
	f.version++
	body, _ := json.Marshal(rec)
	cm := &recordConfigMap{Data: map[string]string{recordKey: string(body)}}
	cm.Metadata.Labels, cm.Metadata.ResourceVersion = map[string]string{recordLabel: "true"}, strconv.Itoa(f.version)
	f.maps[namespace+"/"+recordName(rec.Deploy)] = cm
}

func recordFixture(t *testing.T) (*config.Config, *fakeCluster) {
	t.Helper()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"k8s/web/10-deployment.yaml": "kind: Deployment\nmetadata:\n  name: web\n  namespace: web\n",
		"k8s/two/a.yaml":             "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: one\n",
		"k8s/two/b.yaml":             "kind: ConfigMap\nmetadata:\n  name: b\n  namespace: two\n",
		"k8s/taken/a.yaml":           "kind: ConfigMap\nmetadata:\n  name: kest-record-taken\n  namespace: web\n",
	})
	cfg := &config.Config{
		Project: "github.com/example/platform",
		Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")},
		Targets: map[string]config.TargetConfig{"dev": {Cluster: "eks-dev"}},
		Deploys: map[string]config.Deploy{
			"web":   {Target: "dev", Manifests: "k8s/web"},
			"two":   {Target: "dev", Manifests: "k8s/two"},
			"taken": {Target: "dev", Manifests: "k8s/taken"},
		},
	}
	return cfg, &fakeCluster{t: t, maps: map[string]*recordConfigMap{}}
}

func startManifest(cfg *config.Config, f *fakeCluster, name string, out *bytes.Buffer) (*Recorder, error) {
	place, err := PlaceRecord(cfg, name)
	if err != nil {
		return nil, err
	}
	d := cfg.Deploys[name]
	r := &Recorder{out: out, kubectl: f.kubectl, cluster: []string{"--context", "eks-dev"}, inventory: cfg.InventoryOn(d), prune: cfg.PruneOn(d)}
	r.rec = Record{Schema: RecordSchema, Project: cfg.Project, Deploy: name, Target: d.Target, Commit: "c0ffee", Fingerprint: "v1-new", By: "kest"}
	return r, r.startManifest(cfg, name, d, place)
}

func TestRecord_FirstDeploy(t *testing.T) {
	cfg, f := recordFixture(t)
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.maps) != 0 {
		t.Error("a first deploy wrote before applying")
	}
	_ = r.Finish(true, nil)
	got := f.record("web", "web")
	if got == nil || got.Result != ResultOK || got.Fingerprint != "v1-new" || got.LastOK != nil {
		t.Errorf("record after a first deploy = %+v", got)
	}
	if cm := f.maps["web/kest-record-web"]; cm.Metadata.Labels[recordLabel] != "true" {
		t.Errorf("labels = %v", cm.Metadata.Labels)
	}
	if out.Len() != 0 {
		t.Errorf("unexpected output: %s", out.String())
	}
	for _, call := range f.calls {
		if !strings.HasSuffix(call, "--context eks-dev") {
			t.Errorf("kubectl call without the target's context: %s", call)
		}
	}
}

func TestRecord_MarksThenFinishes(t *testing.T) {
	cfg, f := recordFixture(t)
	f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK, Fingerprint: "v1-old"})
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	marked := f.record("web", "web")
	if marked.Result != ResultAttempting || marked.Fingerprint != "v1-new" || marked.LastOK == nil || marked.LastOK.Fingerprint != "v1-old" {
		t.Errorf("record while deploying = %+v", marked)
	}

	_ = r.Finish(false, nil)
	failed := f.record("web", "web")
	if failed.Result != ResultFailed || failed.LastOK == nil || failed.LastOK.Fingerprint != "v1-old" {
		t.Errorf("record after a failed deploy = %+v", failed)
	}

	// The next attempt keeps the same last good record, not the failure.
	r, err = startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.record("web", "web"); got.LastOK == nil || got.LastOK.Fingerprint != "v1-old" {
		t.Errorf("last_ok after a failure then a new attempt = %+v", got.LastOK)
	}
	_ = r.Finish(true, nil)
	if got := f.record("web", "web"); got.Result != ResultOK || got.LastOK != nil {
		t.Errorf("record after success = %+v", got)
	}
}

func TestRecord_StopsBeforeTheDeploy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(cfg *config.Config, f *fakeCluster)
		app   string
		want  string
	}{
		{name: "lookup refused", app: "web", want: "can't read its record", setup: func(_ *config.Config, f *fakeCluster) { f.deny = "get configmap" }},
		{name: "existing record can't be marked", app: "web", want: "can't be marked", setup: func(cfg *config.Config, f *fakeCluster) {
			f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK})
			f.deny = "apply"
		}},
		{name: "another project's record", app: "web", want: `written by project "github.com/example/other"`, setup: func(_ *config.Config, f *fakeCluster) {
			f.put("web", Record{Project: "github.com/example/other", Deploy: "web", Result: ResultOK})
		}},
		{name: "another deploy's record under the same name", app: "web", want: `belongs to deploy "Web"`, setup: func(cfg *config.Config, f *fakeCluster) {
			f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK})
			var rec Record
			cm := f.maps["web/kest-record-web"]
			_ = json.Unmarshal([]byte(cm.Data[recordKey]), &rec)
			rec.Deploy = "Web"
			body, _ := json.Marshal(rec)
			cm.Data[recordKey] = string(body)
		}},
		{name: "a ConfigMap of that name that isn't a record", app: "web", want: "isn't a kest record", setup: func(_ *config.Config, f *fakeCluster) {
			f.maps["web/kest-record-web"] = &recordConfigMap{Data: map[string]string{"k": "v"}}
		}},
		{name: "the manifests define the record's name", app: "taken", want: "rename it", setup: func(*config.Config, *fakeCluster) {}},
	} {
		cfg, f := recordFixture(t)
		tc.setup(cfg, f)
		before := fmt.Sprint(f.maps)
		var out bytes.Buffer
		_, err := startManifest(cfg, f, tc.app, &out)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tc.name, err, tc.want)
		}
		if tc.name != "another deploy's record under the same name" && fmt.Sprint(f.maps) != before {
			t.Errorf("%s: the cluster changed", tc.name)
		}
	}
}

func TestRecord_FirstWriteRefusedIsAWarning(t *testing.T) {
	cfg, f := recordFixture(t)
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	f.deny = "apply"
	_ = r.Finish(true, nil)
	if !strings.Contains(out.String(), "warning: web: its record in namespace web wasn't written") || !strings.Contains(out.String(), "Forbidden") {
		t.Errorf("output = %q", out.String())
	}
}

func TestRecord_OvertakenDeployLosesTheWrite(t *testing.T) {
	cfg, f := recordFixture(t)
	f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK, Fingerprint: "v1-old"})
	var out bytes.Buffer
	slow, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	fast.rec.Fingerprint = "v1-newer"
	_ = fast.Finish(true, nil)
	_ = slow.Finish(true, nil)
	if got := f.record("web", "web"); got.Fingerprint != "v1-newer" {
		t.Errorf("the overtaken deploy's record won: %+v", got)
	}
	if !strings.Contains(out.String(), "wasn't written") {
		t.Errorf("no warning for the lost write: %q", out.String())
	}
}

// With no record at the start there is no resourceVersion to carry, so one that appeared meanwhile is checked before the final write.
func TestRecord_FirstDeployFindsARecordAtTheEnd(t *testing.T) {
	cfg, f := recordFixture(t)
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	f.put("web", Record{Project: "github.com/example/other", Deploy: "web", Result: ResultOK, Fingerprint: "v1-theirs"})
	_ = r.Finish(true, nil)
	if got := f.record("web", "web"); got.Fingerprint != "v1-theirs" {
		t.Errorf("another project's record was written over: %+v", got)
	}
	if !strings.Contains(out.String(), "something else created ConfigMap kest-record-web") {
		t.Errorf("output = %q", out.String())
	}

	// This deploy's own, from a run that finished first: written over, with its resourceVersion.
	cfg, f = recordFixture(t)
	r, err = startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK, Fingerprint: "v1-earlier"})
	_ = r.Finish(true, nil)
	if got := f.record("web", "web"); got.Fingerprint != "v1-new" {
		t.Errorf("record = %+v", got)
	}
}

func TestRecord_UnplacedWritesNothing(t *testing.T) {
	cfg, f := recordFixture(t)
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Finish(true, nil)
	if len(f.maps) != 0 {
		t.Errorf("an unplaced deploy wrote %v", f.maps)
	}
}

// A record left where the placement used to be would be believed again if the placement went back.
func TestRecord_RetiresARecordLeftBehind(t *testing.T) {
	cfg, f := recordFixture(t)
	f.put("one", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK, Fingerprint: "v1-old"})
	// Not this project's, so not this deploy's to retire.
	f.put("two", Record{Project: "github.com/example/other", Deploy: "two", Result: ResultOK})
	cfg.RecordNamespace = "records"
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "two", &out)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Finish(true, nil)
	if got := f.record("one", "two"); got.Result != ResultOff || got.Fingerprint != "v1-old" {
		t.Errorf("record left behind = %+v", got)
	}
	if got := f.record("two", "two"); got.Result != ResultOK {
		t.Errorf("another project's record was touched: %+v", got)
	}
	if got := f.record("records", "two"); got == nil || got.Result != ResultOK {
		t.Errorf("record at the new placement = %+v", got)
	}
}

func TestRecord_Off(t *testing.T) {
	off := false
	cfg, f := recordFixture(t)
	f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK, Fingerprint: "v1-old"})
	cfg.Records = &off
	var out bytes.Buffer
	r, err := startManifest(cfg, f, "web", &out)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Finish(true, nil)
	if got := f.record("web", "web"); got.Result != ResultOff || got.Fingerprint != "v1-old" {
		t.Errorf("record after a deploy with records off = %+v", got)
	}

	// Already off: nothing more to write.
	writes := len(f.calls)
	if _, err := startManifest(cfg, f, "web", &out); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(f.calls[writes:], func(c string) bool { return strings.HasPrefix(c, "apply") }) {
		t.Error("a record already off was written again")
	}

	// A lookup that fails can't tell whether a record exists: warn and go on.
	f.deny = "get configmap"
	out.Reset()
	if _, err := startManifest(cfg, f, "web", &out); err != nil {
		t.Errorf("records off, lookup refused: %v", err)
	}
	if !strings.Contains(out.String(), "warning: couldn't check web") {
		t.Errorf("output = %q", out.String())
	}

	// Manifests kest can't parse don't stop an opted-out deploy.
	f.deny = ""
	out.Reset()
	writeTree(t, cfg.ProjectDir(), map[string]string{"k8s/web/broken.yaml": "kind: [unclosed\n"})
	if _, err := startManifest(cfg, f, "web", &out); err != nil || !strings.Contains(out.String(), "couldn't look for an old record") {
		t.Errorf("records off, unreadable manifests: err = %v, output = %q", err, out.String())
	}

	// Found and can't be retired: stop.
	cfg, f = recordFixture(t)
	f.put("web", Record{Project: cfg.Project, Deploy: "web", Result: ResultOK})
	cfg.Records = &off
	f.deny = "apply"
	if _, err := startManifest(cfg, f, "web", &out); err == nil || !strings.Contains(err.Error(), "can't be retired") {
		t.Errorf("records off, record can't be retired: err = %v", err)
	}
}

func startHelm(f *fakeCluster, name string, d config.Deploy, extra []string, out *bytes.Buffer) (*Recorder, error) {
	r := &Recorder{out: out, kubectl: f.kubectl}
	r.rec = Record{Project: "github.com/example/platform", Repo: "github.com/example/platform", Path: "apps", Deploy: name, Commit: "3f2a9c1e5b7d4a6c8e0f", Fingerprint: "v1-" + strings.Repeat("a", 64), By: "kestci", Version: "2.0.0", Flags: RecordFlags{ExtraArgs: len(extra) > 0}}
	return r, r.startHelm(name, d, extra)
}

func TestRecord_HelmArgs(t *testing.T) {
	f := &fakeCluster{t: t}
	var out bytes.Buffer
	r, err := startHelm(f, "Web", config.Deploy{Chart: "charts/app", Namespace: "web", ReleaseName: "web"}, nil, &out)
	if err != nil {
		t.Fatal(err)
	}
	args := r.HelmArgs()
	if len(args) != 4 || args[0] != "--labels" || args[2] != "--description" {
		t.Fatalf("args = %v", args)
	}
	labels := map[string]string{}
	for _, kv := range strings.Split(args[1], ",") {
		k, v, _ := strings.Cut(kv, "=")
		labels[k] = v
		if len(v) > 63 {
			t.Errorf("label %s is %d characters", k, len(v))
		}
	}
	for k, want := range map[string]string{
		"kest/commit":      "3f2a9c1e5b7d4a6c8e0f",
		"kest/fingerprint": "v1-" + strings.Repeat("a", 60),
		"kest/by":          "kestci",
		"kest/version":     "2.0.0",
		"kest/dirty":       "false",
		"kest/deploy":      "web-" + shortHash("Web", 8),
		"kest/deploy-id":   shortHash("Web", 16),
		"kest/project":     shortHash("github.com/example/platform", 16),
		"kest/extra-args":  "false",
	} {
		if labels[k] != want {
			t.Errorf("label %s = %q, want %q", k, labels[k], want)
		}
	}
	if args[3] != "kest 3f2a9c1e5b7d github.com/example/platform github.com/example/platform/apps" {
		t.Errorf("description = %q", args[3])
	}
	if !strings.Contains(f.calls[0], "owner=helm,name=web") || !strings.Contains(f.calls[0], "--namespace web") {
		t.Errorf("release lookup = %q", f.calls[0])
	}

	// The passthrough flags the record needs are the user's when given.
	r, err = startHelm(f, "web", config.Deploy{Chart: "charts/app"}, []string{"--description=mine"}, &out)
	if err != nil || r.HelmArgs() != nil || !strings.Contains(out.String(), "isn't recorded") {
		t.Errorf("with --description passed through: args %v, err %v, output %q", r.HelmArgs(), err, out.String())
	}
}

func TestRecord_HelmRefusesAnotherOwner(t *testing.T) {
	release := func(version int, deployID, project string) string {
		labels, _ := json.Marshal(map[string]string{"owner": "helm", "version": strconv.Itoa(version), "kest/deploy": "x", "kest/deploy-id": deployID, "kest/project": project})
		return string(labels) + "\n"
	}
	mine, here := shortHash("web", 16), shortHash("github.com/example/platform", 16)
	var out bytes.Buffer
	for _, tc := range []struct{ name, releases, want string }{
		{"no release yet", "", ""},
		{"a release made outside kest", `{"owner":"helm","version":"3"}` + "\n", ""},
		{"this deploy's release", release(2, mine, here), ""},
		{"another deploy's release", release(2, "ffff", here), "belongs to another kest deploy"},
		{"another project's release", release(2, mine, "ffff"), "another project"},
		// Only the newest revision speaks for the release.
		{"an old revision was someone else's", release(1, "ffff", "ffff") + release(10, mine, here), ""},
	} {
		f := &fakeCluster{t: t, releases: tc.releases}
		_, err := startHelm(f, "web", config.Deploy{Chart: "charts/app"}, nil, &out)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}

	f := &fakeCluster{t: t, deny: "get secrets"}
	if _, err := startHelm(f, "web", config.Deploy{Chart: "charts/app"}, nil, &out); err == nil {
		t.Error("a refused release lookup didn't stop the deploy")
	}

	// The lookup goes where helm keeps the release.
	t.Setenv("HELM_NAMESPACE", "from-env")
	t.Setenv("HELM_DRIVER", "configmap")
	f = &fakeCluster{t: t}
	if _, err := startHelm(f, "web", config.Deploy{Chart: "charts/app"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.calls[0], "get configmaps ") || !strings.Contains(f.calls[0], "--namespace from-env") {
		t.Errorf("lookup = %q", f.calls[0])
	}
	if _, err := startHelm(f, "web", config.Deploy{Chart: "charts/app", Namespace: "web"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.calls[1], "--namespace web") {
		t.Errorf("lookup with namespace: set = %q", f.calls[1])
	}
	t.Setenv("HELM_DRIVER", "sql")
	if _, err := startHelm(f, "web", config.Deploy{Chart: "charts/app"}, nil, &out); err == nil || !strings.Contains(err.Error(), "HELM_DRIVER=sql") {
		t.Errorf("HELM_DRIVER=sql: err = %v", err)
	}
	t.Setenv("HELM_DRIVER", "")

	// Helm follows these to another cluster; kubectl, which does the lookup, doesn't.
	t.Setenv("HELM_KUBECONTEXT", "eks-dev")
	if _, err := startHelm(f, "web", config.Deploy{Chart: "charts/app"}, nil, &out); err == nil || !strings.Contains(err.Error(), "HELM_KUBECONTEXT") {
		t.Errorf("HELM_KUBECONTEXT with no context from config: err = %v", err)
	}
	// An explicit --kube-context from config beats the variable.
	r := &Recorder{out: &out, kubectl: f.kubectl, cluster: []string{"--context", "my-cluster"}}
	r.rec = Record{Project: "p", Deploy: "web"}
	if err := r.startHelm("web", config.Deploy{Chart: "charts/app"}, nil); err != nil {
		t.Errorf("HELM_KUBECONTEXT with a context from config: %v", err)
	}
	t.Setenv("HELM_KUBEAPISERVER", "https://other.example")
	if err := r.startHelm("web", config.Deploy{Chart: "charts/app"}, nil); err == nil || !strings.Contains(err.Error(), "HELM_KUBEAPISERVER") {
		t.Errorf("HELM_KUBEAPISERVER: err = %v", err)
	}
}

// A project with no name yet writes no project label, so naming it later isn't read as a different project.
func TestRecord_HelmUnnamedProject(t *testing.T) {
	var out bytes.Buffer
	f := &fakeCluster{t: t}
	r := &Recorder{out: &out, kubectl: f.kubectl}
	r.rec = Record{Deploy: "web", Commit: "c0ffee"}
	if err := r.startHelm("web", config.Deploy{Chart: "charts/app"}, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.HelmArgs()[1], "kest/project") {
		t.Errorf("labels = %s", r.HelmArgs()[1])
	}
	if r.HelmArgs()[3] != "kest c0ffee" {
		t.Errorf("description = %q", r.HelmArgs()[3])
	}
}

func TestHelmArgs_RecordGoesAheadOfPassthrough(t *testing.T) {
	d := config.Deploy{Chart: "charts/app", Target: "dev"}
	args := helmArgs("web", d, Resolution{}, ActionApply, append([]string{"--labels", "kest/by=kest"}, "--set", "a=b"))
	if i, j := slices.Index(args, "--labels"), slices.Index(args, "--set"); i < 0 || j < i {
		t.Errorf("args = %v", args)
	}
}
