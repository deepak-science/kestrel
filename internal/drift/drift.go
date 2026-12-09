// Package drift is the read-only sweep behind `kest drift` and `kestci drift`: plan every terraform root and diff every deploy, then report one table.
package drift

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/swoop"
)

// Statuses.
const (
	Clean = "clean"
	Drift = "drift"
	Error = "error"
	// Skipped is an excluded check; Summary holds the reason.
	Skipped = "skipped"
)

// Item is one checked root or deploy.
type Item struct {
	Kind string `json:"kind"` // "root" or "deploy"
	Name string `json:"name"`
	// Target is a deploy's target, or the one a root is bound to under roots:.
	Target  string   `json:"target,omitempty"`
	Status  string   `json:"status"`
	Summary string   `json:"summary,omitempty"`
	Details []string `json:"details,omitempty"`
	Error   string   `json:"error,omitempty"`
	// Ignored lists what drift.ignore left out of a deploy's check. It never makes an item drift.
	Ignored []string `json:"ignored,omitempty"`
}

// Sweep checks roots and deploys. The zero value is the `kest drift` posture; Ambient is kestci's.
type Sweep struct {
	Cfg         *config.Config
	BaseDir     string
	Environment string
	Ambient     bool
	// Init runs `init` on every root first, one at a time.
	Init bool
	// Parallel is how many checks run at once. Values below 1 mean 1.
	Parallel int
	// Progress gets a line per finished check. Defaults to os.Stderr.
	Progress io.Writer
	// Orphans finds a target's orphaned records. Defaults to deploy.Orphans.
	Orphans func(target string) (deploy.OrphanReport, error)
	// Ignore holds each deploy's drift.ignore rules, from Selection.
	Ignore map[string][]config.DriftIgnore
}

type job struct {
	root   *swoop.Root
	deploy string
}

// Run checks every root and deploy and returns the results in input order: roots, then deploys.
func (s Sweep) Run(roots []swoop.Root, deploys []string) []Item {
	progress := s.Progress
	if progress == nil {
		progress = os.Stderr
	}
	items := make([]Item, len(roots)+len(deploys))
	jobs := make([]job, 0, len(items))
	for i := range roots {
		jobs = append(jobs, job{root: &roots[i]})
	}
	for _, d := range deploys {
		jobs = append(jobs, job{deploy: d})
	}

	failedInit := map[int]error{}
	if s.Init {
		for i := range roots {
			_, _ = fmt.Fprintf(progress, "init %s\n", roots[i].Path)
			if err := swoop.DriftInit(s.Cfg, roots[i], s.rootResolution(roots[i]), s.swoopPolicy()); err != nil {
				failedInit[i] = err
				continue
			}
			roots[i].Initialized = true
		}
	}

	plans := make([]*swoop.DriftResult, len(jobs))
	var mu sync.Mutex
	done := 0
	sem := make(chan struct{}, max(s.Parallel, 1))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			var it Item
			if err, ok := failedInit[i]; ok {
				it = Item{Kind: "root", Name: j.root.Path, Target: s.Cfg.RootTarget(j.root.Path), Status: Error, Error: err.Error()}
			} else if j.root != nil {
				it, plans[i] = s.checkRoot(*j.root)
			} else {
				it = s.checkDeploy(j.deploy)
			}
			mu.Lock()
			items[i] = it
			done++
			_, _ = fmt.Fprintf(progress, "[%d/%d] %s %s: %s\n", done, len(jobs), it.Kind, it.Name, it.Status)
			mu.Unlock()
		}()
	}
	wg.Wait()

	// After the workers: state is one unlocked file per project.
	for i, p := range plans {
		if p != nil {
			swoop.RecordAction(s.BaseDir, jobs[i].root.Path, "plan", &swoop.ExecResult{ExitCode: p.ExitCode, PlanSummary: p.Summary, PlanResources: p.Resources, Changes: p.Changes})
		}
	}
	return append(items, s.orphaned(deploys, progress)...)
}

