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
	// PruneDelete: deleted, or would be.
	PruneDelete = "pruned"
	// PruneKept: annotated to be kept. Stays in the inventory, so that it goes on blocking the deletion of whatever holds it.
	PruneKept = "kept"
	// PruneProtected: a protected kind the deploy hasn't opted in. Stays in the inventory.
	PruneProtected = "protected"
	// PruneClaimed: a deploy on the target still applies it.
	PruneClaimed = "claimed"
	// PruneForeign: the live object isn't the one the deploy applied, going by its UID. Stays in the inventory while it exists, so it goes on blocking the deletion of whatever holds it.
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
	// crdGroup and crdKind are what a CustomResourceDefinition defines.
	crdGroup, crdKind string
	// blocks is that this object, being left, is why a Namespace or CustomResourceDefinition holding it wasn't deleted.
	blocks bool
	// owners are the UIDs of the objects that own this one: deleting an owner has the cluster delete it too.
	owners []string
	// unread is that the live object couldn't be read, so what owns it isn't known.
	unread bool
	// replaced is that the object turned out, at its delete, to have been replaced since the plan read it.
	replaced bool
}

// held reports whether the object stays in the inventory, to be looked at again by the next deploy.
// A kept object stays, and so does one that blocks its container's deletion: forgotten, neither could block a later deploy's.
func (i PruneItem) held() bool {
	return i.Action == PruneProtected || i.Action == PruneFailed || i.Action == PruneKept || i.Action == PruneForeign || i.blocks
}

