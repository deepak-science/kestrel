package deploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/swoop"
)

// Selection narrows the configured deploys for a batch or a listing.
type Selection struct {
	// Target limits to deploys on one target.
	Target string
	// Changed limits to deploys whose inputs changed: "true" diffs against the merge-base with main, ChangedApplied compares with each deploy's record, anything else is a git ref. Empty is off.
	Changed string
	// Ambient says how ChangedApplied reaches the clusters: credentials from the environment, as kestci has them.
	Ambient bool
}

// ChangedApplied is the Changed value that asks the clusters, not git: what differs from what was last applied.
// A branch of that name is still reachable as refs/heads/applied.
const ChangedApplied = "applied"

// Selected is what a Selection matched.
type Selected struct {
	// Names are sorted. Empty only for a Changed selection, where it means nothing changed.
	Names []string
	// Ref is what Changed was diffed against.
	Ref string
	// Removed are deploys .kestconfig had at Ref and no longer has. Nothing deploys them; their objects are still on the cluster.
	Removed []string
	// Removals are the removed: entries' deploys a run of this selection should carry out: all of them, or under a git ref those added or changed since it.
	// They are listed with Names, so a pipeline that deploys each listed name runs them; a batch runs every entry after its deploys, whatever is listed.
	Removals []string
	// removals are the removed: entries, on any target, that the config at Ref didn't have as they are now.
	removals []config.Removed
	// covered are the Removed deploys a removed: entry accounts for.
	covered []string
	// removedRecord says where one of Removed left its record. It reads git, so it runs only when asked.
	removedRecord func(name string) string
	// Applied is set for a ChangedApplied selection, with the record of every deploy considered, selected or not.
	Applied bool
	Records []RecordStatus
}

// Select applies a Selection to the configured deploys.
func Select(cfg *config.Config, sel Selection) (Selected, error) {
	names := cfg.DeployNames()
	removals := removalNames(cfg.RemovedFor("", sel.Target))
	if sel.Target != "" {
		if names = cfg.DeploysForTarget(sel.Target); len(names) == 0 && len(removals) == 0 {
			return Selected{}, fmt.Errorf("no deploys found for target %q", sel.Target)
		}
	}
	if sel.Changed == "" {
		if len(names) == 0 && len(removals) == 0 {
			return Selected{}, errors.New("no deploys found")
		}
		return Selected{Names: names, Removals: removals}, nil
	}

	if sel.Changed == ChangedApplied {
		// A removal leaves no record to compare with, and an entry still in config is one not yet finished.
		out, err := changedSinceApplied(names, ReadRecords(cfg, names, Policy{Ambient: sel.Ambient}))
		if err == nil {
			out.Removals = removals
		}
		return out, err
	}

	if err := checkSymlinks(cfg, names); err != nil {
		return Selected{}, err
	}
	ref := sel.Changed
	if ref == "true" {
		ref = ""
	}
	out, err := changedSince(cfg, names, ref)
	if err != nil {
		return Selected{}, err
	}
	for _, e := range out.removals {
		if sel.Target == "" || e.Target == sel.Target {
			out.Removals = append(out.Removals, e.Deploy)
		}
	}
	slices.Sort(out.Removals)
	out.Removals = slices.Compact(out.Removals)
	return out, nil
}

// removalNames are the deploys a list of removed: entries names, sorted, each once.
func removalNames(entries []config.Removed) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Deploy)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// changedRemovals are the removed: entries the config at the ref didn't have as they are now.
func changedRemovals(entries []config.Removed, old *config.Config) []config.Removed {
	if old == nil {
		return entries
	}
	var out []config.Removed
	for _, e := range entries {
		if !slices.ContainsFunc(old.Removed, func(was config.Removed) bool { return reflect.DeepEqual(was, e) }) {
			out = append(out, e)
		}
	}
	return out
}

