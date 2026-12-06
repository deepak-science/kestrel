package deploy

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// orphanCluster answers the reads an orphan sweep makes: record ConfigMaps by namespace, and helm release labels by namespace.
type orphanCluster struct {
	t        *testing.T
	records  map[string][]recordConfigMap
	releases map[string][]map[string]string
	// fail maps a substring of a call to the stderr it fails with.
	fail  map[string]string
	calls []string
}

func (c *orphanCluster) kubectl(args []string, _ []byte) (string, string, error) {
	call := strings.Join(args, " ")
	c.calls = append(c.calls, call)
	for part, stderr := range c.fail {
		if strings.Contains(call, part) {
			return "", stderr, errors.New("exit status 1")
		}
	}
	namespace := ""
	if i := slices.Index(args, "--namespace"); i >= 0 {
		namespace = args[i+1]
	}
	switch args[1] {
	case "configmaps":
		var items []recordConfigMap
		for ns, maps := range c.records {
			if namespace == "" || ns == namespace {
				items = append(items, maps...)
			}
		}
		out, _ := json.Marshal(map[string]any{"items": items})
		return string(out), "", nil
	case "view":
		// kubectl config view: a context that names no namespace.
		return "", "", nil
	case "secrets":
		var lines []string
		for _, labels := range c.releases[namespace] {
			line, _ := json.Marshal(labels)
			lines = append(lines, string(line))
		}
		return strings.Join(lines, "\n"), "", nil
	}
	c.t.Fatalf("unexpected kubectl %v", args)
	return "", "", nil
}

func (c *orphanCluster) put(namespace string, rec Record, objects ...ObjectRef) {
	body, _ := json.Marshal(rec)
	cm := recordConfigMap{Data: map[string]string{recordKey: string(body)}}
	cm.Metadata.Name, cm.Metadata.Namespace = recordName(rec.Deploy), namespace
	if len(objects) > 0 {
		cm.Data[inventoryKey], _ = encodeInventory(objects)
	}
	c.records[namespace] = append(c.records[namespace], cm)
}

func orphanFixture(t *testing.T) (*config.Config, *orphanCluster) {
	t.Helper()
	cfg, _ := recordFixture(t)
	cfg.Targets["prd"] = config.TargetConfig{Cluster: "eks-prd"}
	cfg.Deploys["moved"] = config.Deploy{Target: "prd", Manifests: "k8s/web"}
	cfg.Deploys["charted"] = config.Deploy{Target: "dev", Chart: "charted", Namespace: "charted"}
	cfg.Deploys["grafana"] = config.Deploy{Target: "dev", Chart: "grafana", Namespace: "monitoring", ReleaseName: "graf"}
	return cfg, &orphanCluster{t: t, records: map[string][]recordConfigMap{}, releases: map[string][]map[string]string{}}
}

func orphanNames(rep OrphanReport) string {
	var out []string
	for _, o := range rep.Orphans {
		out = append(out, o.Deploy)
	}
	return strings.Join(out, " ")
}

