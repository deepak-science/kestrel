package deploy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// onRemoved is where a removal's pruning is configured.
const onRemoved = "its removed: entry"

// Remove carries out one removed: entry: it deletes what the named deploy left on the target, by the rules a prune goes by, then its record.
// preview says what it would do and changes nothing.
// Like a prune, it deletes only the plain case and warns about the rest; the error is for a delete the cluster refused.
func Remove(cfg *config.Config, entry config.Removed, pol Policy, preview bool) error {
	res, err := Resolve(cfg, entry.Target)
	if err != nil {
		return err
	}
	opts := runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}
	helm := func(args ...string) error {
		if res.KubeContext != "" {
			args = append(args, "--kube-context", res.KubeContext)
		}
		if res.Kubeconfig != "" {
			args = append(args, "--kubeconfig", res.Kubeconfig)
		}
		_, err := runner.RunWithOpts("helm", args, opts)
		return err
	}
	return remove(cfg, entry, targetCluster{kubectl: runnerKubectl(opts), args: clusterArgs(res)}, helm, pol.stdout(), preview)
}

func remove(cfg *config.Config, entry config.Removed, c targetCluster, helm func(args ...string) error, out io.Writer, preview bool) error {
	name, target := entry.Deploy, entry.Target
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	rep, err := orphans(cfg, target, c)
	if err != nil {
		return fmt.Errorf("removing %s from target %s: %w", name, target, err)
	}
	var found []Orphan
	for _, o := range rep.Orphans {
		// A helm release carries the deploy's name only in its label-safe form.
		if o.Deploy == name || (o.Release != "" && (o.Release == name || o.Deploy == nameSafe(name))) {
			found = append(found, o)
		}
	}
	switch {
	case len(found) == 0 && rep.Partial != "":
		say("warning: %s: nothing of it was found on target %s, but not everywhere could be searched: %s", name, target, rep.Partial)
		return nil
	case len(found) == 0:
		say("%s: nothing of it is left on target %s; its removed: entry can go", name, target)
		return nil
	case len(found) > 1:
		var where []string
		for _, o := range found {
			where = append(where, o.Namespace)
		}
		slices.Sort(where)
		say("warning: %s: nothing removed: it left more than one record on target %s, in namespaces %s\n    delete the stale ones by hand, and the next run removes what the last one lists", name, target, strings.Join(where, ", "))
		return nil
	}
	o := found[0]
	if o.Release != "" {
		return removeRelease(o, name, target, helm, say, preview)
	}

	record := "kubectl " + shellJoin(append([]string{"delete", "configmap", recordName(o.Deploy), "--namespace", o.Namespace}, c.args...))
	switch {
	// A deploy of it is running, or died part way. Either way its objects aren't settled.
	case o.record.Result == ResultAttempting:
		say("warning: %s: nothing removed: its record says a deploy of it is under way\n    if that deploy was interrupted, run it once more from a checkout that still has it", name)
		return nil
	case o.unlisted:
		say("warning: %s: nothing removed: the inventory in its record can't be read, so kest can't tell which objects were its own\n    delete them by hand, then its record: %s", name, record)
		return nil
	case len(o.Objects) == 0:
		say("warning: %s: nothing removed: it kept no inventory, so kest can't tell which objects were its own\n    delete them by hand, then its record: %s", name, record)
		return nil
	}
	// What a deploy still in config applies is not this one's to delete.
	claims, err := targetClaims(cfg, target)
	if err != nil {
		say("warning: %s: nothing removed: what the target's deploys still apply couldn't be worked out: %v", name, err)
		return nil
	}
	p := pruner{kubectl: c.kubectl, cluster: c.args, protected: entry.PruneProtected, claims: claims, setOn: onRemoved}
	plan := p.plan(o.Objects)
	plan.hold(name, entry.MaxPrune(), onRemoved)
	left := func() int {
		return len(plan.Items) - plan.count(PruneDelete) - plan.count(PruneGone) - plan.count(PruneKept) - plan.count(PruneClaimed)
	}
	if preview {
		clear := left() == 0
		plan.wait()
		printPrune(out, plan.Items)
		switch {
		case plan.Held != "":
			say("warning: %s", plan.Held)
		case clear:
			say("its record, ConfigMap %s in namespace %s, would be deleted", recordName(o.Deploy), o.Namespace)
		}
		return nil
	}

	rv := o.resourceVersion
	if plan.count(PruneDelete) > 0 {
		// Rewriting the record against the version it was read at fails if a deploy has touched it since, before anything is deleted.
		listed, err := encodeInventory(o.Objects)
		if err != nil {
			return err
		}
		rec := &Recorder{kubectl: c.kubectl, cluster: c.args}
		if rv, err = rec.write(o.Namespace, o.record, rv, listed); err != nil {
			say("warning: %s: nothing removed: its record changed while this ran, so it has been deployed again or removed", name)
			return nil
		}
		p.delete(plan.Items)
	}
	printPrune(out, plan.Items)
	if plan.Held != "" {
		say("warning: %s", plan.Held)
	}
	if failed := plan.count(PruneFailed); failed > 0 {
		return fmt.Errorf("%s: %d object(s) couldn't be removed from target %s; what to do about each is above", name, failed, target)
	}
	if n := left(); n > 0 {
		say("%s: %d object(s) of it are left on target %s, for the reasons above; its record stays until they are settled", name, n, target)
		return nil
	}
	// Only the record as this run last saw it: one a deploy has written since is that deploy's.
	body, _ := json.Marshal(map[string]any{
		"kind": "DeleteOptions", "apiVersion": "v1",
		"preconditions": map[string]string{"resourceVersion": rv},
	})
	path := "/api/v1/namespaces/" + url.PathEscape(o.Namespace) + "/configmaps/" + url.PathEscape(recordName(o.Deploy))
	if _, stderr, err := c.kubectl(append([]string{"delete", "--raw", path, "-f", "-"}, c.args...), body); err != nil {
		msg := lastLine(stderr, err)
		switch {
		case strings.Contains(msg, "(NotFound)"):
		case strings.Contains(msg, "(Conflict)"):
			say("warning: %s: its objects are gone, but its record changed while this ran and was left", name)
			return nil
		default:
			return fmt.Errorf("%s: its objects are gone, but its record wasn't deleted: %s\n    by hand: %s", name, msg, record)
		}
	}
	say("%s: removed from target %s; its removed: entry can go", name, target)
	return nil
}

// removeRelease uninstalls the helm release a removed helm deploy left.
func removeRelease(o Orphan, name, target string, helm func(args ...string) error, say func(string, ...any), preview bool) error {
	where := "the kube context's namespace"
	if o.Namespace != "" {
		where = "namespace " + o.Namespace
	}
	switch {
	// Uninstalling under an install, upgrade or rollback would pull workloads out from a running operation.
	case strings.HasPrefix(o.status, "pending"):
		say("warning: %s: nothing removed: helm release %s in %s is %s, so an operation on it is under way\n    if it was interrupted, settle it with helm (rollback or uninstall) first", name, o.Release, where, o.status)
		return nil
	case preview:
		say("helm release %s in %s would be uninstalled", o.Release, where)
		return nil
	}
	args := []string{"uninstall", o.Release}
	// No namespace is the kube context's, which helm also defaults to.
	if o.Namespace != "" {
		args = append(args, "--namespace", o.Namespace)
	}
	if err := helm(args...); err != nil {
		return fmt.Errorf("%s: helm release %s in %s wasn't uninstalled: %w", name, o.Release, where, err)
	}
	say("%s: removed from target %s; its removed: entry can go", name, target)
	return nil
}
