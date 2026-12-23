package deploy

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
	"github.com/deepak-science/kestrel/internal/swoop"
	"gopkg.in/yaml.v3"
)

// VersionsSchema is bumped when the JSON document changes incompatibly. 2: nixos lists objects, not names.
const VersionsSchema = 2

// VersionUse is one version of a chart or image and the deploys on it.
type VersionUse struct {
	Version string   `json:"version"`
	Deploys []string `json:"deploys"`
}

// VersionEntry is a chart or an image across the deploys that use it.
type VersionEntry struct {
	Kind string `json:"kind"` // "chart" or "image"
	Name string `json:"name"`
	// Versions is newest first.
	Versions []VersionUse `json:"versions"`
	Skew     bool         `json:"skew"`
}

// VersionReport is the chart and image versions the deploys name, read from config and files alone.
type VersionReport struct {
	Schema  int            `json:"schema"`
	Deploys int            `json:"deploys"`
	Entries []VersionEntry `json:"entries"`
	// Unpinned are helm deploys of a remote chart with no version:, which install whatever is newest.
	Unpinned []string `json:"unpinned"`
	// Unrendered are helm deploys: a chart's images are known only once it is rendered, so none are listed.
	Unrendered []string `json:"unrendered"`
	// Nixos is one row per nixos deploy: the release its host runs and the one its flake evaluates to.
	Nixos []NixosVersion `json:"nixos,omitempty"`
}

// NixosVersion is a nixos deploy's NixOS release and nixpkgs revision, running and evaluated.
// A side that couldn't be read is nil, and Errors says why.
type NixosVersion struct {
	Deploy    string           `json:"deploy"`
	Target    string           `json:"target"`
	Running   *nixhost.Release `json:"running"`
	Evaluated *nixhost.Release `json:"evaluated"`
	Errors    []string         `json:"errors,omitempty"`
}

// Differs reports whether both sides were read and name another release or nixpkgs revision.
func (v NixosVersion) Differs() bool {
	if v.Running == nil || v.Evaluated == nil {
		return false
	}
	if v.Running.Version != v.Evaluated.Version {
		return true
	}
	return v.Running.Revision != "" && v.Evaluated.Revision != "" && v.Running.Revision != v.Evaluated.Revision
}

// nixosVersion reads the host's current release over SSH and evaluates the flake's, without a build.
func nixosVersion(cfg *config.Config, name string, d config.Deploy) NixosVersion {
	v := NixosVersion{Deploy: name, Target: d.Target}
	ctx := context.Background()
	if t, ok := cfg.Targets[d.Target]; !ok {
		v.Errors = append(v.Errors, fmt.Sprintf("target %q not configured", d.Target))
	} else {
		h := nixhost.New(t.Host)
		h.Run = NixosRunner
		if rel, err := h.Release(ctx); err != nil {
			v.Errors = append(v.Errors, fmt.Sprintf("running: host %s: %s", d.Target, firstLine(err.Error())))
		} else {
			v.Running = &rel
		}
	}
	flake, attr, _ := strings.Cut(d.Nixos, "#")
	if rel, err := nixhost.EvalRelease(ctx, NixosRunner, cfg.ProjectDir(), cfg.ProjectPath(flake), attr); err != nil {
		v.Errors = append(v.Errors, "evaluated: "+firstLine(err.Error()))
	} else {
		v.Evaluated = &rel
	}
	return v
}

// untagged is the version shown for an image reference with no tag or digest.
const untagged = "(untagged)"

