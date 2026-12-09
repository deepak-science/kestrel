package deploy

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
)

func day(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }

func snapAt(pvc, name string, d int, ready bool) snapInfo {
	return snapInfo{Name: name, Namespace: "apps", PVC: pvc, Ready: ready, Created: day(d)}
}

func names(snaps []snapInfo) []string {
	var out []string
	for _, s := range snaps {
		out = append(out, s.Name)
	}
	return out
}

func TestPlanRetention_KeepsNewestReadyPerPVC(t *testing.T) {
	snaps := []snapInfo{
		snapAt("data", "data-1", 1, true),
		snapAt("data", "data-2", 2, true),
		snapAt("data", "data-3", 3, true),
		snapAt("logs", "logs-1", 1, true),
		snapAt("logs", "logs-2", 2, true),
	}
	plan := planRetention(snaps, map[string]time.Time{"apps/data": day(0), "apps/logs": day(0)}, 2)
	if got, want := names(plan.Delete), []string{"data-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("delete: got %v, want %v", got, want)
	}
	if len(plan.Orphaned) != 0 || len(plan.Earlier) != 0 {
		t.Errorf("kept aside: orphaned %v, earlier %v", plan.Orphaned, plan.Earlier)
	}
}

// A snapshot that never became ready takes no keep slot, and is only deleted once a newer ready one exists.
func TestPlanRetention_FailedSnapshots(t *testing.T) {
	snaps := []snapInfo{
		snapAt("data", "data-1", 1, true),
		snapAt("data", "data-2-failed", 2, false),
		snapAt("data", "data-3", 3, true),
		snapAt("data", "data-4-pending", 4, false),
	}
	plan := planRetention(snaps, map[string]time.Time{"apps/data": day(0)}, 2)
	if got, want := names(plan.Delete), []string{"data-2-failed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("delete: got %v, want %v", got, want)
	}
}

func TestPlanRetention_OrphanedPVCKeepsEverything(t *testing.T) {
	snaps := []snapInfo{
		snapAt("gone", "gone-1", 1, true),
		snapAt("gone", "gone-2", 2, true),
		snapAt("gone", "gone-3", 3, true),
	}
	plan := planRetention(snaps, map[string]time.Time{"apps/data": day(0)}, 1)
	if len(plan.Delete) != 0 {
		t.Errorf("delete: got %v, want none", names(plan.Delete))
	}
	if plan.Orphaned["apps/gone"] != 3 {
		t.Errorf("orphaned: got %v", plan.Orphaned)
	}
}

// Snapshots taken before a PVC was recreated under the same name are of the old volume, so they are kept and take no slot.
func TestPlanRetention_RecreatedPVC(t *testing.T) {
	snaps := []snapInfo{
		snapAt("data", "data-old-1", 1, true),
		snapAt("data", "data-old-2", 2, true),
		snapAt("data", "data-new-1", 5, true),
		snapAt("data", "data-new-2", 6, true),
	}
	plan := planRetention(snaps, map[string]time.Time{"apps/data": day(4)}, 1)
	if got, want := names(plan.Delete), []string{"data-new-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("delete: got %v, want %v", got, want)
	}
	if plan.Earlier["apps/data"] != 2 {
		t.Errorf("earlier: got %v", plan.Earlier)
	}
}

func TestPlanRetention_ZeroKeepsAll(t *testing.T) {
	snaps := []snapInfo{snapAt("data", "data-1", 1, true), snapAt("data", "data-2", 2, true)}
	if plan := planRetention(snaps, map[string]time.Time{"apps/data": day(0)}, 0); len(plan.Delete) != 0 {
		t.Errorf("delete: got %v, want none", names(plan.Delete))
	}
}

func TestRetentionSkip(t *testing.T) {
	manifest := config.Deploy{Manifests: "k8s/app", Target: "dev"}
	helm := config.Deploy{Chart: "charts/app", Target: "dev"}
	waited := Policy{Wait: time.Minute}
	cases := map[string]struct {
		d      config.Deploy
		pol    Policy
		extra  []string
		result *ExecResult
		want   string
	}{
		"verified rollout":      {manifest, waited, nil, &ExecResult{}, ""},
		"wait off":              {manifest, Policy{}, nil, &ExecResult{}, "wasn't checked"},
		"negative wait":         {manifest, Policy{Wait: -time.Second}, nil, &ExecResult{}, "wasn't checked"},
		"--only":                {manifest, Policy{Wait: time.Minute, Only: []string{"web.yaml"}}, nil, &ExecResult{}, "part of the deploy"},
		"unready workload":      {manifest, waited, nil, &ExecResult{Unready: []string{"apps/daemonset/agent"}}, "not ready: apps/daemonset/agent"},
		"manifest dry run":      {manifest, waited, []string{"--dry-run=server"}, &ExecResult{}, "dry run"},
		"helm waits on its own": {helm, Policy{}, nil, &ExecResult{}, ""},
		"helm dry run":          {helm, Policy{}, []string{"--dry-run"}, &ExecResult{}, "dry run"},
		"helm atomic off":       {helm, Policy{}, []string{"--atomic=false"}, &ExecResult{}, "turned off"},
		"helm wait off":         {helm, Policy{}, []string{"--wait=false"}, &ExecResult{}, "turned off"},
	}
	for name, c := range cases {
		got := RetentionSkip(c.d, c.pol, c.extra, c.result)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestParseKubeList_SnapshotFields(t *testing.T) {
	l, err := parseKubeList([]byte(`{"kind":"VolumeSnapshotList","items":[{
		"metadata":{"name":"data-kest-20261111-142530","namespace":"apps","creationTimestamp":"2026-11-11T14:25:30Z"},
		"spec":{"volumeSnapshotClassName":"csi-default","source":{"persistentVolumeClaimName":"data"}},
		"status":{"readyToUse":true}}]}`))
	if err != nil || len(l.Items) != 1 {
		t.Fatalf("parse: %v, %d items", err, len(l.Items))
	}
	it := l.Items[0]
	if it.Spec.Source.PersistentVolumeClaimName != "data" || it.Spec.VolumeSnapshotClassName != "csi-default" || !it.Status.ReadyToUse {
		t.Errorf("fields: %+v", it)
	}
	if !it.Metadata.CreationTimestamp.Equal(time.Date(2026, 11, 11, 14, 25, 30, 0, time.UTC)) || it.Metadata.DeletionTimestamp != nil {
		t.Errorf("timestamps: %v %v", it.Metadata.CreationTimestamp, it.Metadata.DeletionTimestamp)
	}
}
