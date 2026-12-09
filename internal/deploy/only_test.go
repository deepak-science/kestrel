package deploy

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func onlyFixture(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	m := filepath.Join(dir, "apps", "bundle")
	if err := os.MkdirAll(filepath.Join(m, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"web.yaml", "web.yaml.json", "worker.yml", "db.json", "db.yaml", "README.md", "sub/nested.yaml"} {
		if err := os.WriteFile(filepath.Join(m, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("sub", filepath.Join(m, "linked.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "single.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Deploys: map[string]config.Deploy{
		"bundle": {Manifests: "apps/bundle", Target: "dev"},
		"single": {Manifests: "single.yaml", Target: "dev"},
		"chart":  {Chart: "charts/x", Target: "dev"},
		"comma":  {Manifests: "apps/a,b", Target: "dev"},
	}}
	cfg.Sources.Project = filepath.Join(dir, ".kestconfig")
	return cfg
}

func TestNarrowManifests(t *testing.T) {
	cfg := onlyFixture(t)
	bundle := cfg.Deploys["bundle"]

	d, files, err := NarrowManifests(cfg, "bundle", bundle, nil)
	if err != nil || d.Manifests != "apps/bundle" || files != nil {
		t.Errorf("no --only: %q, %v", d.Manifests, err)
	}

	d, files, err = NarrowManifests(cfg, "bundle", bundle, []string{"worker", "web.yaml", "web"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files, []string{"web.yaml", "worker.yml"}) {
		t.Errorf("files = %v", files)
	}
	if want := "apps/bundle/web.yaml,apps/bundle/worker.yml"; d.Manifests != want {
		t.Errorf("Manifests = %q, want %q", d.Manifests, want)
	}
	if cfg.Deploys["bundle"].Manifests != "apps/bundle" {
		t.Error("the configured deploy was changed")
	}

	// An exact file name wins over another file's stem (web.yaml.json); Execute narrows again by the names picked.
	d, files, err = NarrowManifests(cfg, "bundle", bundle, files)
	if err != nil || d.Manifests != "apps/bundle/web.yaml,apps/bundle/worker.yml" {
		t.Errorf("narrowing by the picked names: %q, %v", d.Manifests, err)
	}

	for _, tc := range []struct {
		name, deploy string
		only         []string
		want         string
	}{
		{"unknown file", "bundle", []string{"api"}, "--only api: no such manifest in apps/bundle\navailable: db.json, db.yaml, web.yaml, web.yaml.json, worker.yml"},
		{"ambiguous stem", "bundle", []string{"db"}, "matches db.json and db.yaml"},
		// kubectl -f <dir> doesn't read subdirectories or other extensions, so neither does --only.
		{"subdirectory", "bundle", []string{"sub/nested"}, "no such manifest"},
		{"not a manifest", "bundle", []string{"README.md"}, "no such manifest"},
		{"symlink to a directory", "bundle", []string{"linked"}, "no such manifest"},
		{"empty", "bundle", []string{""}, "needs a manifest name"},
		{"helm", "chart", []string{"web"}, "chart is a helm chart"},
		{"single file", "single", []string{"single"}, "needs single.yaml to be a directory"},
		{"comma in the dir", "comma", []string{"web"}, "has a comma"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := NarrowManifests(cfg, tc.deploy, cfg.Deploys[tc.deploy], tc.only)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCheckOnly(t *testing.T) {
	only := []string{"web"}
	if err := CheckOnly(true, only, false, "", false); err != nil {
		t.Error(err)
	}
	if err := CheckOnly(false, nil, true, "true", true); err != nil {
		t.Error(err)
	}
	// `--only ""` parses to no names; it must not fall through to a whole deploy.
	if err := CheckOnly(true, nil, false, "", false); err == nil {
		t.Error("an empty --only was allowed")
	}
	for _, tc := range []struct {
		all     bool
		changed string
		list    bool
	}{{true, "", false}, {false, "true", false}, {false, "", true}} {
		if err := CheckOnly(true, only, tc.all, tc.changed, tc.list); err == nil {
			t.Errorf("--only with %+v was allowed", tc)
		}
	}
}

func TestNewRecord_Only(t *testing.T) {
	cfg, _ := recordFixture(t)
	var out bytes.Buffer
	rec := newRecord(cfg, "web", cfg.Deploys["web"], Policy{Only: []string{"10-deployment.yaml"}}, nil, RecordWriter{By: "kest"}, &out)
	if !slices.Equal(rec.Flags.Only, []string{"10-deployment.yaml"}) || !rec.Flags.ExtraArgs || rec.Flags.partialReason() != "--only applied part of it" {
		t.Errorf("flags = %+v", rec.Flags)
	}
	if whole := newRecord(cfg, "web", cfg.Deploys["web"], Policy{}, nil, RecordWriter{By: "kest"}, &out); whole.Flags.partial() {
		t.Errorf("a whole deploy recorded as partial: %+v", whole.Flags)
	}
}
