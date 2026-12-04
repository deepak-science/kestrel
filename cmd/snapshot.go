package cmd

import (
	"fmt"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/spf13/cobra"
)

var (
	snapshotTimeout   time.Duration
	snapshotKeep      int
	snapshotPruneOnly bool
)

var snapshotCmd = &cobra.Command{
	Use:   "snapshot <app>",
	Short: "Take a CSI VolumeSnapshot of every PVC in an app's namespace",
	Long: `Create a VolumeSnapshot (snapshot.storage.k8s.io/v1) of every bound PVC in
the app's namespace and wait until each is readyToUse.

The namespace is the deploy's namespace:, or for manifest deploys without one,
the namespaces of the manifests' existing objects. Each PVC gets the deploy's
snapshot_class:, or the default (or only) VolumeSnapshotClass for its storage
driver. If any bound PVC can't be snapshotted, nothing is created; leave
volumes out with the deploy's snapshot_skip: or the target's
snapshot.skip_storage_classes.

Snapshots are labeled kest/deploy=<app>. With snapshot_keep: N on the deploy
(or snapshot.keep, or --keep), kest then deletes its own snapshots beyond the
newest N ready ones per PVC. Without it, nothing is deleted. --prune-only
applies that retention without taking a new snapshot.`,
	Args:              cobra.ExactArgs(1),
	ValidArgsFunction: completeDeployNames,
	GroupID:           "deploy",
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		d, ok := cfg.Deploys[name]
		if !ok {
			return fmt.Errorf("deploy %q not found in .kestconfig\navailable: %v", name, cfg.DeployNames())
		}
		if err := d.Validate(name); err != nil {
			return err
		}
		keep, err := effectiveSnapshotKeep(cmd.Flags().Changed("keep"), "keep", snapshotKeep, d)
		if err != nil {
			return err
		}
		if snapshotPruneOnly && keep == 0 {
			return fmt.Errorf("--prune-only needs a retention count: set snapshot_keep on the deploy or pass --keep N")
		}
		res, err := deploy.Resolve(cfg, d.Target)
		if err != nil {
			return err
		}
		if err := ensureSSOSession(res.AwsProfile); err != nil {
			return err
		}
		if snapshotPruneOnly {
			return deploy.PruneSnapshots(cfg, name, d, res, deploy.Policy{PrintContext: true}, keep)
		}
		if err := deploy.Snapshot(cfg, name, d, res, deploy.Policy{PrintContext: true}, snapshotTimeout); err != nil {
			return err
		}
		return deploy.PruneSnapshots(cfg, name, d, res, deploy.Policy{}, keep)
	},
}

// effectiveSnapshotKeep is the flag's value when it was passed, else the configured snapshot_keep.
func effectiveSnapshotKeep(passed bool, flag string, value int, d config.Deploy) (int, error) {
	if !passed {
		return cfg.EffectiveSnapshotKeep(d), nil
	}
	if value < 0 {
		return 0, fmt.Errorf("--%s can't be negative", flag)
	}
	return value, nil
}

func init() {
	snapshotCmd.Flags().DurationVar(&snapshotTimeout, "timeout", 10*time.Minute, "how long to wait for snapshots to become readyToUse")
	snapshotCmd.Flags().IntVar(&snapshotKeep, "keep", 0, "keep the newest N ready kest snapshots per PVC and delete older ones (overrides snapshot_keep; 0 keeps all)")
	snapshotCmd.Flags().BoolVar(&snapshotPruneOnly, "prune-only", false, "apply snapshot retention without taking a new snapshot")
	rootCmd.AddCommand(snapshotCmd)
}
