package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

// Kinds are what a command's selection reaches.
type Kinds int

const (
	KindRoots Kinds = 1 << iota
	KindDeploys
	KindBoth = KindRoots | KindDeploys
)

func (k Kinds) noun() string {
	switch k {
	case KindRoots:
		return "roots"
	case KindDeploys:
		return "deploys"
	}
	return "roots and deploys"
}

// Selector is the selection every shared command takes: a positional name, --changed[=<ref>], --target and --all.
type Selector struct {
	// Name is the positional: a root path or deploy name, matched as the posture allows.
	Name string
	// Changed is "" (off), "true" (the merge-base with main), deploy.ChangedApplied, or a git ref.
	Changed string
	// Target is a targets: entry. A root's target is its roots: binding.
	Target string
	// All asks for every root or deploy the command acts on.
	All bool
	// Dir and Only are the earlier spellings, kept as hidden aliases on the commands that had them.
	Dir  string
	Only string
}

// Alias names an earlier selection flag a command keeps, hidden and warning when used.
type Alias string

const (
	AliasDir  Alias = "dir"
	AliasOnly Alias = "only"
)

// SelectorFlags registers the selection flags on c: --changed, --target, --all, and the hidden aliases it keeps.
func (p Posture) SelectorFlags(c *cobra.Command, s *Selector, kinds Kinds, aliases ...Alias) {
	noun := kinds.noun()
	f := c.Flags()
	changed := "only " + noun + " whose inputs changed vs the merge-base with main/master, or vs a ref (--changed=<ref>)"
	if kinds&KindDeploys != 0 {
		changed += "; deploys also vs what their record says was last applied (--changed=applied, reads the cluster)"
	}
	f.StringVar(&s.Changed, "changed", "", changed)
	f.Lookup("changed").NoOptDefVal = "true"
	f.StringVar(&s.Target, "target", "", "only "+noun+" on this target (a root's target is its roots: binding)")
	f.BoolVar(&s.All, "all", false, "select all "+noun)
	_ = c.RegisterFlagCompletionFunc("target", p.completeTargets)
	for _, a := range aliases {
		switch a {
		case AliasDir:
			f.StringVar(&s.Dir, "dir", "", "only roots under this top-level directory")
			_ = c.RegisterFlagCompletionFunc("dir", p.completeDirs)
			_ = f.MarkDeprecated("dir", "select roots by name or glob instead")
		case AliasOnly:
			f.StringVar(&s.Only, "only", "", "only terraform roots or only deploys (terraform|deploys)")
			_ = f.MarkDeprecated("only", "select by name or --target instead")
		}
	}
}

// SetName takes the positional, if any.
func (s *Selector) SetName(args []string) {
	s.Name = ""
	if len(args) > 0 {
		s.Name = args[0]
	}
}

func (s Selector) check() error {
	if s.All && s.Name != "" {
		return fmt.Errorf("%q and --all both say what to select; pick one", s.Name)
	}
	switch s.Only {
	case "", "terraform", "deploys":
		return nil
	}
	return fmt.Errorf("--only must be terraform or deploys, not %q", s.Only)
}

// Batch reports whether the selection may reach several roots, however many it reaches today.
func (s Selector) Batch() bool {
	return s.All || s.Changed != "" || s.Dir != "" || s.Target != "" || swoop.IsGlob(s.Name)
}

func (s Selector) changedRef() string {
	if s.Changed == "true" {
		return ""
	}
	return s.Changed
}

// matchRoots resolves a root name. kest takes exact, glob, substring then fuzzy; kestci only exact or glob, since a substring can reach another root once one is added.
func (p Posture) matchRoots(all []swoop.Root, name string) ([]swoop.Root, swoop.MatchType, error) {
	m, t := swoop.ResolveWithType(all, name)
	if len(m) == 0 {
		return nil, t, nil
	}
	if p.CI() && t != swoop.MatchExact && t != swoop.MatchGlob {
		paths := make([]string, len(m))
		for i, r := range m {
			paths[i] = r.Path
		}
		return nil, t, notExactOrGlob("root", name, paths)
	}
	return m, t, nil
}