func TestOrphans_Manifests(t *testing.T) {
	cfg, c := orphanFixture(t)
	ok := func(deploy, target string) Record {
		return Record{Project: cfg.Project, Deploy: deploy, Target: target, Result: ResultOK, Commit: "3f2a9c1e5b7d9a0c1e2f", At: "2026-01-15T10:04:05Z", By: "kestci"}
	}
	c.put("web", ok("web", "dev"))
	c.put("gone", ok("gone", "dev"), webDeployment, webService)
	c.put("web", ok("moved", "dev"))
	c.put("charted", ok("charted", "dev"))
	// None of these is an orphan of this project on this target.
	other := ok("elsewhere", "dev")
	other.Project = "github.com/example/other"
	c.put("elsewhere", other)
	retired := ok("retired", "dev")
	retired.Result = ResultOff
	c.put("retired", retired)
	// Retired when its deploy lost its placement, still holding the list of what that deploy applied.
	left := ok("zz-left", "dev")
	left.Result = ResultOff
	c.put("zz-left", left, webService)
	c.put("prd-only", ok("prd-only", "prd"))
	c.records["junk"] = []recordConfigMap{{Data: map[string]string{recordKey: "not json"}}}

	rep, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl, args: []string{"--context", "eks-dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := orphanNames(rep); got != "charted gone moved zz-left" || rep.Partial != "" {
		t.Fatalf("orphans = %q, partial = %q", got, rep.Partial)
	}
	for i, want := range [][]string{
		{"orphaned: it is a helm deploy now; its record is ConfigMap kest-record-charted in namespace charted, last deployed 2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kestci"},
		{"orphaned: it is no longer in .kestconfig; its record is ConfigMap kest-record-gone in namespace gone, last deployed 2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kestci", "it applied 2 object(s): deployment.apps/web in web, service/web in web"},
		{"orphaned: it deploys to target prd now; its record is ConfigMap kest-record-moved in namespace web, last deployed 2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kestci"},
	} {
		if !slices.Equal(rep.Orphans[i].Details, want) {
			t.Errorf("%s: details = %q\nwant %q", rep.Orphans[i].Deploy, rep.Orphans[i].Details, want)
		}
	}
	if !strings.Contains(c.calls[0], "get configmaps -l kest/record=true -o json --all-namespaces --request-timeout=15s --context eks-dev") {
		t.Errorf("first call = %s", c.calls[0])
	}
	for _, call := range c.calls {
		if strings.Contains(call, "secrets") && strings.Contains(call, "--all-namespaces") {
			t.Errorf("Secrets listed across namespaces: %s", call)
		}
	}
}

func TestOrphans_FallsBackToKnownNamespaces(t *testing.T) {
	cfg, c := orphanFixture(t)
	c.put("web", Record{Project: cfg.Project, Deploy: "gone", Target: "dev", Result: ResultOK})
	// In a namespace no current deploy records in: not seen without the cluster-wide list.
	c.put("hidden", Record{Project: cfg.Project, Deploy: "hidden", Target: "dev", Result: ResultOK})
	c.fail = map[string]string{"--all-namespaces": `Error from server (Forbidden): configmaps is forbidden: User "ci" cannot list resource "configmaps" at the cluster scope`}

	rep, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl})
	if err != nil {
		t.Fatal(err)
	}
	if got := orphanNames(rep); got != "gone" || !strings.Contains(rep.Partial, "only in the namespaces current deploys record in") {
		t.Errorf("orphans = %q, partial = %q", got, rep.Partial)
	}

	// A namespace that refuses too is passed over; a cluster that can't be reached is an error.
	c.fail["--namespace web"] = "Error from server (Forbidden): forbidden"
	if rep, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl}); err != nil || len(rep.Orphans) != 0 {
		t.Errorf("forbidden namespace: orphans = %q, err = %v", orphanNames(rep), err)
	}
	c.fail = map[string]string{"get configmaps": "E0115 memcache.go:265] couldn't get current server API group list\nUnable to connect to the server: dial tcp: i/o timeout"}
	if _, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl}); err == nil || err.Error() != "can't read target dev: Unable to connect to the server: dial tcp: i/o timeout" {
		t.Errorf("unreachable: %v", err)
	}
}

func TestOrphans_HelmReleases(t *testing.T) {
	cfg, c := orphanFixture(t)
	mine := shortHash(cfg.Project, 16)
	release := func(name, version, status, project, deploy string) map[string]string {
		labels := map[string]string{"owner": "helm", "name": name, "version": version, "status": status}
		if project != "" {
			labels["kest/project"], labels["kest/deploy"], labels["kest/deploy-id"] = project, deploy, shortHash(deploy, 16)
			labels["kest/commit"], labels["kest/at"], labels["kest/by"] = "3f2a9c1e5b7d9a0c1e2f", "1768471445", "kest"
		}
		return labels
	}
	c.releases["monitoring"] = []map[string]string{
		release("graf", "1", "superseded", mine, "grafana"),
		release("graf", "2", "deployed", mine, "grafana"),
		// Its deploy is gone from config.
		release("loki", "3", "deployed", mine, "loki"),
		// Not kest's, another project's, and one uninstalled with its history kept.
		release("by-hand", "1", "deployed", "", ""),
		release("theirs", "1", "deployed", shortHash("github.com/example/other", 16), "theirs"),
		release("removed", "4", "uninstalled", mine, "removed"),
	}
	// The deploy still exists, and its release was left in a namespace it no longer uses.
	c.releases["charted"] = []map[string]string{release("stale", "1", "deployed", mine, "grafana")}

	rep, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl})
	if err != nil {
		t.Fatal(err)
	}
	if got := orphanNames(rep); got != "grafana loki" {
		t.Fatalf("orphans = %q", got)
	}
	if want := "orphaned: no deploy in .kestconfig makes helm release loki in namespace monitoring on this target; release status deployed, last deployed 2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kest"; rep.Orphans[1].Details[0] != want {
		t.Errorf("details = %q\nwant %q", rep.Orphans[1].Details[0], want)
	}
	if !strings.Contains(rep.Orphans[0].Details[0], "helm release stale in namespace charted") {
		t.Errorf("details = %q", rep.Orphans[0].Details[0])
	}

	// With no project name, whose a release is can't be told.
	cfg.Project = ""
	if rep, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl}); err != nil || len(rep.Orphans) != 0 {
		t.Errorf("unnamed project: orphans = %q, err = %v", orphanNames(rep), err)
	}
}

