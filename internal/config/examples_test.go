package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The example projects under docs/examples load and validate as kest reads them.
func TestExampleConfigs(t *testing.T) {
	for _, tc := range []struct {
		dir   string
		kinds map[string]string
	}{
		{"deploy", map[string]string{"homepage": DeployHelm, "authentik": DeployHelm, "hello": DeployManifest}},
		{"nixos-appliance", map[string]string{"myapp": DeployNixos, "myapp-route": DeployManifest}},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			dir, err := filepath.Abs(filepath.Join("..", "..", "docs", "examples", tc.dir))
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)
			SetGlobalConfigPath(filepath.Join(t.TempDir(), "missing.yaml"))
			t.Cleanup(func() { SetGlobalConfigPath("") })

			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Deploys) != len(tc.kinds) {
				t.Errorf("deploys = %d, want %d", len(cfg.Deploys), len(tc.kinds))
			}
			for name, kind := range tc.kinds {
				d, ok := cfg.Deploys[name]
				if !ok {
					t.Errorf("no deploy %q", name)
					continue
				}
				if err := d.Validate(name); err != nil {
					t.Errorf("%s: %v", name, err)
				}
				if got := d.Kind(); got != kind {
					t.Errorf("%s: kind = %q, want %q", name, got, kind)
				}
				if d.Nixos != "" {
					flake, _, _ := strings.Cut(d.Nixos, "#")
					if _, err := os.Stat(filepath.Join(flake, "flake.nix")); err != nil {
						t.Errorf("%s: %v", name, err)
					}
				}
				var scripts []string
				if d.DeployScripts != nil {
					scripts = *d.DeployScripts
				}
				for _, s := range append(scripts, d.PostDeployScripts...) {
					if _, err := os.Stat(s); err != nil {
						t.Errorf("%s: %v", name, err)
					}
				}
			}
		})
	}
}