// Versions collects chart versions and manifest images for the named deploys.
func Versions(cfg *config.Config, names []string) (VersionReport, error) {
	report := VersionReport{Schema: VersionsSchema, Deploys: len(names), Unpinned: []string{}, Unrendered: []string{}}
	type key struct{ kind, name string }
	uses := map[key]map[string][]string{}
	add := func(kind, name, version, deploy string) {
		k := key{kind, name}
		if uses[k] == nil {
			uses[k] = map[string][]string{}
		}
		if !slices.Contains(uses[k][version], deploy) {
			uses[k][version] = append(uses[k][version], deploy)
		}
	}

	for _, name := range names {
		d := cfg.Deploys[name]
		// An entry with no source, or both, has no kind and would drop out of a report that still counts it.
		if err := d.Validate(name); err != nil {
			return report, err
		}
		switch d.Kind() {
		case config.DeployNixos:
			report.Nixos = append(report.Nixos, nixosVersion(cfg, name, d))
		case config.DeployHelm:
			report.Unrendered = append(report.Unrendered, name)
			version := d.Version
			if localChart(d) {
				v, err := localChartVersion(cfg.ProjectPath(d.Chart))
				if err != nil {
					return report, fmt.Errorf("%s: %w", name, err)
				}
				version = v
			} else if version == "" {
				report.Unpinned = append(report.Unpinned, name)
				continue
			}
			add("chart", chartRef(cfg, d), version, name)
		case config.DeployManifest:
			images, err := manifestImages(cfg.ProjectPath(d.Manifests))
			if err != nil {
				return report, fmt.Errorf("%s: %w", name, err)
			}
			for _, image := range images {
				repo, version := splitImage(image)
				add("image", repo, version, name)
			}
		}
	}

	for k, versions := range uses {
		entry := VersionEntry{Kind: k.kind, Name: k.name, Skew: len(versions) > 1}
		for version, on := range versions {
			sort.Strings(on)
			entry.Versions = append(entry.Versions, VersionUse{Version: version, Deploys: on})
		}
		sort.Slice(entry.Versions, func(i, j int) bool {
			return swoop.CompareVersions(entry.Versions[i].Version, entry.Versions[j].Version) > 0
		})
		report.Entries = append(report.Entries, entry)
	}
	// Charts before images, then by name.
	sort.Slice(report.Entries, func(i, j int) bool {
		a, b := report.Entries[i], report.Entries[j]
		if a.Kind != b.Kind {
			return a.Kind == "chart"
		}
		return a.Name < b.Name
	})
	sort.Strings(report.Unpinned)
	sort.Strings(report.Unrendered)
	return report, nil
}

// Skewed returns the entries whose deploys disagree on a version.
func (r VersionReport) Skewed() []VersionEntry {
	var out []VersionEntry
	for _, e := range r.Entries {
		if e.Skew {
			out = append(out, e)
		}
	}
	return out
}

// localChart reports whether a helm deploy's chart is a directory in this repo, not a repo or OCI chart.
func localChart(d config.Deploy) bool {
	return d.Chart != "" && d.Repo == "" && !strings.Contains(d.Chart, "://")
}

// chartRef names a chart so the same chart on two deploys compares as one: repo URL and name, an OCI ref, or a local path relative to the project.
func chartRef(cfg *config.Config, d config.Deploy) string {
	if d.Repo != "" {
		return strings.TrimSuffix(d.Repo, "/") + "/" + d.Chart
	}
	if !localChart(d) {
		return d.Chart
	}
	// An absolute path and a relative one to the same chart are one chart.
	if rel, err := filepath.Rel(cfg.ProjectDir(), cfg.ProjectPath(d.Chart)); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(filepath.Clean(d.Chart))
}

// localChartVersion reads version: from a chart directory's Chart.yaml, or from the one inside a packaged chart (.tgz).
func localChartVersion(dir string) (string, error) {
	var data []byte
	info, err := os.Stat(dir)
	if err == nil && !info.IsDir() {
		data, err = packagedChartYAML(dir)
	} else {
		data, err = os.ReadFile(filepath.Join(dir, "Chart.yaml"))
	}
	if err != nil {
		return "", fmt.Errorf("reading chart version: %w", err)
	}
	var chart struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(data, &chart); err != nil {
		return "", fmt.Errorf("reading %s: %w", filepath.Join(dir, "Chart.yaml"), err)
	}
	if chart.Version == "" {
		return "", fmt.Errorf("%s sets no version", filepath.Join(dir, "Chart.yaml"))
	}
	return chart.Version, nil
}

// maxChartYAML bounds what is read from an archive for one Chart.yaml.
const maxChartYAML = 1 << 20

// packagedChartYAML returns the chart's own Chart.yaml from a `helm package` archive, where it sits at <name>/Chart.yaml.
// A dependency's is deeper, under <name>/charts/.
func packagedChartYAML(archive string) ([]byte, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: not a packaged chart: %w", archive, err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: no Chart.yaml in the archive", archive)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", archive, err)
		}
		if parts := strings.Split(path.Clean(hdr.Name), "/"); len(parts) == 2 && parts[1] == "Chart.yaml" {
			return io.ReadAll(io.LimitReader(tr, maxChartYAML))
		}
	}
}

// manifestImages returns every container image named in the files `kubectl apply -f path` would read: one file, or the .yaml, .yml and .json files directly in a directory.
func manifestImages(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	files := []string{path}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		files = nil
		for _, e := range entries {
			if !e.IsDir() && slices.Contains([]string{".yaml", ".yml", ".json"}, filepath.Ext(e.Name())) {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
	}
	var images []string
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(f)
		for {
			var doc any
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("reading %s: %w", file, err)
			}
			images = collectImages(doc, images)
		}
		_ = f.Close()
	}
	return images, nil
}

var containerLists = []string{"containers", "initContainers", "ephemeralContainers"}

