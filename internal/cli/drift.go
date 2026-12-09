package cli

import (
	"errors"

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
left a record behind.

Exits 0 when everything is clean, 2 when anything drifted, 1 when a check failed.`

const driftCILong = `

kestci uses ambient credentials. A fresh checkout needs --init.`

// DriftFlags are drift's flags, shared with status --live.
type DriftFlags struct {
	Filter   drift.Filter
	Init     bool
	Parallel int
}

func (f *DriftFlags) register(c *cobra.Command) {
	c.Flags().StringVar(&f.Filter.Only, "only", "", "check only terraform roots or only deploys (terraform|deploys)")
	c.Flags().StringVar(&f.Filter.Dir, "dir", "", "only roots under this top-level directory")
	c.Flags().StringVar(&f.Filter.Target, "target", "", "only deploys to this target")
	c.Flags().StringArrayVar(&f.Filter.ExcludeRoots, "exclude-root", nil, "skip this root, or every root under this directory, on top of drift.exclude_roots (repeatable)")
	c.Flags().StringArrayVar(&f.Filter.ExcludeDeploys, "exclude-deploy", nil, "skip this deploy, on top of drift.exclude_deploys (repeatable)")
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
		Use:   "drift",
		Short: "Check every terraform root and deploy for drift, read-only",
		Long:  long,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.preflight(); err != nil {
				return err
			}
			items, err := p.sweep(flags)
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
	flags.register(c)
	c.Flags().BoolVar(&asJSON, "json", false, "print results as a JSON document (schema version, time, commit, items) instead of a table")
	return c
}

// sweep selects, logs in and runs the drift checks, returning checked and skipped items.
func (p Posture) sweep(flags DriftFlags) ([]drift.Item, error) {
	if err := flags.Filter.Validate(); err != nil {
		return nil, err
	}
	baseDir, err := p.BaseDir()
	if err != nil {
		return nil, err
	}
	var roots []swoop.Root
	if flags.Filter.WantRoots() {
		if roots, err = p.Discover(baseDir); err != nil {
			return nil, err
		}
	}
	cfg := p.Config()
	filter := flags.Filter
	filter.CI = p.CI()
	sel, err := drift.Select(cfg, roots, filter)
	if err != nil {
		return nil, err
	}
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
