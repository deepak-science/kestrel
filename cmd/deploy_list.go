package cmd

import (
	"fmt"
	"os"

	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/spf13/cobra"
)

var (
	deployListTarget  string
	deployListChanged string
	deployListRecords bool
)

var deployListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the configured deploys",
	Long: `Print a table of the deploys in .kestconfig: kind, target, namespace, the
manifests or chart each applies, a helm deploy's pinned chart version, where
its deploy record is kept, and whether any of its inputs has uncommitted
changes.

Read from config and git only; no cluster is contacted. --target and --changed
narrow the list. For names alone, e.g. for a script, use kest deploy --list.

--records asks each deploy's cluster for its record and adds when it was last
deployed, from which commit, by what, and whether its inputs have changed
since. --changed=applied narrows the list to the deploys that have.`,
	Args:       cobra.NoArgs,
	Deprecated: "use 'kest list' (roots, then deploys)",
	RunE: func(cmd *cobra.Command, args []string) error {
		// This selection reads the cluster itself; any other is narrowed offline first, and only what is left is read.
		if deployListChanged == deploy.ChangedApplied {
			ensureSSOForRecords(recordCandidates(deployListTarget))
		}
		sel, err := deploy.Select(cfg, deploy.Selection{Target: deployListTarget, Changed: deployListChanged})
		if err != nil {
			return err
		}
		// The table's CHANGED column says what the selection's notes would.
		if !sel.Applied {
			for _, note := range sel.Notes() {
				fmt.Fprintln(os.Stderr, note)
			}
		}
		if len(sel.Names) == 0 {
			if sel.Applied {
				fmt.Fprintln(os.Stderr, "no deploys changed since they were last applied")
			}
			return nil
		}
		records := sel.Records
		if deployListRecords && !sel.Applied {
			ensureSSOForRecords(sel.Names)
			records = deploy.ReadRecords(cfg, sel.Names, deploy.Policy{})
		}
		deploy.PrintRows(os.Stdout, deploy.Rows(cfg, sel.Names, records))
		return nil
	},
}

func init() {
	deployListCmd.Flags().StringVar(&deployListTarget, "target", "", "only deploys to this target")
	deployListCmd.Flags().StringVar(&deployListChanged, "changed", "", "only deploys whose inputs changed vs the merge-base with main/master, vs a ref (--changed=HEAD~1), or vs what was last applied (--changed=applied, reads the cluster)")
	deployListCmd.Flags().Lookup("changed").NoOptDefVal = "true"
	deployListCmd.Flags().BoolVar(&deployListRecords, "records", false, "read each deploy's record from its cluster: last deploy, commit, by, and whether its inputs changed since")
	deployCmd.AddCommand(deployListCmd)
}
