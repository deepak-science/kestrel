package main

import (
	"fmt"
	"os"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/guard"
	"github.com/deepak-science/kestrel/internal/runner"
	"github.com/spf13/cobra"
)

var (
	deployAllApps    bool
	deployTargetFltr string
	deployDiff       bool
	deployWait       bool
	deployWaitAll    bool
	deployWaitTO     time.Duration
	deployForceConf  bool
	deploySnapshot   bool
	deploySnapTO     time.Duration
	deploySnapKeep   int
	// deploySnapKeepSet is whether --snapshot-keep was passed, since 0 is a meaningful value.
	deploySnapKeepSet bool
)

var deployCmd = &cobra.Command{
	Use:   "deploy [app] [-- extra args]",
	Short: "Deploy an app (helm chart or raw manifests) to its target cluster",
	Long: `Deploy an app defined under deploys: in .kestconfig, the non-interactive
sibling of 'kest deploy'. Same resolution; credentials and kubeconfig come from
the environment (ambient). Guards are always enforced — there is no --force.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireCI(); err != nil {
			return err
		}
		deploySnapKeepSet = cmd.Flags().Changed("snapshot-keep")
		if deployAllApps {
			return ciDeployAllApps(args)
		}
		if len(args) == 0 {
			return fmt.Errorf("app name required (or use --all)\navailable: %v", cfg.DeployNames())
		}
		return ciDeploySingleApp(args[0], args[1:])
	},
}

func ciDeploySingleApp(name string, extra []string) error {
	d, ok := cfg.Deploys[name]
	if !ok {
		return fmt.Errorf("deploy %q not found in .kestconfig\navailable: %v", name, cfg.DeployNames())
	}
	if err := d.Validate(name); err != nil {
		return err
	}

	keep := cfg.EffectiveSnapshotKeep(d)
	if deploySnapKeepSet {
		if keep = deploySnapKeep; keep < 0 {
			return fmt.Errorf("--snapshot-keep can't be negative")
		}
	}

	action := deploy.ActionApply
	if deployDiff {
		action = deploy.ActionDiff
	}

	// Guards always enforced in CI (no --force); read-only diff skips them.
	if action == deploy.ActionApply {
		if err := guard.CheckCleanWorktree(); err != nil {
			return err
		}
		if err := guard.CheckBranch(d.Target); err != nil {
			return err
		}
	}

	res, err := deploy.Resolve(cfg, d.Target)
	if err != nil {
		return err
	}

	if action == deploy.ActionApply {
		// Before deploy scripts, which may run migrations.
		if deploySnapshot {
			if err := deploy.Snapshot(cfg, name, d, res, deploy.Policy{Ambient: true}, deploySnapTO); err != nil {
				return fmt.Errorf("pre-deploy snapshot: %w", err)
			}
		}
		for _, script := range cfg.EffectiveDeployScriptsForDeploy(d) {
			fmt.Fprintf(os.Stderr, "info: running deploy script %s\n", script)
			if err := runner.Run("bash", script); err != nil {
				return fmt.Errorf("deploy script %s failed: %w", script, err)
			}
		}
	}

	if _, err = deploy.Execute(cfg, name, d, res, action, deploy.Policy{
		Ambient:        true,
		PrintContext:   true,
		Wait:           waitTimeout(),
		WaitAll:        deployWaitAll,
		ForceConflicts: deployForceConf,
	}, extra); err != nil {
		return err
	}
	// Only after a successful apply, so retries of a failing deploy can't rotate out the last good snapshots.
	if action == deploy.ActionApply && deploySnapshot && keep > 0 {
		// Helm waits on its own; a manifest apply with --wait=false hasn't shown the rollout is good.
		if d.Kind() == config.DeployManifest && waitTimeout() == 0 {
			fmt.Fprintln(os.Stderr, "snapshot: retention skipped, the rollout wasn't checked (--wait=false)")
		} else if err := deploy.PruneSnapshots(cfg, name, d, res, deploy.Policy{Ambient: true}, keep); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s deployed, but snapshot retention failed: %v\n", name, err)
		}
	}
	return nil
}

func ciDeployAllApps(extra []string) error {
	names := cfg.DeployNames()
	if deployTargetFltr != "" {
		names = cfg.DeploysForTarget(deployTargetFltr)
	}
	if len(names) == 0 {
		return fmt.Errorf("no deploys found")
	}

	fmt.Fprintf(os.Stderr, "info: deploying %d app(s): %v\n", len(names), names)
	for _, name := range names {
		if err := ciDeploySingleApp(name, extra); err != nil {
			return fmt.Errorf("deploy %s: %w", name, err)
		}
	}
	return nil
}

func init() {
	deployCmd.Flags().BoolVar(&deployAllApps, "all", false, "deploy all configured apps")
	deployCmd.Flags().StringVar(&deployTargetFltr, "target", "", "filter apps by target (used with --all)")
	deployCmd.Flags().BoolVar(&deployDiff, "diff", false, "preview changes (kubectl diff / helm --dry-run) without applying")
	deployCmd.Flags().BoolVar(&deployWait, "wait", true, "after a manifest apply, wait for the Deployments/StatefulSets/DaemonSets it changed to roll out and print each workload's images (--wait=false to skip)")
	deployCmd.Flags().BoolVar(&deployWaitAll, "wait-all", false, "with --wait, wait on every workload in the manifests and fail on any that isn't ready, changed or not")
	deployCmd.Flags().DurationVar(&deployWaitTO, "wait-timeout", 5*time.Minute, "overall rollout deadline for --wait")
	deployCmd.Flags().BoolVar(&deployForceConf, "force-conflicts", false, "server_side deploys: take ownership of fields another field manager holds, reverting live edits to them")
	deployCmd.Flags().BoolVar(&deploySnapshot, "snapshot", false, "before applying, snapshot every PVC in the app's namespace; abort if it fails")
	deployCmd.Flags().DurationVar(&deploySnapTO, "snapshot-timeout", 10*time.Minute, "how long --snapshot waits for snapshots to become readyToUse")
	deployCmd.Flags().IntVar(&deploySnapKeep, "snapshot-keep", 0, "with --snapshot, after a successful apply keep the newest N ready kest snapshots per PVC and delete older ones (overrides snapshot_keep; 0 keeps all)")
	rootCmd.AddCommand(deployCmd)
}

// waitTimeout is the rollout wait for deploy.Policy; zero when --wait is unset.
func waitTimeout() time.Duration {
	if !deployWait {
		return 0
	}
	return deployWaitTO
}