// contains reports whether deleting this object would delete o: a Namespace and what is in it, a CustomResourceDefinition and the objects of its kind.
func (i PruneItem) contains(o ObjectRef) bool {
	switch i.Object.Kind {
	case "Namespace":
		return o.Namespace == i.Object.Name
	case "CustomResourceDefinition":
		group, _, _ := strings.Cut(o.id(), "|")
		return i.crdKind != "" && o.Kind == i.crdKind && group == i.crdGroup
	}
	return false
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

// targetRecords maps each namespace a manifest deploy on the target keeps its record in to that deploy.
// A deploy whose placement can't be worked out is left out: its files failing to read stops a prune elsewhere.
func targetRecords(cfg *config.Config, target string) map[string]string {
	out := map[string]string{}
	for _, name := range cfg.DeploysForTarget(target) {
		if place, err := PlaceRecord(cfg, name); err == nil && place.Namespace != "" {
			out[place.Namespace] = name
		}
	}
	return out
}

// targetHelmNamespaces maps each namespace a helm deploy on the target releases into to that deploy: a chart's objects aren't in any manifest files, so its namespace stands for them.
func targetHelmNamespaces(cfg *config.Config, target string) map[string]string {
	out := map[string]string{}
	for _, name := range cfg.DeploysForTarget(target) {
		if d := cfg.Deploys[name]; d.Kind() == config.DeployHelm {
			out[helmNamespace(d)] = name
		}
	}
	return out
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
		OwnerReferences   []struct {
			UID string `json:"uid"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	// Spec is read only for a CustomResourceDefinition; any other kind's can have any shape.
	Spec json.RawMessage `json:"spec"`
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
	// optIn says how a protected kind is opted in, with KIND for the kind. Empty is a deploy's prune_protected:.
	optIn string
	// recordNamespace holds the deploy's own record, which a deleted namespace would take along.
	recordNamespace string
	// removing is that the record itself is to be deleted with the objects, so its namespace may go once nothing is left to list.
	removing bool
	// beforeRecordNamespace runs just ahead of deleting the namespace of a removal's record; an error keeps the namespace.
	beforeRecordNamespace func() error
	// records maps a namespace to a deploy on the target that keeps its record there.
	records map[string]string
	// helm maps a namespace to a helm deploy on the target that releases into it. The empty key is one that sets no namespace, and could release into any.
	helm map[string]string
	// appliedOwners are the UIDs that own something the deploy just applied.
	appliedOwners map[string]bool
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
	// Whatever can hold other objects goes after them, so each one's own delete has reported before its container's could take it along.
	// The namespace of the record goes last of all: the record has to outlast every other outcome.
	rank := func(i PruneItem) int {
		switch o := i.Object; {
		case o.Kind == "Namespace" && o.Name == p.recordNamespace:
			return 4
		case o.Kind == "Namespace":
			return 3
		case o.Kind == "CustomResourceDefinition":
			return 2
		case o.Namespace == "":
			return 1
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b PruneItem) int { return cmp.Compare(rank(a), rank(b)) })
	// Holding one object back can leave another's deletion unsafe in turn, so the guards run until nothing more is held.
	for deletions := -1; deletions != Deletions(out); {
		deletions = Deletions(out)
		p.guardOwners(out)
		p.guardContainers(out)
	}
	return out
}

// guardOwners holds back an object that owns something which is staying: a delete has the cluster delete what the object owns.
// What is staying is anything in the plan that isn't being deleted, and everything the deploy just applied.
// Dependents the deploy never listed, what a controller made from the owner say, are the owner's to take along.
func (p pruner) guardOwners(items []PruneItem) {
	// Something that couldn't be read may be owned by anything here.
	if unread := slices.IndexFunc(items, func(i PruneItem) bool { return i.unread }); unread >= 0 {
		for i, item := range items {
			if item.Action == PruneDelete {
				items[i].Action, items[i].Why = PruneFailed, items[unread].Object.ref()+" couldn't be read, and this may own it"
			}
		}
		return
	}
	for i, item := range items {
		if item.Action != PruneDelete {
			continue
		}
		if p.appliedOwners[item.Object.UID] {
			items[i].Action, items[i].Why = PruneProtected, "deleting it would delete an object the deploy still applies, which it owns"
			continue
		}
		for j, other := range items {
			if j != i && other.Action != PruneDelete && other.Action != PruneGone && slices.Contains(other.owners, item.Object.UID) {
				// A claimed object needs no listing: the claim is read from the files each time.
				items[j].blocks = items[j].blocks || other.Action != PruneClaimed
				items[i].Action, items[i].Why = PruneProtected, "deleting it would delete "+other.Object.ref()+", which it owns and is being left"
			}
		}
	}
}

// guardContainers holds back a Namespace or CustomResourceDefinition whose deletion would take along something that is staying: deleting one deletes everything in it, or every object of its kind.
// Whatever in the plan blocks one is marked, so it stays in the inventory and blocks the next deploy's plan too.
func (p pruner) guardContainers(items []PruneItem) {
	for i, item := range items {
		kind := item.Object.Kind
		// One protected already, for want of an opt-in, has its blockers marked all the same: they must still be listed when it is opted in.
		if (item.Action != PruneDelete && item.Action != PruneProtected) || (kind != "Namespace" && kind != "CustomResourceDefinition") {
			continue
		}
		why := ""
		for j, other := range items {
			if j != i && item.contains(other.Object) && other.Action != PruneDelete && other.Action != PruneGone {
				// A claimed object needs no listing: the claim is read from the files each time.
				items[j].blocks = items[j].blocks || other.Action != PruneClaimed
				why = cmp.Or(why, other.Object.ref()+" is being left")
			}
		}
		for _, c := range p.claims {
			switch {
			case why != "":
			case kind == "Namespace" && c.namespace == item.Object.Name:
				why = fmt.Sprintf("deploy %q applies objects in it", c.deploy)
			// Where an object with no namespace in its files lands depends on the kube context, and could be here.
			case kind == "Namespace" && c.namespace == "" && !clusterScoped[c.kind]:
				why = fmt.Sprintf("deploy %q applies %s %s, whose namespace its files don't settle", c.deploy, c.kind, c.name)
			// A claim carries no API group, so any object of the kind counts.
			case kind == "CustomResourceDefinition" && c.kind == item.crdKind:
				why = fmt.Sprintf("deploy %q applies %s %s", c.deploy, c.kind, c.name)
			}
		}
		switch {
		case kind == "CustomResourceDefinition" && item.crdKind == "":
			why = "the kind it defines couldn't be read"
		case kind == "Namespace" && item.Object.Name == p.recordNamespace && !p.removing:
			why = "it holds this deploy's record; move the record with record_namespace: first"
		case kind == "Namespace" && p.records[item.Object.Name] != "":
			why = fmt.Sprintf("it holds the record of deploy %q", p.records[item.Object.Name])
		case kind == "Namespace" && p.helm[item.Object.Name] != "":
			why = fmt.Sprintf("helm deploy %q releases into it", p.helm[item.Object.Name])
		case kind == "Namespace" && p.helm[""] != "":
			why = fmt.Sprintf("helm deploy %q sets no namespace, and could release into it", p.helm[""])
		}
		if why != "" && item.Action == PruneDelete {
			what := "what is in it"
			if kind == "CustomResourceDefinition" {
				what = "every object of its kind"
			}
			items[i].Action, items[i].Why = PruneProtected, "deleting it would delete "+what+", and "+why
		}
	}
	if !p.removing {
		return
	}
	// A removal's record goes too, but only once nothing is left for it to list, wherever that is.
	for i, item := range items {
		if item.Action != PruneDelete || item.Object.Kind != "Namespace" || item.Object.Name != p.recordNamespace {
			continue
		}
		if left := slices.IndexFunc(items, func(other PruneItem) bool { return other.held() }); left >= 0 {
			items[i].Action, items[i].Why = PruneProtected, "deleting it would delete what is in it, and it holds the record, which still lists "+items[left].Object.ref()
		}
	}
}

func (p pruner) judge(o ObjectRef) PruneItem {
	item := PruneItem{Object: o}
	// A claimed object is read too: it stays, and what it says owns it must then stay with it.
	claimed := func() bool {
		by := claimedBy(o, p.claims)
		if by != "" {
			item.Action, item.Why, item.self = PruneClaimed, fmt.Sprintf("deploy %q applies it", by), by == p.self
		}
		return by != ""
	}
	args := append(p.objectArgs("get", o), "--ignore-not-found", "-o", "json")
	stdout, stderr, err := p.kubectl(append(args, p.cluster...), nil)
	switch {
	// The kind itself is gone, a CustomResourceDefinition removed say, and its objects with it.
	case err != nil && strings.Contains(stderr, "doesn't have a resource type"):
		item.Action = PruneGone
		return item
	case err != nil:
		item.unread, item.blocks = true, true
		if !claimed() {
			item.Action, item.Why = PruneFailed, "can't read it: "+lastLine(stderr, err)
		}
		return item
	case strings.TrimSpace(stdout) == "":
		item.Action = PruneGone
		return item
	}
	var live liveObject
	if err := json.Unmarshal([]byte(stdout), &live); err != nil {
		item.unread, item.blocks = true, true
		if !claimed() {
			item.Action, item.Why = PruneFailed, "can't read it: "+err.Error()
		}
		return item
	}
	for _, owner := range live.Metadata.OwnerReferences {
		item.owners = append(item.owners, owner.UID)
	}
	if claimed() {
		// The files that claim it say nothing of what owns it, so one that is owned stays listed for later plans to read again.
		item.blocks = len(item.owners) > 0
		return item
	}
	if o.Kind == "CustomResourceDefinition" {
		var spec struct {
			Group string `json:"group"`
			Names struct {
				Kind string `json:"kind"`
			} `json:"names"`
		}
		if json.Unmarshal(live.Spec, &spec) == nil {
			item.crdGroup, item.crdKind = spec.Group, spec.Names.Kind
		}
	}
	keep := func(annotation string) bool { return live.Metadata.Annotations[annotation] == "keep" }
	switch {
	case live.Metadata.DeletionTimestamp != "":
		item.Action = PruneGone
	case keep(keepAnnotation):
		item.Action, item.Why = PruneKept, keepAnnotation+": keep"
	case keep(helmKeepAnnotation):
		item.Action, item.Why = PruneKept, helmKeepAnnotation+": keep"
	// Without a UID the inventory can't say this is the object the deploy applied, and a name alone isn't ownership.
	case o.UID == "":
		item.Action, item.Why = PruneForeign, "the inventory doesn't say which object of that name this deploy applied"
	case live.Metadata.UID != o.UID:
		item.Action, item.Why = PruneForeign, "it isn't the object this deploy applied: that one was deleted, and something made another of the same name"
	case slices.Contains(config.ProtectedKinds, o.Kind) && !slices.Contains(p.protected, o.Kind):
		item.Action, item.Why = PruneProtected, fmt.Sprintf("a %s is deleted only with %s", o.Kind, strings.ReplaceAll(cmp.Or(p.optIn, "prune_protected: [KIND]"), "KIND", o.Kind))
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

// delete removes the plan's deletions and marks any that fail.
// Each delete names the UID the plan read, which the server checks: an object replaced since then is left.
func (p pruner) delete(items []PruneItem) {
	if Deletions(items) == 0 {
		return
	}
	resources, err := p.apiResources()
	// An owner waits for what it owns: its delete would take a dependent along before the dependent's own delete could report.
	done := make([]bool, len(items))
	defer func() {
		for i, item := range items {
			if item.Action == PruneDelete && !done[i] {
				items[i].Action, items[i].Why = PruneFailed, "not deleted: what it was waiting on never finished, as when objects own each other"
			}
		}
	}()
	for progress := true; progress; {
		progress = false
		for i := range items {
			if items[i].Action != PruneDelete || done[i] {
				continue
			}
			// It waits on what it owns, on what it holds, and, for the namespace of the record, on everything: each of those has to have its own outcome first.
			waits := false
			last := items[i].Object.Kind == "Namespace" && items[i].Object.Name == p.recordNamespace
			for j, other := range items {
				pending := j != i && other.Action == PruneDelete && !done[j]
				waits = waits || (pending && (last || items[i].contains(other.Object) || slices.Contains(other.owners, items[i].Object.UID)))
			}
			if waits {
				continue
			}
			done[i], progress = true, true
			p.deleteOne(items, i, resources, err)
		}
	}
}

// deleteOne deletes items[i], unless what has happened to the objects it holds or owns says it must stay.
func (p pruner) deleteOne(items []PruneItem, i int, resources map[string]apiResource, err error) {
	item := items[i]
	o := item.Object
	// An object replaced since the plan read it has owners the plan never saw, and this could be one of them.
	if replaced := slices.IndexFunc(items, func(other PruneItem) bool { return other.replaced }); replaced >= 0 {
		items[i].Action, items[i].Why = PruneFailed, "not deleted, since "+items[replaced].Object.ref()+" was replaced while this ran, and what owns the new one isn't known"
		return
	}
	// Something it owns couldn't be deleted, or turned out to be someone else's: deleting the owner would take it along.
	if left := slices.IndexFunc(items, func(other PruneItem) bool {
		return slices.Contains(other.owners, o.UID) && (other.Action == PruneFailed || other.Action == PruneForeign)
	}); left >= 0 {
		items[left].blocks = true
		items[i].Action, items[i].Why = PruneFailed, "not deleted, since "+items[left].Object.ref()+", which it owns, is still there"
		return
	}
	// Cluster-scoped objects come last, so what happened to the objects a Namespace or CustomResourceDefinition holds is known: one that couldn't be deleted, or turned out to be someone else's, keeps its container.
	if left := slices.IndexFunc(items, func(other PruneItem) bool {
		if item.contains(other.Object) && (other.Action == PruneFailed || other.Action == PruneForeign) {
			return true
		}
		// The namespace of a removal's record stays while a delete anywhere failed or met a replaced object: the record has to go on listing it.
		return p.removing && o.Kind == "Namespace" && o.Name == p.recordNamespace && (other.Action == PruneFailed || other.Action == PruneForeign)
	}); left >= 0 {
		items[left].blocks = true
		items[i].Action, items[i].Why = PruneFailed, "not deleted, since "+items[left].Object.ref()+" is still there"
		return
	}
	// The record goes with its namespace, so the namespace is deleted only while the record is still this removal's.
	if p.removing && p.beforeRecordNamespace != nil && o.Kind == "Namespace" && o.Name == p.recordNamespace {
		if err := p.beforeRecordNamespace(); err != nil {
			items[i].Action, items[i].Why = PruneFailed, "not deleted, since the record in it changed while this ran: "+firstLine(err.Error())
			return
		}
	}
	group, _, _ := strings.Cut(o.id(), "|")
	res, ok := resources[group+"|"+o.Kind]
	switch {
	case err != nil:
		items[i].Action, items[i].Why = PruneFailed, "can't delete it: "+err.Error()
		return
	case !ok:
		items[i].Action, items[i].Why = PruneFailed, "can't delete it: the cluster doesn't list its kind"
		return
	}
	// Background: the server removes what the object owns, and a finalizer can't hold the deploy open.
	body, _ := json.Marshal(map[string]any{
		"kind": "DeleteOptions", "apiVersion": "v1",
		"preconditions":     map[string]string{"uid": o.UID},
		"propagationPolicy": "Background",
	})
	_, stderr, err := p.kubectl(append([]string{"delete", "--raw", res.path(o), "-f", "-"}, p.cluster...), body)
	if err == nil {
		return
	}
	switch msg := lastLine(stderr, err); {
	case strings.Contains(msg, "(NotFound)"):
		items[i].Action = PruneGone
	case strings.Contains(msg, "(Conflict)") && strings.Contains(msg, "precondition"):
		items[i].Action, items[i].Why, items[i].replaced = PruneForeign, "it was replaced by another object of the same name while this deploy ran", true
	default:
		items[i].Action, items[i].Why = PruneFailed, "can't delete it: "+msg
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
	p := pruner{kubectl: r.kubectl, cluster: r.cluster, self: name, protected: d.PruneProtected, claims: claims, recordNamespace: r.namespace, records: targetRecords(cfg, d.Target), helm: targetHelmNamespaces(cfg, d.Target), appliedOwners: r.appliedOwners}
	items := p.plan(candidates)

	_, _ = fmt.Fprintln(r.out)
	if n := Deletions(items); limit > 0 && n > limit {
		printPrune(r.out, items, true)
		return append(applied, candidates...), fmt.Errorf("%s: nothing pruned: %d objects would be deleted, and one unattended run deletes at most %d; run `kest deploy %s` to prune them", name, n, limit, name)
	}
	if Deletions(items) > 0 {
		if err := r.fence(); err != nil {
			return append(applied, candidates...), err
		}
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
// A deploy that applied and then couldn't prune is recorded as failed, so --changed=applied selects it again.
func (r *Recorder) Close(cfg *config.Config, d config.Deploy, result *ExecResult, deployErr error, pruneLimit int) error {
	ok := deployErr == nil && result != nil && len(result.Unready) == 0
	applied := result.Inventory()
	var pruneErr error
	if ok && r != nil {
		r.appliedOwners = map[string]bool{}
		for _, uid := range result.AppliedOwners {
			r.appliedOwners[uid] = true
		}
	}
	if ok {
		applied, pruneErr = r.Prune(cfg, d, applied, pruneLimit)
		ok = pruneErr == nil
	}
	// The record is another deploy's now: this attempt writes nothing over it.
	if _, overtaken := pruneErr.(overtakenError); overtaken {
		return pruneErr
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
	return prunePlanFrom(cfg, name, d, r, place.Namespace)
}

// prunePlanFrom plans from the inventory found with the record at home and with any record left in a namespace the manifests name. home may be empty, for a deploy with nowhere to keep a record now.
func prunePlanFrom(cfg *config.Config, name string, d config.Deploy, r *Recorder, home string) ([]PruneItem, error) {
	own, err := deployObjects(cfg, d)
	if err != nil {
		return nil, err
	}
	if len(own) == 0 {
		return nil, fmt.Errorf("%s holds no objects, so nothing is pruned: an empty path would delete everything", d.Manifests)
	}
	stored, err := r.storedInventory(cfg, d, home)
	if err != nil {
		return nil, err
	}
	prior, err := decodeInventory(stored)
	if err != nil {
		return nil, fmt.Errorf("the inventory of %s can't be read: %w", name, err)
	}
	// Nothing listed, nothing to plan: other deploys' files aren't read for it.
	if len(prior) == 0 {
		return nil, nil
	}
	claims, err := targetClaims(cfg, d.Target)
	if err != nil {
		return nil, err
	}
	// What the deploy's own files still hold isn't a candidate, and isn't read: a preview of a deploy that dropped nothing asks the cluster nothing more.
	mine := slices.DeleteFunc(slices.Clone(claims), func(c claim) bool { return c.deploy != name })
	candidates := slices.DeleteFunc(slices.Clone(prior), func(o ObjectRef) bool { return claimedBy(o, mine) != "" })
	p := pruner{kubectl: r.kubectl, cluster: r.cluster, self: name, protected: d.PruneProtected, claims: claims, recordNamespace: home, records: targetRecords(cfg, d.Target), helm: targetHelmNamespaces(cfg, d.Target)}
	return slices.DeleteFunc(p.plan(candidates), func(i PruneItem) bool { return i.self }), nil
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
