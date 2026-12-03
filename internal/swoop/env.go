package swoop

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/deepak-science/kestrel/internal/kubeconfig"
)

// Environment variables the hashicorp kubernetes/helm providers and the common kubectl providers read.
const (
	envKubeCtx         = "KUBE_CTX"
	envKubeConfigPath  = "KUBE_CONFIG_PATH"
	envKubeConfigPaths = "KUBE_CONFIG_PATHS"
)

// terraformEnv is the environment kest adds for a root's terraform run.
// AWS_PROFILE is left out under ambient credentials; the kube context is set under both postures, matching `--kube-context` on deploys.
func terraformEnv(res Resolution, ambient bool) (map[string]string, error) {
	return buildEnv(res, ambient, os.LookupEnv)
}

func buildEnv(res Resolution, ambient bool, lookup func(string) (string, bool)) (map[string]string, error) {
	env := map[string]string{}
	if !ambient && res.Effective != "" {
		env["AWS_PROFILE"] = res.Effective
	}
	if res.Kube.Context == "" {
		return env, nil
	}

	// A caller's differing value is an error, not overridden: either way one of the two settings would be silently ignored.
	conflict := func(name, want string) error {
		if v, ok := lookup(name); ok && v != "" && v != want {
			return fmt.Errorf("%s=%s is set, but this root is bound to target %q (%s=%s); unset it or change the root's binding in .kestconfig", name, v, res.Target, name, want)
		}
		return nil
	}
	if err := conflict(envKubeCtx, res.Kube.Context); err != nil {
		return nil, err
	}
	env[envKubeCtx] = res.Kube.Context

	// The providers load no kubeconfig by default, so the context always travels with the file it's defined in.
	if res.Kube.Kubeconfig != "" {
		if err := conflict(envKubeConfigPath, res.Kube.Kubeconfig); err != nil {
			return nil, err
		}
		if v, ok := lookup(envKubeConfigPaths); ok && v != "" {
			return nil, fmt.Errorf("%s=%s is set, but this root is bound to target %q, which uses kubeconfig %s; unset it", envKubeConfigPaths, v, res.Target, res.Kube.Kubeconfig)
		}
		env[envKubeConfigPath] = res.Kube.Kubeconfig
		return env, nil
	}
	for _, name := range []string{envKubeConfigPath, envKubeConfigPaths} {
		if v, ok := lookup(name); ok && v != "" {
			return env, nil
		}
	}
	paths := kubeconfig.ConfigPaths()
	if len(paths) == 1 {
		env[envKubeConfigPath] = paths[0]
	} else {
		env[envKubeConfigPaths] = strings.Join(paths, string(filepath.ListSeparator))
	}
	return env, nil
}
