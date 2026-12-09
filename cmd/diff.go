package cmd

import "github.com/spf13/cobra"

var diffCmd = &cobra.Command{
	Use:   "diff [app] [-- extra args]",
	Short: "Preview what deploy would change (kubectl diff / helm --dry-run), read-only",
	Long: `Show what deploying an app would change, without applying anything: kubectl
diff for a manifest deploy, helm upgrade --dry-run for a helm deploy. The same
as kest deploy --diff, with deploy's selection: an app, --all, --target or
--changed. Guards don't apply, since nothing is written.
Args after -- are passed through to helm/kubectl.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		deployDiff, deployConfirm = true, false
		return deployCmd.RunE(cmd, args)
	},
	ValidArgsFunction: completeDeployNames,
	GroupID:           "deploy",
}

func init() {
	diffCmd.Flags().BoolVar(&deployAllApps, "all", false, "preview every configured app")
	diffCmd.Flags().StringVar(&deployTargetFltr, "target", "", "only apps deployed to this target")
	diffCmd.Flags().StringVar(&deployChanged, "changed", "", "only apps whose inputs changed vs the merge-base with main/master, vs a ref (--changed=HEAD~1), or vs what was last applied (--changed=applied, reads the cluster)")
	diffCmd.Flags().Lookup("changed").NoOptDefVal = "true"
	diffCmd.Flags().BoolVar(&deployForceConf, "force-conflicts", false, "server_side deploys: preview taking ownership of fields another field manager holds")
	_ = diffCmd.RegisterFlagCompletionFunc("target", completeTargetNames)
	rootCmd.AddCommand(diffCmd)
}
