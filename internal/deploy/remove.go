package deploy

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// Removal is what removing an orphaned deploy from a target would delete: a plan, until Run.
type Removal struct {
	Orphan Orphan
	Target string
	// Items is what happens to each object the deploy's inventory lists. Empty for a helm release, which helm uninstalls whole.
	Items []PruneItem

	p   pruner
	rec *Recorder
	// helm runs helm against the target. Nil in a plan for a manifest deploy.
	helm func(args ...string) error
}

// PlanRemove finds what the named deploy left on a target and works out what removing it deletes. Nothing is changed.
// Only a deploy that .kestconfig no longer has on that target can be removed: one still there is deployed, not removed.
// protected are the protected kinds the removal may delete.
func PlanRemove(cfg *config.Config, name, target string, protected []string, pol Policy) (*Removal, error) {
	res, err := Resolve(cfg, target)
	if err != nil {
		return nil, err
	}
	opts := runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}
	rm, err := planRemove(cfg, name, target, protected, targetCluster{kubectl: runnerKubectl(opts), args: clusterArgs(res)})
	if err != nil {
		return nil, err
	}
	rm.helm = func(args ...string) error {
		if res.KubeContext != "" {
			args = append(args, "--kube-context", res.KubeContext)
		}
		if res.Kubeconfig != "" {
			args = append(args, "--kubeconfig", res.Kubeconfig)
		}
		_, err := runner.RunWithOpts("helm", args, opts)
		return err
	}
	return rm, nil
}

func planRemove(cfg *config.Config, name, target string, protected []string, c targetCluster) (*Removal, error) {
	if d, ok := cfg.Deploys[name]; ok && d.Target == target {
		return nil, fmt.Errorf("%s is still a deploy on target %s in .kestconfig; --remove is for what a deleted or moved deploy left behind", name, target)
	}
	for _, kind := range protected {
		if !slices.Contains(config.ProtectedKinds, kind) {
			return nil, fmt.Errorf("--prune-protected: %q is not a protected kind (%s)", kind, strings.Join(config.ProtectedKinds, ", "))
		}
	}
	rep, err := orphans(cfg, target, c)
	if err != nil {
		return nil, err
	}
	var found []Orphan
	for _, o := range rep.Orphans {
		// A helm release carries the deploy's name only in its label-safe form.
		if o.Deploy == name || (o.Release != "" && (o.Release == name || o.Deploy == nameSafe(name))) {
			found = append(found, o)
		}
	}
	switch len(found) {
	case 0:
		msg := fmt.Sprintf("nothing of a deploy named %s was found on target %s: no record of this project's that .kestconfig doesn't account for", name, target)
		if rep.Partial != "" {
			msg += " (" + rep.Partial + ")"
		}
		return nil, errors.New(msg)
	case 1:
	default:
		var where []string
		for _, o := range found {
			where = append(where, o.Namespace)
		}
		return nil, fmt.Errorf("%s left more than one record on target %s, in namespaces %s; delete the ones that are stale by hand, then run this again", name, target, strings.Join(where, ", "))
	}

	rm := &Removal{Orphan: found[0], Target: target}
	if rm.Orphan.Release != "" {
		return rm, nil
	}
	if len(rm.Orphan.Objects) == 0 {
		return nil, fmt.Errorf("%s kept no inventory, so kest can't tell which objects were its own; delete them by hand, then its record: kubectl delete configmap %s --namespace %s", name, recordName(name), rm.Orphan.Namespace)
	}
	// What a deploy still in config applies is not this one's to delete.
	claims, err := targetClaims(cfg, target)
	if err != nil {
		return nil, err
	}
	rm.p = pruner{kubectl: c.kubectl, cluster: c.args, protected: protected, claims: claims, optIn: "--prune-protected KIND"}
	rm.rec = &Recorder{kubectl: c.kubectl, cluster: c.args}
	rm.Items = rm.p.plan(rm.Orphan.Objects)
	return rm, nil
}

// Print says what Run would do.
func (rm *Removal) Print(out io.Writer) {
	if rm.Orphan.Release != "" {
		where := "the kube context's namespace"
		if rm.Orphan.Namespace != "" {
			where = "namespace " + rm.Orphan.Namespace
		}
		_, _ = fmt.Fprintf(out, "helm release %s in %s would be uninstalled\n", rm.Orphan.Release, where)
		return
	}
	printPrune(out, rm.Items, true)
	if rm.left() == 0 {
		_, _ = fmt.Fprintf(out, "its record, ConfigMap %s in namespace %s, would be deleted\n", recordName(rm.Orphan.Deploy), rm.Orphan.Namespace)
	}
}

// left counts the objects the plan holds back and keeps listed.
func (rm *Removal) left() int {
	n := 0
	for _, item := range rm.Items {
		if item.held() {
			n++
		}
	}
	return n
}

// Run carries the plan out: the objects, then the record once nothing it lists is left.
// A record with objects still held is kept, listing those, so they go on being reported.
func (rm *Removal) Run(out io.Writer) error {
	o := rm.Orphan
	if o.Release != "" {
		// No namespace is the kube context's, which helm also defaults to.
		if o.Namespace == "" {
			return rm.helm("uninstall", o.Release)
		}
		return rm.helm("uninstall", o.Release, "--namespace", o.Namespace)
	}
	rm.p.delete(rm.Items)
	printPrune(out, rm.Items, false)
	var held []ObjectRef
	for _, item := range rm.Items {
		if item.held() {
			held = append(held, item.Object)
		}
	}
	if len(held) > 0 {
		objects, err := encodeInventory(held)
		if err != nil {
			return err
		}
		if _, err := rm.rec.write(o.Namespace, o.record, o.resourceVersion, objects); err != nil {
			return fmt.Errorf("%d object(s) of %s are left, and its record couldn't be brought up to date: %w", len(held), o.Deploy, err)
		}
		return fmt.Errorf("%d object(s) of %s are left on target %s; its record stays and lists them", len(held), o.Deploy, rm.Target)
	}
	args := append([]string{"delete", "configmap", recordName(o.Deploy), "--namespace", o.Namespace, "--ignore-not-found"}, rm.p.cluster...)
	if _, stderr, err := rm.p.kubectl(args, nil); err != nil {
		return fmt.Errorf("the objects of %s are gone, but its record couldn't be deleted: %s", o.Deploy, lastLine(stderr, err))
	}
	_, _ = fmt.Fprintf(out, "record of %s deleted\n", o.Deploy)
	return nil
}