// matchDeploys resolves a deploy name among candidates: exact, glob, then (kest only) a case-insensitive substring.
// Deploy names are flat, so a substring is their loose match, as fuzzy is for roots.
func (p Posture) matchDeploys(candidates []string, name string) ([]string, swoop.MatchType, error) {
	if slices.Contains(candidates, name) {
		return []string{name}, swoop.MatchExact, nil
	}
	var m []string
	if swoop.IsGlob(name) {
		for _, c := range candidates {
			if ok, _ := filepath.Match(name, c); ok {
				m = append(m, c)
			}
		}
		if len(m) > 0 {
			return m, swoop.MatchGlob, nil
		}
	}
	lower := strings.ToLower(name)
	for _, c := range candidates {
		if strings.Contains(strings.ToLower(c), lower) {
			m = append(m, c)
		}
	}
	if len(m) == 0 {
		return nil, swoop.MatchSubstring, nil
	}
	if p.CI() {
		return nil, swoop.MatchSubstring, notExactOrGlob("deploy", name, m)
	}
	return m, swoop.MatchSubstring, nil
}

func notExactOrGlob(kind, name string, matches []string) error {
	var b strings.Builder
	what := "name"
	if kind == "root" {
		what = "path"
	}
	fmt.Fprintf(&b, "%q is not a %s's exact %s or a glob; use one of:", name, kind, what)
	for _, m := range matches {
		fmt.Fprintf(&b, "\n  %s", m)
	}
	return errors.New(b.String())
}

// confirm asks before acting on a loose match. A posture that can't ask refuses.
func (p Posture) confirm(name string, matches []string) error {
	if p.Ask == nil {
		return notExactOrGlob("root or deploy", name, matches)
	}
	if !p.Ask(fmt.Sprintf("%q is a loose match for:\n  %s", name, strings.Join(matches, "\n  "))) {
		return errors.New("aborted")
	}
	return nil
}

func rootsOnTarget(p Posture, roots []swoop.Root, target string) []swoop.Root {
	var out []swoop.Root
	for _, r := range roots {
		if p.Config().RootTarget(r.Path) == target {
			out = append(out, r)
		}
	}
	return out
}

// PickRoots selects roots for init, plan or apply from every discovered root.
// It needs a name, --all or --changed (or the --dir alias); several roots need one of those flags or a glob.
// The name is matched over every root before --dir, --target and --changed narrow it, so narrowing out an exact match can't fall through to a looser one.
// An empty result is swoop.ErrNoMatches.
func (p Posture) PickRoots(s Selector, all []swoop.Root, baseDir string) ([]swoop.Root, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if s.Name == "" && !s.All && s.Changed == "" && s.Dir == "" {
		if s.Target != "" {
			return nil, errors.New("--target narrows a batch: add --all or --changed, or name a root")
		}
		return nil, errors.New("name a root, or select several with --all or --changed")
	}
	if s.Changed == deploy.ChangedApplied {
		return nil, fmt.Errorf("--changed=%s reads deploy records, and terraform roots have none; use --changed or --changed=<ref>", deploy.ChangedApplied)
	}
	matches, mt := all, swoop.MatchAll
	if s.Name != "" {
		var err error
		if matches, mt, err = p.matchRoots(all, s.Name); err != nil {
			return nil, err
		}
	}
	if s.Dir != "" {
		matches = swoop.ResolveByDir(matches, s.Dir)
	}
	if s.Target != "" {
		matches = rootsOnTarget(p, matches, s.Target)
	}
	if s.Changed != "" && len(matches) > 0 {
		changed, err := swoop.ChangedRoots(matches, baseDir, s.changedRef())
		if err != nil {
			return nil, fmt.Errorf("detecting changed roots: %w", err)
		}
		matches = changed
	}
	if len(matches) == 0 {
		return nil, swoop.ErrNoMatches
	}
	if len(matches) > 1 && !s.Batch() && mt != swoop.MatchGlob {
		return nil, swoop.AmbiguousError(matches, s.Name)
	}
	if mt == swoop.MatchFuzzy {
		paths := make([]string, len(matches))
		for i, r := range matches {
			paths[i] = r.Path
		}
		if err := p.confirm(s.Name, paths); err != nil {
			return nil, err
		}
	}
	return matches, nil
}

