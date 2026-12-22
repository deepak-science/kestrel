package deploy

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// What pruning does with an object the deploy applied before and no longer does.
const (
	// PruneDelete: deleted.
	PruneDelete = "pruned"
	// PruneWaiting: would be deleted, in a preview or in a run that deletes nothing. Stays in the inventory.
	PruneWaiting = "waiting"
	// PruneKept: annotated to be kept. It leaves the inventory: the annotation hands it over.
	PruneKept = "kept"
	// PruneProtected: a protected kind the deploy hasn't opted in. Stays in the inventory.
	PruneProtected = "protected"
	// PruneManual: a kind that is never pruned. Stays in the inventory.
	PruneManual = "manual"
	// PruneClaimed: a deploy on the target still applies it.
	PruneClaimed = "claimed"
	// PruneUnsure: it can't be told that this is the deploy's to delete. Stays in the inventory, and holds the whole run back.
	PruneUnsure = "unsure"
	// PruneGone: not on the cluster.
	PruneGone = "gone"
	// PruneFailed: the cluster refused the delete. Stays in the inventory, and fails the deploy.
	PruneFailed = "failed"
)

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
	// Fix says what someone can do about it.
	Fix string
	// self is that the deploy's own manifests still hold it, by the loose match claims use: listed under another API group, say. It is left alone and not mentioned.
	self bool
	// unread is that the cluster couldn't be asked about it, so it may or may not be there.
	unread bool
}

// held reports whether the object stays in the inventory, to be looked at again by the next deploy.
func (i PruneItem) held() bool {
	return i.Action == PruneWaiting || i.Action == PruneProtected || i.Action == PruneManual || i.Action == PruneUnsure || i.Action == PruneFailed
}

// Pruning is what a deploy does with the objects it stopped applying.
type Pruning struct {
	Items []PruneItem
	// Held says why this run deletes nothing. Empty when it deletes what it can.
	Held string
}

func (p Pruning) count(action string) int {
	n := 0
	for _, i := range p.Items {
		if i.Action == action {
			n++
		}
	}
	return n
}

// Pending counts the objects a preview says a deploy would delete.
func (p Pruning) Pending() int {
	if p.Held != "" {
		return 0
	}
	return p.count(PruneWaiting)
}

// wait marks every delete as one that isn't carried out.
func (p *Pruning) wait() {
	for i := range p.Items {
		if p.Items[i].Action == PruneDelete {
			p.Items[i].Action = PruneWaiting
		}
	}
}

// hold turns the plan into one that deletes nothing when anything about it is out of the ordinary: an object that may not be the deploy's, or more deletes than the deploy allows.
// Pruning is for the plain case. Anything else is left for someone to look at.
func (p *Pruning) hold(name string, limit int, setOn string) {
	n := p.count(PruneDelete)
	unsure := slices.IndexFunc(p.Items, func(i PruneItem) bool { return i.Action == PruneUnsure })
	switch {
	case n == 0:
		return
	case unsure >= 0:
		p.Held = fmt.Sprintf("%s: nothing pruned: %s %s (see above)", name, p.Items[unsure].Object.ref(), p.Items[unsure].Why)
	case n > limit:
		p.Held = fmt.Sprintf("%s: nothing pruned: %d objects would be deleted, and prune_limit is %d\n    if they should all go, set prune_limit: %d on %s and deploy again", name, n, limit, n, setOn)
	default:
		return
	}
	p.wait()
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
	// setOn names where prune_protected and prune_limit are set, for the output.
	setOn string
}

// onDeploy is where a deploy's pruning is configured.
const onDeploy = "the deploy"

func (p pruner) objectArgs(verb string, o ObjectRef) []string {
	args := []string{verb, o.resource(), o.Name}
	if o.Namespace != "" {
		args = append(args, "--namespace", o.Namespace)
	}
	return args
}

// byHand is the command that deletes the object, for someone to run.
func (p pruner) byHand(o ObjectRef) string {
	return "kubectl " + shellJoin(append(p.objectArgs("delete", o), p.cluster...))
}

// handOver is the command that has pruning leave the object and forget it.
func (p pruner) handOver(o ObjectRef) string {
	return "kubectl " + shellJoin(append(append(p.objectArgs("annotate", o), keepAnnotation+"=keep"), p.cluster...))
}

