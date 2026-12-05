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
)

var deployListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the configured deploys",
	Long: `Print a table of the deploys in .kestconfig: kind, target, namespace, the
manifests or chart each applies, a helm deploy's pinned chart version, and
whether any of its inputs has uncommitted changes.

Read from config and git only; no cluster is contacted. --target and --changed
narrow the list. For names alone, e.g. for a script, use kest deploy --list.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		sel, err := deploy.Select(cfg, deploy.Selection{Target: deployListTarget, Changed: deployListChanged})
		if err != nil {
			return err
		}
		for _, note := range sel.Notes() {
			fmt.Fprintln(os.Stderr, note)
		}
		if len(sel.Names) == 0 {
			return nil
		}
		deploy.PrintRows(os.Stdout, deploy.Rows(cfg, sel.Names))
		return nil
	},
}

func init() {
	deployListCmd.Flags().StringVar(&deployListTarget, "target", "", "only deploys to this target")
	deployListCmd.Flags().StringVar(&deployListChanged, "changed", "", "only deploys whose inputs changed vs the merge-base with main/master, or vs a ref (--changed=HEAD~1)")
	deployListCmd.Flags().Lookup("changed").NoOptDefVal = "true"
	deployCmd.AddCommand(deployListCmd)
}
