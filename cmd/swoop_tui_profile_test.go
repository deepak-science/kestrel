package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

const backendOnlyTF = `terraform {
  backend "s3" {
    bucket      = "state"
    key         = "k"
    region      = "us-east-2"
    assume_role = { role_arn = "arn:aws:iam::111122223333:role/tfstate_backend_role" }
  }
}
`

func tuiRoot(t *testing.T, path, dir, tf string) swoop.Root {
	t.Helper()
	abs := t.TempDir()
	if err := os.WriteFile(filepath.Join(abs, "main.tf"), []byte(tf), 0o644); err != nil {
		t.Fatal(err)
	}
	return swoop.Root{Path: path, AbsPath: abs, Dir: dir}
}

func TestSwoopTUIMarksBackendOnlyProfile(t *testing.T) {
	prevCfg, prevEnv := cfg, environment
	t.Cleanup(func() { cfg, environment = prevCfg, prevEnv })
	cfg = &config.Config{}
	cfg.AWS.Accounts = map[string]config.AWSAccountConfig{
		"111122223333": {AwsProfile: "dev-admin"},
	}
	environment = ""

	state := tuiRoot(t, "live/state/app", "state", backendOnlyTF)
	provider := tuiRoot(t, "live/infra/app", "infra", "terraform {}\n")
	provider.AccountID = "111122223333"
	roots := []swoop.Root{state, provider}

	m := newSwoopTUI(roots, nil)
	m.width = 200

	rows := map[string]string{}
	for _, l := range strings.Split(m.viewRootPicker(), "\n") {
		for _, r := range roots {
			// First match is the list row; the preview pane repeats the path.
			if _, seen := rows[r.Path]; !seen && strings.Contains(l, r.Path) {
				rows[r.Path] = l
			}
		}
	}
	if row := rows[state.Path]; !strings.Contains(row, "→ dev-admin (state)") {
		t.Errorf("backend-only row = %q, want → dev-admin (state)", row)
	}
	if row := rows[provider.Path]; !strings.Contains(row, "→ dev-admin") || strings.Contains(row, "(state)") {
		t.Errorf("provider row = %q, want → dev-admin without (state)", row)
	}

	awsField := func(r swoop.Root) string {
		for _, l := range strings.Split(m.renderPreview(r), "\n") {
			if strings.Contains(l, "aws:") {
				return l
			}
		}
		return ""
	}
	if f := awsField(state); !strings.HasSuffix(f, " dev-admin (state)") {
		t.Errorf("backend-only preview aws field = %q, want dev-admin (state)", f)
	}
	if f := awsField(provider); !strings.HasSuffix(f, " dev-admin") {
		t.Errorf("provider preview aws field = %q, want dev-admin", f)
	}
}
