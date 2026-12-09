package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
)

// NarrowManifests limits a manifest deploy to the named files of its manifest dir, for `deploy --only`.
// A name is a file kubectl reads from the dir, with or without its extension.
// The narrowed Manifests is a comma-separated list, which kubectl's -f takes as several files; files are the file names picked.
func NarrowManifests(cfg *config.Config, name string, d config.Deploy, only []string) (narrowed config.Deploy, files []string, err error) {
	if len(only) == 0 {
		return d, nil, nil
	}
	if d.Kind() != config.DeployManifest {
		return d, nil, fmt.Errorf("--only narrows a manifests: deploy, and %s is a helm chart", name)
	}
	if strings.Contains(d.Manifests, ",") {
		return d, nil, fmt.Errorf("--only: kubectl can't take the path %s, which has a comma", d.Manifests)
	}
	entries, err := os.ReadDir(cfg.ProjectPath(d.Manifests))
	if err != nil {
		return d, nil, fmt.Errorf("--only needs %s to be a directory of manifests: %w", d.Manifests, err)
	}
	var all []string
	for _, e := range entries {
		if !slices.Contains(manifestExts, filepath.Ext(e.Name())) {
			continue
		}
		// Stat follows a symlink, which may point at a directory.
		if fi, err := os.Stat(filepath.Join(cfg.ProjectPath(d.Manifests), e.Name())); err != nil || fi.IsDir() {
			continue
		}
		all = append(all, e.Name())
	}

	var picked []string
	for _, want := range only {
		if want == "" {
			continue
		}
		var hits []string
		if slices.Contains(all, want) {
			hits = []string{want}
		} else {
			for _, f := range all {
				if strings.TrimSuffix(f, filepath.Ext(f)) == want {
					hits = append(hits, f)
				}
			}
		}
		switch {
		case len(hits) == 0:
			return d, nil, fmt.Errorf("--only %s: no such manifest in %s\navailable: %s", want, d.Manifests, strings.Join(all, ", "))
		case len(hits) > 1:
			return d, nil, fmt.Errorf("--only %s matches %s in %s; name the file", want, strings.Join(hits, " and "), d.Manifests)
		case strings.Contains(hits[0], ","):
			return d, nil, fmt.Errorf("--only %s: kubectl can't take a file name with a comma", hits[0])
		}
		if !slices.Contains(picked, hits[0]) {
			picked = append(picked, hits[0])
		}
	}
	if len(picked) == 0 {
		return d, nil, fmt.Errorf("--only needs a manifest name")
	}
	slices.Sort(picked)
	paths := make([]string, len(picked))
	for i, f := range picked {
		paths[i] = filepath.Join(d.Manifests, f)
	}
	d.Manifests = strings.Join(paths, ",")
	return d, picked, nil
}

// CheckOnly rejects --only on a run that selects several apps, and a given --only that names nothing: that would deploy the whole app.
func CheckOnly(set bool, only []string, all bool, changed string, list bool) error {
	if set && len(only) == 0 {
		return fmt.Errorf("--only needs a manifest name")
	}
	if len(only) > 0 && (all || changed != "" || list) {
		return fmt.Errorf("--only narrows one app's manifests: name the app instead of using --all, --changed or --list")
	}
	return nil
}
