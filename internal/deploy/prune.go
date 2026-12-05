package deploy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// What pruning does with an object the deploy applied before and no longer does.
const (
	// PruneDelete: deleted, or would be.
	PruneDelete = "pruned"
	// PruneKept: annotated to be kept. Dropped from the inventory.
	PruneKept = "kept"
	// PruneProtected: a protected kind the deploy hasn't opted in. Stays in the inventory.
	PruneProtected = "protected"
	// PruneClaimed: a deploy on the target still applies it.
	PruneClaimed = "claimed"
	// PruneForeign: the live object isn't the one the deploy applied, going by its UID. Dropped from the inventory.
	PruneForeign = "foreign"
	// PruneGone: not on the cluster.
	PruneGone = "gone"
	// PruneFailed: couldn't be read or deleted. Stays in the inventory.
	PruneFailed = "failed"
)

// UnattendedPruneLimit is the most objects one kestci deploy may prune. A plan over it deletes nothing and fails the run, for someone to prune with kest.
const UnattendedPruneLimit = 10

// The annotations that hold an object back from pruning, read from the live object: its file is already gone from git.
const (
	keepAnnotation     = "kest/resource-policy"
	helmKeepAnnotation = "helm.sh/resource-policy"
)

// PruneItem is one object pruning looked at.
type PruneItem struct {
	Object ObjectRef
	Action string
	// Why says what held it back.
	Why string
	// self is that the deploy's own manifests still hold it, by the loose match claims use: listed under another API group, say. It is left alone and not mentioned.
	self bool
}

// held reports whether the object stays in the inventory, to be looked at again by the next deploy.
func (i PruneItem) held() bool {
	return i.Action == PruneProtected || i.Action == PruneFailed
}

// Deletions counts the objects a plan deletes.
func Deletions(items []PruneItem) int {
	n := 0
	for _, i := range items {
		if i.Action == PruneDelete {
			n++
		}
	}
	return n
}

// ref renders the object the way kubectl names it, with its namespace.
func (o ObjectRef) ref() string {
	k := kubeObject{APIVersion: o.APIVersion, Kind: o.Kind}
	k.Metadata.Name = o.Name
	if o.Namespace == "" {
		return k.ref()
	}
	return k.ref() + " in " + o.Namespace
}

// resource is the type argument kubectl takes for the object: its kind, qualified by its API group.
func (o ObjectRef) resource() string {
	if group, _, ok := strings.Cut(o.APIVersion, "/"); ok {
		return o.Kind + "." + group
	}
	return o.Kind
}

// missingFrom lists the objects of prior that current doesn't have.
func missingFrom(prior, current []ObjectRef) []ObjectRef {
	have := map[string]bool{}
	for _, o := range current {
		have[o.id()] = true
	}
	var out []ObjectRef
	for _, o := range prior {
		if !have[o.id()] {
			out = append(out, o)
		}
	}
	return out
}

// claim is an object a deploy's manifest files hold.
// A namespace left empty is one the files don't settle, and matches any.
type claim struct{ kind, namespace, name, deploy string }

// targetClaims lists what every manifest deploy on the target applies, read from its files.
// Two targets that resolve to one cluster don't see each other's.
func targetClaims(cfg *config.Config, target string) ([]claim, error) {
	var out []claim
	for _, name := range cfg.DeployNames() {
		d := cfg.Deploys[name]
		if d.Target != target || d.Kind() != config.DeployManifest {
			continue
		}
		objects, err := deployObjects(cfg, d)
		if err != nil {
			return nil, fmt.Errorf("reading what deploy %s applies: %w", name, err)
		}
		for _, o := range objects {
			ns := o.namespace
			if ns == "" {
				ns = d.Namespace
			}
			out = append(out, claim{kind: o.kind, namespace: ns, name: o.name, deploy: name})
		}
	}
	return out, nil
}

// claimedBy names a deploy whose files hold the object, or "".
// The match is loose on purpose, by kind and name with no API group: a wrong match leaves an object running, and a missed one deletes something a deploy still applies.
func claimedBy(o ObjectRef, claims []claim) string {
	for _, c := range claims {
		if c.kind == o.Kind && c.name == o.Name && (c.namespace == "" || o.Namespace == "" || c.namespace == o.Namespace) {
			return c.deploy
		}
	}
	return ""
}

