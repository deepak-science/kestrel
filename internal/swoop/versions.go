package swoop

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

// VersionsSchema is bumped when the JSON document changes incompatibly.
const VersionsSchema = 1

const lockFile = ".terraform.lock.hcl"

// VersionUse is one version of a tool or provider and the roots on it.
type VersionUse struct {
	Version string   `json:"version"`
	Roots   []string `json:"roots"`
}

// VersionEntry is a pinned tool or a locked provider across the roots that use it.
type VersionEntry struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Versions is newest first.
	Versions []VersionUse `json:"versions"`
	Skew     bool         `json:"skew"`
}

// VersionReport is what the roots pin and lock, read from files alone.
type VersionReport struct {
	Schema  int            `json:"schema"`
	Roots   int            `json:"roots"`
	Entries []VersionEntry `json:"entries"`
	// Unpinned roots have no version-pin file; Unlocked roots have no provider lock file.
	Unpinned []string `json:"unpinned"`
	Unlocked []string `json:"unlocked"`
}

// Skewed returns the entries whose roots disagree on a version.
func (r VersionReport) Skewed() []VersionEntry {
	var out []VersionEntry
	for _, e := range r.Entries {
		if e.Skew {
			out = append(out, e)
		}
	}
	return out
}

// Failed returns one line per named check ("skew", "pin", "lock") the report fails.
// No checks means skew alone.
func (r VersionReport) Failed(checks []string) ([]string, error) {
	if len(checks) == 0 {
		checks = []string{"skew"}
	}
	var failed []string
	for _, check := range checks {
		n, what := 0, ""
		switch check {
		case "skew":
			n, what = len(r.Skewed()), "version(s) skew across roots"
		case "pin":
			n, what = len(r.Unpinned), "root(s) with no version pin"
		case "lock":
			n, what = len(r.Unlocked), "root(s) with no "+lockFile
		default:
			return nil, fmt.Errorf("terraform.version_checks: unknown check %q (want skew, pin or lock)", check)
		}
		if n > 0 {
			failed = append(failed, fmt.Sprintf("%d %s", n, what))
		}
	}
	return failed, nil
}

// LockedProvider is one provider block of a dependency lock file.
type LockedProvider struct {
	Source  string
	Version string
}

var (
	lockProviderRe = regexp.MustCompile(`^provider\s+"([^"]+)"\s*\{`)
	lockVersionRe  = regexp.MustCompile(`^\s*version\s*=\s*"([^"]+)"`)
)

// ParseLock reads the provider versions out of a dependency lock file.
// The file is generated, so a line scan is exact.
func ParseLock(r io.Reader) ([]LockedProvider, error) {
	var out []LockedProvider
	source := ""
	sc := bufio.NewScanner(r)
	// Hash lists are long, but each hash is its own line; the default buffer is enough.
	for sc.Scan() {
		line := sc.Text()
		if m := lockProviderRe.FindStringSubmatch(line); m != nil {
			source = m[1]
			continue
		}
		if strings.HasPrefix(line, "}") {
			source = ""
			continue
		}
		if source == "" {
			continue
		}
		if m := lockVersionRe.FindStringSubmatch(line); m != nil {
			out = append(out, LockedProvider{Source: source, Version: m[1]})
			source = ""
		}
	}
	return out, sc.Err()
}

// parsedVersion is a release core and its prerelease identifiers, by semver's rules.
type parsedVersion struct {
	core []int
	pre  []string
}

func parseVersion(s string) (parsedVersion, bool) {
	s = strings.TrimPrefix(s, "v")
	s, _, _ = strings.Cut(s, "+")
	core, pre, hasPre := strings.Cut(s, "-")
	var v parsedVersion
	for _, part := range strings.Split(core, ".") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return parsedVersion{}, false
		}
		v.core = append(v.core, n)
	}
	if hasPre {
		v.pre = strings.Split(pre, ".")
	}
	return v, true
}

// CompareVersions orders by semver precedence: positive when a is newer than b.
// A value that isn't a version (a constraint, a channel name) sorts below every version, and such values sort by text, so the order is total.
func CompareVersions(a, b string) int {
	va, okA := parseVersion(a)
	vb, okB := parseVersion(b)
	switch {
	case !okA && !okB:
		return strings.Compare(a, b)
	case !okA:
		return -1
	case !okB:
		return 1
	}
	for i := 0; i < len(va.core) || i < len(vb.core); i++ {
		var na, nb int
		if i < len(va.core) {
			na = va.core[i]
		}
		if i < len(vb.core) {
			nb = vb.core[i]
		}
		if na != nb {
			return na - nb
		}
	}
	// A release outranks its own prereleases.
	if (len(va.pre) == 0) != (len(vb.pre) == 0) {
		if len(va.pre) == 0 {
			return 1
		}
		return -1
	}
	for i := 0; i < len(va.pre) && i < len(vb.pre); i++ {
		ia, errA := strconv.Atoi(va.pre[i])
		ib, errB := strconv.Atoi(vb.pre[i])
		switch {
		case errA == nil && errB == nil:
			if ia != ib {
				return ia - ib
			}
		// Numeric identifiers rank below alphanumeric ones.
		case errA == nil:
			return -1
		case errB == nil:
			return 1
		default:
			if c := strings.Compare(va.pre[i], vb.pre[i]); c != 0 {
				return c
			}
		}
	}
	if len(va.pre) != len(vb.pre) {
		return len(va.pre) - len(vb.pre)
	}
	return strings.Compare(a, b)
}

