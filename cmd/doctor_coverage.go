package cmd

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

// unmatchedRootKeys returns the `roots:` keys with no discovered root at or under them.
// Such a key binds nothing: a typo, or a root that has moved.
func unmatchedRootKeys(c *config.Config, roots []swoop.Root) []string {
	var unmatched []string
	for key := range c.Roots {
		norm := strings.Trim(filepath.ToSlash(key), "/")
		// The rule Config.RootTarget binds by: "." is a root at the base dir itself, not every root.
		matches := func(r swoop.Root) bool {
			path := strings.Trim(filepath.ToSlash(r.Path), "/")
			return path == norm || strings.HasPrefix(path, norm+"/")
		}
		if !slices.ContainsFunc(roots, matches) {
			unmatched = append(unmatched, key)
		}
	}
	sort.Strings(unmatched)
	return unmatched
}

// undeclaredDeployDirs returns the manifest and chart directories `kest config init` would propose a deploy for that no deploys: entry uses, less coverage.ignore_dirs.
// Paths are relative to the project root.
func undeclaredDeployDirs(c *config.Config, projectRoot string) []string {
	rel := func(p string) string {
		if r, err := filepath.Rel(projectRoot, c.ProjectPath(p)); err == nil {
			return filepath.ToSlash(r)
		}
		return filepath.ToSlash(filepath.Clean(p))
	}
	var declared []string
	for _, d := range c.Deploys {
		switch {
		case d.Manifests != "":
			declared = append(declared, rel(d.Manifests))
		case d.Repo == "" && !strings.Contains(d.Chart, "://"):
			declared = append(declared, rel(d.Chart))
		}
	}

	var undeclared []string
	for _, d := range detectDeploys(projectRoot, c.TargetNames()) {
		dir := d.Manifests
		if dir == "" {
			dir = d.Chart
		}
		// A values file with no chart beside it proposes a deploy with no directory to report.
		if dir == "" {
			continue
		}
		dir = filepath.ToSlash(filepath.Clean(dir))
		switch {
		case slices.Contains(undeclared, dir):
		// A deploy of one file in the directory counts: someone has looked at it.
		// A deploy of a subdirectory doesn't: kubectl apply -f isn't recursive, so nothing applies the directory's own files.
		case slices.ContainsFunc(declared, func(p string) bool {
			return p == dir || (path.Dir(p) == dir && !isDir(filepath.Join(projectRoot, p)))
		}):
		case slices.ContainsFunc(c.Coverage.IgnoreDirs, func(p string) bool { return within(rel(p), dir) }):
		default:
			undeclared = append(undeclared, dir)
		}
	}
	sort.Strings(undeclared)
	return undeclared
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// within reports whether path is dir or sits under it. Both are slash-separated and relative; "." is above everything.
func within(dir, path string) bool {
	return dir == "." || path == dir || strings.HasPrefix(path, dir+"/")
}
