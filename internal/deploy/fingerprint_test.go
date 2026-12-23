package deploy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func fingerprintTree(t *testing.T) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"k8s/web/10-deployment.yaml":           "kind: Deployment\n",
		"k8s/web/README.md":                    "notes\n",
		"k8s/web/extra/patch.yaml":             "kind: Patch\n",
		"charts/app/Chart.yaml":                "name: app\n",
		"charts/app/templates/deployment.yaml": "kind: Deployment\n",
		"deploys/local.yaml":                   "replicas: 1\n",
		"scripts/migrate.sh":                   "#!/bin/sh\n",
		"scripts/shared.sh":                    "#!/bin/sh\n",
		"scripts/after.sh":                     "#!/bin/sh\n",
	})
	return dir, changedCfg(dir)
}

func fingerprints(t *testing.T, cfg *config.Config) map[string]string {
	t.Helper()
	f := &Fingerprinter{cfg: cfg, project: cfg}
	out := map[string]string{}
	for _, name := range cfg.DeployNames() {
		fp, err := f.Of(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out[name] = fp
	}
	return out
}

func TestFingerprint_Files(t *testing.T) {
	dir, cfg := fingerprintTree(t)
	base := fingerprints(t, cfg)
	if !strings.HasPrefix(base["web"], "v1-") || len(base["web"]) != len("v1-")+64 {
		t.Errorf("web fingerprint = %q", base["web"])
	}
	if base["oci"] != Unpinned {
		t.Errorf("a remote chart with no version fingerprints as %q, want %q", base["oci"], Unpinned)
	}

	// The same files and deploys as TestChangedDeploys_Files: a file changes a fingerprint exactly when --changed=<ref> would select the deploy.
	for _, tc := range []struct{ file, want string }{
		{"k8s/web/10-deployment.yaml", "web"},
		{"k8s/web/config.json", "web"},
		{"k8s/web/README.md", ""},
		{"k8s/web/extra/patch.yaml", ""},
		{"k8s/webhook/10-deployment.yaml", ""},
		{"charts/app/templates/deployment.yaml", "local"},
		{"charts/app/files/new.txt", "local"},
		{"deploys/local.yaml", "local"},
		{"scripts/migrate.sh", "local"},
		// An unpinned chart stays unpinned whatever its scripts do.
		{"scripts/shared.sh", "remote,web"},
		{"scripts/after.sh", "web"},
		{"docs/notes.md", ""},
	} {
		p := filepath.Join(dir, tc.file)
		before, readErr := os.ReadFile(p)
		writeTree(t, dir, map[string]string{tc.file: "changed\n"})

		var got []string
		for name, fp := range fingerprints(t, cfg) {
			if fp != base[name] {
				got = append(got, name)
			}
		}
		var selected []string
		for _, name := range mustChangedDeploys(t, cfg, nil, nil, false, cfg.DeployNames(), []string{p}) {
			if base[name] != Unpinned {
				selected = append(selected, name)
			}
		}
		if s := sortedJoin(got); s != tc.want {
			t.Errorf("%s changed the fingerprint of %q, want %q", tc.file, s, tc.want)
		}
		if s := sortedJoin(selected); s != tc.want {
			t.Errorf("%s: --changed selects %q, want %q", tc.file, s, tc.want)
		}

		if readErr != nil {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		} else {
			writeTree(t, dir, map[string]string{tc.file: string(before)})
		}
	}
	if after := fingerprints(t, cfg); after["web"] != base["web"] || after["local"] != base["local"] {
		t.Error("restoring every file didn't restore the fingerprints")
	}
}

func sortedJoin(names []string) string {
	out := slices.Clone(names)
	slices.Sort(out)
	return strings.Join(out, ",")
}

func TestFingerprint_IgnoresWhereAndWhen(t *testing.T) {
	_, a := fingerprintTree(t)
	dirB, b := fingerprintTree(t)
	if err := os.Chmod(filepath.Join(dirB, "scripts/shared.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	fa, fb := fingerprints(t, a), fingerprints(t, b)
	for name := range fa {
		if fa[name] != fb[name] {
			t.Errorf("%s fingerprints differently in another checkout", name)
		}
	}
}

func TestFingerprint_Config(t *testing.T) {
	_, cfg := fingerprintTree(t)
	base := fingerprints(t, cfg)

	edit := func(name string, f func(*config.Deploy)) string {
		t.Helper()
		d := cfg.Deploys[name]
		orig := d
		f(&d)
		cfg.Deploys[name] = d
		defer func() { cfg.Deploys[name] = orig }()
		return fingerprints(t, cfg)[name]
	}

	if edit("web", func(d *config.Deploy) { d.Namespace = "web" }) == base["web"] {
		t.Error("a namespace change left the fingerprint alone")
	}
	if edit("local", func(d *config.Deploy) { d.Set = map[string]string{"image.tag": "2"} }) == base["local"] {
		t.Error("a --set change left the fingerprint alone")
	}
	if edit("remote", func(d *config.Deploy) { d.Version = "1.0.1" }) == base["remote"] {
		t.Error("a chart version change left the fingerprint alone")
	}
	// Snapshot settings change no object.
	keep := 3
	if edit("web", func(d *config.Deploy) { d.SnapshotKeep = &keep; d.SnapshotSkip = []string{"cache"} }) != base["web"] {
		t.Error("snapshot settings changed the fingerprint")
	}

	target := cfg.Targets["dev"]
	target.Snapshot.SkipStorageClasses = []string{"local"}
	cfg.Targets["dev"] = target
	if fingerprints(t, cfg)["web"] != base["web"] {
		t.Error("target snapshot settings changed the fingerprint")
	}
	target.Cluster = "my-cluster"
	cfg.Targets["dev"] = target
	if fingerprints(t, cfg)["web"] == base["web"] {
		t.Error("a target's cluster change left the fingerprint alone")
	}
}

// Scripts a machine's global config supplies count by content, not by where that machine keeps them.
func TestFingerprint_InheritedScripts(t *testing.T) {
	dir, cfg := fingerprintTree(t)
	project := changedCfg(dir)
	project.Helm.DeployScripts = nil

	of := func(script, body string) string {
		t.Helper()
		writeTree(t, dir, map[string]string{script: body})
		cfg.Helm.DeployScripts = []string{filepath.Join(dir, script)}
		fp, err := (&Fingerprinter{cfg: cfg, project: project}).Of("web")
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	here := of("global/a/hook.sh", "#!/bin/sh\n")
	if of("global/b/hook.sh", "#!/bin/sh\n") != here {
		t.Error("an inherited script's path changed the fingerprint")
	}
	if of("global/b/hook.sh", "#!/bin/sh\nexit 1\n") == here {
		t.Error("an inherited script's content left the fingerprint alone")
	}
}

func TestNewFingerprinter_GlobalOnly(t *testing.T) {
	dir, cfg := fingerprintTree(t)
	cfg.Sources = config.Sources{Global: filepath.Join(dir, "global/config.yaml")}
	t.Chdir(dir)

	of := func(script string) string {
		t.Helper()
		writeTree(t, dir, map[string]string{script: "#!/bin/sh\n"})
		own := []string{filepath.Join(dir, script)}
		cfg.Helm.DeployScripts = own
		local := cfg.Deploys["local"]
		local.DeployScripts = &own
		cfg.Deploys["local"] = local
		f, err := NewFingerprinter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var fps []string
		for _, name := range []string{"web", "local"} {
			fp, err := f.Of(name)
			if err != nil {
				t.Fatal(err)
			}
			fps = append(fps, fp)
		}
		return strings.Join(fps, " ")
	}
	if of("global/a/hook.sh") != of("global/b/hook.sh") {
		t.Error("with global config alone, a script's path changed a fingerprint")
	}
}

func TestFingerprint_MissingInput(t *testing.T) {
	dir, cfg := fingerprintTree(t)
	if err := os.Remove(filepath.Join(dir, "deploys/local.yaml")); err != nil {
		t.Fatal(err)
	}
	f := &Fingerprinter{cfg: cfg, project: cfg}
	if _, err := f.Of("local"); err == nil {
		t.Error("a missing values file fingerprinted without error")
	}
	if _, err := f.Of("nope"); err == nil {
		t.Error("an unknown deploy fingerprinted without error")
	}
}
