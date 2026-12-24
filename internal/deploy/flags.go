package deploy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
)

func spellFlag(f string) string {
	if f == config.ArgsFlag {
		return "-- <args>"
	}
	return "--" + f
}

func modeRefusal(mode string) error {
	return fmt.Errorf("%s needs one named deploy: name the app instead of using --all, --changed, --list or a glob that matches several", spellFlag(mode))
}

// CheckModes refuses a single-deploy mode on a run that is a batch whatever it matches: --all, --changed or --list.
// A glob is checked by CheckFlags, once it is known how many deploys it matched. set is the executor flags the user gave.
func CheckModes(set []string, all bool, changed string, list bool) error {
	if !all && changed == "" && !list {
		return nil
	}
	for _, f := range set {
		if slices.Contains(config.SingleDeployModes, f) {
			return modeRefusal(f)
		}
	}
	return nil
}

// CheckFlags checks the executor flags the user gave against the kinds of the deploys a run selected.
// A single-deploy mode is refused in a batch. With one deploy, a flag its kind doesn't accept is refused.
// In a batch a tuning flag applies to the deploys whose kind accepts it; notes name the ones that ignore it, and it is refused only when none accepts it.
// Names that aren't under deploys: (removed: entries) take no executor flags and are not checked here.
func CheckFlags(cfg *config.Config, names []string, batch bool, set []string) (notes []string, err error) {
	return checkFlags(cfg, names, batch, set, config.DeployAccepts)
}

func checkFlags(cfg *config.Config, names []string, batch bool, set []string, accepts func(string) (config.Accepts, bool)) ([]string, error) {
	if batch {
		for _, f := range set {
			if slices.Contains(config.SingleDeployModes, f) {
				return nil, modeRefusal(f)
			}
		}
	}
	type deployKind struct {
		name, kind string
		accepts    config.Accepts
	}
	var picked []deployKind
	for _, name := range names {
		d, ok := cfg.Deploys[name]
		if !ok {
			continue
		}
		a, known := accepts(d.Kind())
		if !known {
			// An invalid deploy, which Validate refuses when it runs.
			continue
		}
		picked = append(picked, deployKind{name, d.Kind(), a})
	}
	if !batch {
		for _, p := range picked {
			for _, f := range set {
				if !p.accepts.TakesFlag(f) {
					return nil, p.accepts.FlagRefusal(p.name, f, p.kind)
				}
			}
		}
		return nil, nil
	}
	var notes []string
	for _, f := range set {
		var ignored []string
		for _, p := range picked {
			if !p.accepts.TakesFlag(f) {
				ignored = append(ignored, fmt.Sprintf("%s (%s)", p.name, p.kind))
			}
		}
		switch {
		case len(ignored) == 0:
		case len(ignored) == len(picked):
			return nil, fmt.Errorf("%s applies to none of the selected deploys: %s", spellFlag(f), strings.Join(ignored, ", "))
		default:
			notes = append(notes, fmt.Sprintf("note: %s ignored by %s", spellFlag(f), strings.Join(ignored, ", ")))
		}
	}
	return notes, nil
}

// CheckRollback refuses a --rollback=<n> that can't name a generation, and --rollback with a diff (--diff, --confirm):
// a diff previews what git builds, and a rollback builds nothing.
func CheckRollback(n int, diff bool) error {
	if n < 0 {
		return fmt.Errorf("--rollback=%d: a generation number is 1 or more; --rollback alone is the previous generation", n)
	}
	if diff {
		return fmt.Errorf("--rollback builds nothing, so there is no diff to show; run it without --diff or --confirm")
	}
	return nil
}

// CheckSaved refuses --save on a run that doesn't only diff, and --saved with a diff (--diff, --confirm) or a --rollback:
// --save keeps what a diff built, and --saved switches to that without diffing or choosing a system again.
func CheckSaved(save, saved, diffOnly, diffing, rollback bool) error {
	switch {
	case save && !diffOnly:
		return fmt.Errorf("--save keeps the system a diff builds; run kest diff <app> --save, then kest deploy <app> --saved")
	case saved && diffing:
		return fmt.Errorf("--saved switches to the system a diff --save kept, without diffing again; run it without --diff or --confirm")
	case saved && rollback:
		return fmt.Errorf("--saved and --rollback each name the system to switch to; pass one of them")
	}
	return nil
}
