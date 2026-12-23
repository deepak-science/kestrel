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
	// flake is a nixos deploy's flake directory; flakeRoot is what Nix copies for it, and flakeInGit whether that is a git work tree.
	flake, flakeRoot string
	flakeInGit       bool
	// values and scripts are in the order config gives them.
	values, scripts, postScripts []string
}

func deployInputs(cfg *config.Config, d config.Deploy) (inputs, error) {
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
		var err error
		if in.flakeRoot, in.flakeInGit, err = flakeRoot(in.flake); err != nil {
			return inputs{}, err
		}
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
	return in, nil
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
	for _, dir := range []string{in.chart, in.flakeRoot} {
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
		files, err := flakeFiles(in.flakeRoot, in.flakeInGit)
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

// flakeRoot is the directory Nix copies for the flake at dir: the root of the git work tree holding it, which the flake can import from with ../, or dir itself outside git.
// The root is dir with git's prefix stripped rather than --show-toplevel, so it is spelled as dir is even with a symlink above the work tree; a symlink inside it is refused.
func flakeRoot(dir string) (root string, inGit bool, err error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", false, err
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("flake path %s is not a directory", dir)
	}
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree", "--show-toplevel", "--show-prefix")
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// Only this means outside git; on any other failure the files Nix copies are unknown.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 128 && strings.Contains(stderr.String(), "not a git repository") {
			return dir, false, nil
		}
		return "", false, fmt.Errorf("finding the git work tree of flake %s: %w: %s", dir, err, strings.TrimSpace(stderr.String()))
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) < 2 || lines[0] != "true" {
		return "", false, fmt.Errorf("flake %s is inside a git directory but not in a work tree", dir)
	}
	toplevel, prefix := lines[1], ""
	if len(lines) > 2 {
		prefix = lines[2]
	}
	root = dir
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		for range strings.Split(prefix, "/") {
			root = filepath.Dir(root)
		}
	}
	// git's prefix is of the resolved path, so a symlink inside the work tree makes the count wrong.
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false, err
	}
	if top, err := filepath.EvalSymlinks(toplevel); err != nil {
		return "", false, err
	} else if resolved != top {
		return "", false, fmt.Errorf("flake path %s crosses a symlink inside its git work tree %s, which can't be fingerprinted: don't use symlinks for deploy inputs", dir, toplevel)
	}
	return root, true, nil
}

// flakeFiles lists what Nix copies of root, a flakeRoot: in git the files tracked in the work tree, outside it every file but .git. Paths are sorted, so the order is fixed.
// A tracked file deleted from the work tree isn't copied, and a submodule's directory isn't either without ?submodules=1, so both are left out.
func flakeFiles(root string, inGit bool) ([]inputFile, error) {
	var rels []string
	var err error
	if inGit {
		rels, err = gitTracked(root)
	} else {
		err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() {
				if e.Name() == ".git" {
					return fs.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(root, p)
			rels = append(rels, rel)
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	slices.Sort(rels)
	var out []inputFile
	for _, rel := range slices.Compact(rels) {
		p := filepath.Join(root, rel)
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

// gitTracked lists the files git tracks in the work tree rooted at root, relative to it.
func gitTracked(root string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z", "--cached")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the flake's git-tracked files: %w", err)
	}
	var files []string
	for f := range strings.SplitSeq(string(out), "\x00") {
		if f != "" {
			files = append(files, filepath.FromSlash(f))
		}
	}
	return files, nil
}