// PickDeployName resolves a deploy command's name among candidates: the configured deploys, plus removed: entries for a command that carries them out.
// Several names come back only for a glob. kest asks before acting on a substring match; act is false for a read-only listing.
func (p Posture) PickDeployName(name string, candidates []string, act bool) ([]string, error) {
	m, mt, err := p.matchDeploys(candidates, name)
	if err != nil {
		return nil, err
	}
	switch {
	case len(m) == 0:
		return nil, fmt.Errorf("deploy %q not found in .kestconfig\navailable: %v", name, p.Config().DeployNames())
	case mt == swoop.MatchSubstring && len(m) > 1:
		return nil, fmt.Errorf("%q matches %d deploys; be more specific or use a glob:\n  %s", name, len(m), strings.Join(m, "\n  "))
	case mt == swoop.MatchSubstring && act:
		if err := p.confirm(name, m); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// DeployArgs splits a deploy command's args into the name and the args for helm/kubectl: the name is the first arg before any "--".
func DeployArgs(args []string, atDash int) (name string, extra []string) {
	if len(args) == 0 || atDash == 0 {
		return "", args
	}
	return args[0], args[1:]
}

// PickedDeploys is what a Selector chose for deploy, diff or snapshot.
type PickedDeploys struct {
	deploy.Selected
	// Batch is --all, --changed or a glob over several deploys; otherwise Names is the one name to act on.
	Batch bool
	// Removals says the batch also carries out removed: entries, as --all and --changed do and a glob doesn't.
	Removals bool
}

// PickDeploys selects for deploy, diff or snapshot: a name (exact, glob, or for kest a substring it asks about), or a batch with --all or --changed.
// --target narrows a batch; candidates are the names a name may match.
func (p Posture) PickDeploys(s Selector, candidates []string) (PickedDeploys, error) {
	if err := s.check(); err != nil {
		return PickedDeploys{}, err
	}
	cfg := p.Config()
	if s.All || s.Changed != "" {
		if s.Name != "" {
			return PickedDeploys{}, fmt.Errorf("%q and --changed both say what to select; pick one", s.Name)
		}
		if s.Changed == deploy.ChangedApplied {
			p.recordLogin(p.DeploysOnTarget(cfg.DeployNames(), s.Target))
		}
		sel, err := deploy.Select(cfg, deploy.Selection{Target: s.Target, Changed: s.Changed, Ambient: p.Ambient()})
		return PickedDeploys{Selected: sel, Batch: true, Removals: true}, err
	}
	if s.Name == "" {
		return PickedDeploys{}, fmt.Errorf("app name required (or use --all)\navailable: %v", cfg.DeployNames())
	}
	names, err := p.PickDeployName(s.Name, candidates, true)
	if err != nil {
		return PickedDeploys{}, err
	}
	if len(names) == 1 {
		return PickedDeploys{Selected: deploy.Selected{Names: names}}, nil
	}
	if names = p.DeploysOnTarget(names, s.Target); len(names) == 0 {
		return PickedDeploys{}, fmt.Errorf("%q matched no deploys on target %q", s.Name, s.Target)
	}
	return PickedDeploys{Selected: deploy.Selected{Names: names}, Batch: true}, nil
}

// DeployCandidates are the names deploy and diff take: the configured deploys and the removed: entries they carry out.
func DeployCandidates(cfg *config.Config) []string {
	names := cfg.DeployNames()
	for _, e := range cfg.Removed {
		if !slices.Contains(names, e.Deploy) {
			names = append(names, e.Deploy)
		}
	}
	return names
}

// DeploysOnTarget keeps the names deployed to target; an empty target keeps them all.
func (p Posture) DeploysOnTarget(names []string, target string) []string {
	if target == "" {
		return names
	}
	var out []string
	for _, n := range names {
		if p.Config().Deploys[n].Target == target {
			out = append(out, n)
		}
	}
	return out
}

// Picked is what a Selector chose on a command over both roots and deploys.
type Picked struct {
	BaseDir string
	// All is every discovered root, which drift exclusions validate against. Nil when roots weren't wanted.
	All     []swoop.Root
	Roots   []swoop.Root
	Deploys []string
	// WantRoots and WantDeploys say which kinds the selection reaches; a command shows nothing of the other.
	WantRoots, WantDeploys bool
	// Notes are a --changed selection's lines about deploys, for stderr.
	Notes []string
}

// Pick applies a Selector to both roots and deploys, for drift, list, status and versions.
// A name narrows to the kind it matches (the closer match, if both); --dir and --only keep their meaning, roots only or one kind outright.
// --target narrows both kinds and leaves out one with nothing on it; --changed=applied reaches deploys only.
func (p Posture) Pick(s Selector, discover func(baseDir string) ([]swoop.Root, error)) (Picked, error) {
	var out Picked
	if err := s.check(); err != nil {
		return out, err
	}
	wantRoots, wantDeploys, err := versionsKinds(s.Only, s.Dir != "", false)
	if err != nil {
		return out, err
	}
	if s.Changed == deploy.ChangedApplied {
		if !wantDeploys {
			return out, fmt.Errorf("--changed=%s reads deploy records; it can't be combined with a roots-only selection", deploy.ChangedApplied)
		}
		wantRoots = false
	}
	cfg := p.Config()
	if wantRoots {
		if out.BaseDir, err = p.BaseDir(); err != nil {
			return out, err
		}
		if out.All, err = discover(out.BaseDir); err != nil {
			return out, err
		}
		out.Roots = out.All
	}
	var names []string
	if wantDeploys && cfg != nil {
		names = cfg.DeployNames()
	}

	if s.Name != "" {
		var rm []swoop.Root
		var dm []string
		rt, dt := swoop.MatchFuzzy+1, swoop.MatchFuzzy+1
		var rerr, derr error
		if wantRoots {
			rm, rt, rerr = p.matchRoots(out.All, s.Name)
		}
		if wantDeploys {
			dm, dt, derr = p.matchDeploys(names, s.Name)
		}
		switch {
		case len(rm) == 0 && len(dm) == 0:
			if err := errors.Join(rerr, derr); err != nil {
				return out, err
			}
			return out, fmt.Errorf("%q matched no %s", s.Name, kindsOf(wantRoots, wantDeploys).noun())
		case len(rm) > 0 && len(dm) > 0 && rt < dt:
			dm = nil
		case len(rm) > 0 && len(dm) > 0 && dt < rt:
			rm = nil
		}
		wantRoots, wantDeploys = len(rm) > 0, len(dm) > 0
		out.Roots, names = rm, dm
	}

	if wantRoots {
		if s.Dir != "" {
			if out.Roots = swoop.ResolveByDir(out.Roots, s.Dir); len(out.Roots) == 0 {
				return out, fmt.Errorf("--dir %q matched no terraform roots", s.Dir)
			}
		}
		if s.Target != "" {
			out.Roots = rootsOnTarget(p, out.Roots, s.Target)
		}
	}
	if wantDeploys {
		names = p.DeploysOnTarget(names, s.Target)
	}
	if s.Target != "" {
		if len(out.Roots) == 0 && len(names) == 0 {
			return out, fmt.Errorf("--target %q matched no %s", s.Target, kindsOf(wantRoots, wantDeploys).noun())
		}
		wantRoots = wantRoots && len(out.Roots) > 0
		wantDeploys = wantDeploys && len(names) > 0
	}

	if s.Changed != "" {
		if wantRoots && len(out.Roots) > 0 {
			if out.Roots, err = swoop.ChangedRoots(out.Roots, out.BaseDir, s.changedRef()); err != nil {
				return out, fmt.Errorf("detecting changed roots: %w", err)
			}
		}
		if wantDeploys && len(names) > 0 {
			if s.Changed == deploy.ChangedApplied {
				p.recordLogin(names)
			}
			sel, err := deploy.Select(cfg, deploy.Selection{Target: s.Target, Changed: s.Changed, Ambient: p.Ambient()})
			if err != nil {
				return out, err
			}
			names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(sel.Names, n) })
			out.Notes = sel.Notes()
		}
	}
	if !wantRoots {
		out.Roots, out.All = nil, nil
	}
	out.Deploys = names
	out.WantRoots, out.WantDeploys = wantRoots, wantDeploys
	return out, nil
}

// only is the --only spelling of the kinds picked, as drift exclusions take it.
func (pk Picked) only() string {
	switch {
	case !pk.WantRoots:
		return "deploys"
	case !pk.WantDeploys:
		return "terraform"
	}
	return ""
}

func kindsOf(roots, deploys bool) Kinds {
	switch {
	case roots && !deploys:
		return KindRoots
	case deploys && !roots:
		return KindDeploys
	}
	return KindBoth
}
