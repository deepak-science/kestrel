package cmd

import (
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

func TestSwoopTUIShowsBoundTarget(t *testing.T) {
	prev := cfg
	t.Cleanup(func() { cfg = prev })
	cfg = &config.Config{Roots: map[string]config.RootConfig{
		"live/dev": {Target: "my-cluster"},
	}}

	roots := []swoop.Root{
		{Path: "live/dev/app", Dir: "dev"},
		{Path: "live/prod/app", Dir: "prod"},
	}
	m := swoopTUIModel{allRoots: roots, filtered: roots, width: 80}
	view := m.viewRootPicker()

	lines := map[string]string{}
	for _, l := range strings.Split(view, "\n") {
		for _, r := range roots {
			// First match is the list row; the preview pane repeats the path.
			if _, seen := lines[r.Path]; !seen && strings.Contains(l, r.Path) {
				lines[r.Path] = l
			}
		}
	}
	dev, prod := lines["live/dev/app"], lines["live/prod/app"]
	if !strings.Contains(dev, "[dev]   my-cluster") {
		t.Errorf("bound root row missing target: %q", dev)
	}
	// Padded to the bound target's width.
	if !strings.Contains(prod, "[prod]  -          ") {
		t.Errorf("unbound root row should show a padded '-': %q", prod)
	}
}
