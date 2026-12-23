// Package deploy is the cluster-agnostic app-deploy spine shared by
// `kest deploy` and `kestci deploy`: resolve a target, then execute via a
// pluggable executor (helm or kubectl) under an interactive or CI Policy.
package deploy

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/resolve"
	"github.com/deepak-science/kestrel/internal/runner"
)

// Deploy actions.
const (
	ActionApply = "apply" // helm upgrade --install / kubectl apply
	ActionDiff  = "diff"  // helm upgrade --dry-run / kubectl diff (read-only)
)

// Resolution is the resolved cluster access for a deploy target.
type Resolution struct {
	// KubeContext is the context to act in. Empty uses the current-context.
	KubeContext string
	// Kubeconfig is an explicit kubeconfig path (resolved against the project
	// root). Empty uses the ambient kubeconfig.
	Kubeconfig string
	// AwsProfile is injected as AWS_PROFILE under the non-ambient policy. Empty
	// for non-AWS clusters.
	AwsProfile string
	// Host is a host target's SSH destination, and empty for a cluster.
	Host string
	// AccountID is the expected AWS account, echoed for legibility.
	AccountID string
}

// Policy parameterizes execution. The zero value is the `kest deploy` posture
// (inject the resolved AWS profile); Ambient is the `kestci` posture
// (credentials and kubeconfig from the environment).
type Policy struct {
	// Ambient: don't set AWS_PROFILE; credentials come from the environment.
	Ambient bool
	// PrintContext: print the app/target/aws block before running.
	PrintContext bool
	// Out is where the context block is written. Defaults to os.Stderr.
	Out io.Writer
	// Wait, for manifest applies, is how long to wait for the workloads the apply changed to roll out.
	// Zero skips it. Helm applies already wait via --atomic.
	Wait time.Duration
	// WaitAll waits on every workload in the manifests and fails on any that isn't ready.
	WaitAll bool
	// ForceConflicts takes ownership of fields another field manager holds (server_side deploys only).
	ForceConflicts bool
	// DriftIgnore holds the drift.ignore rules for this deploy that apply to the running binary. Helm deploys only.
	DriftIgnore []config.DriftIgnore
	// Stdout receives the server-side apply change summary. Defaults to os.Stdout.
	Stdout io.Writer
	// HelmRecord are the flags that write the deploy record onto a helm release (Recorder.HelmArgs). Applies only.
	HelmRecord []string
	// Inventory asks a manifest apply to report the objects it left on the cluster (Recorder.Inventory).
	Inventory bool
	// Only narrows a manifest deploy to these files of its dir (NarrowManifests). A narrowed deploy prunes nothing and keeps its inventory.
	Only []string
}

func (p Policy) out() io.Writer {
	if p.Out != nil {
		return p.Out
	}
	return os.Stderr
}

func (p Policy) stdout() io.Writer {
	if p.Stdout != nil {
		return p.Stdout
	}
	return os.Stdout
}

// ExecResult captures the outcome of a deploy execution.
type ExecResult struct {
	ExitCode int
	// Unready names the workloads a manifest apply's rollout wait found not ready, including ones it didn't wait on.
	Unready []string
	// Applied lists the objects a manifest apply left on the cluster, when Policy.Inventory asked. Nil when they couldn't be read.
	Applied []ObjectRef
	// Prune is what a manifest diff found the deploy would prune.
	Prune Pruning
	// Unchanged is a diff's finding that applying would change nothing. Helm's dry-run can't tell, so it is never set for helm.
	Unchanged bool
	// StorePath is the system a nixos diff built, and Fingerprint the deploy's inputs' when it began: deploy --confirm switches to that path only while they are unchanged.
	StorePath   string
	Fingerprint string
}

// Inventory is Applied, or nil for a deploy that ended before it produced a result.
func (r *ExecResult) Inventory() []ObjectRef {
	if r == nil {
		return nil
	}
	return r.Applied
}