// settle says how someone gets an object pruning won't touch out of the inventory, either way.
func (p pruner) settle(o ObjectRef) string {
	return "to delete it: " + p.byHand(o) + "\n    to keep it: " + p.handOver(o)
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

// plan decides what happens to each candidate. Nothing is deleted.
func (p pruner) plan(candidates []ObjectRef) Pruning {
	var out Pruning
	for _, o := range candidates {
		out.Items = append(out.Items, p.judge(o))
	}
	return out
}

func (p pruner) judge(o ObjectRef) PruneItem {
	item := PruneItem{Object: o}
	if by := claimedBy(o, p.claims); by != "" {
		item.Action, item.Why, item.self = PruneClaimed, fmt.Sprintf("deploy %q applies it", by), by == p.self
		return item
	}
	unsure := func(why string) PruneItem {
		item.Action, item.Why, item.Fix = PruneUnsure, why, p.settle(o)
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
		item.unread = true
		return unsure("couldn't be read: " + lastLine(stderr, err))
	case strings.TrimSpace(stdout) == "":
		item.Action = PruneGone
		return item
	}
	var live liveObject
	if err := json.Unmarshal([]byte(stdout), &live); err != nil {
		item.unread = true
		return unsure("couldn't be read: " + err.Error())
	}
	keep := func(annotation string) bool { return live.Metadata.Annotations[annotation] == "keep" }
	switch {
	case live.Metadata.DeletionTimestamp != "":
		item.Action = PruneGone
	case keep(keepAnnotation):
		item.Action, item.Why = PruneKept, keepAnnotation+": keep"
	case keep(helmKeepAnnotation):
		item.Action, item.Why = PruneKept, helmKeepAnnotation+": keep"
	// What is never deleted needs no proof of whose it is.
	case slices.Contains(config.UnprunedKinds, o.Kind):
		takes := "everything in it, whoever put it there"
		if o.Kind == "CustomResourceDefinition" {
			takes = "every object of its kind, whoever applied it"
		}
		item.Action, item.Why = PruneManual, fmt.Sprintf("a %s is never pruned, since deleting one deletes %s", o.Kind, takes)
		item.Fix = "once nothing else needs it: " + p.byHand(o) + "\n    to keep it: " + p.handOver(o)
	case slices.Contains(config.ProtectedKinds, o.Kind) && !slices.Contains(p.protected, o.Kind):
		item.Action, item.Why = PruneProtected, fmt.Sprintf("a %s is pruned only with prune_protected: [%s] on %s", o.Kind, o.Kind, p.setOn)
		item.Fix = "to keep it: " + p.handOver(o)
	// Without a UID the inventory can't say this is the object the deploy applied, and a name alone isn't ownership.
	case o.UID == "":
		return unsure("is listed without the UID of the object this deploy applied")
	case live.Metadata.UID != o.UID:
		return unsure("isn't the object this deploy applied: that one was deleted, and something made another of the same name")
	default:
		item.Action = PruneDelete
	}
	return item
}

// apiResource is where the API server serves a kind.
type apiResource struct {
	apiVersion, plural string
	namespaced         bool
}

// path is the object's URL on the API server.
func (a apiResource) path(o ObjectRef) string {
	base := "/apis/" + a.apiVersion
	if !strings.Contains(a.apiVersion, "/") {
		base = "/api/" + a.apiVersion
	}
	if a.namespaced {
		base += "/namespaces/" + url.PathEscape(o.Namespace)
	}
	return base + "/" + a.plural + "/" + url.PathEscape(o.Name)
}

// apiResources maps each kind, as group|Kind, to where it is served, from `kubectl api-resources`.
func (p pruner) apiResources() (map[string]apiResource, error) {
	stdout, stderr, err := p.kubectl(append([]string{"api-resources", "--no-headers"}, p.cluster...), nil)
	if err != nil {
		return nil, errors.New(lastLine(stderr, err))
	}
	out := map[string]apiResource{}
	for _, line := range strings.Split(stdout, "\n") {
		// NAME [SHORTNAMES] APIVERSION NAMESPACED KIND: the short names can be missing, so the rest is counted from the end.
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		res := apiResource{plural: f[0], apiVersion: f[len(f)-3], namespaced: f[len(f)-2] == "true"}
		group := ""
		if g, _, ok := strings.Cut(res.apiVersion, "/"); ok {
			group = g
		}
		out[group+"|"+f[len(f)-1]] = res
	}
	return out, nil
}

// delete removes the plan's deletions and marks any the cluster refuses.
// Each delete names the UID the plan read, which the server checks: an object replaced since then is left.
func (p pruner) delete(items []PruneItem) {
	resources, listErr := p.apiResources()
	for i, item := range items {
		if item.Action != PruneDelete {
			continue
		}
		o := item.Object
		failed := func(why, fix string) {
			items[i].Action, items[i].Why, items[i].Fix = PruneFailed, why, fix
		}
		group, _, _ := strings.Cut(o.id(), "|")
		res, ok := resources[group+"|"+o.Kind]
		switch {
		case listErr != nil:
			failed("the cluster's API resources couldn't be listed, which a delete needs: "+listErr.Error(), "let the deploying identity run `kubectl api-resources`, or delete it by hand: "+p.byHand(o))
			continue
		case !ok:
			failed("the cluster doesn't list its kind", p.settle(o))
			continue
		}
		// Background: the server removes what the object owns, and a finalizer can't hold the deploy open.
		body, _ := json.Marshal(map[string]any{
			"kind": "DeleteOptions", "apiVersion": "v1",
			"preconditions":     map[string]string{"uid": o.UID},
			"propagationPolicy": "Background",
		})
		_, stderr, err := p.kubectl(append([]string{"delete", "--raw", res.path(o), "-f", "-"}, p.cluster...), body)
		if err == nil {
			continue
		}
		switch msg := lastLine(stderr, err); {
		case strings.Contains(msg, "(NotFound)"):
			items[i].Action = PruneGone
		case strings.Contains(msg, "(Conflict)") && strings.Contains(msg, "precondition"):
			items[i].Action, items[i].Why, items[i].Fix = PruneUnsure, "was replaced by another object of the same name while this deploy ran", p.settle(o)
		case strings.Contains(msg, "(Forbidden)"):
			failed("the delete was refused: "+msg, fmt.Sprintf("let the deploying identity `delete` %s, or delete it by hand: %s", res.plural, p.byHand(o)))
		default:
			failed("the delete was refused: "+msg, p.settle(o))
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

// printPrune writes one line per object pruning acted on or held back, and under it what someone can do about one that was held.
func printPrune(out io.Writer, items []PruneItem) {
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
		case PruneWaiting:
			line = "would be pruned"
		case PruneKept:
			line = "kept, and no longer tracked: " + item.Why
		case PruneFailed:
			line = "not pruned: " + item.Why
		case PruneUnsure:
			line = "left: it " + item.Why
		default:
			line = "left: " + item.Why
		}
		_, _ = fmt.Fprintf(out, "%s %s\n", item.Object.ref(), line)
		if item.Fix != "" {
			_, _ = fmt.Fprintf(out, "    %s\n", item.Fix)
		}
	}
}

// Prune deletes the objects the deploy applied before and no longer does, and returns the inventory to keep: applied, plus what was held back for the next deploy to look at again.
// It runs only after a whole, successful apply whose objects were read back.
// A run with anything out of the ordinary deletes nothing and warns. Only a delete the cluster refuses is an error.
func (r *Recorder) Prune(cfg *config.Config, d config.Deploy, applied []ObjectRef) ([]ObjectRef, error) {
	if r == nil || !r.prune {
		return applied, nil
	}
	name := r.rec.Deploy
	if r.rec.Flags.partial() {
		_, _ = fmt.Fprintf(r.out, "note: %s: nothing is pruned, since %s\n", name, r.rec.Flags.partialReason())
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
	all := slices.Concat(applied, candidates)
	_, _ = fmt.Fprintln(r.out)
	claims, err := targetClaims(cfg, d.Target)
	if err != nil {
		_, _ = fmt.Fprintf(r.out, "warning: %s: nothing pruned: what the target's other deploys still apply couldn't be worked out: %v\n", name, err)
		return all, nil
	}
	p := pruner{kubectl: r.kubectl, cluster: r.cluster, self: name, protected: d.PruneProtected, claims: claims, setOn: onDeploy}
	plan := p.plan(candidates)
	plan.hold(name, d.MaxPrune(), onDeploy)
	if plan.count(PruneDelete) > 0 {
		if err := r.fence(); err != nil {
			return all, err
		}
		p.delete(plan.Items)
	}
	printPrune(r.out, plan.Items)
	if plan.Held != "" {
		_, _ = fmt.Fprintf(r.out, "warning: %s\n", plan.Held)
	}

	keep := slices.Clone(applied)
	for _, item := range plan.Items {
		if item.held() {
			keep = append(keep, item.Object)
		}
	}
	if failed := plan.count(PruneFailed); failed > 0 {
		return keep, fmt.Errorf("%s: %d object(s) couldn't be pruned; what to do about each is above. They stay in the inventory, and the next deploy tries again", name, failed)
	}
	return keep, nil
}

// overtakenError is a prune stopped because another deploy of the same app has taken over its record.
type overtakenError string

func (e overtakenError) Error() string { return string(e) }

// fence checks, just before anything is deleted, that no other deploy of this one has touched its record since this run marked it.
// A deploy overtaken by a newer one would otherwise prune by an older checkout's manifests what the newer one applied.
// It narrows the race and doesn't close it: a deploy that starts during the deletes isn't seen.
func (r *Recorder) fence() error {
	// No record here when this run started, its list having come from a retired one: any record here now is another deploy's work.
	if r.resourceVersion == "" {
		cm, err := r.get(r.namespace)
		if err != nil {
			return fmt.Errorf("%s: nothing pruned: its record couldn't be checked for another deploy: %w", r.rec.Deploy, err)
		}
		if cm != nil {
			return overtakenError(fmt.Sprintf("%s: nothing pruned: a record appeared in namespace %s while this deploy ran, so another deploy of it is under way or has finished", r.rec.Deploy, r.namespace))
		}
	}
	attempt := r.rec
	attempt.Result, attempt.LastOK = ResultAttempting, r.lastOK
	rv, err := r.write(r.namespace, attempt, r.resourceVersion, r.priorObjects)
	if err != nil {
		return overtakenError(fmt.Sprintf("%s: nothing pruned: its record changed while this deploy ran, so another deploy of it is under way or has finished\n%v", r.rec.Deploy, err))
	}
	r.resourceVersion = rv
	return nil
}

// storedInventory reads the inventory a deploy of d would start from, changing nothing: the record at home, and any left in a namespace the manifests name, joined the way a deploy joins them.
func (r *Recorder) storedInventory(cfg *config.Config, d config.Deploy, home string) (string, error) {
	namespaces, _, err := manifestNamespaces(cfg, d)
	if err != nil {
		return "", err
	}
	if home != "" {
		namespaces = append(namespaces, home)
	}
	sort.Strings(namespaces)
	var live, stale []string
	for _, ns := range slices.Compact(namespaces) {
		cm, err := r.get(ns)
		if err != nil {
			return "", fmt.Errorf("can't read the record of %s in namespace %s: %w", r.rec.Deploy, ns, err)
		}
		if cm == nil {
			continue
		}
		prior, mine := r.mine(cm)
		switch {
		case !mine && ns == home:
			return "", fmt.Errorf("the record of %s in namespace %s isn't this deploy's", r.rec.Deploy, ns)
		case !mine:
		case prior.Result != ResultOff && ns == home:
			live = append([]string{cm.Data[inventoryKey]}, live...)
		case prior.Result != ResultOff:
			live = append(live, cm.Data[inventoryKey])
		default:
			stale = append(stale, cm.Data[inventoryKey])
		}
	}
	return mergeInventories(append(live, stale...)), nil
}

// Close ends a deploy: it prunes, when the deploy succeeded and has prune on, then writes the record.
// deployErr is the deploy's own error and comes back first; after it, whatever went wrong pruning or writing the inventory.
// A deploy that applied and then had a delete refused is recorded as failed, so --changed=applied selects it again.
func (r *Recorder) Close(cfg *config.Config, d config.Deploy, result *ExecResult, deployErr error) error {
	ok := deployErr == nil && result != nil && len(result.Unready) == 0
	applied := result.Inventory()
	var pruneErr error
	if ok {
		applied, pruneErr = r.Prune(cfg, d, applied)
		ok = pruneErr == nil
	}
	// The record is another deploy's now: this attempt writes nothing over it.
	if _, overtaken := pruneErr.(overtakenError); overtaken {
		return pruneErr
	}
	writeErr := r.Finish(ok, applied)
	return cmp.Or(deployErr, pruneErr, writeErr)
}

// pruneKubectl is the kubectl a prune plan reads the cluster with; tests swap in a fake cluster.
var pruneKubectl = runnerKubectl

// PrunePlan says what a deploy of d would prune as the manifests stand, deleting nothing: a preview for --diff.
// It goes by the files, where the apply goes by what the cluster reported, so an object whose namespace the files don't settle is left out here.
func PrunePlan(cfg *config.Config, name string, d config.Deploy, res Resolution, pol Policy) (Pruning, error) {
	if !cfg.PruneOn(d) {
		return Pruning{}, nil
	}
	opts := runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}
	return prunePlan(cfg, name, d, &Recorder{kubectl: pruneKubectl(opts), cluster: clusterArgs(res), rec: Record{Deploy: name, Project: recordProject(cfg)}})
}

func prunePlan(cfg *config.Config, name string, d config.Deploy, r *Recorder) (Pruning, error) {
	place, err := PlaceRecord(cfg, name)
	if err != nil {
		return Pruning{}, err
	}
	if place.Namespace == "" {
		return Pruning{}, fmt.Errorf("%s has prune: true and nowhere to keep its inventory (set record_namespace:)", name)
	}
	return prunePlanFrom(cfg, name, d, r, place.Namespace)
}

// prunePlanFrom plans from the inventory found with the record at home and with any record left in a namespace the manifests name. home may be empty, for a deploy with nowhere to keep a record now.
func prunePlanFrom(cfg *config.Config, name string, d config.Deploy, r *Recorder, home string) (Pruning, error) {
	own, err := deployObjects(cfg, d)
	if err != nil {
		return Pruning{}, err
	}
	if len(own) == 0 {
		return Pruning{}, fmt.Errorf("%s holds no objects, so nothing is pruned: an empty path would delete everything", d.Manifests)
	}
	stored, err := r.storedInventory(cfg, d, home)
	if err != nil {
		return Pruning{}, err
	}
	prior, err := decodeInventory(stored)
	if err != nil {
		return Pruning{}, fmt.Errorf("the inventory of %s can't be read: %w", name, err)
	}
	// Nothing listed, nothing to plan: other deploys' files aren't read for it.
	if len(prior) == 0 {
		return Pruning{}, nil
	}
	claims, err := targetClaims(cfg, d.Target)
	if err != nil {
		return Pruning{}, err
	}
	// What the deploy's own files still hold isn't a candidate, and isn't read: a preview of a deploy that dropped nothing asks the cluster nothing more.
	mine := slices.DeleteFunc(slices.Clone(claims), func(c claim) bool { return c.deploy != name })
	candidates := slices.DeleteFunc(slices.Clone(prior), func(o ObjectRef) bool { return claimedBy(o, mine) != "" })
	p := pruner{kubectl: r.kubectl, cluster: r.cluster, self: name, protected: d.PruneProtected, claims: claims, setOn: onDeploy}
	plan := p.plan(candidates)
	plan.hold(name, d.MaxPrune(), onDeploy)
	plan.wait()
	return plan, nil
}

// PrintPrunePlan prints a preview, under a line saying it is one. It prints nothing for a plan that would touch nothing.
func PrintPrunePlan(out io.Writer, plan Pruning) {
	items := slices.DeleteFunc(slices.Clone(plan.Items), func(i PruneItem) bool { return i.Action == PruneGone || i.self })
	if len(items) == 0 {
		return
	}
	_, _ = fmt.Fprintln(out, "\nno longer in the manifests:")
	printPrune(out, items)
	if plan.Held != "" {
		_, _ = fmt.Fprintf(out, "warning: %s\n", plan.Held)
	}
}