// collectImages walks an object for container lists at any depth, so a pod template is found in a Deployment, a CronJob or a custom resource alike.
func collectImages(node any, images []string) []string {
	switch n := node.(type) {
	case map[string]any:
		for key, value := range n {
			if list, ok := value.([]any); ok && slices.Contains(containerLists, key) {
				for _, c := range list {
					if container, ok := c.(map[string]any); ok {
						if image, ok := container["image"].(string); ok && image != "" {
							images = append(images, image)
						}
					}
				}
				continue
			}
			images = collectImages(value, images)
		}
	case []any:
		for _, value := range n {
			images = collectImages(value, images)
		}
	}
	return images
}

// splitImage splits an image reference into its repository and its tag, or its digest when it has no tag.
func splitImage(ref string) (repo, version string) {
	name, digest, _ := strings.Cut(ref, "@")
	// A colon before the last slash is a registry port, not a tag.
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		return name[:i], name[i+1:]
	}
	if digest != "" {
		return name, digest
	}
	return name, untagged
}

// PrintVersionsJSON writes the report as an indented JSON document.
func PrintVersionsJSON(w io.Writer, report VersionReport) error {
	if report.Entries == nil {
		report.Entries = []VersionEntry{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

// PrintVersions writes one row per version in use, then a row for unpinned charts, then a table of nixos deploys.
// A skewed entry names the deploys on each version except the most common one.
func PrintVersions(w io.Writer, report VersionReport) {
	if len(report.Entries) > 0 || len(report.Unpinned) > 0 || len(report.Nixos) == 0 {
		printChartsAndImages(w, report)
		if len(report.Nixos) > 0 {
			_, _ = fmt.Fprintln(w)
		}
	}
	if len(report.Nixos) > 0 {
		printNixosVersions(w, report.Nixos)
	}
}

// printNixosVersions writes two rows per nixos deploy, the running system and the evaluated one.
func printNixosVersions(w io.Writer, rows []NixosVersion) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NIXOS\tSYSTEM\tRELEASE\tVERSION\tNIXPKGS")
	line := func(name, side string, rel *nixhost.Release) {
		if rel == nil {
			_, _ = fmt.Fprintf(tw, "%s\t%s\tunread\t-\t-\n", name, side)
			return
		}
		rev := "-"
		if rel.Revision != "" {
			rev = rel.Revision[:min(12, len(rel.Revision))]
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", name, side, rel.Release, rel.Version, rev)
	}
	for _, v := range rows {
		line(v.Deploy, "running", v.Running)
		line("", "evaluated", v.Evaluated)
	}
	_ = tw.Flush()
}

func printChartsAndImages(w io.Writer, report VersionReport) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KIND\tNAME\tVERSION\tDEPLOYS\tWHERE")
	for _, e := range report.Entries {
		common := 0
		for i, v := range e.Versions {
			if len(v.Deploys) > len(e.Versions[common].Deploys) {
				common = i
			}
		}
		for i, v := range e.Versions {
			where := ""
			if e.Skew && i != common {
				where = swoop.NameList(v.Deploys)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", e.Kind, e.Name, v.Version, len(v.Deploys), where)
		}
	}
	if n := len(report.Unpinned); n > 0 {
		_, _ = fmt.Fprintf(tw, "chart\t-\tno version\t%d\t%s\n", n, swoop.NameList(report.Unpinned))
	}
	_ = tw.Flush()
}

// VersionNotes are the lines printed under the table: one per kind of finding, and what the table leaves out.
func VersionNotes(report VersionReport) []string {
	var notes []string
	if skewed := report.Skewed(); len(skewed) > 0 {
		names := make([]string, len(skewed))
		for i, e := range skewed {
			names[i] = e.Name
		}
		notes = append(notes, fmt.Sprintf("skew: %s", strings.Join(names, ", ")))
	}
	if n := len(report.Unpinned); n > 0 {
		notes = append(notes, fmt.Sprintf("missing: %d helm deploy(s) of a remote chart with no version:", n))
	}
	if n := len(report.Unrendered); n > 0 {
		notes = append(notes, fmt.Sprintf("not covered: images of %d helm deploy(s), which need a render: %s", n, swoop.NameList(report.Unrendered)))
	}
	var differ []string
	for _, v := range report.Nixos {
		if v.Differs() {
			differ = append(differ, v.Deploy)
		}
	}
	if len(differ) > 0 {
		notes = append(notes, fmt.Sprintf("differs: %d nixos deploy(s) run another NixOS version or nixpkgs than their flake evaluates to: %s", len(differ), swoop.NameList(differ)))
	}
	for _, v := range report.Nixos {
		for _, e := range v.Errors {
			notes = append(notes, fmt.Sprintf("unread: %s: %s", v.Deploy, e))
		}
	}
	return notes
}
