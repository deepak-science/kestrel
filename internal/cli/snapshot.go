package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/spf13/cobra"
)

const snapshotLong = `Create a VolumeSnapshot (snapshot.storage.k8s.io/v1) of every bound PVC in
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
applies that retention without taking a new snapshot.

--all, --changed or a glob select several apps, narrowed by --target, which
are snapshotted in turn: a failed app doesn't stop the rest, and a summary
follows.`

// NewSnapshotCmd builds `snapshot`.
func NewSnapshotCmd(p Posture) *cobra.Command {
	var timeout time.Duration
	var keepFlag int
	var pruneOnly bool
	var sel Selector
	c := &cobra.Command{
		Use:               "snapshot [app]",
		Short:             "Take a CSI VolumeSnapshot of every PVC in an app's namespace",
		Long:              snapshotLong,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: p.completeDeploys,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.preflight(); err != nil {
				return err
			}
			cfg := p.Config()
			sel.SetName(args)
			picked, err := p.PickDeploys(sel, cfg.DeployNames())
			if err != nil {
				return err
			}
			for _, note := range picked.Notes() {
				fmt.Fprintln(os.Stderr, note)
			}
			one := func(name string) error {
				d := cfg.Deploys[name]
				if err := d.Validate(name); err != nil {
					return err
				}
				if d.Kind() == config.DeployNixos {
					if picked.Batch {
						return deploy.Skip(deploy.NoSnapshot(name).Error())
					}
					return deploy.NoSnapshot(name)
				}
				keep, err := SnapshotKeep(cfg, cmd.Flags().Changed("keep"), "keep", keepFlag, d)
				if err != nil {
					return err
				}
				if pruneOnly && keep == 0 {
					return fmt.Errorf("--prune-only needs a retention count: set snapshot_keep on the deploy or pass --keep N")
				}
				res, err := deploy.Resolve(cfg, d.Target)
				if err != nil {
					return err
				}
				if err := p.login([]string{res.AwsProfile}); err != nil {
					return err
				}
				pol := deploy.Policy{Ambient: p.Ambient()}
				loud := pol
				loud.PrintContext = true
				if pruneOnly {
					return deploy.PruneSnapshots(cfg, name, d, res, loud, keep)
				}
				if err := deploy.Snapshot(cfg, name, d, res, loud, timeout); err != nil {
					return err
				}
				return deploy.PruneSnapshots(cfg, name, d, res, pol, keep)
			}
			if !picked.Batch {
				return one(picked.Names[0])
			}
			_, err = deploy.RunBatch(os.Stderr, deploy.DeploySteps(picked.Names, one), nil)
			return err
		},
	}
	p.SelectorFlags(c, &sel, KindDeploys)
	c.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long to wait for snapshots to become readyToUse")
	c.Flags().IntVar(&keepFlag, "keep", 0, "keep the newest N ready kest snapshots per PVC and delete older ones (overrides snapshot_keep; 0 keeps all)")
	c.Flags().BoolVar(&pruneOnly, "prune-only", false, "apply snapshot retention without taking a new snapshot")
	return c
}

// SnapshotKeep is the flag's value when it was passed, else the configured snapshot_keep.
func SnapshotKeep(cfg *config.Config, passed bool, flag string, value int, d config.Deploy) (int, error) {
	if !passed {
		return cfg.EffectiveSnapshotKeep(d), nil
	}
	if value < 0 {
		return 0, fmt.Errorf("--%s can't be negative", flag)
	}
	return value, nil
}
