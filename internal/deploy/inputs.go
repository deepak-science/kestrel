package deploy

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
)

// manifestExts are the extensions kubectl apply -f <dir> reads.
var manifestExts = []string{".yaml", ".yml", ".json"}

// inputs is what a deploy applies or runs, as cleaned absolute paths.
// --changed=<ref> and the fingerprint both read it, so they can't disagree on what counts.
type inputs struct {
	// manifests is a file, or a directory read the way kubectl apply -f reads one: these extensions, no subdirectories.
	manifests string
	// chart is a local chart directory, read recursively. Empty for a chart that isn't in this repo.
	chart string
	// values and scripts are in the order config gives them.
	values, scripts, postScripts []string
}

func deployInputs(cfg *config.Config, d config.Deploy) inputs {
	// Cleaned: an absolute path is used as written, and a trailing slash would never match a changed file.
	resolve := func(p string) string { return filepath.Clean(cfg.ProjectPath(p)) }
	var in inputs
	if d.Manifests != "" {
		in.manifests = resolve(d.Manifests)
	}
	if localChart(d) {
		in.chart = resolve(d.Chart)
	}
	for _, p := range d.Values {
		in.values = append(in.values, resolve(p))
	}
	for _, p := range cfg.EffectiveDeployScriptsForDeploy(d) {
		in.scripts = append(in.scripts, resolve(p))
	}
	for _, p := range d.PostDeployScripts {
		in.postScripts = append(in.postScripts, resolve(p))
	}
	return in
}

// has reports whether file, an absolute path, is one of the inputs. The file needn't exist: a deleted input is a change.
func (in inputs) has(file string) bool {
	if in.manifests != "" {
		if file == in.manifests {
			return true
		}
		if filepath.Dir(file) == in.manifests && slices.Contains(manifestExts, filepath.Ext(file)) {
			return true
		}
	}
	if in.chart != "" && (file == in.chart || strings.HasPrefix(file, in.chart+string(filepath.Separator))) {
		return true
	}
	return slices.Contains(in.values, file) || slices.Contains(in.scripts, file) || slices.Contains(in.postScripts, file)
}

// inputFile is one input on disk, labelled without reference to where the project is checked out.
type inputFile struct {
	// label is the file's role and its place within it: a path under the manifest or chart dir, an index for values and scripts.
	label string
	path  string
}

// files lists every input on disk, in a fixed order. Every file listed satisfies has.
func (in inputs) files() ([]inputFile, error) {
	var out []inputFile
	if in.manifests != "" {
		info, err := os.Stat(in.manifests)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			out = append(out, inputFile{"manifests", in.manifests})
		} else {
			entries, err := os.ReadDir(in.manifests)
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if slices.Contains(manifestExts, filepath.Ext(e.Name())) {
					p := filepath.Join(in.manifests, e.Name())
					// Stat, not the entry: kubectl follows a symlink to a file and skips a directory whatever it is named.
					if fi, err := os.Stat(p); err != nil {
						return nil, err
					} else if fi.IsDir() {
						continue
					}
					out = append(out, inputFile{"manifests/" + e.Name(), p})
				}
			}
		}
	}
	if in.chart != "" {
		err := filepath.WalkDir(in.chart, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			if e.Type()&fs.ModeSymlink != 0 {
				if fi, err := os.Stat(p); err != nil {
					return err
				} else if fi.IsDir() {
					return fmt.Errorf("%s is a symlink to a directory, which can't be fingerprinted: don't use symlinks for deploy inputs", p)
				}
			}
			rel, err := filepath.Rel(in.chart, p)
			if err != nil {
				return err
			}
			out = append(out, inputFile{"chart/" + filepath.ToSlash(rel), p})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for i, p := range in.values {
		out = append(out, inputFile{fmt.Sprintf("values/%d", i), p})
	}
	for i, p := range in.scripts {
		out = append(out, inputFile{fmt.Sprintf("scripts/%d", i), p})
	}
	for i, p := range in.postScripts {
		out = append(out, inputFile{fmt.Sprintf("post_scripts/%d", i), p})
	}
	return out, nil
}
