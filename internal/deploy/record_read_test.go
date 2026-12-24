package deploy

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

// readCluster stands in for kubectl on the read side: record ConfigMaps by namespace, helm revisions by release.
type readCluster struct {
	t       *testing.T
	records map[string][]Record
	// revisions are a release's label maps; descriptions go by revision number.
	revisions    []map[string]string
	descriptions map[string]string
	// fail maps a substring of a call to the stderr it fails with.
	fail  map[string]string
	calls []string
}

func (c *readCluster) kubectl(args []string, _ []byte) (string, string, error) {
	call := strings.Join(args, " ")
	c.calls = append(c.calls, call)
	for part, stderr := range c.fail {
		if strings.Contains(call, part) {
			return "", stderr, errors.New("exit status 1")
		}
	}
	flag := func(name string) string {
		for i, a := range args {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	switch {
	case args[1] == "configmaps":
		var list struct {
			Items []recordConfigMap `json:"items"`
		}
		for _, rec := range c.records[flag("--namespace")] {
			body, _ := json.Marshal(rec)
			cm := recordConfigMap{Data: map[string]string{recordKey: string(body)}}
			cm.Metadata.Name = recordName(rec.Deploy)
			list.Items = append(list.Items, cm)
		}
		out, _ := json.Marshal(list)
		return string(out), "", nil
	case args[1] == "secrets" && args[2] == "-l":
		var lines []string
		for _, labels := range c.revisions {
			line, _ := json.Marshal(labels)
			lines = append(lines, string(line))
		}
		return strings.Join(lines, "\n"), "", nil
	case args[1] == "secrets":
		revision := args[2][strings.LastIndex(args[2], ".v")+2:]
		description, ok := c.descriptions[revision]
		if !ok {
			return "", "", nil
		}
		return storedRelease(c.t, description, true), "", nil
	}
	c.t.Fatalf("unexpected kubectl %v", args)
	return "", "", nil
}

// storedRelease encodes a release the way helm stores one, and the way kubectl prints a Secret's data when asked.
func storedRelease(t *testing.T, description string, secret bool) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": "grafana", "info": map[string]string{"description": description}})
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	if _, err := zw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	out := base64.StdEncoding.EncodeToString(zipped.Bytes())
	if secret {
		out = base64.StdEncoding.EncodeToString([]byte(out))
	}
	return out
}

func readFixture(t *testing.T) (*config.Config, *readCluster, *recordReader) {
	t.Helper()
	for _, env := range []string{"HELM_DRIVER", "HELM_NAMESPACE", "HELM_KUBEAPISERVER", "HELM_KUBECONTEXT"} {
		t.Setenv(env, "")
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"k8s/web/10-deployment.yaml": "kind: Deployment\nmetadata:\n  name: web\n  namespace: web\n",
		"k8s/api/10-deployment.yaml": "kind: Deployment\nmetadata:\n  name: api\n  namespace: web\n",
		"k8s/db/10-statefulset.yaml": "kind: StatefulSet\nmetadata:\n  name: db\n  namespace: db\n",
		"k8s/two/a.yaml":             "kind: ConfigMap\nmetadata:\n  name: a\n  namespace: one\n",
		"k8s/two/b.yaml":             "kind: ConfigMap\nmetadata:\n  name: b\n  namespace: two\n",
	})
	off := false
	cfg := &config.Config{
		Project: "github.com/example/platform",
		Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")},
		Targets: map[string]config.TargetConfig{"dev": {Cluster: "eks-dev"}},
		Deploys: map[string]config.Deploy{
			"web":     {Target: "dev", Manifests: "k8s/web"},
			"api":     {Target: "dev", Manifests: "k8s/api"},
			"db":      {Target: "dev", Manifests: "k8s/db"},
			"two":     {Target: "dev", Manifests: "k8s/two"},
			"quiet":   {Target: "dev", Manifests: "k8s/web", Records: &off},
			"grafana": {Target: "dev", Chart: "grafana", Repo: "https://charts.example.com", Version: "8.0.0", Namespace: "monitoring"},
			"latest":  {Target: "dev", Chart: "loki", Repo: "https://charts.example.com", Namespace: "monitoring"},
		},
	}
	c := &readCluster{t: t, records: map[string][]Record{}, descriptions: map[string]string{}, fail: map[string]string{}}
	r := newRecordReader(cfg, func(string) (targetCluster, error) {
		return targetCluster{kubectl: c.kubectl, args: []string{"--context", "eks-dev"}}, nil
	})
	r.fp, r.fpErr = &Fingerprinter{cfg: cfg, project: cfg}, nil
	return cfg, c, r
}

