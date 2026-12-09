package deploy

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

type snapInfo struct {
	Name, Namespace, PVC, Class string
	Ready                       bool
	Created                     time.Time
}

type retentionPlan struct {
	Delete []snapInfo
	// Orphaned counts kept snapshots per namespace/PVC whose PVC no longer exists.
	Orphaned map[string]int
	// Earlier counts kept snapshots per namespace/PVC taken before the current PVC of that name was created.
	Earlier map[string]int
}

// planRetention picks the snapshots to delete so each PVC keeps its newest keep ready ones.
// A snapshot that never became ready doesn't count toward keep, and goes once a newer ready one exists.
// Snapshots of a volume that is gone may be the last copy of its data, so they are all kept: the PVC was deleted, or was recreated under the same name after the snapshot was taken.
// livePVCs maps namespace/name to the PVC's creation time.
func planRetention(snaps []snapInfo, livePVCs map[string]time.Time, keep int) retentionPlan {
	plan := retentionPlan{Orphaned: map[string]int{}, Earlier: map[string]int{}}
	if keep <= 0 {
		return plan
	}
	groups := map[string][]snapInfo{}
	for _, s := range snaps {
		if s.PVC == "" {
			continue
		}
		key := s.Namespace + "/" + s.PVC
		switch pvcCreated, ok := livePVCs[key]; {
		case !ok:
			plan.Orphaned[key]++
		case s.Created.Before(pvcCreated):
			plan.Earlier[key]++
		default:
			groups[key] = append(groups[key], s)
		}
	}

	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := groups[k]
		sort.Slice(g, func(i, j int) bool {
			if !g[i].Created.Equal(g[j].Created) {
				return g[i].Created.After(g[j].Created)
			}
			return g[i].Name > g[j].Name
		})
		ready := 0
		for _, s := range g {
			switch {
			case s.Ready:
				ready++
				if ready > keep {
					plan.Delete = append(plan.Delete, s)
				}
			case ready > 0:
				plan.Delete = append(plan.Delete, s)
			}
		}
	}
	return plan
}

func sortedCountKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// RetentionSkip says why a successful apply shouldn't be followed by pruning, or "" when it may.
// Pruning treats the newest snapshots as the ones worth keeping, which only holds once the apply is shown to have left the app healthy.
func RetentionSkip(d config.Deploy, pol Policy, extra []string, result *ExecResult) string {
	if isDryRun(extra) {
		return "the apply was a dry run"
	}
	// Helm applies wait on their own (--atomic), unless a passthrough flag turns that off.
	if d.Kind() != config.DeployManifest {
		for _, a := range extra {
			if a == "--atomic=false" || a == "--wait=false" {
				return "helm's rollout wait was turned off (" + a + ")"
			}
		}
		return ""
	}
	if pol.Wait <= 0 {
		return "the rollout wasn't checked (--wait is off)"
	}
	if len(pol.Only) > 0 {
		// Snapshots cover the whole deploy's namespace; the wait covered only the named files.
		return "--only checked the rollout of part of the deploy"
	}
	if result != nil && len(result.Unready) > 0 {
		return "not ready: " + strings.Join(result.Unready, ", ")
	}
	return ""
}

// PruneSnapshots deletes the deploy's kest-labeled snapshots beyond the newest keep ready ones per PVC.
// It looks in the same namespaces Snapshot does and never touches snapshots without both kest labels.
func PruneSnapshots(cfg *config.Config, name string, d config.Deploy, res Resolution, pol Policy, keep int) error {
	if err := d.Validate(name); err != nil {
		return err
	}
	if keep <= 0 {
		return nil
	}
	out := pol.out()
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	opts := runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}
	if pol.PrintContext {
		printContext(out, name, d, res, pol)
	}

	namespaces, err := snapshotNamespaces(d, res, opts)
	if err != nil {
		return err
	}
	pvcs, err := listPVCs(namespaces, res, opts)
	if err != nil {
		return err
	}
	live := map[string]time.Time{}
	for _, pvc := range pvcs {
		live[pvc.Namespace+"/"+pvc.Name] = pvc.Created
	}

	selector := managedByLabel + "=kest," + DeployLabel + "=" + name
	var snaps []snapInfo
	for _, ns := range namespaces {
		l, err := kubectlList([]string{"get", "volumesnapshot", "--namespace", ns, "--selector", selector}, res, opts)
		if err != nil {
			return fmt.Errorf("list VolumeSnapshots in %s: %w", ns, err)
		}
		for _, it := range l.Items {
			if it.Metadata.DeletionTimestamp != nil {
				continue
			}
			snaps = append(snaps, snapInfo{
				Name:      it.Metadata.Name,
				Namespace: ns,
				PVC:       it.Spec.Source.PersistentVolumeClaimName,
				Class:     it.Spec.VolumeSnapshotClassName,
				Ready:     it.Status.ReadyToUse,
				Created:   it.Metadata.CreationTimestamp,
			})
		}
	}

	plan := planRetention(snaps, live, keep)
	del := plan.Delete
	for _, k := range sortedCountKeys(plan.Orphaned) {
		p("snapshot: keeping all %d of %s (PVC no longer exists)\n", plan.Orphaned[k], k)
	}
	for _, k := range sortedCountKeys(plan.Earlier) {
		p("snapshot: keeping all %d of %s taken before the PVC was recreated\n", plan.Earlier[k], k)
	}
	if len(del) == 0 {
		p("snapshot: keep %d per volume, nothing to delete\n\n", keep)
		return nil
	}

	warnRetainClasses(del, res, opts, p)

	byNS := map[string][]string{}
	var order []string
	for _, s := range del {
		note := ""
		if !s.Ready {
			note = " (never ready)"
		}
		p("snapshot: delete %s/%s%s\n", s.Namespace, s.Name, note)
		if _, ok := byNS[s.Namespace]; !ok {
			order = append(order, s.Namespace)
		}
		byNS[s.Namespace] = append(byNS[s.Namespace], "volumesnapshot/"+s.Name)
	}
	quiet := opts
	quiet.CaptureStdout = true
	quiet.Silent = true
	for _, ns := range order {
		// The storage backend can take a while to release a snapshot; its finalizer finishes the delete.
		args := append([]string{"delete", "--wait=false", "--namespace", ns}, byNS[ns]...)
		if _, err := runner.RunWithOpts("kubectl", append(args, clusterArgs(res)...), quiet); err != nil {
			return fmt.Errorf("delete VolumeSnapshots in %s: %w", ns, err)
		}
	}
	p("snapshot: keep %d per volume, %d deleted\n\n", keep, len(del))
	return nil
}

// warnRetainClasses flags classes whose deletionPolicy leaves the backend snapshot behind when the VolumeSnapshot goes.
func warnRetainClasses(del []snapInfo, res Resolution, opts runner.Options, p func(string, ...any)) {
	vscs, err := kubectlList([]string{"get", "volumesnapshotclass"}, res, opts)
	if err != nil {
		p("warning: couldn't list VolumeSnapshotClasses to check deletionPolicy (%v); a Retain class keeps the data of deleted snapshots\n", err)
		return
	}
	used := map[string]bool{}
	for _, s := range del {
		used[s.Class] = true
	}
	var retain []string
	for _, it := range vscs.Items {
		if used[it.Metadata.Name] && it.DeletionPolicy == "Retain" {
			retain = append(retain, it.Metadata.Name)
		}
	}
	if len(retain) > 0 {
		sort.Strings(retain)
		p("warning: VolumeSnapshotClass %s has deletionPolicy Retain; the storage backend keeps the data of deleted snapshots\n", strings.Join(retain, ", "))
	}
}