func Resolve(cfg *config.Config, targetName string) (Resolution, error) {
	if cfg == nil {
		return Resolution{}, fmt.Errorf("no config loaded")
	}
	t, ok := cfg.Targets[targetName]
	if !ok {
		return Resolution{}, fmt.Errorf("target %q not configured (check your .kestconfig targets)", targetName)
	}
	// A host target has no cluster, and an empty kube context would act on whichever one is current.
	if t.IsHost() {
		return Resolution{}, config.HostTargetError(targetName)
	}

	kube := resolve.KubeForTarget(cfg, t)
	res := Resolution{KubeContext: kube.Context, Kubeconfig: kube.Kubeconfig}
	if acct := resolve.AccountForTarget(t, kube); acct != "" {
		res.AccountID = acct
		res.AwsProfile = cfg.ResolveAccountProfile(acct)
	}
	return res, nil
}

// Execute runs one deploy action, picking the executor from d.Kind() and
// applying credentials per policy. It runs from the project root so
// chart/manifest/values paths resolve relative to it.
func Execute(cfg *config.Config, name string, d config.Deploy, res Resolution, action string, pol Policy, extra []string) (*ExecResult, error) {
	if err := d.Validate(name); err != nil {
		return nil, err
	}
	if d.Kind() == config.DeployNixos {
		if action == ActionDiff {
			return NixosDiff(cfg, name, d, pol)
		}
		return nil, fmt.Errorf("%s: a nixos deploy is applied by NixosDeploy, not Execute", name)
	}
	d, _, err := NarrowManifests(cfg, name, d, pol.Only)
	if err != nil {
		return nil, err
	}

	if pol.PrintContext {
		printContext(pol.out(), name, d, res, pol)
	}

	env := deployEnv(res, pol)

	var command string
	var args []string
	switch d.Kind() {
	case config.DeployHelm:
		command = "helm"
		release := d.ReleaseName
		if release == "" {
			release = name
		}
		helmExtra := extra
		if action == ActionApply {
			// Ahead of the passthrough arguments, which may end in a `--`-style tail.
			helmExtra = append(append([]string{}, pol.HelmRecord...), extra...)
		}
		args = helmArgs(release, d, res, action, helmExtra)
	case config.DeployManifest:
		command = "kubectl"
		args = kubectlArgs(d.Manifests, res, d.Namespace, kubectlOpts{
			Diff:           action == ActionDiff,
			ServerSide:     d.UsesServerSide(),
			ForceConflicts: pol.ForceConflicts,
		}, extra)
	}

	opts := runner.Options{Dir: projectRoot(cfg), Env: env, CaptureStderr: d.UsesServerSide()}
	manifestApply := d.Kind() == config.DeployManifest && action == ActionApply
	wait := manifestApply && pol.Wait > 0

	// The pre-apply view feeds both the change summary and the choice of workloads to wait on.
	var base *baseline
	if manifestApply && (d.UsesServerSide() || wait) {
		before, snapErr := getObjects(d.Manifests, res, d.Namespace, opts)
		if snapErr == nil {
			base = &baseline{objects: before}
		} else {
			_, _ = fmt.Fprintf(pol.out(), "warning: couldn't snapshot objects before apply (%v); %s\n", snapErr, noBaselineEffect(d.UsesServerSide(), wait))
		}
	}

	var result *runner.Result
	if manifestApply && d.UsesServerSide() {
		ko := kubectlOpts{ServerSide: true, ForceConflicts: pol.ForceConflicts}
		result, err = serverSideApply(d.Manifests, res, d.Namespace, ko, extra, base, opts, pol.stdout(), pol.out())
	} else {
		result, err = runner.RunWithOpts(command, args, opts)
	}
	out := &ExecResult{ExitCode: result.ExitCode}

	// kubectl diff exits 1 when differences exist; higher codes are real errors.
	if d.Kind() == config.DeployManifest && action == ActionDiff && (err == nil || result.ExitCode == 1) {
		// kubectl diff can't show an object the manifests dropped. A deploy with passthrough arguments or --only prunes nothing.
		if cfg.PruneOn(d) && len(extra) == 0 && len(pol.Only) == 0 {
			var planErr error
			if out.Prune, planErr = PrunePlan(cfg, name, d, res, pol); planErr != nil {
				return out, fmt.Errorf("working out what would be pruned: %w", planErr)
			}
			PrintPrunePlan(pol.stdout(), out.Prune)
		}
		out.Unchanged = result.ExitCode == 0 && out.Prune.Pending() == 0
		return out, nil
	}
	if err != nil {
		if strings.Contains(result.Stderr, csaConflict) {
			err = fmt.Errorf("%w\n%s", err, csaConflictHint)
		}
		return out, err
	}

	if manifestApply && pol.Inventory {
		// A server-side apply already returned what it applied.
		var applied []kubeObject
		if base != nil {
			applied = base.applied
		}
		if len(applied) == 0 {
			var getErr error
			if applied, getErr = getObjects(d.Manifests, res, d.Namespace, opts); getErr != nil {
				_, _ = fmt.Fprintf(pol.out(), "warning: couldn't read back what was applied (%v)\n", getErr)
			}
		}
		out.Applied = objectRefs(applied)
	}

	if wait {
		pollOpts := opts
		pollOpts.CaptureStderr = false
		pollOpts.SilentStderr = true
		fetch := func(ctx context.Context) ([]kubeObject, error) {
			o := pollOpts
			o.Context = ctx
			return getObjects(d.Manifests, res, d.Namespace, o)
		}
		out.Unready, err = waitForRollouts(fetch, base, waitSpec{Timeout: pol.Wait, All: pol.WaitAll, Interval: waitPollInterval}, pol.out())
		return out, err
	}
	return out, nil
}

