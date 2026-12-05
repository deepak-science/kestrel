package deploy

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
)

// removedRecord says where a deploy that is gone from .kestconfig kept its record.
// Config no longer says, so it is placed from the project config and the manifests as they were at ref. Nothing is asked of the cluster.
func removedRecord(old *config.Config, projectDir, ref, name string) string {
	d := old.Deploys[name]
	objects := func() ([]manifestObject, error) { return objectsAt(projectDir, ref, d) }
	place, err := placeRecord(old, d, objects)
	switch {
	case err != nil:
		return fmt.Sprintf("where its record was can't be told (%s)", firstLine(err.Error()))
	case place.Off:
		// A record from before records were turned off is kept, marked off, where it would be with them on.
		on := true
		recorded := d
		recorded.Records = &on
		if would, err := placeRecord(old, recorded, objects); err == nil && would.Namespace != "" {
			return fmt.Sprintf("records were off for it (records: false); one from before that may remain as ConfigMap %s in namespace %s, on target %s", recordName(name), would.Namespace, d.Target)
		}
		return "records were off for it (records: false); one from before that may remain"
	case place.Helm:
		release := d.ReleaseName
		if release == "" {
			release = name
		}
		// How it was deployed then isn't in git.
		namespace := "the namespace HELM_NAMESPACE or the kube context gave it"
		if d.Namespace != "" {
			namespace = "namespace " + d.Namespace
		}
		return fmt.Sprintf("its record is helm release %s in %s, on target %s", release, namespace, d.Target)
	case place.Unplaced():
		return fmt.Sprintf("it had nowhere to keep a record (unplaced); one from an earlier placement may remain as ConfigMap %s", recordName(name))
	}
	return fmt.Sprintf("its record is ConfigMap %s in namespace %s, on target %s", recordName(name), place.Namespace, d.Target)
}

// objectsAt reads the deploy's manifest objects from git as of ref: the files kubectl apply -f would have read then.
func objectsAt(projectDir, ref string, d config.Deploy) ([]manifestObject, error) {
	path := filepath.Clean(d.Manifests)
	if filepath.IsAbs(path) {
		// An absolute path may still be inside the project.
		if rel, err := filepath.Rel(projectDir, path); err == nil {
			path = rel
		}
	}
	path = filepath.ToSlash(path)
	if filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
		return nil, fmt.Errorf("%s is outside the project, so git can't show it at %s", d.Manifests, shortRef(ref))
	}
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = projectDir
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return string(out), nil
	}

	kind, err := git("cat-file", "-t", ref+":./"+path)
	if err != nil {
		return nil, fmt.Errorf("%s isn't in git at %s", d.Manifests, shortRef(ref))
	}
	files := []string{path}
	if strings.TrimSpace(kind) == "tree" {
		// -z: names come unquoted. Paths are relative to the project dir, where git runs.
		listing, err := git("ls-tree", "-z", ref, "./"+path+"/")
		if err != nil {
			return nil, err
		}
		files = nil
		for _, entry := range strings.Split(listing, "\x00") {
			meta, file, ok := strings.Cut(entry, "\t")
			// Blobs directly in the directory: kubectl reads no subdirectories.
			if ok && strings.Fields(meta)[1] == "blob" && slices.Contains(manifestExts, filepath.Ext(file)) {
				files = append(files, file)
			}
		}
	}

	var out []manifestObject
	for _, file := range files {
		data, err := git("show", ref+":./"+file)
		if err != nil {
			return nil, err
		}
		objects, err := parseManifestObjects(file, []byte(data))
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}
