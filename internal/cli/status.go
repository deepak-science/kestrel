package cli

import (
	"errors"
	"fmt"
	"os"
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

A name narrows to the roots or deploys it matches, --target to the roots and
deploys on a target, and --changed to those whose inputs changed.

status always exits 0 unless it can't run: it reports, and drift is what
fails a pipeline on drift.`

// NewStatusCmd builds `status`.
func NewStatusCmd(p Posture) *cobra.Command {
	var flags DriftFlags
	var records, live, asJSON bool
	var from string
	c := &cobra.Command{
		Use:               "status [name]",
		Short:             "One offline table of every root and deploy: last apply, changes, drift",
		Long:              statusLong,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: p.completeNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			flags.Sel.SetName(args)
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
			pk, err := p.Pick(flags.Sel, p.Discover)
			if err != nil {
				return err
			}
			for _, note := range pk.Notes {
				fmt.Fprintln(os.Stderr, note)
			}
			in, err := p.statusInput(pk, flags, records)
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
				items, err := p.sweepPicked(pk, flags)
				if err != nil && !errors.Is(err, errNothingChanged) {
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
	flags.register(p, c)
	c.Flags().BoolVar(&records, "records", false, "read each deploy's record from its cluster: last deploy, and whether its inputs changed since")
	c.Flags().StringVar(&from, "from", "", "fill the drift column from this drift --json document")
	c.Flags().BoolVar(&live, "live", false, "run a drift sweep now (read-only) to fill the drift column")
	c.Flags().BoolVar(&asJSON, "json", false, "print the table as a JSON document")
	return c
}

// statusInput gathers the offline columns: discovered roots and local state, deploy rows, records when asked, and which checks drift exclusions skip.
func (p Posture) statusInput(pk Picked, flags DriftFlags, records bool) (status.Input, error) {
	cfg := p.Config()
	in := status.Input{Cfg: cfg, Records: records}
	if records && !pk.WantDeploys {
		return in, errors.New("--records reads deploy records; it can't be combined with a roots-only status")
	}
	if pk.WantRoots {
		in.Roots = pk.Roots
		in.State, _ = swoop.LoadState(pk.BaseDir)
		swoop.SortRoots(in.Roots, in.State, "alpha")
	}
	names := pk.Deploys
	if len(names) > 0 {
		var recs []deploy.RecordStatus
		if records {
			p.recordLogin(names)
			recs = deploy.ReadRecords(cfg, names, deploy.Policy{Ambient: p.Ambient()})
		}
		in.Deploys = deploy.Rows(cfg, names, recs)
	}
	f := drift.Filter{Only: pk.only(), ExcludeRoots: flags.ExcludeRoots, ExcludeDeploys: flags.ExcludeDeploys, CI: p.CI()}
	var err error
	in.Excluded, err = drift.Exclusions(cfg, pk.All, in.Roots, names, f)
	return in, err
}
