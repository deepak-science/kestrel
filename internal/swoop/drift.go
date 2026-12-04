package swoop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/runner"
)

// DriftResult is the outcome of a read-only drift plan.
type DriftResult struct {
	Changes bool
	// Summary is the plan's summary line, e.g. "1 to add, 0 to change, 0 to destroy".
	Summary string
	// ExitCode is terraform's, kept so the plan can be recorded to state.
	ExitCode int
	// Resources is one line per changed resource, with changed attributes under it and sensitive values masked. Only set when Changes.
	Resources []string
	// ResourcesErr is why Resources is empty for a plan with changes.
	ResourcesErr error
}

// DriftInit runs a quiet `init -input=false`.
// Callers run inits one at a time: terraform's plugin cache isn't safe for concurrent init.
func DriftInit(cfg *config.Config, root Root, res Resolution, pol Policy) error {
	_, err := quietTerraform(cfg, root, res, pol, "init", "-input=false", "-no-color")
	return err
}

// DriftPlan runs `plan -detailed-exitcode` without taking the state lock, so a sweep never blocks a real apply.
// Output is captured; on failure the error carries terraform's first "Error:" line.
func DriftPlan(cfg *config.Config, root Root, res Resolution, pol Policy) (DriftResult, error) {
	if !root.Initialized {
		return DriftResult{}, errors.New("not initialized (run kest swoop init, or drift --init)")
	}
	// Outside the root: .terraform/kest.tfplan may be a reviewed plan waiting for `apply --plan`.
	// Planfiles hold sensitive values in plaintext, so the directory is private and removed on return.
	tmp, err := os.MkdirTemp("", "kest-drift-")
	if err != nil {
		return DriftResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	planfile := filepath.Join(tmp, "plan.tfplan")

	args := append([]string{"plan", "-detailed-exitcode", "-lock=false", "-input=false", "-no-color", "-out=" + planfile}, pol.ExtraArgs...)
	r, err := quietTerraform(cfg, root, res, pol, args...)
	out := DriftResult{ExitCode: r.ExitCode, Summary: parsePlanSummary(r.Stdout)}
	if r.ExitCode != 2 {
		return out, err
	}
	out.Changes = true
	out.Resources, out.ResourcesErr = planResources(cfg, root, res, pol, planfile)
	return out, nil
}

// planResources renders a planfile as the per-resource lines of FormatPlanSummary, without its closing tally.
func planResources(cfg *config.Config, root Root, res Resolution, pol Policy, planfile string) ([]string, error) {
	r, err := quietTerraform(cfg, root, res, pol, "show", "-json", planfile)
	if err != nil {
		return nil, err
	}
	summary, err := FormatPlanSummary([]byte(r.Stdout))
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(summary, "\n") {
		if l == "" || strings.HasPrefix(l, "Plan: ") {
			continue
		}
		lines = append(lines, l)
	}
	return lines, nil
}

func quietTerraform(cfg *config.Config, root Root, res Resolution, pol Policy, args ...string) (*runner.Result, error) {
	command := "terraform"
	if cfg != nil {
		command = cfg.TerraformCommand()
	}
	env, err := terraformEnv(res, pol.Ambient)
	if err != nil {
		return &runner.Result{}, err
	}
	r, err := runner.RunWithOpts(command, args, runner.Options{
		Dir:           root.AbsPath,
		Env:           env,
		CaptureStdout: true,
		Silent:        true,
		SilentStderr:  true,
		Stdin:         strings.NewReader(""),
	})
	if err != nil && r.ExitCode != 2 {
		err = fmt.Errorf("%s %s: %s", command, args[0], runner.ErrorExcerpt(r.Stderr, err))
	}
	return r, err
}
