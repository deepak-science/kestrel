package cmd

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

func TestUnmatchedRootKeys(t *testing.T) {
	c := &config.Config{Roots: map[string]config.RootConfig{
		"live/dev/":      {Target: "dev"},
		"live/prod/apps": {Target: "prod"},
		"live/pro":       {Target: "prod"},
		"live/stage":     {Target: "dev"},
	}}
	roots := []swoop.Root{{Path: "live/dev/network"}, {Path: "live/prod/apps"}}
	if got, want := unmatchedRootKeys(c, roots), []string{"live/pro", "live/stage"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unmatchedRootKeys = %v, want %v", got, want)
	}
	dot := &config.Config{Roots: map[string]config.RootConfig{".": {Target: "dev"}}}
	if got := unmatchedRootKeys(dot, roots); len(got) != 1 {
		t.Errorf(`"." with only descendant roots: got %v, want it unmatched`, got)
	}
	if got := unmatchedRootKeys(dot, []swoop.Root{{Path: "."}}); got != nil {
		t.Errorf(`"." with a root at the base dir: got %v`, got)
	}
	if got := unmatchedRootKeys(&config.Config{}, nil); got != nil {
		t.Errorf("no roots: keys: got %v", got)
	}
}

func TestUndeclaredDeployDirsValuesWithoutChart(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "values", "dev.yaml"))
	c := &config.Config{
		Sources: config.Sources{Project: filepath.Join(root, ".kestconfig")},
		Targets: map[string]config.TargetConfig{"dev": {Cluster: "my-cluster"}},
		Deploys: map[string]config.Deploy{"grafana": {Chart: "grafana", Repo: "https://charts.example", Target: "dev", Values: []string{"values/dev.yaml"}}},
	}
	if got := undeclaredDeployDirs(c, root); len(got) != 0 {
		t.Errorf("values dir with no local chart: got %v", got)
	}
}

func TestUndeclaredDeployDirs(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"k8s/gitea/deploy.yaml", "k8s/10-wiki/deploy.yaml", "k8s/template/deploy.yaml", "k8s/single/pod.yaml", "k8s/new/deploy.yaml", "charts/app/Chart.yaml"} {
		writeFile(t, filepath.Join(root, f))
	}
	c := &config.Config{
		Sources: config.Sources{Project: filepath.Join(root, ".kestconfig")},
		Deploys: map[string]config.Deploy{
			"gitea":  {Manifests: "./k8s/gitea/", Target: "dev"},
			"wiki":   {Manifests: filepath.Join(root, "k8s/10-wiki"), Target: "dev"},
			"single": {Manifests: "k8s/single/pod.yaml", Target: "dev"},
			"remote": {Chart: "app", Repo: "https://charts.example", Target: "dev"},
		},
	}
	if got, want := undeclaredDeployDirs(c, root), []string{"charts/app", "k8s/new", "k8s/template"}; !reflect.DeepEqual(got, want) {
		t.Errorf("undeclaredDeployDirs = %v, want %v", got, want)
	}

	c.Coverage.IgnoreDirs = []string{"k8s/template/", "charts"}
	if got, want := undeclaredDeployDirs(c, root), []string{"k8s/new"}; !reflect.DeepEqual(got, want) {
		t.Errorf("with ignore_dirs: undeclaredDeployDirs = %v, want %v", got, want)
	}

	// A deploy of a subdirectory leaves the directory's own files unapplied.
	writeFile(t, filepath.Join(root, "k8s/new/sub/deploy.yaml"))
	c.Coverage.IgnoreDirs = nil
	c.Deploys["sub"] = config.Deploy{Manifests: "k8s/new/sub", Target: "dev"}
	c.Deploys["subchart"] = config.Deploy{Chart: "charts/app/charts/dep", Target: "dev"}
	if got, want := undeclaredDeployDirs(c, root), []string{"charts/app", "k8s/new", "k8s/template"}; !reflect.DeepEqual(got, want) {
		t.Errorf("with deploys of subdirectories: undeclaredDeployDirs = %v, want %v", got, want)
	}
	delete(c.Deploys, "sub")
	delete(c.Deploys, "subchart")

	for _, all := range []string{".", root} {
		c.Coverage.IgnoreDirs = []string{all}
		if got := undeclaredDeployDirs(c, root); len(got) != 0 {
			t.Errorf("ignore_dirs [%q]: got %v", all, got)
		}
	}

	c.Deploys["app"] = config.Deploy{Chart: "charts/app", Target: "dev"}
	c.Deploys["new"] = config.Deploy{Manifests: "k8s/new", Target: "dev"}
	c.Coverage.IgnoreDirs = []string{"k8s/template"}
	if got := undeclaredDeployDirs(c, root); len(got) != 0 {
		t.Errorf("everything declared or ignored: got %v", got)
	}
}
