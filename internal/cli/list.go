package cli

import (
	"fmt"
	"os"

	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

const listLong = `Print the terraform roots, then the deploys, as configured and as git has
them: one table each, since they share few columns.

Roots: the swoop list table (directory, AWS profile, version pin, init, dirty,
last local activity, changed since this machine's last apply). Deploys: the
deploy list table (kind, target, namespace, source, chart version, where the
record is kept, dirty).

Nothing is contacted. --records asks each deploy's cluster for its record and
adds when it was last deployed, from which commit, by what, and whether its
inputs changed since.

A root argument or --dir narrows the roots, --target narrows the deploys, and
narrowing one kind leaves the other out. --only picks a kind outright.`

// NewListCmd builds `list`.
func NewListCmd(p Posture) *cobra.Command {
	var only, dir, target string
	var records bool
	c := &cobra.Command{
		Use:               "list [root]",
		Short:             "List terraform roots and deploys, read-only",
		Long:              listLong,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: p.completeRoots,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.preflight(); err != nil {
				return err
			}
			rootArg := ""
			if len(args) > 0 {
				rootArg = args[0]
			}
			wantRoots, wantDeploys, err := versionsKinds(only, rootArg != "" || dir != "", target != "")
			if err != nil {
				return err
			}
			if records && !wantDeploys {
				return fmt.Errorf("--records reads deploy records; it can't be combined with a roots-only list")
			}
			cfg := p.Config()
			printed := false
			if wantRoots {
				baseDir, err := p.BaseDir()
				if err != nil {
					return err
				}
				roots, err := p.Discover(baseDir)
				if err != nil {
					return err
				}
				if dir != "" {
					roots = swoop.ResolveByDir(roots, dir)
				}
				if rootArg != "" {
					roots = swoop.Resolve(roots, rootArg)
				}
				if len(roots) == 0 {
					fmt.Fprintln(os.Stderr, "No matching terraform roots found.")
				} else {
					state, _ := swoop.LoadState(baseDir)
					swoop.SortRoots(roots, state, cfg.Swoop.SortOrder)
					swoop.PrintRootTable(os.Stdout, cfg, roots, state, p.Environment())
					printed = true
				}
			}
			// With nothing asked of deploys, a project that configures none prints no deploy table.
			if wantDeploys && (len(cfg.Deploys) > 0 || only == "deploys" || target != "") {
				sel, err := deploy.Select(cfg, deploy.Selection{Target: target, Ambient: p.Ambient()})
				if err != nil {
					return err
				}
				var recs []deploy.RecordStatus
				if records {
					p.recordLogin(sel.Names)
					recs = deploy.ReadRecords(cfg, sel.Names, deploy.Policy{Ambient: p.Ambient()})
				}
				if printed {
					fmt.Println()
				}
				deploy.PrintRows(os.Stdout, deploy.Rows(cfg, sel.Names, recs))
			}
			return nil
		},
	}
	c.Flags().StringVar(&only, "only", "", "list only terraform roots or only deploys (terraform|deploys)")
	c.Flags().StringVar(&dir, "dir", "", "only roots under this top-level directory")
	c.Flags().StringVar(&target, "target", "", "only deploys to this target")
	c.Flags().BoolVar(&records, "records", false, "read each deploy's record from its cluster: last deploy, commit, by, and whether its inputs changed since")
	p.completeSelection(c)
	return c
}

// recordLogin signs in to the AWS accounts behind the named deploys' records, ahead of reading them.
// A failed login is a warning: the read reports that target as unreadable, and the others are still read.
func (p Posture) recordLogin(names []string) {
	if p.Login == nil {
		return
	}
	cfg := p.Config()
	seen := map[string]bool{"": true}
	for _, name := range names {
		if place, err := deploy.PlaceRecord(cfg, name); err != nil || place.Off || place.Unplaced() {
			continue
		}
		res, err := deploy.Resolve(cfg, cfg.Deploys[name].Target)
		if err != nil || seen[res.AwsProfile] {
			continue
		}
		seen[res.AwsProfile] = true
		if err := p.Login(res.AwsProfile); err != nil {
			fmt.Fprintf(os.Stderr, "warning: no AWS session for profile %s, so its records may not be readable: %v\n", res.AwsProfile, err)
		}
	}
}

// DiscoverRoots finds the roots under baseDir with what a listing shows: account IDs, git status and .tf modification times.
func DiscoverRoots(baseDir string) ([]swoop.Root, error) {
	roots, err := swoop.Discover(baseDir)
	if err != nil {
		return nil, fmt.Errorf("discovering roots: %w", err)
	}
	if len(roots) > 0 {
		swoop.EnrichWithAccountIDs(roots, baseDir)
		swoop.EnrichGitStatus(roots, baseDir)
		swoop.EnrichTFMtimes(roots)
	}
	return roots, nil
}