// orphaned sweeps each target the checked deploys name for records no deploy accounts for.
// A target left with no deploys at all isn't swept: nothing says it holds any.
func (s Sweep) orphaned(deploys []string, progress io.Writer) []Item {
	find := s.Orphans
	if find == nil {
		find = func(target string) (deploy.OrphanReport, error) {
			return deploy.Orphans(s.Cfg, target, deploy.Policy{Ambient: s.Ambient})
		}
	}
	seen := map[string]bool{}
	var targets []string
	for _, name := range deploys {
		if t := s.Cfg.Deploys[name].Target; t != "" && !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	slices.Sort(targets)
	var items []Item
	for _, target := range targets {
		rep, err := find(target)
		if err != nil {
			items = append(items, Item{Kind: "deploy", Name: "(orphans)", Target: target, Status: Error, Error: err.Error()})
			_, _ = fmt.Fprintf(progress, "orphans on %s: %s\n", target, Error)
			continue
		}
		if rep.Partial != "" {
			_, _ = fmt.Fprintf(progress, "note: orphans on %s: %s\n", target, rep.Partial)
		}
		for _, o := range rep.Orphans {
			items = append(items, Item{Kind: "deploy", Name: o.Deploy, Target: target, Status: Drift, Details: o.Details})
		}
		_, _ = fmt.Fprintf(progress, "orphans on %s: %d\n", target, len(rep.Orphans))
	}
	return items
}

func (s Sweep) swoopPolicy() swoop.Policy { return swoop.Policy{Ambient: s.Ambient} }

func (s Sweep) rootResolution(root swoop.Root) swoop.Resolution {
	return swoop.EffectiveProfiles(s.Cfg, root, s.Environment)
}

// checkRoot returns the plan result too, for recording when it completed.
func (s Sweep) checkRoot(root swoop.Root) (Item, *swoop.DriftResult) {
	resolution := s.rootResolution(root)
	it := Item{Kind: "root", Name: root.Path, Target: resolution.Target}
	res, err := swoop.DriftPlan(s.Cfg, root, resolution, s.swoopPolicy())
	switch {
	case err != nil:
		it.Status, it.Error = Error, err.Error()
		return it, nil
	case res.Changes:
		it.Status, it.Summary, it.Details = Drift, res.Summary, res.Resources
		if res.ResourcesErr != nil {
			it.Details = []string{"(no per-resource detail: " + res.ResourcesErr.Error() + ")"}
		}
	default:
		it.Status, it.Summary = Clean, res.Summary
	}
	return it, &res
}

func (s Sweep) checkDeploy(name string) Item {
	it := Item{Kind: "deploy", Name: name}
	d, ok := s.Cfg.Deploys[name]
	if !ok {
		it.Status, it.Error = Error, "not found in .kestconfig"
		return it
	}
	it.Target = d.Target
	res, err := deploy.Resolve(s.Cfg, d.Target)
	if err != nil {
		it.Status, it.Error = Error, err.Error()
		return it
	}
	rep, err := deploy.Drift(s.Cfg, name, d, res, deploy.Policy{Ambient: s.Ambient, DriftIgnore: s.Ignore[name]})
	it.Ignored = rep.Ignored
	switch {
	case err != nil:
		it.Status, it.Error = Error, err.Error()
	case rep.Drift:
		it.Status, it.Details = Drift, rep.Details
	default:
		it.Status = Clean
	}
	return it
}

// Counts tallies checked items by status; skipped items are in none of the three.
func Counts(items []Item) (clean, drifted, errored int) {
	for _, it := range items {
		switch it.Status {
		case Clean:
			clean++
		case Drift:
			drifted++
		case Error:
			errored++
		}
	}
	return
}

// Result maps a sweep to the exit contract: an error if any check failed, else swoop.ErrChanges if anything drifted.
func Result(items []Item) error {
	clean, drifted, errored := Counts(items)
	switch {
	case errored > 0:
		return fmt.Errorf("%d of %d check(s) failed", errored, clean+drifted+errored)
	case drifted > 0:
		return swoop.ErrChanges
	}
	return nil
}

// PrintTable writes one row per item, with extra detail lines under it, then the tally.
func PrintTable(w io.Writer, items []Item) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KIND\tNAME\tSTATUS\tDETAIL")
	for _, it := range items {
		lines := it.Details
		switch {
		case it.Error != "":
			lines = []string{it.Error}
		case len(lines) == 0:
			lines = []string{it.Summary}
		case it.Summary != "":
			// A drifted root: the plan's tally, then its resources.
			lines = append([]string{it.Summary}, lines...)
		}
		if len(it.Ignored) > 0 && it.Error == "" {
			note := "ignored (drift.ignore): " + strings.Join(it.Ignored, "; ")
			if len(lines) == 1 && lines[0] == "" {
				lines = []string{note}
			} else {
				lines = append(lines, note)
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", it.Kind, it.Name, strings.ToUpper(it.Status), lines[0])
		for _, l := range lines[1:] {
			_, _ = fmt.Fprintf(tw, "\t\t\t%s\n", l)
		}
	}
	_ = tw.Flush()
	clean, drifted, errored := Counts(items)
	checked := clean + drifted + errored
	_, _ = fmt.Fprintf(w, "\n%d checked: %d clean, %d drifted, %d errored", checked, clean, drifted, errored)
	if skipped := len(items) - checked; skipped > 0 {
		_, _ = fmt.Fprintf(w, "; %d skipped", skipped)
	}
	_, _ = fmt.Fprintln(w)
}

// SchemaVersion is the version of the --json document. It moves when a field is renamed, removed or changes meaning; added fields don't move it.
const SchemaVersion = 1

// Document is the --json output of a sweep.
type Document struct {
	Schema      int       `json:"schema"`
	GeneratedAt time.Time `json:"generated_at"`
	// Commit is the HEAD the sweep compared against; empty outside a git repo.
	Commit string `json:"commit,omitempty"`
	Items  []Item `json:"items"`
}

// PrintJSON writes the sweep as a Document.
func PrintJSON(w io.Writer, doc Document) error {
	if doc.Items == nil {
		doc.Items = []Item{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// Filter narrows a sweep: Only is "", "terraform" or "deploys"; Dir limits roots to a top-level dir; Target limits deploys to a target.
type Filter struct {
	Only   string
	Dir    string
	Target string
	// ExcludeRoots and ExcludeDeploys drop checks from whatever the other filters select, on top of the project's drift: exclusions.
	ExcludeRoots   []string
	ExcludeDeploys []string
	// CI is the kestci posture, which decides whether a configured exclusion's only: applies.
	CI bool

	// allRoots is every discovered root, kept by Select to validate root exclusions.
	allRoots []swoop.Root
}

// Selection is what a sweep checks, plus the excluded checks it would otherwise have run.
type Selection struct {
	Roots   []swoop.Root
	Deploys []string
	Skipped []Item
	// Ignore holds the drift.ignore rules for the selected deploys that apply to this binary.
	Ignore map[string][]config.DriftIgnore
}

// exclusion is one configured or flag-given exclusion.
type exclusion struct {
	subject string
	reason  string
	// source names where it came from, for errors.
	source string
	// active is false for a configured exclusion that belongs to the other binary; it is still validated.
	active bool
}

// Validate rejects an unknown Only.
func (f Filter) Validate() error {
	switch f.Only {
	case "", "terraform", "deploys":
		return nil
	}
	return fmt.Errorf("--only must be terraform or deploys, not %q", f.Only)
}

// WantRoots reports whether the caller needs to discover roots.
func (f Filter) WantRoots() bool { return f.Only != "deploys" }

func (f Filter) applies(only string) bool {
	return only == "" || (only == "kestci") == f.CI
}

// Select applies the filter and the project's drift: exclusions to discovered roots and the configured deploys.
// A --dir or --target that matches nothing is an error: a sweep that quietly drops what was asked for reads as clean.
func Select(cfg *config.Config, roots []swoop.Root, f Filter) (Selection, error) {
	var sel Selection
	if cfg != nil {
		if err := cfg.Drift.Validate(); err != nil {
			return sel, err
		}
	}
	f.allRoots = roots
	switch {
	case !f.WantRoots() && f.Dir != "":
		return sel, errors.New("--dir selects terraform roots; it can't be combined with --only deploys")
	case !f.WantRoots():
		roots = nil
	case f.Dir != "":
		if roots = swoop.ResolveByDir(roots, f.Dir); len(roots) == 0 {
			return sel, fmt.Errorf("--dir %q matched no terraform roots", f.Dir)
		}
	}
	var deploys []string
	switch {
	case f.Only == "terraform" && f.Target != "":
		return sel, errors.New("--target selects deploys; it can't be combined with --only terraform")
	case f.Only != "terraform" && cfg != nil:
		deploys = cfg.DeployNames()
		if f.Target != "" {
			if deploys = cfg.DeploysForTarget(f.Target); len(deploys) == 0 {
				return sel, fmt.Errorf("--target %q matched no deploys", f.Target)
			}
		}
	}
	var err error
	if sel.Roots, sel.Skipped, err = excludeRoots(cfg, roots, f); err != nil {
		return Selection{}, err
	}
	var skipped []Item
	if sel.Deploys, skipped, err = excludeDeploys(cfg, deploys, f); err != nil {
		return Selection{}, err
	}
	sel.Skipped = append(sel.Skipped, skipped...)
	if sel.Ignore, err = ignoreRules(cfg, sel.Deploys, f); err != nil {
		return Selection{}, err
	}
	if len(sel.Roots) == 0 && len(sel.Deploys) == 0 {
		return Selection{}, errors.New("nothing to check: no terraform roots or deploys matched")
	}
	return sel, nil
}

// Exclusions lists the checks among roots and deploys that a sweep with this filter would skip, without selecting anything else.
// allRoots is every discovered root, which root exclusions are validated against.
func Exclusions(cfg *config.Config, allRoots, roots []swoop.Root, deploys []string, f Filter) ([]Item, error) {
	if cfg != nil {
		if err := cfg.Drift.Validate(); err != nil {
			return nil, err
		}
	}
	f.allRoots = allRoots
	_, skipped, err := excludeRoots(cfg, roots, f)
	if err != nil {
		return nil, err
	}
	_, more, err := excludeDeploys(cfg, deploys, f)
	return append(skipped, more...), err
}

// excludeRoots splits roots into kept and skipped. An exclusion names a root path, or a directory above it.
// Each exclusion must match a discovered root, selected or not, so a typo can't leave in a root that was meant to be skipped.
func excludeRoots(cfg *config.Config, roots []swoop.Root, f Filter) ([]swoop.Root, []Item, error) {
	if !f.WantRoots() {
		if len(f.ExcludeRoots) > 0 {
			return nil, nil, errors.New("--exclude-root can't be combined with --only deploys")
		}
		// Roots weren't discovered, so configured exclusions have nothing to match against.
		return roots, nil, nil
	}
	var exs []exclusion
	if cfg != nil {
		for _, e := range cfg.Drift.ExcludeRoots {
			exs = append(exs, exclusion{e.Path, e.Reason, "drift.exclude_roots", f.applies(e.Only)})
		}
	}
	for _, ex := range f.ExcludeRoots {
		exs = append(exs, exclusion{ex, "--exclude-root", "--exclude-root", true})
	}
	under := func(r swoop.Root, ex exclusion) bool {
		dir := strings.TrimSuffix(ex.subject, "/")
		return r.Path == dir || strings.HasPrefix(r.Path, dir+"/")
	}
	for _, ex := range exs {
		if !slices.ContainsFunc(f.allRoots, func(r swoop.Root) bool { return under(r, ex) }) {
			return nil, nil, fmt.Errorf("%s %q matched no terraform roots", ex.source, ex.subject)
		}
	}
	var kept []swoop.Root
	var skipped []Item
	for _, r := range roots {
		if i := slices.IndexFunc(exs, func(ex exclusion) bool { return ex.active && under(r, ex) }); i >= 0 {
			skipped = append(skipped, Item{Kind: "root", Name: r.Path, Target: cfg.RootTarget(r.Path), Status: Skipped, Summary: exs[i].reason})
		} else {
			kept = append(kept, r)
		}
	}
	return kept, skipped, nil
}

// excludeDeploys splits deploys into kept and skipped; each exclusion must name a configured deploy.
func excludeDeploys(cfg *config.Config, deploys []string, f Filter) ([]string, []Item, error) {
	if len(f.ExcludeDeploys) > 0 && f.Only == "terraform" {
		return nil, nil, errors.New("--exclude-deploy can't be combined with --only terraform")
	}
	var exs []exclusion
	var known []string
	if cfg != nil {
		known = cfg.DeployNames()
		for _, e := range cfg.Drift.ExcludeDeploys {
			exs = append(exs, exclusion{e.Name, e.Reason, "drift.exclude_deploys", f.applies(e.Only)})
		}
	}
	for _, ex := range f.ExcludeDeploys {
		exs = append(exs, exclusion{ex, "--exclude-deploy", "--exclude-deploy", true})
	}
	for _, ex := range exs {
		if !slices.Contains(known, ex.subject) {
			return nil, nil, fmt.Errorf("%s %q is not a configured deploy", ex.source, ex.subject)
		}
	}
	var kept []string
	var skipped []Item
	for _, d := range deploys {
		if i := slices.IndexFunc(exs, func(ex exclusion) bool { return ex.active && ex.subject == d }); i >= 0 {
			skipped = append(skipped, Item{Kind: "deploy", Name: d, Target: cfg.Deploys[d].Target, Status: Skipped, Summary: exs[i].reason})
		} else {
			kept = append(kept, d)
		}
	}
	return kept, skipped, nil
}

// ignoreRules checks that each drift.ignore rule names a configured helm deploy, then groups the active rules by deploy.
func ignoreRules(cfg *config.Config, deploys []string, f Filter) (map[string][]config.DriftIgnore, error) {
	if cfg == nil {
		return nil, nil
	}
	out := map[string][]config.DriftIgnore{}
	for _, r := range cfg.Drift.Ignore {
		d, ok := cfg.Deploys[r.Deploy]
		switch {
		case !ok:
			return nil, fmt.Errorf("drift.ignore %q is not a configured deploy", r.Deploy)
		case d.Kind() != config.DeployHelm:
			return nil, fmt.Errorf("drift.ignore %q: only helm deploys take ignore rules; a manifest deploy's objects are in git", r.Deploy)
		}
		if f.applies(r.Only) && slices.Contains(deploys, r.Deploy) {
			out[r.Deploy] = append(out[r.Deploy], r)
		}
	}
	return out, nil
}

// Report prints items as a table (or JSON) to stdout and returns the exit contract from Result. dir is where the sweep ran, for the commit.
func Report(dir string, items []Item, asJSON bool) error {
	if asJSON {
		doc := Document{Schema: SchemaVersion, GeneratedAt: time.Now().UTC().Truncate(time.Second), Commit: swoop.GitHead(dir), Items: items}
		if err := PrintJSON(os.Stdout, doc); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprintln(os.Stderr)
		PrintTable(os.Stdout, items)
	}
	return Result(items)
}