// providerName drops the public registry hosts, so one provider installed by terraform and by tofu compares as one.
func providerName(source string) string {
	for _, host := range []string{"registry.terraform.io/", "registry.opentofu.org/"} {
		if rest, ok := strings.CutPrefix(source, host); ok {
			return rest
		}
	}
	return source
}

// pinTool names the binary a root's pin file is for, with the pinned version.
// .terraform-version pins whichever binary the project runs, so it takes command's name.
func pinTool(dir, command string) (tool, version string, err error) {
	for _, pin := range []struct{ file, tool string }{{".opentofu-version", "tofu"}, {".terraform-version", filepath.Base(command)}} {
		data, err := os.ReadFile(filepath.Join(dir, pin.file))
		if os.IsNotExist(err) {
			continue
		}
		// A pin that exists but can't be read must not fall through to the other file or to "no pin".
		if err != nil {
			return "", "", fmt.Errorf("reading %s: %w", pin.file, err)
		}
		return pin.tool, strings.TrimSpace(string(data)), nil
	}
	return "", "", nil
}

// Versions collects the pin and locked provider versions of roots.
// command is the terraform-compatible binary the project runs.
func Versions(roots []Root, command string) (VersionReport, error) {
	report := VersionReport{Schema: VersionsSchema, Roots: len(roots), Unpinned: []string{}, Unlocked: []string{}}
	type key struct{ kind, name string }
	uses := map[key]map[string][]string{}
	add := func(kind, name, version, root string) {
		k := key{kind, name}
		if uses[k] == nil {
			uses[k] = map[string][]string{}
		}
		// One lock file can hold a provider under both public registries; that is still one root.
		if on := uses[k][version]; len(on) > 0 && on[len(on)-1] == root {
			return
		}
		uses[k][version] = append(uses[k][version], root)
	}

	for _, root := range roots {
		tool, version, err := pinTool(root.AbsPath, command)
		if err != nil {
			return report, fmt.Errorf("%s: %w", root.Path, err)
		}
		if version != "" {
			add("tool", tool, version, root.Path)
		} else {
			report.Unpinned = append(report.Unpinned, root.Path)
		}

		f, err := os.Open(filepath.Join(root.AbsPath, lockFile))
		if os.IsNotExist(err) {
			report.Unlocked = append(report.Unlocked, root.Path)
			continue
		}
		if err != nil {
			return report, fmt.Errorf("%s: %w", root.Path, err)
		}
		providers, err := ParseLock(f)
		_ = f.Close()
		if err != nil {
			return report, fmt.Errorf("%s: reading %s: %w", root.Path, lockFile, err)
		}
		for _, p := range providers {
			add("provider", providerName(p.Source), p.Version, root.Path)
		}
	}

	for k, versions := range uses {
		entry := VersionEntry{Kind: k.kind, Name: k.name, Skew: len(versions) > 1}
		for version, on := range versions {
			sort.Strings(on)
			entry.Versions = append(entry.Versions, VersionUse{Version: version, Roots: on})
		}
		sort.Slice(entry.Versions, func(i, j int) bool {
			return CompareVersions(entry.Versions[i].Version, entry.Versions[j].Version) > 0
		})
		report.Entries = append(report.Entries, entry)
	}
	// Tools before providers, then by name.
	sort.Slice(report.Entries, func(i, j int) bool {
		a, b := report.Entries[i], report.Entries[j]
		if a.Kind != b.Kind {
			return a.Kind == "tool"
		}
		return a.Name < b.Name
	})
	sort.Strings(report.Unpinned)
	sort.Strings(report.Unlocked)
	return report, nil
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

// maxNamedRoots caps the roots a table row names; the JSON report has them all.
const maxNamedRoots = 5

// NameList joins names for a table cell, eliding past maxNamedRoots.
func NameList(roots []string) string {
	if len(roots) <= maxNamedRoots {
		return strings.Join(roots, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(roots[:maxNamedRoots], ", "), len(roots)-maxNamedRoots)
}

// PrintVersions writes one row per version in use, then a row each for roots with no pin and no lock file.
// A skewed entry names the roots on each version except the most common one.
func PrintVersions(w io.Writer, report VersionReport) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KIND\tNAME\tVERSION\tROOTS\tWHERE")
	for _, e := range report.Entries {
		common := 0
		for i, v := range e.Versions {
			if len(v.Roots) > len(e.Versions[common].Roots) {
				common = i
			}
		}
		for i, v := range e.Versions {
			where := ""
			if e.Skew && i != common {
				where = NameList(v.Roots)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", e.Kind, e.Name, v.Version, len(v.Roots), where)
		}
	}
	if n := len(report.Unpinned); n > 0 {
		_, _ = fmt.Fprintf(tw, "tool\t-\tno pin\t%d\t%s\n", n, NameList(report.Unpinned))
	}
	if n := len(report.Unlocked); n > 0 {
		_, _ = fmt.Fprintf(tw, "provider\t-\tno lock\t%d\t%s\n", n, NameList(report.Unlocked))
	}
	_ = tw.Flush()
}

// VersionNotes are the lines printed under the table: one per kind of finding.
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
		notes = append(notes, fmt.Sprintf("missing: %d root(s) with no version pin", n))
	}
	if n := len(report.Unlocked); n > 0 {
		notes = append(notes, fmt.Sprintf("missing: %d root(s) with no %s", n, lockFile))
	}
	return notes
}