// changedSince narrows names to the deploys with an input, or a config entry, that differs between ref and the working tree. An empty ref is the merge-base with main.
func changedSince(cfg *config.Config, names []string, ref string) (Selected, error) {
	ch, err := swoop.ChangedFiles(cfg.ProjectDir(), ref)
	if err != nil {
		return Selected{}, fmt.Errorf("detecting changed deploys: %w", err)
	}
	files := make([]string, len(ch.Files))
	for i, f := range ch.Files {
		files[i] = filepath.Join(ch.RepoRoot, f)
	}

	out := Selected{Ref: ch.Ref}
	// Both sides of the entry comparison are the project file, each given the same global fallback: comparing cfg itself would count global settings as a change.
	var now, old *config.Config
	configChanged := cfg.Sources.Project != "" && slices.Contains(files, cfg.Sources.Project)
	if configChanged {
		if now, err = config.LoadFromPath(cfg.Sources.Project); err != nil {
			return Selected{}, err
		}
		global, err := config.LoadGlobal()
		if err != nil {
			return Selected{}, fmt.Errorf("loading global config: %w", err)
		}
		inheritScripts(now, global.Helm.DeployScripts)
		if old = configAt(cfg.Sources.Project, ch.Ref); old != nil {
			inheritScripts(old, global.Helm.DeployScripts)
			for name := range old.Deploys {
				if _, ok := now.Deploys[name]; !ok {
					out.Removed = append(out.Removed, name)
				}
			}
			slices.Sort(out.Removed)
			for _, name := range out.Removed {
				// An entry for another target leaves this one's objects where they are.
				if target := old.Deploys[name].Target; target != "" && len(now.RemovedFor(name, target)) > 0 {
					out.covered = append(out.covered, name)
				}
			}
			out.removedRecord = func(name string) string { return removedRecord(old, cfg.ProjectDir(), ch.Ref, name) }
		}
	}
	if configChanged {
		out.removals = changedRemovals(now.Removed, old)
	}
	if out.Names, err = changedDeploys(cfg, now, old, configChanged, names, files); err != nil {
		return Selected{}, err
	}
	return out, nil
}

// changedSinceApplied narrows names to the deploys whose record doesn't say the tree is what was last applied.
// A deploy with records off has nothing to compare, and skipping or redeploying it unasked would both be guesses, so it is refused.
func changedSinceApplied(names []string, records []RecordStatus) (Selected, error) {
	out := Selected{Applied: true, Records: records}
	var off []string
	for _, st := range records {
		switch {
		case st.Off:
			off = append(off, st.Name)
		case st.Changed():
			out.Names = append(out.Names, st.Name)
		}
	}
	if len(off) > 0 {
		return Selected{}, fmt.Errorf("--changed=%s can't say whether these deploys changed, since they keep no record (records: false): %s\nselect a target without them with --target, or deploy them by name", ChangedApplied, strings.Join(off, ", "))
	}
	return out, nil
}

