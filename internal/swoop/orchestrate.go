package swoop

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/resolve"
)

// Resolution is the resolved credential picture for a terraform root: the
// provider/target AWS profile, the (different) profile its S3 backend needs,
// and the effective profile that should source credentials. This is the one
// resolver shared by `kest swoop` and `kestci` so the two never diverge —
// "works via swoop locally" must predict "works in kestci".
type Resolution struct {
	// ProviderProfile is the profile from account/target/directory mapping
	// (resolve.AWSProfileForRoot). Empty when nothing maps the root.
	ProviderProfile string
	// BackendProfile is the profile a root's S3 backend needs (from its
	// assume_role / profile attribute) when it differs from ProviderProfile.
	// Empty when the backend block has no auth, or it matches ProviderProfile.
	BackendProfile string
	// Effective is the profile that should source credentials: ProviderProfile,
	// falling back to BackendProfile when no provider profile resolved.
	Effective string
	// AccountID is the AWS account the root is expected to act in, for echoing
	// under ambient (CI) credentials so a mismatch fails legibly.
	AccountID string
	// Target is the target bound to the root under `roots:`; empty when unbound.
	Target string
	// Kube is the bound target's cluster access. Only a binding sets it: `-e` never does, so a batch can't put every root on one cluster.
	Kube resolve.Kube
}

// EffectiveProfiles resolves the credential picture for a root. environment is
// the active `-e` target (may be empty). It combines resolve.AWSProfileForRoot
// (account/target/directory mapping) with the root's S3 backend auth
// (ExtractBackendAuth), mirroring exactly what `kest swoop` applies so
// `kestci` and `kest swoop list` resolve identically.
// A root bound under `roots:` uses its target in place of environment.
func EffectiveProfiles(cfg *config.Config, root Root, environment string) Resolution {
	bound := cfg.RootTarget(root.Path)
	var kube resolve.Kube
	if bound != "" {
		kube = resolve.KubeForTarget(cfg, cfg.Targets[bound])
		environment = bound
	}

	provider := resolve.AWSProfileForRoot(cfg, root.Dir, root.AccountID, environment)

	auth := ExtractBackendAuth(root.AbsPath)
	backend := ""
	switch {
	case auth.Profile != "":
		backend = auth.Profile
	case auth.AccountID != "" && cfg != nil:
		backend = cfg.ResolveAccountProfile(auth.AccountID)
	}
	// Only surface the backend profile when it's a distinct extra credential.
	if backend == provider {
		backend = ""
	}

	effective := provider
	if effective == "" {
		effective = backend
	}

	accountID := resolve.AccountIDForRoot(cfg, root.Dir, root.AccountID, environment)
	if accountID == "" {
		accountID = auth.AccountID
	}

	return Resolution{
		ProviderProfile: provider,
		BackendProfile:  backend,
		Effective:       effective,
		AccountID:       accountID,
		Target:          bound,
		Kube:            kube,
	}
}

// Policy parameterizes how a resolved action is executed. The default
// (zero-value) policy is the `kest swoop` posture: inject the effective
// profile as AWS_PROFILE. Ambient is the `kestci` posture: credentials come
// from the environment (OIDC / env vars), so the resolved profile is echoed
// for legibility but never injected.
type Policy struct {
	// Ambient: don't set AWS_PROFILE; credentials come from the environment.
	Ambient bool
	// PrintContext: print the root/aws/tf context block before running.
	PrintContext bool
	// Out is where the context block is written. Defaults to os.Stderr.
	Out io.Writer
	// SavePlan (plan only) writes the plan to PlanPath and records what it was made from.
	SavePlan bool
	// Summary (plan only) prints a resource-level summary instead of full plan output; implies SavePlan.
	Summary bool
	// SummaryRoot heads the summary on Stdout with the root, so a batch's summaries stay attributable without stderr.
	// Runner sets it for several roots; set it for a batch selection that reached only one.
	SummaryRoot bool
	// ApplyPlan (apply only) applies the saved planfile instead of re-planning, refusing if it's missing or stale.
	ApplyPlan bool
	// ExtraArgs are forwarded to terraform after kest's own args (before the planfile on apply --saved). Check them with CheckPassthrough.
	ExtraArgs []string
	// Stdout receives the plan summary. Defaults to os.Stdout.
	Stdout io.Writer
}

