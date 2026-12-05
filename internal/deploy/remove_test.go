package deploy

import (
	"bytes"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

var removeDocs = config.Removed{Deploy: "docs", Target: "dev"}

// removeFixture is a target holding the record of a deploy, docs, that .kestconfig no longer has, with what it applied still live.
func removeFixture(t *testing.T, objects ...ObjectRef) (*config.Config, *orphanCluster, *fakeCluster, targetCluster) {
	t.Helper()
	cfg, c := orphanFixture(t)
	_, f := recordFixture(t)
	f.live = map[string]string{}
	c.put("docs", Record{Project: cfg.Project, Deploy: "docs", Target: "dev", Result: ResultOK, Commit: "3f2a9c1e5b7d", At: "2026-01-15T10:04:05Z", By: "kestci"}, objects...)
	for _, o := range objects {
		f.live[o.resource()+"/"+o.Namespace+"/"+o.Name] = liveJSON(o.UID)
	}
	// Lists go to the record store, everything else to the cluster of live objects.
	kubectl := func(args []string, stdin []byte) (string, string, error) {
		if args[0] == "get" && (args[1] == "configmaps" || args[1] == "secrets") {
			return c.kubectl(args, stdin)
		}
		return f.kubectl(args, stdin)
	}
	return cfg, c, f, targetCluster{kubectl: kubectl, args: []string{"--context", "eks-dev"}}
}

// noHelm fails a test that reaches for helm.
func noHelm(t *testing.T) func(...string) error {
	return func(args ...string) error {
		t.Errorf("helm %v", args)
		return nil
	}
}

func TestRemove_Manifest(t *testing.T) {
	svc, settings := ref("v1", "Service", "docs", "docs"), ref("v1", "ConfigMap", "docs", "settings")
	// A deploy still in config applies this one now.
	shared := ref("apps/v1", "Deployment", "web", "web")
	cfg, _, f, cluster := removeFixture(t, svc, settings, shared)

	var out bytes.Buffer
	if err := remove(cfg, removeDocs, cluster, noHelm(t), &out, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"service/docs in docs would be pruned\n",
		`deployment.apps/web in web left: deploy "web" applies it` + "\n",
		"its record, ConfigMap kest-record-docs in namespace docs, would be deleted\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("preview lacks %q:\n%s", want, out.String())
		}
	}
	if len(f.deleted) != 0 || len(f.maps) != 0 {
		t.Fatalf("a preview deleted %v and wrote %v", f.deleted, f.maps)
	}

	out.Reset()
	if err := remove(cfg, removeDocs, cluster, noHelm(t), &out, false); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "ConfigMap/docs/settings Service/docs/docs record docs/kest-record-docs" {
		t.Errorf("deleted = %q", got)
	}
	if !strings.Contains(out.String(), "docs: removed from target dev; its removed: entry can go\n") {
		t.Errorf("output:\n%s", out.String())
	}
}

// A Namespace is never deleted, so the record stays to go on listing it, and the run still succeeds.
func TestRemove_WhatIsLeftKeepsTheRecord(t *testing.T) {
	svc, namespace, claim := ref("v1", "Service", "docs", "docs"), ref("v1", "Namespace", "", "docs"), ref("v1", "PersistentVolumeClaim", "docs", "data")
	cfg, _, f, cluster := removeFixture(t, svc, namespace, claim)
	var out bytes.Buffer
	if err := remove(cfg, removeDocs, cluster, noHelm(t), &out, true); err != nil || strings.Contains(out.String(), "its record") {
		t.Errorf("preview: err = %v\n%s", err, out.String())
	}
	out.Reset()
	if err := remove(cfg, removeDocs, cluster, noHelm(t), &out, false); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, " "); got != "Service/docs/docs" {
		t.Errorf("deleted = %q", got)
	}
	for _, want := range []string{
		"namespace/docs left: a Namespace is never pruned",
		"    once nothing else needs it: kubectl delete Namespace docs --context eks-dev\n",
		"persistentvolumeclaim/data in docs left: a PersistentVolumeClaim is pruned only with prune_protected: [PersistentVolumeClaim] on its removed: entry\n",
		"docs: 2 object(s) of it are left on target dev, for the reasons above; its record stays until they are settled\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	// The entry opts the claim in.
	entry := removeDocs
	entry.PruneProtected = []string{"PersistentVolumeClaim"}
	if err := remove(cfg, entry, cluster, noHelm(t), &out, false); err != nil || !strings.Contains(strings.Join(f.deleted, " "), "PersistentVolumeClaim/docs/data") {
		t.Errorf("opted in: err = %v, deleted = %v", err, f.deleted)
	}
}

