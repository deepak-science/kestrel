package deploy

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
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
	// current reads the helm release's revision afresh; "" when it is no longer an orphan there.
	current func() (revision, status string, err error)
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
		slices.Sort(where)
		return nil, fmt.Errorf("%s left more than one record on target %s, in namespaces %s; delete the ones that are stale by hand, then run this again", name, target, strings.Join(where, ", "))
	}

	rm := &Removal{Orphan: found[0], Target: target}
	if rm.Orphan.Release != "" {
		// The release as it stands when asked again, for checking the plan is still about the same one.
		rm.current = func() (revision, status string, err error) {
			again, err := orphans(cfg, target, c)
			if err != nil {
				return "", "", err
			}
			for _, o := range again.Orphans {
				if o.Release == rm.Orphan.Release && o.Namespace == rm.Orphan.Namespace {
					return o.revision, o.status, nil
				}
			}
			return "", "", nil
		}
		if err := helmBusy(rm.Orphan.Release, rm.Orphan.status); err != nil {
			return nil, err
		}
		return rm, nil
	}
	// A deploy of it is running, or died part way. Either way its objects aren't settled.
	if rm.Orphan.record.Result == ResultAttempting {
		return nil, fmt.Errorf("the record of %s says a deploy of it is under way; wait for it to finish, or if it was interrupted, deploy it once more from a checkout that still has it, then run this again", name)
	}
	if len(rm.Orphan.Objects) == 0 {
		return nil, fmt.Errorf("%s kept no inventory, so kest can't tell which objects were its own; delete them by hand, then its record: %s", name, shellJoin(append([]string{"kubectl", "delete", "configmap", recordName(name), "--namespace", rm.Orphan.Namespace}, c.args...)))
	}
	// What a deploy still in config applies is not this one's to delete.
	claims, err := targetClaims(cfg, target)
	if err != nil {
		return nil, err
	}
	rm.p = pruner{kubectl: c.kubectl, cluster: c.args, protected: protected, claims: claims, optIn: "--prune-protected KIND", recordNamespace: rm.Orphan.Namespace, removing: true, records: targetRecords(cfg, target), helm: targetHelmNamespaces(cfg, target)}
	// Another removed deploy's record or release in a namespace is all that is left to say what that deploy applied.
	for _, other := range rep.Orphans {
		if other.Namespace != "" && (other.Deploy != rm.Orphan.Deploy || other.Namespace != rm.Orphan.Namespace) && rm.p.records[other.Namespace] == "" {
			rm.p.records[other.Namespace] = other.Deploy
		}
	}
	rm.rec = &Recorder{kubectl: c.kubectl, cluster: c.args}
	rm.Items = rm.p.plan(rm.Orphan.Objects)
	return rm, nil
}

// helmBusy refuses a release with an install, upgrade or rollback under way: uninstalling under it would pull workloads out from a running operation.
func helmBusy(release, status string) error {
	if strings.HasPrefix(status, "pending") {
		return fmt.Errorf("nothing removed: helm release %s is %s, so an operation on it is under way; wait for it to finish, or if it was interrupted, settle it with helm (rollback or uninstall) first", release, status)
	}
	return nil
}

// shellJoin renders a command for pasting into a shell, quoting any argument that isn't plainly safe.
func shellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@") == "" {
			out[i] = a
			continue
		}
		out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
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
		// The plan may have sat at a prompt: a release upgraded or made again since is not the one that was shown.
		now, status, err := rm.current()
		if err != nil {
			return err
		}
		if now != o.revision {
			return fmt.Errorf("nothing removed: helm release %s changed since this plan was made (revision %s then, %s now); run this again to see where it stands", o.Release, o.revision, cmp.Or(now, "none"))
		}
		// An operation can start without the revision moving.
		if err := helmBusy(o.Release, status); err != nil {
			return err
		}
		// No namespace is the kube context's, which helm also defaults to.
		if o.Namespace == "" {
			return rm.helm("uninstall", o.Release)
		}
		return rm.helm("uninstall", o.Release, "--namespace", o.Namespace)
	}
	// The plan may have sat at a prompt. Rewriting the record against the version it was read at fails if a deploy has touched it since, before anything is deleted.
	listed, err := encodeInventory(o.Objects)
	if err != nil {
		return err
	}
	rv, err := rm.rec.write(o.Namespace, o.record, o.resourceVersion, listed)
	if err != nil {
		return fmt.Errorf("nothing removed: the record of %s changed since this plan was made, so it has been deployed again or removed; run this again to see where it stands\n%w", o.Deploy, err)
	}
	// Checked once more just ahead of the namespace that holds it: a deploy that rewrote the record meanwhile keeps its namespace.
	rm.p.beforeRecordNamespace = func() error {
		// The version held is kept on a failure: later writes must still fail against a record that changed.
		next, err := rm.rec.write(o.Namespace, o.record, rv, listed)
		if err == nil {
			rv = next
		}
		return err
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
		if _, err := rm.rec.write(o.Namespace, o.record, rv, objects); err != nil {
			return fmt.Errorf("%d object(s) of %s are left, and its record couldn't be brought up to date: %w", len(held), o.Deploy, err)
		}
		return fmt.Errorf("%d object(s) of %s are left on target %s; its record stays and lists them", len(held), o.Deploy, rm.Target)
	}
	// Only the record as this removal last wrote it: one a deploy has written since is that deploy's.
	body, _ := json.Marshal(map[string]any{
		"kind": "DeleteOptions", "apiVersion": "v1",
		"preconditions": map[string]string{"resourceVersion": rv},
	})
	path := "/api/v1/namespaces/" + url.PathEscape(o.Namespace) + "/configmaps/" + url.PathEscape(recordName(o.Deploy))
	if _, stderr, err := rm.p.kubectl(append([]string{"delete", "--raw", path, "-f", "-"}, rm.p.cluster...), body); err != nil {
		// Gone already, with its namespace say.
		if msg := lastLine(stderr, err); !strings.Contains(msg, "(NotFound)") {
			return fmt.Errorf("the objects of %s are gone, but its record wasn't deleted: %s", o.Deploy, msg)
		}
	}
	_, _ = fmt.Fprintf(out, "record of %s deleted\n", o.Deploy)
	return nil
}