// Execute runs one terraform action against a root and records it to local
// state, applying credentials per policy. It is the shared execution spine for
// `kest swoop` and `kestci`: the only differences between the two are carried
// in Policy and in the resolved Resolution, not in forked control flow.
func Execute(cfg *config.Config, root Root, baseDir, action string, res Resolution, pol Policy) (*ExecResult, error) {
	env, err := terraformEnv(res, pol.Ambient)
	if err != nil {
		return nil, err
	}
	kubeEnv := kubeEnvSeen(env, os.LookupEnv)

	if pol.PrintContext {
		printContext(pol.out(), root, res, pol)
	}

	command := "terraform"
	if cfg != nil {
		command = cfg.TerraformCommand()
	}

	args := []string{action}
	savePlan := action == "plan" && (pol.SavePlan || pol.Summary)
	applyPlan := action == "apply" && pol.ApplyPlan
	var applying ApplyRecord
	switch {
	case savePlan:
		clearPlan(root)
		if err := os.MkdirAll(filepath.Dir(PlanPath(root)), 0o755); err != nil {
			return nil, err
		}
		args = append(args, "-out="+PlanPath(root))
	case applyPlan:
		meta, err := CheckPlan(root, res, kubeEnv)
		if err != nil {
			return nil, err
		}
		// What the plan was made from is what gets applied, whatever the checkout says by then.
		applying = ApplyRecord{Commit: meta.GitHead, Fingerprint: meta.Fingerprint}
		p := func(format string, a ...any) { _, _ = fmt.Fprintf(pol.out(), format, a...) }
		p("applying saved plan from %s (%s ago)\n", meta.CreatedAt.Local().Format("2006-01-02 15:04:05"), time.Since(meta.CreatedAt).Round(time.Second))
		if report, err := ShowPlanReport(command, root, env); err == nil {
			p("%s\n", report)
		}
	}
	args = append(args, pol.ExtraArgs...)
	if applyPlan {
		// Terraform wants options before the planfile.
		args = append(args, PlanPath(root))
	}

	if action == "apply" && !applyPlan {
		// Before terraform runs: this is the config it is given.
		applying.Commit = GitHead(root.AbsPath)
		applying.Fingerprint, _ = rootFingerprint(root.AbsPath)
	}

	result, err := runTerraform(command, root, env, pol.Summary && savePlan, args...)
	if action == "plan" && result.ExitCode == 2 && DetailedExitCode(pol.ExtraArgs) {
		err = nil
		result.Changes = true
	}
	if err == nil && savePlan {
		err = finishSavedPlan(command, root, env, res, kubeEnv, pol, result)
	}
	if err == nil && applyPlan {
		// Terraform won't reapply a used plan; removing it keeps `--saved` from pointing at one.
		clearPlan(root)
	}
	if action == "apply" {
		recordApply(baseDir, root.Path, applying, err == nil)
	} else {
		RecordAction(baseDir, root.Path, action, result)
	}
	return result, err
}

// finishSavedPlan writes the planfile's sidecar and, with --summary, prints the rendered plan and records it on result.
func finishSavedPlan(command string, root Root, env map[string]string, res Resolution, kubeEnv map[string]string, pol Policy, result *ExecResult) error {
	if err := writePlanMeta(root, res, kubeEnv); err != nil {
		return err
	}
	if !pol.Summary {
		return nil
	}
	report, err := ShowPlanReport(command, root, env)
	if err != nil {
		return err
	}
	result.PlanSummary = report.Summary(result.PlanSummary)
	result.PlanResources = report.Lines()
	if pol.SummaryRoot {
		_, _ = fmt.Fprintf(pol.stdout(), "━━━ %s ━━━\n", root.Path)
	}
	_, _ = fmt.Fprint(pol.stdout(), report)
	return nil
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

func printContext(out io.Writer, root Root, res Resolution, pol Policy) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }

	p("root:    %s\n", root.Path)
	p("dir:     %s\n", root.Dir)

	switch {
	case pol.Ambient:
		// Creds are ambient — echo what we expect so an OIDC/role mismatch is
		// legible instead of a cryptic backend auth error.
		switch {
		case res.AccountID != "" && res.Effective != "":
			p("aws:     ambient (expect account %s, profile %s)\n", res.AccountID, res.Effective)
		case res.AccountID != "":
			p("aws:     ambient (expect account %s)\n", res.AccountID)
		case res.Effective != "":
			p("aws:     ambient (expect profile %s)\n", res.Effective)
		default:
			p("aws:     ambient\n")
		}
	case res.Effective != "":
		p("aws:     %s\n", res.Effective)
	}

	if res.Kube.Context != "" {
		p("kube:    %s (target %s)\n", res.Kube.Context, res.Target)
		if res.Kube.Kubeconfig != "" {
			p("kubecfg: %s\n", res.Kube.Kubeconfig)
		}
	}

	if root.TFVersion != "" {
		p("tf:      %s\n", root.TFVersion)
	}
	p("\n")
}

// RecordAction records a completed init or plan to local swoop state.
// Failures to load or save state are non-fatal and silently ignored — state
// is a convenience (staleness tracking), not a source of truth, and on an
// ephemeral CI runner it may not persist at all.
func RecordAction(baseDir, rootPath, action string, result *ExecResult) {
	state, err := LoadState(baseDir)
	if err != nil {
		return
	}

	switch action {
	case "init":
		state.RecordInit(rootPath)
	case "plan":
		var summary string
		var resources []string
		if result != nil {
			summary, resources = result.PlanSummary, result.PlanResources
		}
		state.RecordPlan(rootPath, summary, resources)
	}

	_ = state.Save()
}

// recordApply records an apply to local swoop state, as quietly as RecordAction.
func recordApply(baseDir, rootPath string, rec ApplyRecord, ok bool) {
	state, err := LoadState(baseDir)
	if err != nil {
		return
	}
	state.RecordApply(rootPath, rec, ok)
	_ = state.Save()
}