// Whatever would hold a prune back holds a removal back the same way: nothing is deleted, and the run doesn't fail.
func TestRemove_HeldBack(t *testing.T) {
	svc, settings := ref("v1", "Service", "docs", "docs"), ref("v1", "ConfigMap", "docs", "settings")
	limit := 1
	// project is the fixture's, for the records a case adds.
	var project string
	for _, tc := range []struct {
		name  string
		entry config.Removed
		setup func(c *orphanCluster, f *fakeCluster)
		want  string
	}{
		{"an object that isn't the one it applied", removeDocs, func(_ *orphanCluster, f *fakeCluster) { f.live["Service/docs/docs"] = liveJSON("someone-elses") },
			"warning: docs: nothing pruned: service/docs in docs isn't the object this deploy applied"},
		{"over the limit", config.Removed{Deploy: "docs", Target: "dev", PruneLimit: &limit}, func(*orphanCluster, *fakeCluster) {},
			"warning: docs: nothing pruned: 2 objects would be deleted, and prune_limit is 1\n    if they should all go, set prune_limit: 2 on its removed: entry and deploy again"},
		{"a deploy of it under way", removeDocs, func(c *orphanCluster, _ *fakeCluster) {
			c.records["docs"] = nil
			c.put("docs", Record{Project: project, Deploy: "docs", Target: "dev", Result: ResultAttempting}, svc, settings)
		}, "warning: docs: nothing removed: its record says a deploy of it is under way"},
		{"a record that changed meanwhile", removeDocs, func(c *orphanCluster, f *fakeCluster) {
			c.records["docs"][0].Metadata.ResourceVersion = "stale"
			f.put("docs", Record{Deploy: "docs"})
		}, "warning: docs: nothing removed: its record changed while this ran"},
		{"more than one record", removeDocs, func(c *orphanCluster, _ *fakeCluster) {
			c.put("elsewhere", Record{Project: project, Deploy: "docs", Target: "dev", Result: ResultOK})
		}, "warning: docs: nothing removed: it left more than one record on target dev, in namespaces docs, elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, c, f, cluster := removeFixture(t, svc, settings)
			project = cfg.Project
			tc.setup(c, f)
			var out bytes.Buffer
			if err := remove(cfg, tc.entry, cluster, noHelm(t), &out, false); err != nil || len(f.deleted) != 0 {
				t.Errorf("err = %v, deleted = %v", err, f.deleted)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out.String())
			}
		})
	}
}

func TestRemove_NothingToGoBy(t *testing.T) {
	// No inventory: kest never knew what the deploy applied.
	cfg, _, f, cluster := removeFixture(t)
	var out bytes.Buffer
	if err := remove(cfg, removeDocs, cluster, noHelm(t), &out, false); err != nil || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
	if want := "warning: docs: nothing removed: it kept no inventory, so kest can't tell which objects were its own\n    delete them by hand, then its record: kubectl delete configmap kest-record-docs --namespace docs --context eks-dev\n"; out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}

	// Nothing of it there at all: the entry has done its work.
	out.Reset()
	if err := remove(cfg, config.Removed{Deploy: "long-gone", Target: "dev"}, cluster, noHelm(t), &out, false); err != nil || out.String() != "long-gone: nothing of it is left on target dev; its removed: entry can go\n" {
		t.Errorf("err = %v, output %q", err, out.String())
	}
}

// A delete the cluster refuses fails the run, and leaves the record.
func TestRemove_ARefusedDeleteFails(t *testing.T) {
	svc := ref("v1", "Service", "docs", "docs")
	cfg, _, f, cluster := removeFixture(t, svc)
	f.deny = "services/docs"
	var out bytes.Buffer
	err := remove(cfg, removeDocs, cluster, noHelm(t), &out, false)
	if err == nil || !strings.Contains(err.Error(), "docs: 1 object(s) couldn't be removed from target dev") || len(f.deleted) != 0 {
		t.Errorf("err = %v, deleted = %v", err, f.deleted)
	}
	if !strings.Contains(out.String(), "let the deploying identity `delete` services, or delete it by hand: kubectl delete Service docs --namespace docs --context eks-dev") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRemove_HelmRelease(t *testing.T) {
	cfg, c, f, cluster := removeFixture(t)
	labels := map[string]string{
		"owner": "helm", "name": "loki", "version": "3", "status": "deployed",
		"kest/project": shortHash(cfg.Project, 16), "kest/deploy": "loki", "kest/deploy-id": shortHash("loki", 16),
	}
	c.releases["monitoring"] = []map[string]string{labels}
	entry := config.Removed{Deploy: "loki", Target: "dev"}
	var ran []string
	helm := func(args ...string) error {
		ran = args
		return nil
	}

	var out bytes.Buffer
	if err := remove(cfg, entry, cluster, helm, &out, true); err != nil || out.String() != "helm release loki in namespace monitoring would be uninstalled\n" || ran != nil {
		t.Errorf("preview: err = %v, helm %v, printed %q", err, ran, out.String())
	}
	// An operation under way on the release is left to finish.
	labels["status"] = "pending-upgrade"
	out.Reset()
	if err := remove(cfg, entry, cluster, helm, &out, false); err != nil || ran != nil || !strings.Contains(out.String(), "warning: loki: nothing removed: helm release loki in namespace monitoring is pending-upgrade") {
		t.Errorf("pending: err = %v, helm %v, printed %q", err, ran, out.String())
	}
	labels["status"] = "deployed"
	if err := remove(cfg, entry, cluster, helm, &out, false); err != nil || strings.Join(ran, " ") != "uninstall loki --namespace monitoring" {
		t.Errorf("err = %v, helm %v", err, ran)
	}
	if len(f.deleted) != 0 {
		t.Errorf("kubectl deleted %v for a helm release", f.deleted)
	}
}