type liveObject struct {
	Metadata struct {
		UID               string            `json:"uid"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
		Annotations       map[string]string `json:"annotations"`
	} `json:"metadata"`
}

// pruner reads and deletes pruning candidates on one cluster.
type pruner struct {
	kubectl kubectlFunc
	cluster []string
	// self is the deploy being pruned.
	self string
	// protected are the protected kinds the deploy lets pruning delete.
	protected []string
	claims    []claim
}

func (p pruner) objectArgs(verb string, o ObjectRef) []string {
	args := []string{verb, o.resource(), o.Name}
	if o.Namespace != "" {
		args = append(args, "--namespace", o.Namespace)
	}
	return args
}

// plan decides what happens to each candidate. Nothing is deleted.
func (p pruner) plan(candidates []ObjectRef) []PruneItem {
	var out []PruneItem
	for _, o := range candidates {
		out = append(out, p.judge(o))
	}
	// Namespaced objects go before the cluster-scoped ones that may hold them.
	slices.SortStableFunc(out, func(a, b PruneItem) int {
		switch {
		case a.Object.Namespace != "" && b.Object.Namespace == "":
			return -1
		case a.Object.Namespace == "" && b.Object.Namespace != "":
			return 1
		}
		return 0
	})
	return out
}

func (p pruner) judge(o ObjectRef) PruneItem {
	item := PruneItem{Object: o}
	if by := claimedBy(o, p.claims); by != "" {
		item.Action, item.Why, item.self = PruneClaimed, fmt.Sprintf("deploy %q applies it", by), by == p.self
		return item
	}
	args := append(p.objectArgs("get", o), "--ignore-not-found", "-o", "json")
	stdout, stderr, err := p.kubectl(append(args, p.cluster...), nil)
	switch {
	// The kind itself is gone, a CustomResourceDefinition removed say, and its objects with it.
	case err != nil && strings.Contains(stderr, "doesn't have a resource type"):
		item.Action = PruneGone
		return item
	case err != nil:
		item.Action, item.Why = PruneFailed, "can't read it: "+lastLine(stderr, err)
		return item
	case strings.TrimSpace(stdout) == "":
		item.Action = PruneGone
		return item
	}
	var live liveObject
	if err := json.Unmarshal([]byte(stdout), &live); err != nil {
		item.Action, item.Why = PruneFailed, "can't read it: "+err.Error()
		return item
	}
	keep := func(annotation string) bool { return live.Metadata.Annotations[annotation] == "keep" }
	switch {
	case live.Metadata.DeletionTimestamp != "":
		item.Action = PruneGone
	case keep(keepAnnotation):
		item.Action, item.Why = PruneKept, keepAnnotation+": keep"
	case keep(helmKeepAnnotation):
		item.Action, item.Why = PruneKept, helmKeepAnnotation+": keep"
	case o.UID != "" && live.Metadata.UID != o.UID:
		item.Action, item.Why = PruneForeign, "it isn't the object this deploy applied: that one was deleted, and something made another of the same name"
	case slices.Contains(config.ProtectedKinds, o.Kind) && !slices.Contains(p.protected, o.Kind):
		item.Action, item.Why = PruneProtected, fmt.Sprintf("a %s is deleted only with prune_protected: [%s]", o.Kind, o.Kind)
	default:
		item.Action = PruneDelete
	}
	return item
}

// delete removes the plan's deletions and marks any that fail.
func (p pruner) delete(items []PruneItem) {
	for i, item := range items {
		if item.Action != PruneDelete {
			continue
		}
		// Not waited on: a finalizer can hold a deletion open long after the deploy is done.
		args := append(p.objectArgs("delete", item.Object), "--ignore-not-found", "--wait=false")
		if _, stderr, err := p.kubectl(append(args, p.cluster...), nil); err != nil {
			items[i].Action, items[i].Why = PruneFailed, "can't delete it: "+lastLine(stderr, err)
		}
	}
}

func lastLine(stderr string, err error) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return err.Error()
}

// printPrune writes one line per object pruning acted on or held back. would is for a plan nothing has carried out.
func printPrune(out io.Writer, items []PruneItem, would bool) {
	for _, item := range items {
		var line string
		switch item.Action {
		case PruneGone:
			continue
		case PruneClaimed:
			if item.self {
				continue
			}
			line = "left: " + item.Why
		case PruneDelete:
			line = "pruned"
			if would {
				line = "would be pruned"
			}
		case PruneFailed:
			line = "not pruned: " + item.Why
		case PruneForeign:
			line = "left: " + item.Why
		default:
			line = item.Action + ": " + item.Why
		}
		_, _ = fmt.Fprintf(out, "%s %s\n", item.Object.ref(), line)
	}
}

// Prune deletes the objects the deploy applied before and no longer does, and returns the inventory to keep: applied, plus what was held back for the next deploy to look at again.
// It runs only after a whole, successful apply whose objects were read back. limit, when positive, is the most objects one run may delete; a plan over it deletes nothing.
func (r *Recorder) Prune(cfg *config.Config, d config.Deploy, applied []ObjectRef, limit int) ([]ObjectRef, error) {
	if r == nil || !r.prune {
		return applied, nil
	}
	name := r.rec.Deploy
	if r.rec.Flags.ExtraArgs {
		_, _ = fmt.Fprintf(r.out, "note: %s: nothing is pruned, since passthrough arguments can change what is applied\n", name)
		return applied, nil
	}
	// An empty set is an apply that couldn't be read back, not one that applied nothing.
	if len(applied) == 0 {
		return applied, nil
	}
	prior, err := decodeInventory(r.priorObjects)
	if err != nil {
		return applied, fmt.Errorf("%s: nothing pruned: its inventory can't be read: %w", name, err)
	}
	candidates := missingFrom(prior, applied)
	if len(candidates) == 0 {
		return applied, nil
	}
	claims, err := targetClaims(cfg, d.Target)
	if err != nil {
		return append(applied, candidates...), fmt.Errorf("%s: nothing pruned: %w", name, err)
	}
	p := pruner{kubectl: r.kubectl, cluster: r.cluster, self: name, protected: d.PruneProtected, claims: claims}
	items := p.plan(candidates)

	_, _ = fmt.Fprintln(r.out)
	if n := Deletions(items); limit > 0 && n > limit {
		printPrune(r.out, items, true)
		return append(applied, candidates...), fmt.Errorf("%s: nothing pruned: %d objects would be deleted, and one unattended run deletes at most %d; run `kest deploy %s` to prune them", name, n, limit, name)
	}
	p.delete(items)
	printPrune(r.out, items, false)

	keep, failed := applied, 0
	for _, item := range items {
		if item.held() {
			keep = append(keep, item.Object)
		}
		if item.Action == PruneFailed {
			failed++
		}
	}
	if failed > 0 {
		return keep, fmt.Errorf("%s: %d object(s) couldn't be pruned; they stay in the inventory for the next deploy", name, failed)
	}
	return keep, nil
}

// Close ends a deploy: it prunes, when the deploy succeeded and has prune on, then writes the record.
// deployErr is the deploy's own error and comes back first; after it, whatever went wrong pruning or writing the inventory.
// A deploy that applied and then couldn't prune is recorded as failed, so --changed=applied selects it again.
func (r *Recorder) Close(cfg *config.Config, d config.Deploy, result *ExecResult, deployErr error, pruneLimit int) error {
	ok := deployErr == nil && result != nil && len(result.Unready) == 0
	applied := result.Inventory()
	var pruneErr error
	if ok {
		applied, pruneErr = r.Prune(cfg, d, applied, pruneLimit)
		ok = pruneErr == nil
	}
	writeErr := r.Finish(ok, applied)
	return cmp.Or(deployErr, pruneErr, writeErr)
}

// PrunePlan says what a deploy of d would prune as the manifests stand, deleting nothing: a preview for --diff.
// It goes by the files, where the apply goes by what the cluster reported, so an object whose namespace the files don't settle is left out here.
func PrunePlan(cfg *config.Config, name string, d config.Deploy, res Resolution, pol Policy) ([]PruneItem, error) {
	if !cfg.PruneOn(d) {
		return nil, nil
	}
	opts := runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}
	return prunePlan(cfg, name, d, &Recorder{kubectl: runnerKubectl(opts), cluster: clusterArgs(res), rec: Record{Deploy: name, Project: recordProject(cfg)}})
}

func prunePlan(cfg *config.Config, name string, d config.Deploy, r *Recorder) ([]PruneItem, error) {
	place, err := PlaceRecord(cfg, name)
	if err != nil {
		return nil, err
	}
	if place.Namespace == "" {
		return nil, fmt.Errorf("%s has prune: true and nowhere to keep its inventory (set record_namespace:)", name)
	}
	own, err := deployObjects(cfg, d)
	if err != nil {
		return nil, err
	}
	if len(own) == 0 {
		return nil, fmt.Errorf("%s holds no objects, so nothing is pruned: an empty path would delete everything", d.Manifests)
	}
	cm, err := r.get(place.Namespace)
	if err != nil {
		return nil, fmt.Errorf("can't read the inventory of %s in namespace %s: %w", name, place.Namespace, err)
	}
	if cm == nil {
		return nil, nil
	}
	if _, mine := r.mine(cm); !mine {
		return nil, fmt.Errorf("the record of %s in namespace %s isn't this deploy's", name, place.Namespace)
	}
	prior, err := decodeInventory(cm.Data[inventoryKey])
	if err != nil {
		return nil, fmt.Errorf("the inventory of %s can't be read: %w", name, err)
	}
	claims, err := targetClaims(cfg, d.Target)
	if err != nil {
		return nil, err
	}
	p := pruner{kubectl: r.kubectl, cluster: r.cluster, self: name, protected: d.PruneProtected, claims: claims}
	return slices.DeleteFunc(p.plan(prior), func(i PruneItem) bool { return i.self }), nil
}

// PrintPrunePlan prints a preview, under a line saying it is one. It prints nothing for a plan that would touch nothing.
func PrintPrunePlan(out io.Writer, items []PruneItem) {
	items = slices.DeleteFunc(slices.Clone(items), func(i PruneItem) bool { return i.Action == PruneGone })
	if len(items) == 0 {
		return
	}
	_, _ = fmt.Fprintln(out, "\nno longer in the manifests:")
	printPrune(out, items, true)
}
