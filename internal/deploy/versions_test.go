package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func versionsConfig(t *testing.T, files map[string]string, deploys map[string]config.Deploy) *config.Config {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, files)
	return &config.Config{Deploys: deploys, Sources: config.Sources{Project: filepath.Join(dir, ".kestconfig")}}
}

const deploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      initContainers:
        - name: migrate
          image: ghcr.io/example/web:1.4.0
      containers:
        - name: web
          image: ghcr.io/example/web:1.4.0
        - name: proxy
          image: registry.example:5000/proxy
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: backup
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: backup
              image: postgres:16@sha256:abc
`

func TestSplitImage(t *testing.T) {
	cases := []struct{ ref, repo, version string }{
		{"postgres:16", "postgres", "16"},
		{"postgres", "postgres", untagged},
		{"registry.example:5000/proxy", "registry.example:5000/proxy", untagged},
		{"registry.example:5000/proxy:2.1", "registry.example:5000/proxy", "2.1"},
		{"postgres:16@sha256:abc", "postgres", "16"},
		{"ghcr.io/example/web@sha256:abc", "ghcr.io/example/web", "sha256:abc"},
	}
	for _, c := range cases {
		if repo, version := splitImage(c.ref); repo != c.repo || version != c.version {
			t.Errorf("splitImage(%q) = %q, %q; want %q, %q", c.ref, repo, version, c.repo, c.version)
		}
	}
}

func TestVersions(t *testing.T) {
	cfg := versionsConfig(t, map[string]string{
		"k8s/web/deploy.yaml":    deploymentYAML,
		"k8s/web/notes.txt":      "image: ignored:1",
		"k8s/web/sub/extra.yaml": "spec: {containers: [{image: ignored:2}]}",
		"k8s/old/pod.json":       `{"kind":"Pod","spec":{"containers":[{"image":"ghcr.io/example/web:1.3.0"}]}}`,
		"charts/app/Chart.yaml":  "name: app\nversion: 0.3.1\n",
	}, map[string]config.Deploy{
		"web":       {Manifests: "k8s/web", Target: "dev"},
		"old":       {Manifests: "k8s/old/pod.json", Target: "dev"},
		"app":       {Chart: "./charts/app", Target: "dev"},
		"grafana":   {Chart: "grafana", Repo: "https://charts.example/", Version: "8.0.0", Target: "dev"},
		"grafana-b": {Chart: "grafana", Repo: "https://charts.example", Version: "8.1.0", Target: "prod"},
		"loose":     {Chart: "oci://ghcr.io/example/loose", Target: "dev"},
	})
	report, err := Versions(cfg, cfg.DeployNames())
	if err != nil {
		t.Fatal(err)
	}

	want := []VersionEntry{
		{Kind: "chart", Name: "charts/app", Versions: []VersionUse{{"0.3.1", []string{"app"}}}},
		{Kind: "chart", Name: "https://charts.example/grafana", Skew: true, Versions: []VersionUse{{"8.1.0", []string{"grafana-b"}}, {"8.0.0", []string{"grafana"}}}},
		{Kind: "image", Name: "ghcr.io/example/web", Skew: true, Versions: []VersionUse{{"1.4.0", []string{"web"}}, {"1.3.0", []string{"old"}}}},
		{Kind: "image", Name: "postgres", Versions: []VersionUse{{"16", []string{"web"}}}},
		{Kind: "image", Name: "registry.example:5000/proxy", Versions: []VersionUse{{untagged, []string{"web"}}}},
	}
	if !reflect.DeepEqual(report.Entries, want) {
		t.Errorf("entries:\n got %+v\nwant %+v", report.Entries, want)
	}
	if !reflect.DeepEqual(report.Unpinned, []string{"loose"}) {
		t.Errorf("unpinned = %v", report.Unpinned)
	}
	if !reflect.DeepEqual(report.Unrendered, []string{"app", "grafana", "grafana-b", "loose"}) {
		t.Errorf("unrendered = %v", report.Unrendered)
	}

	var table bytes.Buffer
	PrintVersions(&table, report)
	for _, line := range []string{"chart  https://charts.example/grafana  8.0.0", "image  ghcr.io/example/web             1.3.0       1        old", "chart  -                               no version  1        loose"} {
		if !strings.Contains(table.String(), line) {
			t.Errorf("table lacks %q:\n%s", line, table.String())
		}
	}
	notes := strings.Join(VersionNotes(report), "\n")
	for _, s := range []string{"skew: https://charts.example/grafana, ghcr.io/example/web", "no version:", "images of 4 helm deploy(s)"} {
		if !strings.Contains(notes, s) {
			t.Errorf("notes lack %q:\n%s", s, notes)
		}
	}
}

func TestVersionsLocalChartSpelledTwoWays(t *testing.T) {
	cfg := versionsConfig(t, map[string]string{"charts/app/Chart.yaml": "version: 0.3.1\n"}, nil)
	cfg.Deploys = map[string]config.Deploy{
		"a": {Chart: "./charts/app/", Target: "dev"},
		"b": {Chart: filepath.Join(cfg.ProjectDir(), "charts", "app"), Target: "prod"},
	}
	report, err := Versions(cfg, cfg.DeployNames())
	if err != nil {
		t.Fatal(err)
	}
	want := []VersionEntry{{Kind: "chart", Name: "charts/app", Versions: []VersionUse{{"0.3.1", []string{"a", "b"}}}}}
	if !reflect.DeepEqual(report.Entries, want) {
		t.Errorf("entries = %+v, want %+v", report.Entries, want)
	}
}

func TestVersionsPackagedChart(t *testing.T) {
	cfg := versionsConfig(t, map[string]string{"charts/notes.txt": "not an archive"}, map[string]config.Deploy{
		"app":  {Chart: "charts/app-0.4.0.tgz", Target: "dev"},
		"junk": {Chart: "charts/notes.txt", Target: "dev"},
	})
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	// The dependency's Chart.yaml comes first, so taking the first one found would report 9.9.9.
	for _, file := range []struct{ name, body string }{{"app/charts/dep/Chart.yaml", "version: 9.9.9\n"}, {"app/Chart.yaml", "name: app\nversion: 0.4.0\n"}} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Mode: 0644, Size: int64(len(file.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProjectDir(), "charts", "app-0.4.0.tgz"), buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}

	report, err := Versions(cfg, []string{"app"})
	if err != nil {
		t.Fatal(err)
	}
	want := []VersionEntry{{Kind: "chart", Name: "charts/app-0.4.0.tgz", Versions: []VersionUse{{"0.4.0", []string{"app"}}}}}
	if !reflect.DeepEqual(report.Entries, want) {
		t.Errorf("entries = %+v, want %+v", report.Entries, want)
	}
	if _, err := Versions(cfg, []string{"junk"}); err == nil || !strings.Contains(err.Error(), "not a packaged chart") {
		t.Errorf("junk: err = %v", err)
	}
}

func TestVersionsErrors(t *testing.T) {
	cfg := versionsConfig(t, map[string]string{
		"k8s/bad/broken.yaml":        "kind: [unclosed",
		"charts/blank/Chart.yaml":    "name: blank\n",
		"charts/nochart/values.yaml": "",
	}, map[string]config.Deploy{
		"bad":     {Manifests: "k8s/bad", Target: "dev"},
		"gone":    {Manifests: "k8s/gone", Target: "dev"},
		"blank":   {Chart: "charts/blank", Target: "dev"},
		"nochart": {Chart: "charts/nochart", Target: "dev"},
	})
	cfg.Deploys["empty"] = config.Deploy{Target: "dev"}
	cfg.Deploys["both"] = config.Deploy{Chart: "charts/blank", Manifests: "k8s/bad", Target: "dev"}
	for name, want := range map[string]string{"empty": "set either chart:", "both": "only one of chart:, manifests: or nixos:"} {
		if _, err := Versions(cfg, []string{name}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	delete(cfg.Deploys, "empty")
	delete(cfg.Deploys, "both")
	for name, want := range map[string]string{"bad": "broken.yaml", "gone": "k8s/gone", "blank": "sets no version", "nochart": "Chart.yaml"} {
		_, err := Versions(cfg, []string{name})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), name+": ") {
			t.Errorf("%s: err = %v, want it to name %q", name, err, want)
		}
	}
}

func TestPrintVersionsJSONEmpty(t *testing.T) {
	report, err := Versions(&config.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := PrintVersionsJSON(&buf, report); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"entries", "unpinned", "unrendered"} {
		if list, ok := doc[key].([]any); !ok || len(list) != 0 {
			t.Errorf("%s = %v, want an empty array", key, doc[key])
		}
	}
	if doc["schema"] != float64(VersionsSchema) {
		t.Errorf("schema = %v", doc["schema"])
	}
}