func (r *recordReader) fingerprint(t *testing.T, name string) string {
	t.Helper()
	fp, err := r.fp.Of(name)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func TestReadRecords_Manifest(t *testing.T) {
	cfg, c, r := readFixture(t)
	good := Record{Schema: RecordSchema, Project: cfg.Project, Deploy: "web", Result: ResultOK, Fingerprint: r.fingerprint(t, "web"), Commit: "c0ffee"}
	with := func(edit func(*Record)) Record {
		rec := good
		edit(&rec)
		return rec
	}
	for _, tc := range []struct {
		name   string
		record *Record
		want   string
	}{
		{"matching", &good, ""},
		{"none", nil, "no record"},
		{"other inputs", ptr(with(func(r *Record) { r.Fingerprint = "v1-old" })), "inputs changed"},
		{"failed", ptr(with(func(r *Record) { r.Result = ResultFailed })), "last deploy failed"},
		{"interrupted", ptr(with(func(r *Record) { r.Result = ResultAttempting })), "last deploy didn't finish"},
		{"retired", ptr(with(func(r *Record) { r.Result = ResultOff })), "deployed since with records off"},
		{"passthrough arguments", ptr(with(func(r *Record) { r.Flags.ExtraArgs = true })), "last deployed with passthrough arguments"},
		{"rollback", ptr(with(func(r *Record) { r.Flags.Rollback = 40 })), "last deploy rolled back to generation 40, not what git builds"},
		{"--only", ptr(with(func(r *Record) { r.Flags.Only = []string{"web.yaml"} })), "last deployed with --only"},
		{"newer schema", ptr(with(func(r *Record) { r.Schema = RecordSchema + 1 })), "record was written by a newer kest"},
		{"another project", ptr(with(func(r *Record) { r.Project = "github.com/example/other" })), `record written by project "github.com/example/other"`},
		{"no fingerprint", ptr(with(func(r *Record) { r.Fingerprint = "" })), "record has no fingerprint"},
		// A project that had no name when it recorded still owns its records.
		{"unnamed project", ptr(with(func(r *Record) { r.Project = "" })), ""},
	} {
		c.records["web"] = nil
		if tc.record != nil {
			c.records["web"] = []Record{*tc.record}
		}
		r.lists = map[string]recordList{}
		if got := r.status("web"); got.Reason != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, got.Reason, tc.want)
		}
	}

	c.records["web"] = []Record{good}
	r.lists = map[string]recordList{}
	if got := r.status("web"); got.Changed() || got.Record == nil || got.Record.Commit != "c0ffee" {
		t.Errorf("status = %+v", got)
	}
}

func ptr[T any](v T) *T { return &v }

func TestReadRecords_NeverReadsAsUnchangedWithoutARecord(t *testing.T) {
	_, c, r := readFixture(t)
	for name, want := range map[string]string{
		"two":    "no record (unplaced)",
		"quiet":  "records off",
		"latest": "no record",
	} {
		if got := r.status(name); got.Reason != want || got.Off != (name == "quiet") {
			t.Errorf("%s: %+v, want reason %q", name, got, want)
		}
	}
	// Records off asks the cluster nothing.
	for _, call := range c.calls {
		if strings.Contains(call, "configmaps") {
			t.Errorf("unexpected read: %s", call)
		}
	}
}