// checkSymlinks refuses a --changed selection over deploys with a symlinked input.
// Changed files are matched by path as written, so a change behind a symlink would be skipped without a word.
func checkSymlinks(cfg *config.Config, names []string) error {
	linked := symlinkedInputs(cfg, names)
	var found []string
	for _, name := range names {
		for _, p := range linked[name] {
			found = append(found, fmt.Sprintf("  %s: %s", name, p))
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("--changed can't be trusted here: these deploy inputs are symlinks, or sit behind one, and changes behind a symlink aren't seen\n%s\nDON'T USE SYMLINKS for deploy inputs: point the deploy at the real path, or deploy by name", strings.Join(found, "\n"))
}

// symlinkedInputs maps each deploy to its inputs that are symlinks or sit behind one.
func symlinkedInputs(cfg *config.Config, names []string) map[string][]string {
	root := cfg.ProjectDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	// through reports whether a path inside the project crosses a symlink. Missing paths and paths outside the project aren't judged.
	through := func(p string) bool {
		rel, err := filepath.Rel(root, filepath.Clean(cfg.ProjectPath(p)))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
		real, err := filepath.EvalSymlinks(filepath.Join(root, rel))
		return err == nil && real != filepath.Join(realRoot, rel)
	}

	found := map[string][]string{}
	for _, name := range names {
		d := cfg.Deploys[name]
		inputs := append(slices.Clone(d.Values), cfg.EffectiveDeployScriptsForDeploy(d)...)
		inputs = append(inputs, d.PostDeployScripts...)
		if d.Manifests != "" {
			inputs = append(inputs, d.Manifests)
			entries, _ := os.ReadDir(cfg.ProjectPath(d.Manifests))
			for _, e := range entries {
				inputs = append(inputs, filepath.Join(d.Manifests, e.Name()))
			}
		}
		if localChart(d) {
			inputs = append(inputs, d.Chart)
		}
		if d.Nixos != "" {
			flake, _, _ := strings.Cut(d.Nixos, "#")
			inputs = append(inputs, flake)
		}
		for _, p := range inputs {
			if through(p) {
				found[name] = append(found[name], p)
			}
		}
	}
	return found
}

// inheritScripts gives a project config the global deploy scripts when it sets none, as composing does.
// Without it a deploy going from inheriting global scripts to `deploy_scripts: []` would compare as unchanged.
func inheritScripts(project *config.Config, global []string) {
	if len(project.Helm.DeployScripts) == 0 {
		project.Helm.DeployScripts = global
	}
}

// configAt reads the project config as of ref. Nil means there was none, or it didn't parse: every deploy then counts as new.
func configAt(configPath, ref string) *config.Config {
	cmd := exec.Command("git", "show", ref+":./"+filepath.Base(configPath))
	cmd.Dir = filepath.Dir(configPath)
	data, err := cmd.Output()
	if err != nil {
		return nil
	}
	old, err := config.Parse(data)
	if err != nil {
		return nil
	}
	return old
}

// changedDeploys is the pure logic: the names whose entry differs between the project configs now and old, or that have an input among files (absolute paths).
func changedDeploys(cfg, now, old *config.Config, configChanged bool, names, files []string) ([]string, error) {
	var out []string
	for _, name := range names {
		in, err := deployInputs(cfg, cfg.Deploys[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		changed := configChanged && entryChanged(now, old, name)
		for i := 0; !changed && i < len(files); i++ {
			changed = in.has(files[i])
		}
		if changed {
			out = append(out, name)
		}
	}
	return out, nil
}

// entryChanged compares what a deploy applies, and where, between two project configs.
func entryChanged(now, old *config.Config, name string) bool {
	if old == nil {
		return true
	}
	was, ok := old.Deploys[name]
	if !ok {
		return true
	}
	is := now.Deploys[name]
	if !slices.Equal(now.EffectiveDeployScriptsForDeploy(is), old.EffectiveDeployScriptsForDeploy(was)) {
		return true
	}
	if !reflect.DeepEqual(applied(is), applied(was)) {
		return true
	}
	return !reflect.DeepEqual(appliedTarget(now.Targets[is.Target]), appliedTarget(old.Targets[was.Target]))
}

// applied is the deploy entry less its scripts, compared separately, and less snapshot and record settings, which change no object.
func applied(d config.Deploy) config.Deploy {
	d.DeployScripts = nil
	d.SnapshotClass, d.SnapshotSkip, d.SnapshotKeep, d.SnapshotOnDeploy = "", nil, nil, nil
	d.Records, d.RecordNamespace, d.Inventory = nil, "", nil
	return d
}

func appliedTarget(t config.TargetConfig) config.TargetConfig {
	t.Snapshot = config.TargetSnapshotConfig{}
	t.Records, t.RecordNamespace = nil, ""
	return t
}

// CheckBatchFlags rejects flag combinations around --changed / --list. nargs and atDash are cobra's len(args) and ArgsLenAtDash.
func CheckBatchFlags(changed string, list, asJSON bool, nargs, atDash int) error {
	if asJSON && !list {
		return errors.New("--json needs --list")
	}
	positional := atDash
	if atDash < 0 {
		positional = nargs
	}
	if (changed != "" || list) && positional > 0 {
		// `--changed HEAD~1` parses as --changed plus an argument, which would otherwise reach kubectl/helm.
		return errors.New("--changed and --list select the apps, so they take no app argument; pass a ref as --changed=<ref>")
	}
	return nil
}

// PrintSelection writes the selected names, one per line or as a JSON array.
func PrintSelection(w io.Writer, names []string, asJSON bool) error {
	if asJSON {
		if names == nil {
			names = []string{}
		}
		return json.NewEncoder(w).Encode(names)
	}
	for _, n := range names {
		if _, err := fmt.Fprintln(w, n); err != nil {
			return err
		}
	}
	return nil
}

// Listed is what --list prints: the selected deploys and the removals, sorted, a name in both once.
func (s Selected) Listed() []string {
	out := append(slices.Clone(s.Names), s.Removals...)
	slices.Sort(out)
	return slices.Compact(out)
}

// RemovedRecord says where a deploy in Removed left its record, or "" for any other name.
func (s Selected) RemovedRecord(name string) string {
	if s.removedRecord == nil || !slices.Contains(s.Removed, name) {
		return ""
	}
	return s.removedRecord(name)
}

// Notes are the lines a Changed selection reports before acting: removed deploys, why each deploy was selected against its record, and nothing having changed.
func (s Selected) Notes() []string {
	var notes []string
	for _, name := range s.Removed {
		note := fmt.Sprintf("note: deploy %q was removed from .kestconfig since %s; nothing deploys it now, and its objects are still on the cluster", name, shortRef(s.Ref))
		if slices.Contains(s.covered, name) {
			note = fmt.Sprintf("note: deploy %q was removed from .kestconfig since %s; a removed: entry has a deploy run delete what it left on the cluster", name, shortRef(s.Ref))
		}
		if where := s.RemovedRecord(name); where != "" {
			note += "; " + where
		}
		notes = append(notes, note)
	}
	if s.Applied {
		for _, st := range s.Records {
			if st.Changed() {
				notes = append(notes, fmt.Sprintf("%s: %s", st.Name, st.Reason))
			}
		}
		if len(s.Names) == 0 {
			notes = append(notes, "no deploys changed since they were last applied")
		}
	}
	if s.Ref != "" && len(s.Names) == 0 {
		notes = append(notes, fmt.Sprintf("no deploys changed since %s", shortRef(s.Ref)))
	}
	return notes
}

// shortRef abbreviates a full commit hash and leaves a named ref alone.
func shortRef(ref string) string {
	if len(ref) == 40 && strings.Trim(ref, "0123456789abcdef") == "" {
		return ref[:12]
	}
	return ref
}