func TestOrphans_HelmReleaseEdges(t *testing.T) {
	cfg, c := orphanFixture(t)
	mine := shortHash(cfg.Project, 16)
	release := func(name, status, deploy string) map[string]string {
		return map[string]string{"owner": "helm", "name": name, "version": "1", "status": status, "kest/project": mine, "kest/deploy": deploy, "kest/deploy-id": shortHash(deploy, 16)}
	}
	// A second target name for the same cluster, with a helm deploy of its own in the shared namespace.
	cfg.Targets["dev-alias"] = cfg.Targets["dev"]
	cfg.Deploys["tempo"] = config.Deploy{Target: "dev-alias", Chart: "tempo", Namespace: "monitoring"}
	// A helm deploy with no namespace goes where the kube context points.
	cfg.Deploys["bare"] = config.Deploy{Target: "dev", Chart: "bare"}
	c.releases["monitoring"] = []map[string]string{
		release("graf", "deployed", "grafana"),
		// The deploy's release_name used to be this.
		release("graf-old", "deployed", "grafana"),
		// A failed upgrade can leave workloads running.
		release("loki", "failed", "loki"),
		// Made when tempo's deploy had another name in config: still tempo's release, and no orphan.
		release("tempo", "deployed", "traces"),
		release("removed", "uninstalled", "removed"),
		// An uninstall that never finished can still have workloads running.
		release("zz-halfgone", "uninstalling", "zz-halfgone"),
	}
	// The context names no namespace, so this is default. grafana used to go here, before it was given a namespace.
	c.releases["default"] = []map[string]string{release("bare", "deployed", "bare"), release("adrift", "pending-upgrade", "adrift"), release("graf", "deployed", "grafana")}

	rep, err := orphans(cfg, "dev", targetCluster{kubectl: c.kubectl})
	if err != nil {
		t.Fatal(err)
	}
	if got := orphanNames(rep); got != "adrift grafana grafana loki zz-halfgone" {
		t.Fatalf("orphans = %q", got)
	}
	for i, want := range []string{
		"helm release adrift in namespace default on this target; release status pending-upgrade",
		"helm release graf in namespace default on this target; release status deployed",
		"helm release graf-old in namespace monitoring on this target; release status deployed",
		"helm release loki in namespace monitoring on this target; release status failed",
	} {
		if !strings.Contains(rep.Orphans[i].Details[0], want) {
			t.Errorf("details = %q, want %q", rep.Orphans[i].Details[0], want)
		}
	}

	// A namespace whose releases can't be listed is said to be unsearched.
	c.fail = map[string]string{"--namespace monitoring": "Error from server (Forbidden): secrets is forbidden"}
	rep, err = orphans(cfg, "dev", targetCluster{kubectl: c.kubectl})
	if err != nil || orphanNames(rep) != "adrift grafana" || rep.Partial != "helm releases couldn't be listed in namespace monitoring" {
		t.Errorf("forbidden: orphans = %q, partial = %q, err = %v", orphanNames(rep), rep.Partial, err)
	}
}

