package cmd

import (
	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/spf13/cobra"
)

var diffCmd = &cobra.Command{
	Use:   "diff [app] [-- extra args]",
	Short: "Preview what deploy would change (kubectl diff / helm --dry-run), read-only",
	Long: `Show what deploying an app would change, without applying anything: kubectl
diff for a manifest deploy, helm upgrade --dry-run for a helm deploy, and for a
nixos deploy a build, a copy to the host, its closure diff and
switch-to-configuration dry-activate. The same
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
	posture.SelectorFlags(diffCmd, &deploySel, cli.KindDeploys)
	diffCmd.Flags().BoolVar(&deployForceConf, "force-conflicts", false, "server_side deploys: preview taking ownership of fields another field manager holds")
	cli.SaveFlag(diffCmd, &deploySave)
	rootCmd.AddCommand(diffCmd)
}
