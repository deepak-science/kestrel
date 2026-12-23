package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/drift"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

const driftLong = `Plan every terraform root and diff every deploy against the live cluster,
then print one table. Nothing is applied, and plans don't take the state lock.

Roots: plan -detailed-exitcode. Manifest deploys: kubectl diff, plus fields set
by live kubectl edits (edit, patch, scale, ...), which a re-apply doesn't
revert. Helm deploys: release status and chart version, then the same two
checks on the chart as a dry-run upgrade renders it, less what drift.ignore
leaves out. Going by deploy records: objects a deploy with an inventory dropped from
git that are still on the cluster, and deploys removed from .kestconfig that
left a record behind. NixOS deploys: the flake's system, evaluated without a
build, against what the host runs (CLEAN) and what its profile boots (CLEAN
(reboot pending)).

Exits 0 when everything is clean, 2 when anything drifted, 1 when a check failed.`

const driftCILong = `

kestci uses ambient credentials. A fresh checkout needs --init.`

// DriftFlags are drift's flags, shared with status --live.
type DriftFlags struct {
	Sel            Selector
	ExcludeRoots   []string
	ExcludeDeploys []string
	Init           bool
	Parallel       int
}

func (f *DriftFlags) register(p Posture, c *cobra.Command) {
	p.SelectorFlags(c, &f.Sel, KindBoth, AliasDir, AliasOnly)
	c.Flags().StringArrayVar(&f.ExcludeRoots, "exclude-root", nil, "skip this root, or every root under this directory, on top of drift.exclude_roots (repeatable)")
	c.Flags().StringArrayVar(&f.ExcludeDeploys, "exclude-deploy", nil, "skip this deploy, on top of drift.exclude_deploys (repeatable)")
	c.Flags().BoolVar(&f.Init, "init", false, "run terraform init on each root first, one at a time")
	c.Flags().IntVar(&f.Parallel, "parallel", 4, "checks to run at once")
}

// NewDriftCmd builds `drift`.
func NewDriftCmd(p Posture) *cobra.Command {
	var flags DriftFlags
	var asJSON bool
	long := driftLong
	if p.CI() {
		long += driftCILong
	}
	c := &cobra.Command{
		Use:               "drift [name]",
		Short:             "Check every terraform root and deploy for drift, read-only",
		Long:              long,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: p.completeNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.preflight(); err != nil {
				return err
			}
			flags.Sel.SetName(args)
			items, err := p.sweep(flags)
			if errors.Is(err, errNothingChanged) {
				fmt.Fprintln(os.Stderr, "nothing changed; nothing to check")
				return nil
			}
			if err != nil {
				return err
			}
			// The project dir, not the root base dir: a deploys-only sweep doesn't need iac_dir to exist.
			err = drift.Report(p.Config().ProjectDir(), items, asJSON)
			if errors.Is(err, swoop.ErrChanges) {
				cmd.SilenceErrors = true
			}
			return err
		},
	}
	flags.register(p, c)
	c.Flags().BoolVar(&asJSON, "json", false, "print results as a JSON document (schema version, time, commit, items) instead of a table")
	return c
}

// errNothingChanged is a --changed sweep that selected nothing: clean, not a failed selection.
var errNothingChanged = errors.New("nothing changed")

// sweep selects, logs in and runs the drift checks, returning checked and skipped items.
func (p Posture) sweep(flags DriftFlags) ([]drift.Item, error) {
	pk, err := p.Pick(flags.Sel, p.Discover)
	if err != nil {
		return nil, err
	}
	for _, note := range pk.Notes {
		fmt.Fprintln(os.Stderr, note)
	}
	return p.sweepPicked(pk, flags)
}

// sweepPicked runs the drift checks on what a Selector picked.
func (p Posture) sweepPicked(pk Picked, flags DriftFlags) ([]drift.Item, error) {
	if flags.Sel.Changed != "" && len(pk.Roots) == 0 && len(pk.Deploys) == 0 {
		return nil, errNothingChanged
	}
	var err error
	baseDir := pk.BaseDir
	if baseDir == "" {
		if baseDir, err = p.BaseDir(); err != nil {
			return nil, err
		}
	}
	sel, err := sweepSelection(p, pk, flags)
	if err != nil {
		return nil, err
	}
	cfg := p.Config()
	if err := p.login(p.sweepProfiles(sel)); err != nil {
		return nil, err
	}
	items := drift.Sweep{
		Cfg:         cfg,
		BaseDir:     baseDir,
		Environment: p.Environment(),
		Ambient:     p.Ambient(),
		Init:        flags.Init,
		Parallel:    flags.Parallel,
		Ignore:      sel.Ignore,
	}.Run(sel.Roots, sel.Deploys)
	return append(items, sel.Skipped...), nil
}

// sweepSelection applies drift exclusions to what a Selector picked.
func sweepSelection(p Posture, pk Picked, flags DriftFlags) (drift.Selection, error) {
	filter := drift.Filter{Only: pk.only(), ExcludeRoots: flags.ExcludeRoots, ExcludeDeploys: flags.ExcludeDeploys, CI: p.CI()}
	return drift.Select(p.Config(), pk.All, pk.Roots, pk.Deploys, filter)
}

func (p Posture) sweepProfiles(sel drift.Selection) []string {
	if p.Login == nil {
		return nil
	}
	cfg := p.Config()
	var profiles []string
	for _, r := range sel.Roots {
		res := swoop.EffectiveProfiles(cfg, r, p.Environment())
		profiles = append(profiles, res.ProviderProfile, res.BackendProfile)
	}
	for _, name := range sel.Deploys {
		if res, err := deploy.Resolve(cfg, cfg.Deploys[name].Target); err == nil {
			profiles = append(profiles, res.AwsProfile)
		}
	}
	return profiles
}
