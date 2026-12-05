package deploy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// Orphan is a deploy record on a target that no deploy in .kestconfig accounts for: what a removed or moved deploy left behind.
type Orphan struct {
	// Deploy is the deploy the record names. A helm release only carries the name in its label-safe form.
	Deploy  string
	Details []string
	// Namespace holds the record: the ConfigMap's, or the helm release's.
	Namespace string
	// Release is the helm release, for a helm deploy's orphan.
	Release string
	// Objects is the inventory the record kept, if it kept one.
	Objects []ObjectRef
	// record and resourceVersion are the manifest record as read, for rewriting or deleting it.
	record          Record
	resourceVersion string
	// revision is the helm release's, so a removal can tell the release it planned for from one made since.
	revision string
	// status is the helm release's: a pending one has an operation under way.
	status string
}

// OrphanReport is what one target's sweep found.
type OrphanReport struct {
	Orphans []Orphan
	// Partial says what the sweep couldn't see, or "".
	Partial string
}

// Orphans looks on a target for this project's records that no current deploy accounts for. It only reads.
// Manifest records are listed across namespaces where that is allowed, and otherwise in the namespaces current deploys record in.
// Helm releases are looked at only in the namespaces current helm deploys use: kest never lists Secrets across namespaces.
func Orphans(cfg *config.Config, target string, pol Policy) (OrphanReport, error) {
	res, err := Resolve(cfg, target)
	if err != nil {
		return OrphanReport{}, err
	}
	c := targetCluster{kubectl: runnerKubectl(runner.Options{Dir: projectRoot(cfg), Env: deployEnv(res, pol)}), args: clusterArgs(res)}
	return orphans(cfg, target, c)
}

func orphans(cfg *config.Config, target string, c targetCluster) (OrphanReport, error) {
	var rep OrphanReport
	project := recordProject(cfg)
	// forbidden is true for a read the identity isn't allowed, which narrows the sweep. Any other failure ends it.
	read := func(args ...string) (stdout string, forbidden bool, err error) {
		stdout, stderr, err := c.kubectl(append(append(args, "--request-timeout="+recordReadTimeout), c.args...), nil)
		if err == nil {
			return stdout, false, nil
		}
		msg := lastLine(stderr, err)
		if strings.Contains(strings.ToLower(msg), "forbidden") {
			return "", true, nil
		}
		return "", false, fmt.Errorf("can't read target %s: %s", target, msg)
	}

	var maps []recordConfigMap
	list := func(scope ...string) (forbidden bool, err error) {
		stdout, forbidden, err := read(append([]string{"get", "configmaps", "-l", recordLabel + "=true", "-o", "json"}, scope...)...)
		if forbidden || err != nil {
			return forbidden, err
		}
		var got struct {
			Items []recordConfigMap `json:"items"`
		}
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			return false, fmt.Errorf("records on target %s are unreadable: %w", target, err)
		}
		maps = append(maps, got.Items...)
		return false, nil
	}
	forbidden, err := list("--all-namespaces")
	if err != nil {
		return rep, err
	}
	if forbidden {
		rep.Partial = "listing ConfigMaps across namespaces isn't allowed, so records were looked for only in the namespaces current deploys record in"
		for _, ns := range recordNamespaces(cfg, target) {
			if _, err := list("--namespace", ns); err != nil {
				return rep, err
			}
		}
	}
	for _, cm := range maps {
		var rec Record
		if json.Unmarshal([]byte(cm.Data[recordKey]), &rec) != nil || rec.Target != target {
			continue
		}
		// A retired record that kept its list is still the only thing naming what its deploy left running.
		if rec.Result == ResultOff && cm.Data[inventoryKey] == "" {
			continue
		}
		if rec.Project != "" && project != "" && rec.Project != project {
			continue
		}
		why := ""
		switch d, ok := cfg.Deploys[rec.Deploy]; {
		case !ok:
			why = "it is no longer in .kestconfig"
		case d.Target != target:
			why = "it deploys to target " + d.Target + " now"
		case d.Kind() != config.DeployManifest:
			why = "it is a helm deploy now"
		default:
			continue
		}
		o := Orphan{Deploy: rec.Deploy, Namespace: cm.Metadata.Namespace, record: rec, resourceVersion: cm.Metadata.ResourceVersion, Details: []string{fmt.Sprintf("orphaned: %s; its record is ConfigMap %s in namespace %s, last deployed %s", why, cm.Metadata.Name, cm.Metadata.Namespace, lastDeployed(rec.At, rec.Commit, rec.By))}}
		if objects, err := decodeInventory(cm.Data[inventoryKey]); err == nil && len(objects) > 0 {
			refs := make([]string, 0, len(objects))
			for _, obj := range objects {
				refs = append(refs, obj.ref())
			}
			o.Objects = objects
			o.Details = append(o.Details, fmt.Sprintf("it applied %d object(s): %s", len(objects), capList(refs, 3)))
		}
		rep.Orphans = append(rep.Orphans, o)
	}

	released, partial, err := orphanedReleases(cfg, target, project, c.args, read)
	if err != nil {
		return rep, err
	}
	if partial != "" {
		rep.Partial = strings.TrimPrefix(rep.Partial+"; "+partial, "; ")
	}
	rep.Orphans = append(rep.Orphans, released...)
	sort.SliceStable(rep.Orphans, func(i, j int) bool { return rep.Orphans[i].Deploy < rep.Orphans[j].Deploy })
	return rep, nil
}

