package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/cli"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/spf13/cobra"
	"golang.org/x/term"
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
	deployConfirm     bool
	deploySnapKeep    int
	// deploySnapKeepSet is whether --snapshot-keep was passed, since 0 is a meaningful value.
	deploySnapKeepSet bool
	snapshotTimeout   time.Duration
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
	Long: `Deploy an app defined under deploys: in .kestconfig. Each deploy is a
helm chart (chart:) or a directory of raw manifests (manifests:); kest picks
the executor automatically. The deploy's target determines the cluster — no
-e flag needed. Works against any cluster: named kube contexts, an explicit
kubeconfig, or EKS.

The app is an exact name, a glob, or a substring, which asks first. A glob is
a batch when it matches more than one deploy. Use --all to deploy every app
(optionally filtered by --target), --changed for only the apps whose inputs
changed in git (--changed=applied: since each was last deployed, going by its
deploy record), --list to print that selection without deploying, and --force
to bypass guards. kest diff is the read-only preview (kubectl diff / helm
--dry-run).
A batch (--all, --changed) keeps going past a failed app, prints a summary,
and exits non-zero if any failed.
Args after -- are passed through to helm/kubectl.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		deploySnapKeepSet = cmd.Flags().Changed("snapshot-keep")
		deploySnapshotSet = cmd.Flags().Changed("snapshot")
		if deployRollbackSet = cmd.Flags().Changed("rollback"); deployRollbackSet {
			if err := deploy.CheckRollback(deployRollback, deployDiff || deployConfirm); err != nil {
				return err
			}
		}
		deploySaveSet, deploySavedSet = cmd.Flags().Changed("save"), cmd.Flags().Changed("saved")
		if err := deploy.CheckSaved(deploySaveSet, deploySavedSet, deployDiff && !deployConfirm, deployDiff || deployConfirm, deployRollbackSet); err != nil {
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
			return deployBatch(picked, extra)
		}
		return deployNamedApp(picked.Names[0], extra, deploySingleApp, removeEntries)
	},
	ValidArgsFunction: completeDeployNames,
	GroupID:           "deploy",
}

// deployNamedApp deploys an app by name, then carries out a removed: entry of that name: a deploy moved to another target has both.
// It is how a pipeline that deploys each name --list prints gets a removal run.
func deployNamedApp(name string, extra []string, deployOne func(string, []string) error, remove func([]config.Removed) error) error {
	if err := deployOne(name, extra); err != nil && !deploy.IsSkip(err) {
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
	return remove(entries)
}

func deploySingleApp(name string, extra []string) error {
	d, ok := cfg.Deploys[name]
	if !ok {
		if entries := cfg.RemovedFor(name, deploySel.Target); len(entries) > 0 {
			if len(deployOnly) > 0 {
				return fmt.Errorf("%s is under removed: in .kestconfig, and --only narrows a deploy", name)
			}
			if len(extra) > 0 {
				return fmt.Errorf("%s is under removed: in .kestconfig, and a removal takes no arguments", name)
			}
			return removeEntries(entries)
		}
		return fmt.Errorf("deploy %q not found in .kestconfig\navailable: %v", name, cfg.DeployNames())
	}
	if err := d.Validate(name); err != nil {
		return err
	}
	if d.Kind() == config.DeployNixos {
		if deployDiff && !deployConfirm {
			if deploySaveSet {
				_, err := deploy.NixosDiffSave(cfg, name, d, deploy.Policy{PrintContext: true}, deploySave)
				return err
			}
			_, err := deploy.NixosDiff(cfg, name, d, deploy.Policy{PrintContext: true})
			return err
		}
		return deployNixos(name, d)
	}
	// Before the record, snapshot and scripts, so a bad name stops the deploy while nothing has changed.
	_, only, err := deploy.NarrowManifests(cfg, name, d, deployOnly)
	if err != nil {
		return err
	}

	keep, err := cli.SnapshotKeep(cfg, deploySnapKeepSet, "snapshot-keep", deploySnapKeep, d)
	if err != nil {
		return err
	}

	res, err := deploy.Resolve(cfg, d.Target)
	if err != nil {
		return err
	}
	if err := ensureSSOSession(res.AwsProfile); err != nil {
		return err
	}

	action := deploy.ActionApply
	if deployDiff && !deployConfirm {
		action = deploy.ActionDiff
	}

	// Guards apply to mutating applies only; --diff is read-only.
	if action == deploy.ActionApply {
		if err := applyGuards(d.Target); err != nil {
			return err
		}
	}

	printContext := true
	if deployConfirm {
		if _, err := diffAndConfirm(name, d, res, only, extra); err != nil {
			return err
		}
		printContext = false
	}

	pol := deploy.Policy{PrintContext: printContext, Wait: waitTimeout(), WaitAll: deployWaitAll, ForceConflicts: deployForceConf, Only: only}
	var rec *deploy.Recorder
	if action == deploy.ActionApply {
		// Before the snapshot and the scripts: a record that can't be kept honest stops the deploy while nothing has changed.
		if rec, err = deploy.StartRecord(cfg, name, d, res, pol, extra, deploy.RecordWriter{By: "kest", Version: buildVersion}); err != nil {
			return err
		}
		pol.HelmRecord, pol.Inventory = rec.HelmArgs(), rec.Inventory()
	}

	snapshotted := action == deploy.ActionApply && snapshotOnDeploy(d)
	result, err := func() (*deploy.ExecResult, error) {
		if action == deploy.ActionApply {
			// Before deploy scripts, which may run migrations.
			if snapshotted {
				if err := deploy.Snapshot(cfg, name, d, res, deploy.Policy{}, snapshotTimeout); err != nil {
					return nil, fmt.Errorf("pre-deploy snapshot: %w", err)
				}
			}
			if err := deploy.RunScripts(cfg, name, d, res, deploy.Policy{}, deploy.PhasePre, cfg.EffectiveDeployScriptsForDeploy(d)); err != nil {
				return nil, err
			}
		}
		slog.Info("deploying app", "app", name, "kind", d.Kind(), "target", d.Target, "action", action)
		return deploy.Execute(cfg, name, d, res, action, pol, extra)
	}()
	if err = rec.Close(cfg, d, result, err); err != nil {
		return err
	}
	if action == deploy.ActionApply {
		// After the record and the rollout wait; a failure leaves the snapshots unpruned.
		if err := deploy.RunScripts(cfg, name, d, res, deploy.Policy{}, deploy.PhasePost, d.PostDeployScripts); err != nil {
			return fmt.Errorf("%s deployed, but %w", name, err)
		}
	}
	// Only after a successful apply, so retries of a failing deploy can't rotate out the last good snapshots.
	if snapshotted && keep > 0 {
		if why := deploy.RetentionSkip(d, pol, extra, result); why != "" {
			fmt.Fprintf(os.Stderr, "snapshot: retention skipped, %s\n", why)
		} else if err := deploy.PruneSnapshots(cfg, name, d, res, deploy.Policy{}, keep); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s deployed, but snapshot retention failed: %v\n", name, err)
		}
	}
	return nil
}

// deployNixos runs a nixos deploy under the guards; under --confirm it diffs and asks first, and switches to the path that diff built.
// Under --saved it switches to the path a diff --save kept.
func deployNixos(name string, d config.Deploy) error {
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
	if err := ensureSSOSession(res.AwsProfile); err != nil {
		return err
	}
	if err := applyGuards(d.Target); err != nil {
		return err
	}
	apply := deploy.NixosApply{Saved: saved, TakeOver: deployTakeOver, Boot: deployBoot, Rollback: deployRollbackSet, RollbackTo: deployRollback, Who: deploy.RecordWriter{By: "kest", Version: buildVersion}}
	if deployConfirm {
		if apply.Diffed, err = diffAndConfirm(name, d, res, nil, nil); err != nil {
			return err
		}
	}
	slog.Info("deploying app", "app", name, "kind", d.Kind(), "target", d.Target, "action", deploy.ActionApply)
	return deploy.NixosDeploy(cfg, name, d, res, deploy.Policy{PrintContext: !deployConfirm}, apply)
}

// diffAndConfirm runs the diff and asks before applying.
// A diff that finds no changes skips the apply; helm's dry-run can't tell, so it always asks.
// Not applying is a deploy.Skip error. The result is the diff's, which a nixos deploy switches to.
func diffAndConfirm(name string, d config.Deploy, res deploy.Resolution, only, extra []string) (*deploy.ExecResult, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil, fmt.Errorf("--confirm needs a terminal to ask; run --diff, then deploy without it")
	}
	out, err := deploy.Execute(cfg, name, d, res, deploy.ActionDiff, deploy.Policy{PrintContext: true, Only: only}, extra)
	if err != nil {
		return nil, err
	}
	if out.Unchanged {
		fmt.Fprintf(os.Stderr, "%s: no changes, nothing to apply\n", name)
		return nil, deploy.Skip("no changes, nothing to apply")
	}

	fmt.Fprintf(os.Stderr, "\nApply %s to %s? [y/N] ", name, d.Target)
	var answer string
	_, _ = fmt.Scanln(&answer)
	answer = strings.TrimSpace(strings.ToLower(answer))
	if answer != "y" && answer != "yes" {
		fmt.Fprintf(os.Stderr, "%s: not applied\n", name)
		return nil, deploy.Skip("not applied")
	}
	fmt.Fprintln(os.Stderr)
	return out, nil
}

// ensureSSOForRecords signs in to the AWS accounts behind the named deploys' targets, ahead of a read of their records.
// Only deploys with a record on a cluster count. A login that fails is a warning: the read reports that target, and the others are still read.
func ensureSSOForRecords(names []string) {
	seen := map[string]bool{}
	for _, name := range names {
		if place, err := deploy.PlaceRecord(cfg, name); err != nil || place.Off || place.Unplaced() {
			continue
		}
		res, err := deploy.Resolve(cfg, cfg.Deploys[name].Target)
		if err != nil || res.AwsProfile == "" || seen[res.AwsProfile] {
			continue
		}
		seen[res.AwsProfile] = true
		if err := ensureSSOSession(res.AwsProfile); err != nil {
			fmt.Fprintf(os.Stderr, "warning: no AWS session for profile %s, so its records may not be readable: %v\n", res.AwsProfile, err)
		}
	}
}

// recordCandidates are the deploys a --changed=applied selection will read: all of them, or one target's.
func recordCandidates(target string) []string {
	if target != "" {
		return cfg.DeploysForTarget(target)
	}
	return cfg.DeployNames()
}

// deployBatch deploys what --all, --changed or a glob selected, keeping going past a failure; --list prints the selection instead.
func deployBatch(sel cli.PickedDeploys, extra []string) error {
	for _, note := range sel.Notes() {
		fmt.Fprintln(os.Stderr, note)
	}
	names := sel.Names
	if deployList {
		return deploy.PrintSelection(os.Stdout, sel.Listed(), deployJSON)
	}
	if len(names) > 0 {
		slog.Info("batch deploying apps", "count", len(names), "apps", names)
		fmt.Fprintf(os.Stderr, "info: deploying %d app(s): %v\n", len(names), names)
	}
	var removals []config.Removed
	if sel.Removals {
		removals = cfg.RemovedFor("", deploySel.Target)
	}
	_, err := deploy.RunBatch(os.Stderr, deploy.DeploySteps(names, func(name string) error {
		return deploySingleApp(name, extra)
	}), deploy.RemovalSteps(removals, removeEntry))
	return err
}

// removeEntries carries out removed: entries in turn, stopping at the first failure.
func removeEntries(entries []config.Removed) error {
	for _, entry := range entries {
		if err := removeEntry(entry); err != nil && !deploy.IsSkip(err) {
			return err
		}
	}
	return nil
}

// removeEntry carries out a removed: entry as a deploy would be: guarded, previewed under --diff, asked about under --confirm.
func removeEntry(entry config.Removed) error {
	res, err := deploy.Resolve(cfg, entry.Target)
	if err != nil {
		return err
	}
	if err := ensureSSOSession(res.AwsProfile); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "info: removing %s from target %s (removed: in .kestconfig)\n", entry.Deploy, entry.Target)
	if deployDiff || deployConfirm {
		if err := deploy.Remove(cfg, entry, deploy.Policy{PrintContext: true}, true); err != nil {
			return fmt.Errorf("remove %s: %w", entry.Deploy, err)
		}
	}
	if deployDiff && !deployConfirm {
		return nil
	}
	if deployConfirm {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return fmt.Errorf("--confirm needs a terminal to ask; run --diff, then deploy without it")
		}
		fmt.Fprintf(os.Stderr, "\nRemove %s from %s? [y/N] ", entry.Deploy, entry.Target)
		var answer string
		_, _ = fmt.Scanln(&answer)
		if answer = strings.TrimSpace(strings.ToLower(answer)); answer != "y" && answer != "yes" {
			fmt.Fprintf(os.Stderr, "%s: not removed\n", entry.Deploy)
			return deploy.Skip("not removed")
		}
	}
	if err := applyGuards(entry.Target); err != nil {
		return err
	}
	if err := deploy.Remove(cfg, entry, deploy.Policy{}, false); err != nil {
		return fmt.Errorf("remove %s: %w", entry.Deploy, err)
	}
	return nil
}

func init() {
	posture.SelectorFlags(deployCmd, &deploySel, cli.KindDeploys)
	deployCmd.Flags().BoolVar(&deployList, "list", false, "print the apps that would be deployed (all, or narrowed by --target / --changed) and deploy nothing")
	deployCmd.Flags().BoolVar(&deployJSON, "json", false, "with --list, print a JSON array")
	deployCmd.Flags().BoolVar(&deployDiff, "diff", false, "preview changes (kubectl diff / helm --dry-run) without applying")
	_ = deployCmd.Flags().MarkDeprecated("diff", "use 'kest diff'")
	deployCmd.Flags().BoolVar(&deployWait, "wait", true, "after a manifest apply, wait for the Deployments/StatefulSets/DaemonSets it changed to roll out and print each workload's images (--wait=false to skip)")
	deployCmd.Flags().BoolVar(&deployWaitAll, "wait-all", false, "manifest deploys, with --wait: wait on every workload in the manifests and fail on any that isn't ready, changed or not; refused on a helm deploy")
	deployCmd.Flags().StringSliceVar(&deployOnly, "only", nil, "apply only these files of the app's manifest dir, named with or without the extension (repeatable or comma-separated); the deploy record marks the deploy partial, and nothing is pruned")
	forceFlag(deployCmd)
	deployCmd.Flags().BoolVar(&deployConfirm, "confirm", false, "show the diff, ask, then apply in one run (needs a terminal)")
	deployCmd.Flags().BoolVar(&deployTakeOver, "take-over", false, "nixos deploys: deploy a host whose record names another project or deploy as its owner, and make it this deploy's")
	deployCmd.Flags().BoolVar(&deployBoot, "boot", false, "nixos deploys: install the system for the host's next boot without activating it (switch-to-configuration boot): no health checks, revert timer or confirm")
	deployCmd.Flags().IntVar(&deployRollback, "rollback", 0, "nixos deploys: switch the host back to its previous system generation, or --rollback=<n> to generation n, through the same guards, checks and record; builds nothing, runs no deploy scripts, and never restores data")
	deployCmd.Flags().Lookup("rollback").NoOptDefVal = "0"
	cli.SaveFlag(deployCmd, &deploySave)
	cli.SavedFlag(deployCmd, &deploySaved)
	deployCmd.Flags().DurationVar(&deployWaitTO, "wait-timeout", 5*time.Minute, "manifest deploys: overall rollout deadline for --wait; refused on a helm deploy (pass -- --timeout <duration> to helm)")
	deployCmd.Flags().BoolVar(&deployForceConf, "force-conflicts", false, "server_side manifest deploys: take ownership of fields another field manager holds, reverting live edits to them; refused on a helm deploy")
	deployCmd.Flags().BoolVar(&deploySnapshot, "snapshot", false, "before applying, snapshot every PVC in the app's namespace (see kest snapshot); abort if it fails (default: snapshot_on_deploy / snapshot.on_deploy; --snapshot=false skips)")
	deployCmd.Flags().DurationVar(&snapshotTimeout, "snapshot-timeout", 10*time.Minute, "how long --snapshot waits for snapshots to become readyToUse")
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
