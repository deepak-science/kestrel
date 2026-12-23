package deploy

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// Script phases, as named in messages and in KEST_SCRIPT_PHASE.
const (
	PhasePre  = "pre"
	PhasePost = "post"
)

// RunScripts runs a deploy's scripts in order with bash, from the project root, stopping at the first failure.
func RunScripts(cfg *config.Config, name string, d config.Deploy, res Resolution, pol Policy, phase string, scripts []string) error {
	if len(scripts) == 0 {
		return nil
	}
	env := scriptEnv(name, d, res, pol, phase)
	what := "deploy script"
	if phase == PhasePost {
		what = "post-deploy script"
	}
	for _, script := range scripts {
		slog.Info("running "+what, "deploy", name, "script", script)
		fmt.Fprintf(os.Stderr, "info: running %s %s\n", what, script)
		if _, err := runner.RunWithOpts("bash", []string{cfg.ProjectPath(script)}, runner.Options{Dir: projectRoot(cfg), Env: env}); err != nil {
			return fmt.Errorf("%s %s failed: %w", what, script, err)
		}
	}
	return nil
}

// scriptEnv is what kest adds to a script's environment.
// kubectl has no context env var, so scripts pass --context "$KUBE_CTX"; empty means the current context.
// A host target's scripts get KEST_HOST instead, and no kube settings.
func scriptEnv(name string, d config.Deploy, res Resolution, pol Policy, phase string) map[string]string {
	env := map[string]string{
		"KEST_DEPLOY":       name,
		"KEST_TARGET":       d.Target,
		"KEST_SCRIPT_PHASE": phase,
	}
	if res.Host != "" {
		env["KEST_HOST"] = res.Host
	} else {
		env["KUBE_CTX"] = res.KubeContext
	}
	if res.Kubeconfig != "" {
		env["KUBECONFIG"] = res.Kubeconfig
	}
	for k, v := range deployEnv(res, pol) {
		env[k] = v
	}
	return env
}
