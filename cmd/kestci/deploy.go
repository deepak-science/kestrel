package main

import (
	"fmt"
	"os"
	"time"

	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/guard"
	"github.com/spf13/cobra"
)

var (
	deploySel       cli.Selector
	deployList      bool
	deployJSON      bool
	deployDiff      bool
	deployWait      bool
	deployWaitAll   bool
	deployWaitTO    time.Duration
	deployForceConf bool
	deployOnly      []string
	deploySnapshot  bool
	// deploySnapshotSet is whether --snapshot was passed, which overrides snapshot_on_deploy either way.
	deploySnapshotSet bool
	deploySnapTO      time.Duration
	deploySnapKeep    int
	// deploySnapKeepSet is whether --snapshot-keep was passed, since 0 is a meaningful value.
	deploySnapKeepSet bool
	deployTakeOver    bool
	deployBoot        bool
	deployRollback    int
	// deployRollbackSet is whether --rollback was passed; its value 0 is the previous generation.
	deployRollbackSet bool
	// deploySave and deploySaved are the files --save and --saved name; deploySaveSet and deploySavedSet are whether each was passed.
	deploySave, deploySaved       string
	deploySaveSet, deploySavedSet bool
)

var deployCmd = &cobra.Command{
	Use:   "deploy [app] [-- extra args]",
	Short: "Deploy an app (helm chart or raw manifests) to its target cluster",
	Long: `Deploy an app defined under deploys: in .kestconfig, the non-interactive
sibling of 'kest deploy'. Same resolution; credentials and kubeconfig come from
the environment (ambient). Guards are always enforced — there is no --force.
The app is an exact name or a glob; a substring is refused. A glob is a batch
when it matches more than one deploy.
A batch (--all, --changed) keeps going past a failed app, prints a summary,
and exits non-zero if any failed.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireCI(); err != nil {
			return err
		}
		deploySnapKeepSet = cmd.Flags().Changed("snapshot-keep")
		deploySnapshotSet = cmd.Flags().Changed("snapshot")
		if deployRollbackSet = cmd.Flags().Changed("rollback"); deployRollbackSet {
			if err := deploy.CheckRollback(deployRollback, deployDiff); err != nil {
				return err
			}
		}
		deploySaveSet, deploySavedSet = cmd.Flags().Changed("save"), cmd.Flags().Changed("saved")
		if err := deploy.CheckSaved(deploySaveSet, deploySavedSet, deployDiff, deployDiff, deployRollbackSet); err != nil {
			return err
		}
		if err := deploy.CheckBatchFlags(deploySel.Changed, deployList, deployJSON, len(args), cmd.ArgsLenAtDash()); err != nil {
			return err
		}
		if err := deploy.CheckOnly(cmd.Flags().Changed("only"), deployOnly); err != nil {
			return err
		}
		var extra []string
		deploySel.Name, extra = cli.DeployArgs(args, cmd.ArgsLenAtDash())
		execFlags := cli.ExecutorFlagsSet(cmd, extra)
		if err := deploy.CheckModes(execFlags, deploySel.All, deploySel.Changed, deployList); err != nil {
			return err
		}
		sel := deploySel
		sel.All = sel.All || deployList
		picked, err := posture.PickDeploys(sel, cli.DeployCandidates(cfg))
		if err != nil {
			return err
		}
		notes, err := deploy.CheckFlags(cfg, picked.Names, picked.Batch, execFlags)
		if err != nil {
			return err
		}
		if picked.Batch {
			if !deployList {
				for _, note := range notes {
					fmt.Fprintln(os.Stderr, note)
				}
			}
			return ciDeployBatch(picked, extra)
		}
		return ciDeployNamedApp(picked.Names[0], extra)
	},
}

// ciDeployNamedApp deploys an app by name, then carries out a removed: entry of that name: a deploy moved to another target has both.
// It is how a matrix over `deploy --list` gets a removal run.
func ciDeployNamedApp(name string, extra []string) error {
	if err := ciDeploySingleApp(name, extra); err != nil {
		return err
	}
	if _, ok := cfg.Deploys[name]; !ok || len(deployOnly) > 0 {
		// No deploy of that name, so the removal was the run; or --only deployed part of one, which leaves removals to a whole deploy.
		return nil
	}
	entries := cfg.RemovedFor(name, deploySel.Target)
	if len(entries) > 0 && len(extra) > 0 {
		fmt.Fprintf(os.Stderr, "note: %s is also under removed: in .kestconfig, and a removal takes no arguments; run it without them\n", name)
		return nil
	}
	return ciRemoveEntries(entries)
}

func ciDeploySingleApp(name string, extra []string) error {
	d, ok := cfg.Deploys[name]
	if !ok {
		if entries := cfg.RemovedFor(name, deploySel.Target); len(entries) > 0 {
			if len(deployOnly) > 0 {
				return fmt.Errorf("%s is under removed: in .kestconfig, and --only narrows a deploy", name)
			}
			if len(extra) > 0 {
				return fmt.Errorf("%s is under removed: in .kestconfig, and a removal takes no arguments", name)
			}
			return ciRemoveEntries(entries)
		}
		return fmt.Errorf("deploy %q not found in .kestconfig\navailable: %v", name, cfg.DeployNames())
	}
	if err := d.Validate(name); err != nil {
		return err
	}
	if d.Kind() == config.DeployNixos {
		if deployDiff {
			if deploySaveSet {
				_, err := deploy.NixosDiffSave(cfg, name, d, deploy.Policy{Ambient: true, PrintContext: true}, deploySave)
				return err
			}
			_, err := deploy.NixosDiff(cfg, name, d, deploy.Policy{Ambient: true, PrintContext: true})
			return err
		}
		return ciDeployNixos(name, d)
	}
	// Before the record, snapshot and scripts, so a bad name stops the deploy while nothing has changed.
	_, only, err := deploy.NarrowManifests(cfg, name, d, deployOnly)
	if err != nil {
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

	pol := deploy.Policy{
		Ambient:        true,
		PrintContext:   true,
		Wait:           waitTimeout(),
		WaitAll:        deployWaitAll,
		ForceConflicts: deployForceConf,
		Only:           only,
	}
	var rec *deploy.Recorder
	if action == deploy.ActionApply {
		// Before the snapshot and the scripts: a record that can't be kept honest stops the deploy while nothing has changed.
		if rec, err = deploy.StartRecord(cfg, name, d, res, pol, extra, deploy.RecordWriter{By: "kestci", Version: buildVersion}); err != nil {
			return err
		}
		pol.HelmRecord, pol.Inventory = rec.HelmArgs(), rec.Inventory()
	}

	snapshotted := action == deploy.ActionApply && snapshotOnDeploy(d)
	result, err := func() (*deploy.ExecResult, error) {
		if action == deploy.ActionApply {
			// Before deploy scripts, which may run migrations.
			if snapshotted {
				if err := deploy.Snapshot(cfg, name, d, res, deploy.Policy{Ambient: true}, deploySnapTO); err != nil {
					return nil, fmt.Errorf("pre-deploy snapshot: %w", err)
				}
			}
			if err := deploy.RunScripts(cfg, name, d, res, deploy.Policy{Ambient: true}, deploy.PhasePre, cfg.EffectiveDeployScriptsForDeploy(d)); err != nil {
				return nil, err
			}
		}
		return deploy.Execute(cfg, name, d, res, action, pol, extra)
	}()
	if err = rec.Close(cfg, d, result, err); err != nil {
		return err
	}
	if action == deploy.ActionApply {
		// After the record and the rollout wait; a failure leaves the snapshots unpruned.
		if err := deploy.RunScripts(cfg, name, d, res, deploy.Policy{Ambient: true}, deploy.PhasePost, d.PostDeployScripts); err != nil {
			return fmt.Errorf("%s deployed, but %w", name, err)
		}
	}
	// Only after a successful apply, so retries of a failing deploy can't rotate out the last good snapshots.
	if snapshotted && keep > 0 {
		if why := deploy.RetentionSkip(d, pol, extra, result); why != "" {
			fmt.Fprintf(os.Stderr, "snapshot: retention skipped, %s\n", why)
		} else if err := deploy.PruneSnapshots(cfg, name, d, res, deploy.Policy{Ambient: true}, keep); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s deployed, but snapshot retention failed: %v\n", name, err)
		}
	}
	return nil
}

// ciDeployBatch deploys what --all, --changed or a glob selected, keeping going past a failure; --list prints the selection instead.
func ciDeployBatch(sel cli.PickedDeploys, extra []string) error {
	for _, note := range sel.Notes() {
		fmt.Fprintln(os.Stderr, note)
	}
	names := sel.Names
	if deployList {
		return deploy.PrintSelection(os.Stdout, sel.Listed(), deployJSON)
	}
	if len(names) > 0 {
		fmt.Fprintf(os.Stderr, "info: deploying %d app(s): %v\n", len(names), names)
	}
	var removals []config.Removed
	if sel.Removals {
		removals = cfg.RemovedFor("", deploySel.Target)
	}
	_, err := deploy.RunBatch(os.Stderr, deploy.DeploySteps(names, func(name string) error {
		return ciDeploySingleApp(name, extra)
	}), deploy.RemovalSteps(removals, ciRemoveEntry))
	return err
}

// ciRemoveEntries carries out removed: entries in turn, stopping at the first failure.
func ciRemoveEntries(entries []config.Removed) error {
	for _, entry := range entries {
		if err := ciRemoveEntry(entry); err != nil {
			return err
		}
	}
	return nil
}

// ciRemoveEntry carries out a removed: entry under the guards a deploy to the same target gets. --diff previews.
func ciRemoveEntry(entry config.Removed) error {
	fmt.Fprintf(os.Stderr, "info: removing %s from target %s (removed: in .kestconfig)\n", entry.Deploy, entry.Target)
	if !deployDiff {
		if err := guard.CheckCleanWorktree(); err != nil {
			return err
		}
		if err := guard.CheckBranch(entry.Target); err != nil {
			return err
		}
	}
	if err := deploy.Remove(cfg, entry, deploy.Policy{Ambient: true}, deployDiff); err != nil {
		return fmt.Errorf("remove %s: %w", entry.Deploy, err)
	}
	return nil
}

func init() {
	posture.SelectorFlags(deployCmd, &deploySel, cli.KindDeploys)
	deployCmd.Flags().BoolVar(&deployList, "list", false, "print the apps that would be deployed (all, or narrowed by --target / --changed) and deploy nothing")
	deployCmd.Flags().BoolVar(&deployJSON, "json", false, "with --list, print a JSON array, e.g. for a job matrix")
	deployCmd.Flags().BoolVar(&deployDiff, "diff", false, "preview changes (kubectl diff / helm --dry-run) without applying")
	_ = deployCmd.Flags().MarkDeprecated("diff", "use 'kestci diff'")
	deployCmd.Flags().BoolVar(&deployWait, "wait", true, "after a manifest apply, wait for the Deployments/StatefulSets/DaemonSets it changed to roll out and print each workload's images (--wait=false to skip)")
	deployCmd.Flags().BoolVar(&deployWaitAll, "wait-all", false, "manifest deploys, with --wait: wait on every workload in the manifests and fail on any that isn't ready, changed or not; refused on a helm deploy")
	deployCmd.Flags().StringSliceVar(&deployOnly, "only", nil, "apply only these files of the app's manifest dir, named with or without the extension (repeatable or comma-separated); the deploy record marks the deploy partial, and nothing is pruned")
	deployCmd.Flags().BoolVar(&deployTakeOver, "take-over", false, "nixos deploys: deploy a host whose record names another project or deploy as its owner, and make it this deploy's")
	deployCmd.Flags().BoolVar(&deployBoot, "boot", false, "nixos deploys: install the system for the host's next boot without activating it (switch-to-configuration boot): no health checks, revert timer or confirm")
	deployCmd.Flags().IntVar(&deployRollback, "rollback", 0, "nixos deploys: switch the host back to its previous system generation, or --rollback=<n> to generation n, through the same guards, checks and record; builds nothing, runs no deploy scripts, and never restores data")
	deployCmd.Flags().Lookup("rollback").NoOptDefVal = "0"
	cli.SaveFlag(deployCmd, &deploySave)
	cli.SavedFlag(deployCmd, &deploySaved)
	deployCmd.Flags().DurationVar(&deployWaitTO, "wait-timeout", 5*time.Minute, "manifest deploys: overall rollout deadline for --wait; refused on a helm deploy (pass -- --timeout <duration> to helm)")
	deployCmd.Flags().BoolVar(&deployForceConf, "force-conflicts", false, "server_side manifest deploys: take ownership of fields another field manager holds, reverting live edits to them; refused on a helm deploy")
	deployCmd.Flags().BoolVar(&deploySnapshot, "snapshot", false, "before applying, snapshot every PVC in the app's namespace; abort if it fails (default: snapshot_on_deploy / snapshot.on_deploy; --snapshot=false skips)")
	deployCmd.Flags().DurationVar(&deploySnapTO, "snapshot-timeout", 10*time.Minute, "how long --snapshot waits for snapshots to become readyToUse")
	deployCmd.Flags().IntVar(&deploySnapKeep, "snapshot-keep", 0, "with --snapshot, after a successful apply keep the newest N ready kest snapshots per PVC and delete older ones (overrides snapshot_keep; 0 keeps all)")
	rootCmd.AddCommand(deployCmd)
}

// snapshotOnDeploy is --snapshot when passed, else the deploy's snapshot_on_deploy setting.
func snapshotOnDeploy(d config.Deploy) bool {
	if deploySnapshotSet {
		return deploySnapshot
	}
	return cfg.SnapshotOnDeploy(d)
}

// waitTimeout is the rollout wait for deploy.Policy; zero when --wait is unset.
func waitTimeout() time.Duration {
	if !deployWait {
		return 0
	}
	return deployWaitTO
}

// ciDeployNixos runs a nixos deploy under the guards, which CI always enforces; under --saved it switches to the path a diff --save kept.
func ciDeployNixos(name string, d config.Deploy) error {
	var saved *deploy.SavedDiff
	if deploySavedSet {
		var err error
		if saved, err = deploy.LoadSaved(cfg, name, d, deploySaved); err != nil {
			return err
		}
	}
	res, err := deploy.ResolveHost(cfg, d.Target)
	if err != nil {
		return err
	}
	if err := guard.CheckCleanWorktree(); err != nil {
		return err
	}
	if err := guard.CheckBranch(d.Target); err != nil {
		return err
	}
	apply := deploy.NixosApply{Saved: saved, TakeOver: deployTakeOver, Boot: deployBoot, Rollback: deployRollbackSet, RollbackTo: deployRollback, Who: deploy.RecordWriter{By: "kestci", Version: buildVersion}}
	return deploy.NixosDeploy(cfg, name, d, res, deploy.Policy{Ambient: true, PrintContext: true}, apply)
}