// What drift reports for a deploy with an inventory: objects gone from its files and still live, with prune on or off.
func TestDroppedFrom(t *testing.T) {
	dep := ref("apps/v1", "Deployment", "web", "web")
	dropped := ref("v1", "Service", "web", "web")
	protected := ref("v1", "PersistentVolumeClaim", "web", "data")
	kept := ref("v1", "ConfigMap", "web", "kept")
	claimed := ref("v1", "ConfigMap", "one", "a")
	gone := ref("v1", "ConfigMap", "web", "gone")
	// What pruning leaves for someone to settle is reported too: a kind it never deletes, and an object it can't tell is the deploy's.
	never, remade := ref("v1", "Namespace", "", "old"), ref("v1", "Secret", "web", "remade")
	for _, prune := range []bool{false, true} {
		cfg, f := pruneFixture(t, dep, dropped, protected, kept, claimed, gone, never, remade)
		f.live["Secret/web/remade"] = liveJSON("someone-elses")
		f.live["ConfigMap/web/kept"] = liveJSON(kept.UID, keepAnnotation, "keep")
		delete(f.live, "ConfigMap/web/gone")
		d := cfg.Deploys["web"]
		on := true
		d.Prune, d.Inventory = prune, &on
		cfg.Deploys["web"] = d
		r := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "web", Project: cfg.Project}}

		got, err := droppedFrom(cfg, "web", d, r)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if want := []string{"namespace/old", "persistentvolumeclaim/data in web", "secret/remade in web", "service/web in web"}; !slices.Equal(got, want) {
			t.Errorf("prune %v: dropped = %q, want %q", prune, got, want)
		}
		if len(f.deleted) != 0 {
			t.Errorf("prune %v: a drift check deleted %v", prune, f.deleted)
		}

		// An object that can't be read may still be there.
		f.deny = "get Service"
		if _, err := droppedFrom(cfg, "web", d, r); err == nil || !strings.Contains(err.Error(), "service/web in web couldn't be read") {
			t.Errorf("prune %v: unreadable object: %v", prune, err)
		}
	}

	// No inventory, or nowhere to keep one: nothing to go by, and nothing asked of the cluster.
	cfg, f := pruneFixture(t, dep, dropped)
	d := cfg.Deploys["web"]
	d.Prune = false
	calls := len(f.calls)
	if got, err := droppedObjects(cfg, "web", d, Resolution{}, runner.Options{}); err != nil || got != nil || len(f.calls) != calls {
		t.Errorf("inventory off: %q, %v", got, err)
	}
	on := true
	cfg.Inventory = &on
	// Unplaced now, with no record anywhere its manifests name: nothing to report.
	unplaced := &Recorder{kubectl: f.kubectl, rec: Record{Deploy: "two", Project: cfg.Project}}
	if got, err := droppedFrom(cfg, "two", cfg.Deploys["two"], unplaced); err != nil || got != nil {
		t.Errorf("unplaced: %q, %v", got, err)
	}
	// It used to record in one of its namespaces, and the list is still there.
	old := ref("v1", "ConfigMap", "one", "old")
	stored, _ := encodeInventory([]ObjectRef{old})
	f.put("one", Record{Project: cfg.Project, Deploy: "two", Result: ResultOK})
	f.maps["one/kest-record-two"].Data[inventoryKey] = stored
	f.live["ConfigMap/one/old"] = liveJSON(old.UID)
	if got, err := droppedFrom(cfg, "two", cfg.Deploys["two"], unplaced); err != nil || !slices.Equal(got, []string{"configmap/old in one"}) {
		t.Errorf("unplaced with a list left behind: %q, %v", got, err)
	}
}

func TestLastDeployed(t *testing.T) {
	for _, tc := range []struct{ at, commit, by, want string }{
		{"2026-01-15T10:04:05Z", "3f2a9c1e5b7d9a0c1e2f", "kest", "2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kest"},
		{"", "abc", "", "at commit abc"},
		{"", "", "", "at an unknown time"},
	} {
		if got := lastDeployed(tc.at, tc.commit, tc.by); got != tc.want {
			t.Errorf("lastDeployed(%q, %q, %q) = %q, want %q", tc.at, tc.commit, tc.by, got, tc.want)
		}
	}
}