const waitPollInterval = 2 * time.Second

func noBaselineEffect(serverSide, wait bool) string {
	var effects []string
	if serverSide {
		effects = append(effects, "change summary unavailable")
	}
	if wait {
		effects = append(effects, "waiting on every workload")
	}
	return strings.Join(effects, ", ")
}

// kubectl doesn't hand client-side ownership of an atomic field (e.g. a StatefulSet's volumeClaimTemplates) to the server-side manager when the live value has defaults filled in.
const (
	csaConflict     = `conflict with "kubectl-client-side-apply"`
	csaConflictHint = "the conflicting fields were last set by client-side kubectl apply (an earlier kest deploy, or kubectl apply by hand).\n" +
		"Apply once with --force-conflicts to hand them to kest (--diff --force-conflicts previews it), or set server_side: false."
)

func deployEnv(res Resolution, pol Policy) map[string]string {
	if pol.Ambient || res.AwsProfile == "" {
		return nil
	}
	return map[string]string{"AWS_PROFILE": res.AwsProfile}
}

func projectRoot(cfg *config.Config) string { return cfg.ProjectDir() }

func printContext(out io.Writer, name string, d config.Deploy, res Resolution, pol Policy) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }

	p("app:     %s (%s)\n", name, d.Kind())
	p("target:  %s\n", d.Target)
	if res.KubeContext != "" {
		p("context: %s\n", res.KubeContext)
	}
	if res.Kubeconfig != "" {
		p("config:  %s\n", res.Kubeconfig)
	}
	switch {
	case pol.Ambient && res.AccountID != "":
		p("aws:     ambient (expect account %s)\n", res.AccountID)
	case pol.Ambient:
		p("aws:     ambient\n")
	case res.AwsProfile != "":
		p("aws:     %s\n", res.AwsProfile)
	}
	p("\n")
}

// sortedSetArgs flattens a --set map into deterministic key=value strings.
func sortedSetArgs(set map[string]string) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+set[k])
	}
	return out
}

// ResolveHost resolves a host target: its SSH destination, and the AWS profile its aws_account names for deploy scripts.
func ResolveHost(cfg *config.Config, targetName string) (Resolution, error) {
	t, ok := cfg.Targets[targetName]
	if !ok {
		return Resolution{}, fmt.Errorf("target %q not configured (check your .kestconfig targets)", targetName)
	}
	if !t.IsHost() {
		return Resolution{}, fmt.Errorf("target %s is not a host: target", targetName)
	}
	res := Resolution{Host: t.Host, AccountID: t.AWSAccount}
	if t.AWSAccount != "" {
		res.AwsProfile = cfg.ResolveAccountProfile(t.AWSAccount)
	}
	return res, nil
}