func TestReadRecords_OneListPerNamespace(t *testing.T) {
	cfg, c, r := readFixture(t)
	c.records["web"] = []Record{
		{Schema: RecordSchema, Project: cfg.Project, Deploy: "web", Result: ResultOK, Fingerprint: r.fingerprint(t, "web")},
		{Schema: RecordSchema, Project: cfg.Project, Deploy: "api", Result: ResultOK, Fingerprint: r.fingerprint(t, "api")},
	}
	for _, name := range []string{"web", "api"} {
		if got := r.status(name); got.Changed() {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if len(c.calls) != 1 || !strings.Contains(c.calls[0], "get configmaps -l kest/record=true --namespace web") || !strings.HasSuffix(c.calls[0], "--context eks-dev") {
		t.Errorf("calls = %v", c.calls)
	}
}

func TestReadRecords_Failures(t *testing.T) {
	_, c, r := readFixture(t)
	// Forbidden is about one namespace: the next is still asked.
	c.fail["--namespace web"] = `Error from server (Forbidden): configmaps is forbidden: User "ci" cannot list resource "configmaps" in the namespace "web"`
	if got := r.status("web"); !strings.HasPrefix(got.Reason, "not allowed to read it:") {
		t.Errorf("forbidden: %+v", got)
	}
	if got := r.status("db"); got.Reason != "no record" {
		t.Errorf("after a forbidden namespace: %+v", got)
	}

	// Anything else is the cluster: its other deploys aren't asked, and none reads as unchanged.
	c.fail["--namespace db"] = "E1205 memcache.go:381] couldn't get current server API group list\nUnable to connect to the server: dial tcp: i/o timeout\n"
	r.lists = map[string]recordList{}
	before := len(c.calls)
	for _, name := range []string{"db", "web", "grafana"} {
		if got := r.status(name); got.Reason != "can't read target dev: Unable to connect to the server: dial tcp: i/o timeout" {
			t.Errorf("%s unreachable: %+v", name, got)
		}
	}
	if len(c.calls) != before+1 {
		t.Errorf("an unreachable target was asked %d times", len(c.calls)-before)
	}
}

func TestReadRecords_Helm(t *testing.T) {
	_, c, r := readFixture(t)
	fp := labelFingerprint(r.fingerprint(t, "grafana"))
	if len(fp) != 63 {
		t.Fatalf("label fingerprint is %d characters", len(fp))
	}
	revision := func(version, status, fingerprint string) map[string]string {
		return map[string]string{
			"version": version, "status": status,
			"kest/deploy": "grafana", "kest/deploy-id": shortHash("grafana", 16), "kest/project": shortHash("github.com/example/platform", 16),
			"kest/fingerprint": fingerprint, "kest/commit": "c0ffee", "kest/at": "1767261845", "kest/by": "kestci", "kest/version": "2.0.0", "kest/extra-args": "false",
		}
	}
	const mine = "kest c0ffee github.com/example/platform"
	for _, tc := range []struct {
		name         string
		revisions    []map[string]string
		descriptions map[string]string
		want         string
	}{
		{"never deployed", nil, nil, "no record"},
		{"matching", []map[string]string{revision("1", "superseded", "v1-old"), revision("2", "deployed", fp)}, map[string]string{"2": mine}, ""},
		// Outside a repo and with no project: name, the description is the marker alone.
		{"bare marker", []map[string]string{revision("1", "deployed", fp)}, map[string]string{"1": "kest"}, ""},
		{"other inputs", []map[string]string{revision("1", "deployed", "v1-old")}, map[string]string{"1": mine}, "inputs changed"},
		// The labels carry forward onto an upgrade kest didn't make; the description doesn't.
		{"upgraded outside kest", []map[string]string{revision("1", "superseded", fp), revision("2", "deployed", fp)}, map[string]string{"1": mine, "2": "Upgrade complete"}, "release was upgraded outside kest"},
		{"rolled back to kest's", []map[string]string{revision("1", "superseded", fp), revision("2", "failed", "v1-bad"), revision("3", "deployed", fp)}, map[string]string{"1": mine, "3": "Rollback to 1"}, ""},
		{"rolled back to another's", []map[string]string{revision("1", "superseded", fp), revision("2", "deployed", fp)}, map[string]string{"1": "Upgrade complete", "2": "Rollback to 1"}, "release was upgraded outside kest"},
		{"rolled back past history", []map[string]string{revision("9", "deployed", fp)}, map[string]string{"9": "Rollback to 1"}, "release revision 1 is gone, so who made it can't be told"},
		{"failed", []map[string]string{revision("1", "deployed", fp), revision("2", "failed", fp)}, map[string]string{"1": mine, "2": mine}, "last deploy failed"},
		{"interrupted", []map[string]string{revision("1", "pending-upgrade", fp)}, nil, "last deploy didn't finish"},
		{"uninstalled", []map[string]string{revision("1", "uninstalled", fp)}, nil, "release was uninstalled"},
		{"not kest's", []map[string]string{{"version": "1", "status": "deployed"}}, nil, "release wasn't deployed by kest"},
		{"another deploy's", []map[string]string{{"version": "1", "status": "deployed", "kest/deploy": "other", "kest/deploy-id": shortHash("other", 16)}}, nil, `release belongs to deploy "other"`},
	} {
		c.revisions, c.descriptions = tc.revisions, tc.descriptions
		got := r.status("grafana")
		if got.Reason != tc.want {
			t.Errorf("%s: reason = %q, want %q", tc.name, got.Reason, tc.want)
		}
		if tc.name == "matching" && (got.Record == nil || got.Record.At != "2026-01-01T10:04:05Z" || got.Record.By != "kestci" || got.Record.Commit != "c0ffee") {
			t.Errorf("matching: record = %+v", got.Record)
		}
	}
	for _, call := range c.calls {
		if !strings.Contains(call, "--namespace monitoring") {
			t.Errorf("read outside the release's namespace: %s", call)
		}
	}

	t.Setenv("HELM_DRIVER", "sql")
	if got := r.status("grafana"); !strings.Contains(got.Reason, "HELM_DRIVER=sql") {
		t.Errorf("unsupported driver: %+v", got)
	}
}

func TestDecodeReleaseDescription(t *testing.T) {
	for _, secret := range []bool{true, false} {
		got, err := decodeReleaseDescription(storedRelease(t, "kest c0ffee", secret))
		if err != nil || got != "kest c0ffee" {
			t.Errorf("secret=%v: %q, %v", secret, got, err)
		}
	}
	if _, err := decodeReleaseDescription("not a release"); err == nil {
		t.Error("garbage decoded")
	}
}

func TestChangedSinceApplied(t *testing.T) {
	records := []RecordStatus{{Name: "api"}, {Name: "db", Reason: "no record"}, {Name: "web", Reason: "inputs changed"}}
	sel, err := changedSinceApplied([]string{"api", "db", "web"}, records)
	if err != nil || strings.Join(sel.Names, ",") != "db,web" {
		t.Fatalf("names = %v, err = %v", sel.Names, err)
	}
	if got, want := strings.Join(sel.Notes(), "\n"), "db: no record\nweb: inputs changed"; got != want {
		t.Errorf("notes = %q, want %q", got, want)
	}

	sel, err = changedSinceApplied([]string{"api"}, records[:1])
	if err != nil || len(sel.Names) != 0 || fmt.Sprint(sel.Notes()) != "[no deploys changed since they were last applied]" {
		t.Errorf("unchanged: %+v, %v, notes %v", sel, err, sel.Notes())
	}

	// A deploy that keeps no record can't be called changed or unchanged.
	_, err = changedSinceApplied([]string{"api", "quiet"}, append(records[:1:1], RecordStatus{Name: "quiet", Off: true, Reason: "records off"}))
	if err == nil || !strings.Contains(err.Error(), "records: false): quiet") {
		t.Errorf("err = %v", err)
	}
}

func TestPrintRows_Records(t *testing.T) {
	rows := []Row{
		{Name: "web", Kind: "manifest", Target: "dev", Source: "k8s/web", Record: "web", Status: &RecordStatus{Name: "web", Record: &Record{At: "2026-01-15T10:04:05Z", Commit: "3f2a9c1e4b5d6a7f8091", By: "kestci", Version: "2.0.0", Dirty: true}}},
		{Name: "db", Kind: "manifest", Target: "dev", Source: "k8s/db", Record: "db", Status: &RecordStatus{Name: "db", Reason: "no record"}},
	}
	var b bytes.Buffer
	PrintRows(&b, rows)
	for _, want := range []string{
		"RECORD  DIRTY  LAST DEPLOY           COMMIT         BY            CHANGED",
		"web   manifest  dev     -          k8s/web  -        web            2026-01-15T10:04:05Z  3f2a9c1e4b5d*  kestci 2.0.0  no",
		"db    manifest  dev     -          k8s/db   -        db             -                     -              -             no record",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("table missing %q:\n%s", want, b.String())
		}
	}
}