// recordNamespaces are the namespaces the target's current manifest deploys keep records in.
func recordNamespaces(cfg *config.Config, target string) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range cfg.DeploysForTarget(target) {
		place, err := PlaceRecord(cfg, name)
		if err != nil || place.Namespace == "" || seen[place.Namespace] {
			continue
		}
		seen[place.Namespace] = true
		out = append(out, place.Namespace)
	}
	sort.Strings(out)
	return out
}

// sameCluster reports whether two targets resolve to one cluster as far as config can tell: the same kube context and kubeconfig.
func sameCluster(cfg *config.Config, a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := Resolve(cfg, a)
	rb, errB := Resolve(cfg, b)
	return errA == nil && errB == nil && ra.KubeContext == rb.KubeContext && ra.Kubeconfig == rb.Kubeconfig
}

// helmRelease is a release a helm deploy in config makes.
type helmRelease struct{ id, name, namespace string }

// orphanedReleases finds this project's helm releases that no helm deploy on the target's cluster makes, in the namespaces its helm deploys use.
// partial names the namespaces it wasn't allowed to look in.
func orphanedReleases(cfg *config.Config, target, project string, cluster []string, read func(args ...string) (string, bool, error)) (found []Orphan, partial string, err error) {
	// With no project name the releases carry none either, and whose they are can't be told.
	if project == "" || helmElsewhere(cluster) != "" {
		return nil, "", nil
	}
	kind, err := helmStore()
	if err != nil {
		return nil, "", nil
	}
	// A release carries no target, so a deploy on another target of the same cluster accounts for its release too.
	var made []helmRelease
	scopes := map[string]bool{}
	contextNamespace := ""
	for _, name := range cfg.DeployNames() {
		d := cfg.Deploys[name]
		if d.Kind() != config.DeployHelm || !sameCluster(cfg, target, d.Target) {
			continue
		}
		release := d.ReleaseName
		if release == "" {
			release = name
		}
		ns := helmNamespace(d)
		if ns == "" {
			// No namespace is the kube context's. It is looked up once, so that scope is matched and searched under its real name.
			if contextNamespace == "" {
				stdout, _, err := read("config", "view", "--minify", "-o", "jsonpath={..namespace}")
				if err != nil {
					return nil, "", err
				}
				contextNamespace = cmp.Or(strings.TrimSpace(stdout), "default")
			}
			ns = contextNamespace
		}
		made = append(made, helmRelease{id: shortHash(name, 16), name: release, namespace: ns})
		if d.Target == target {
			scopes[ns] = true
		}
	}
	accounted := func(labels map[string]string, ns string) bool {
		for _, m := range made {
			// By release, not by the deploy id on it: a deploy renamed in config still makes, and uses, the release it always did.
			if m.name == labels["name"] && m.namespace == ns {
				return true
			}
		}
		return false
	}

	namespaces := make([]string, 0, len(scopes))
	for ns := range scopes {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	var denied []string
	for _, ns := range namespaces {
		where := "namespace " + ns
		stdout, forbidden, err := read("get", kind, "-l", "owner=helm", "--namespace", ns, "-o", `jsonpath={range .items[*]}{.metadata.labels}{"\n"}{end}`)
		if err != nil {
			return nil, "", err
		}
		if forbidden {
			denied = append(denied, where)
			continue
		}
		for _, labels := range newestRevisions(stdout) {
			// A finished uninstall kept for its history is done. A failed or interrupted upgrade, or an uninstall that never finished, can still have workloads running.
			if labels["kest/deploy-id"] == "" || labels["kest/project"] != shortHash(project, 16) || labels["status"] == "uninstalled" {
				continue
			}
			if accounted(labels, ns) {
				continue
			}
			at := ""
			if unix, err := strconv.ParseInt(labels["kest/at"], 10, 64); err == nil {
				at = time.Unix(unix, 0).UTC().Format(time.RFC3339)
			}
			found = append(found, Orphan{Deploy: labels["kest/deploy"], Namespace: ns, Release: labels["name"], revision: labels["version"], status: labels["status"], Details: []string{fmt.Sprintf("orphaned: no deploy in .kestconfig makes helm release %s in %s on this target; release status %s, last deployed %s", labels["name"], where, labels["status"], lastDeployed(at, labels["kest/commit"], labels["kest/by"]))}})
		}
	}
	if len(denied) > 0 {
		partial = "helm releases couldn't be listed in " + strings.Join(denied, ", ")
	}
	return found, partial, nil
}

// newestRevisions picks each release's highest revision from one JSON label map per line.
func newestRevisions(lines string) []map[string]string {
	byRelease := map[string][]string{}
	var names []string
	for _, line := range strings.Split(lines, "\n") {
		var labels map[string]string
		if json.Unmarshal([]byte(line), &labels) != nil || labels["name"] == "" {
			continue
		}
		if _, ok := byRelease[labels["name"]]; !ok {
			names = append(names, labels["name"])
		}
		byRelease[labels["name"]] = append(byRelease[labels["name"]], line)
	}
	sort.Strings(names)
	var out []map[string]string
	for _, name := range names {
		if newest := newestRevision(strings.Join(byRelease[name], "\n")); newest != nil {
			out = append(out, newest)
		}
	}
	return out
}

func lastDeployed(at, commit, by string) string {
	if len(commit) > 12 {
		commit = commit[:12]
	}
	var parts []string
	if at != "" {
		parts = append(parts, at)
	}
	if commit != "" {
		parts = append(parts, "at commit "+commit)
	}
	if by != "" {
		parts = append(parts, "by "+by)
	}
	if len(parts) == 0 {
		return "at an unknown time"
	}
	return strings.Join(parts, " ")
}

// droppedObjects lists the objects a deploy's inventory holds that its manifests no longer do and that are still on the cluster: what a deploy with prune on would delete, or hold back as a protected kind.
func droppedObjects(cfg *config.Config, name string, d config.Deploy, res Resolution, opts runner.Options) ([]string, error) {
	if !cfg.InventoryOn(d) {
		return nil, nil
	}
	return droppedFrom(cfg, name, d, &Recorder{kubectl: runnerKubectl(opts), cluster: clusterArgs(res), rec: Record{Deploy: name, Project: recordProject(cfg)}})
}

func droppedFrom(cfg *config.Config, name string, d config.Deploy, r *Recorder) ([]string, error) {
	place, err := PlaceRecord(cfg, name)
	if err != nil {
		return nil, err
	}
	// A deploy with nowhere to keep a record now may have left a list where it used to: what that names is still on the cluster.
	items, err := prunePlanFrom(cfg, name, d, r, place.Namespace)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, item := range items {
		switch item.Action {
		case PruneDelete, PruneProtected:
			out = append(out, item.Object.ref())
		case PruneFailed:
			// An object that couldn't be read may still be there: the check is incomplete, not clean.
			return nil, fmt.Errorf("%s: %s", item.Object.ref(), item.Why)
		}
	}
	return out, nil
}
