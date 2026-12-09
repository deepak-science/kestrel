package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/drift"
	"github.com/deepak-science/kestrel/internal/status"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

const statusLong = `One table of every terraform root and deploy: target, uncommitted changes,
the last apply, whether the inputs changed since, and the last drift result.
Each cell says where it came from and how old it is, and anything unknown is
shown as ? and never as clean.

Offline by default: nothing is planned and no cluster is contacted.

- Roots: the last apply and whether the root changed since come from this
  machine's own applies of this checkout (local). Applies from CI or another
  checkout aren't seen.
- Deploys: --records reads each deploy's record from its cluster for the last
  deploy and whether its inputs changed since.
- Drift: --from reads a drift --json document, e.g. a CI sweep's artifact,
  and shows its results with their age. --live runs the sweep now, read-only,
  as drift does (and takes drift's --init, --parallel and --exclude-* flags).
- Checks drift exclusions skip for this binary say so in the DRIFT column.

--dir narrows the roots and --target the deploys, and narrowing one kind
leaves the other out. --only picks a kind outright.

status always exits 0 unless it can't run: it reports, and drift is what
fails a pipeline on drift.`

// NewStatusCmd builds `status`.
func NewStatusCmd(p Posture) *cobra.Command {
	var flags DriftFlags
	var records, live, asJSON bool
	var from string
	c := &cobra.Command{
		Use:   "status",
		Short: "One offline table of every root and deploy: last apply, changes, drift",
		Long:  statusLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.preflight(); err != nil {
				return err
			}
			if !live {
				for _, f := range []string{"init", "parallel"} {
					if cmd.Flags().Changed(f) {
						return fmt.Errorf("--%s is for the sweep --live runs", f)
					}
				}
			}
			if live && from != "" {
				return errors.New("--live and --from both fill the drift column; pick one")
			}
			if err := narrowKinds(&flags.Filter); err != nil {
				return err
			}
			in, err := p.statusInput(flags.Filter, records)
			if err != nil {
				return err
			}
			if from != "" {
				f, err := os.Open(from)
				if err != nil {
					return err
				}
				in.Sweep, err = status.ReadSweep(f, from)
				_ = f.Close()
				if err != nil {
					return err
				}
			}
			if live {
				items, err := p.sweep(flags)
				if err != nil {
					return err
				}
				in.Sweep = &status.Sweep{Source: status.SourceLive, Doc: drift.Document{Schema: drift.SchemaVersion, GeneratedAt: time.Now().UTC(), Items: items}}
			}
			rows := status.Build(in)
			if asJSON {
				return status.PrintJSON(os.Stdout, rows, in, time.Now(), swoop.GitHead(p.Config().ProjectDir()))
			}
			if live {
				fmt.Fprintln(os.Stderr)
			}
			status.PrintTable(os.Stdout, rows, in, swoop.RelativeTime)
			return nil
		},
	}
	flags.register(c)
	c.Flags().BoolVar(&records, "records", false, "read each deploy's record from its cluster: last deploy, and whether its inputs changed since")
	c.Flags().StringVar(&from, "from", "", "fill the drift column from this drift --json document")
	c.Flags().BoolVar(&live, "live", false, "run a drift sweep now (read-only) to fill the drift column")
	c.Flags().BoolVar(&asJSON, "json", false, "print the table as a JSON document")
	p.completeSelection(c)
	return c
}

// statusInput gathers the offline columns: discovered roots and local state, deploy rows, records when asked, and which checks drift exclusions skip.
func (p Posture) statusInput(f drift.Filter, records bool) (status.Input, error) {
	cfg := p.Config()
	in := status.Input{Cfg: cfg, Records: records}
	if err := f.Validate(); err != nil {
		return in, err
	}
	wantRoots, wantDeploys, err := versionsKinds(f.Only, f.Dir != "", f.Target != "")
	if err != nil {
		return in, err
	}
	if records && !wantDeploys {
		return in, errors.New("--records reads deploy records; it can't be combined with a roots-only status")
	}
	var all []swoop.Root
	if wantRoots {
		baseDir, err := p.BaseDir()
		if err != nil {
			return in, err
		}
		if all, err = p.Discover(baseDir); err != nil {
			return in, err
		}
		in.Roots = all
		if f.Dir != "" {
			if in.Roots = swoop.ResolveByDir(all, f.Dir); len(in.Roots) == 0 {
				return in, fmt.Errorf("--dir %q matched no terraform roots", f.Dir)
			}
		}
		in.State, _ = swoop.LoadState(baseDir)
		swoop.SortRoots(in.Roots, in.State, "alpha")
	}
	var names []string
	if wantDeploys && len(cfg.Deploys) > 0 {
		names = cfg.DeployNames()
		if f.Target != "" {
			if names = cfg.DeploysForTarget(f.Target); len(names) == 0 {
				return in, fmt.Errorf("--target %q matched no deploys", f.Target)
			}
		}
		slices.Sort(names)
		var recs []deploy.RecordStatus
		if records {
			p.recordLogin(names)
			recs = deploy.ReadRecords(cfg, names, deploy.Policy{Ambient: p.Ambient()})
		}
		in.Deploys = deploy.Rows(cfg, names, recs)
	} else if f.Target != "" {
		return in, fmt.Errorf("--target %q matched no deploys", f.Target)
	}
	if !wantRoots {
		// Exclusions validate against discovered roots; without them root exclusions aren't checked, as in drift --only deploys.
		f.Only = "deploys"
	}
	f.CI = p.CI()
	in.Excluded, err = drift.Exclusions(cfg, all, in.Roots, names, f)
	return in, err
}

// narrowKinds sets Only when a filter on one kind leaves the other out, so --live sweeps only what the table shows.
func narrowKinds(f *drift.Filter) error {
	wantRoots, wantDeploys, err := versionsKinds(f.Only, f.Dir != "", f.Target != "")
	switch {
	case err != nil:
		return err
	case !wantRoots:
		f.Only = "deploys"
	case !wantDeploys:
		f.Only = "terraform"
	}
	return nil
}
