package deploy

import (
	"reflect"
	"testing"
	"time"
)

func snapAt(pvc, name string, day int, ready bool) snapInfo {
	return snapInfo{Name: name, Namespace: "apps", PVC: pvc, Ready: ready, Created: time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC)}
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
	del, orphaned := planRetention(snaps, map[string]bool{"apps/data": true, "apps/logs": true}, 2)
	if got, want := names(del), []string{"data-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("delete: got %v, want %v", got, want)
	}
	if len(orphaned) != 0 {
		t.Errorf("orphaned: got %v", orphaned)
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
	del, _ := planRetention(snaps, map[string]bool{"apps/data": true}, 2)
	if got, want := names(del), []string{"data-2-failed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("delete: got %v, want %v", got, want)
	}
}

func TestPlanRetention_OrphanedPVCKeepsEverything(t *testing.T) {
	snaps := []snapInfo{
		snapAt("gone", "gone-1", 1, true),
		snapAt("gone", "gone-2", 2, true),
		snapAt("gone", "gone-3", 3, true),
	}
	del, orphaned := planRetention(snaps, map[string]bool{"apps/data": true}, 1)
	if len(del) != 0 {
		t.Errorf("delete: got %v, want none", names(del))
	}
	if orphaned["apps/gone"] != 3 {
		t.Errorf("orphaned: got %v", orphaned)
	}
}

func TestPlanRetention_ZeroKeepsAll(t *testing.T) {
	snaps := []snapInfo{snapAt("data", "data-1", 1, true), snapAt("data", "data-2", 2, true)}
	if del, _ := planRetention(snaps, map[string]bool{"apps/data": true}, 0); len(del) != 0 {
		t.Errorf("delete: got %v, want none", names(del))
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
