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

// planRetention picks the snapshots to delete so each PVC keeps its newest keep ready ones.
// A snapshot that never became ready doesn't count toward keep, and goes once a newer ready one exists.
// Snapshots of a PVC that no longer exists may be the last copy of its data, so they are all kept and counted in orphaned.
func planRetention(snaps []snapInfo, livePVCs map[string]bool, keep int) (del []snapInfo, orphaned map[string]int) {
	orphaned = map[string]int{}
	if keep <= 0 {
		return nil, orphaned
	}
	groups := map[string][]snapInfo{}
	for _, s := range snaps {
		if s.PVC == "" {
			continue
		}
		key := s.Namespace + "/" + s.PVC
		if !livePVCs[key] {
			orphaned[key]++
			continue
		}
		groups[key] = append(groups[key], s)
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
					del = append(del, s)
				}
			case ready > 0:
				del = append(del, s)
			}
		}
	}
	return del, orphaned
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
	live := map[string]bool{}
	for _, pvc := range pvcs {
		live[pvc.Namespace+"/"+pvc.Name] = true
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

	del, orphaned := planRetention(snaps, live, keep)
	orphanKeys := make([]string, 0, len(orphaned))
	for k := range orphaned {
		orphanKeys = append(orphanKeys, k)
	}
	sort.Strings(orphanKeys)
	for _, k := range orphanKeys {
		p("snapshot: keeping all %d of %s (PVC no longer exists)\n", orphaned[k], k)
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
