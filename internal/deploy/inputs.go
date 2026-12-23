package deploy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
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
	// flake is a nixos deploy's flake directory: its git-tracked files, read recursively, as Nix sees them.
	flake string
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
	if d.Nixos != "" {
		flake, _, _ := strings.Cut(d.Nixos, "#")
		in.flake = resolve(flake)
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
	for _, dir := range []string{in.chart, in.flake} {
		if dir != "" && (file == dir || strings.HasPrefix(file, dir+string(filepath.Separator))) {
			return true
		}
	}
	return slices.Contains(in.values, file) || slices.Contains(in.scripts, file) || slices.Contains(in.postScripts, file)
}

// inputFile is one input on disk, labelled without reference to where the project is checked out.
type inputFile struct {
	// label is the file's role and its place within it: a path under the manifest or chart dir, an index for values and scripts.
	label string
	path  string
	// link is a symlink hashed by its target, as a flake copies it, not followed.
	link bool
}

// read is the bytes the fingerprint hashes for the file.
func (f inputFile) read() ([]byte, error) {
	if f.link {
		target, err := os.Readlink(f.path)
		return []byte(target), err
	}
	return os.ReadFile(f.path)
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
			out = append(out, inputFile{label: "manifests", path: in.manifests})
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
					out = append(out, inputFile{label: "manifests/" + e.Name(), path: p})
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
			out = append(out, inputFile{label: "chart/" + filepath.ToSlash(rel), path: p})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if in.flake != "" {
		files, err := flakeFiles(in.flake)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	for i, p := range in.values {
		out = append(out, inputFile{label: fmt.Sprintf("values/%d", i), path: p})
	}
	for i, p := range in.scripts {
		out = append(out, inputFile{label: fmt.Sprintf("scripts/%d", i), path: p})
	}
	for i, p := range in.postScripts {
		out = append(out, inputFile{label: fmt.Sprintf("post_scripts/%d", i), path: p})
	}
	return out, nil
}

// flakeFiles lists what Nix copies of a flake directory: in a git work tree its tracked files, outside one every file. Paths are sorted, so the order is fixed.
// A tracked file deleted from the work tree isn't copied, and a submodule's directory isn't either without ?submodules=1, so both are left out.
func flakeFiles(dir string) ([]inputFile, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("flake path %s is not a directory", dir)
	}
	rels, inGit, err := gitTracked(dir)
	if err != nil {
		return nil, err
	}
	if !inGit {
		err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			rel, err := filepath.Rel(dir, p)
			rels = append(rels, rel)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(rels)
	var out []inputFile
	for _, rel := range slices.Compact(rels) {
		p := filepath.Join(dir, rel)
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, err
		case fi.IsDir():
			continue
		}
		label := "flake/" + filepath.ToSlash(rel)
		link := fi.Mode()&fs.ModeSymlink != 0
		if link {
			label = "flake-link/" + filepath.ToSlash(rel)
		}
		out = append(out, inputFile{label: label, path: p, link: link})
	}
	return out, nil
}

// gitTracked lists the files git tracks under dir, relative to it; inGit is false when dir isn't in a git work tree.
func gitTracked(dir string) (files []string, inGit bool, err error) {
	inside := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	inside.Dir = dir
	if out, err := inside.Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		return nil, false, nil
	}
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--", ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, true, fmt.Errorf("listing the flake's git-tracked files: %w", err)
	}
	for f := range strings.SplitSeq(string(out), "\x00") {
		if f != "" {
			files = append(files, filepath.FromSlash(f))
		}
	}
	return files, true, nil
}
