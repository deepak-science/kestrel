package activator

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Outcomes of a switch, as written to switch.json.
const (
	OutcomeSwitched        = "switched"
	OutcomePreSwitchFailed = "pre-switch-failed"
	OutcomeSwitchFailed    = "switch-failed"
	OutcomeChecksFailed    = "checks-failed"
	OutcomeRolledBack      = "rolled-back"
	OutcomeRollbackFailed  = "rollback-failed"
)

// States of a switch: switching while the activator runs, done once Outcome is set.
const (
	StateSwitching = "switching"
	StateDone      = "done"
)

// SwitchRecord is /var/lib/kest/switch.json, and what `switch` prints when it ends.
type SwitchRecord struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	State    string    `json:"state"`
	Outcome  string    `json:"outcome,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
}

// HostConfig is etc/kest/host.json in a system closure, written by the host module.
type HostConfig struct {
	RollbackOnFailure bool `json:"rollbackOnFailure"`
}

// Host is the paths and commands a switch acts on; the fields are fixed on a
// real host and replaced in tests.
type Host struct {
	StoreDir      string
	CurrentSystem string
	Profile       string
	StateDir      string
	// Run runs one command, with its output on the activator's stderr.
	Run func(name string, args ...string) error
	Now func() time.Time
}

func defaultHost(stderr io.Writer) Host {
	return Host{
		StoreDir:      "/nix/store",
		CurrentSystem: "/run/current-system",
		Profile:       "/nix/var/nix/profiles/system",
		StateDir:      "/var/lib/kest",
		Run: func(name string, args ...string) error {
			cmd := exec.Command(name, args...)
			cmd.Stdout = stderr
			cmd.Stderr = stderr
			return cmd.Run()
		},
		Now: func() time.Time { return time.Now().UTC() },
	}
}

// Switch moves the host to the system at to, runs its checks, and reverts on
// a failure when the new system's config sets rollbackOnFailure. An error
// means the switch was refused before anything ran; every other result is in
// the returned record, which is also written to switch.json.
func (h Host) Switch(to string, log io.Writer) (SwitchRecord, error) {
	to, cfg, err := h.checkSystem(to)
	if err != nil {
		return SwitchRecord{}, err
	}
	from, err := filepath.EvalSymlinks(h.CurrentSystem)
	if err != nil {
		return SwitchRecord{}, fmt.Errorf("reading the current system: %w", err)
	}
	rec := SwitchRecord{From: from, To: to, State: StateSwitching, Started: h.Now()}
	if err := h.write(rec); err != nil {
		return SwitchRecord{}, err
	}

	// The new closure's tools, so the switch doesn't depend on the unit's PATH.
	systemctl := filepath.Join(to, "sw/bin/systemctl")
	nixEnv := filepath.Join(to, "sw/bin/nix-env")
	step := func(msg string) { _, _ = fmt.Fprintf(log, "kest-activate: %s\n", msg) }

	done := func(outcome string) (SwitchRecord, error) {
		step("outcome " + outcome)
		rec.State, rec.Outcome, rec.Finished = StateDone, outcome, h.Now()
		return rec, h.write(rec)
	}
	failed := func(outcome string) (SwitchRecord, error) {
		if !cfg.RollbackOnFailure {
			return done(outcome)
		}
		step("rollbackOnFailure: reverting to " + from)
		if err := h.Run(nixEnv, "-p", h.Profile, "--set", from); err != nil {
			step("setting the profile back: " + err.Error())
			return done(OutcomeRollbackFailed)
		}
		if err := h.Run(filepath.Join(from, "bin/switch-to-configuration"), "switch"); err != nil {
			step("switching back: " + err.Error())
			return done(OutcomeRollbackFailed)
		}
		return done(OutcomeRolledBack)
	}

	step("starting kest-pre-switch.target")
	if err := h.Run(systemctl, "start", "kest-pre-switch.target"); err != nil {
		step("kest-pre-switch.target: " + err.Error())
		return done(OutcomePreSwitchFailed)
	}
	step("setting the system profile to " + to)
	if err := h.Run(nixEnv, "-p", h.Profile, "--set", to); err != nil {
		step("setting the profile: " + err.Error())
		return done(OutcomeSwitchFailed)
	}
	step("switch-to-configuration switch")
	if err := h.Run(filepath.Join(to, "bin/switch-to-configuration"), "switch"); err != nil {
		step("switch-to-configuration: " + err.Error())
		return failed(OutcomeSwitchFailed)
	}
	step("starting kest-healthy.service")
	if err := h.Run(systemctl, "start", "kest-healthy.service"); err != nil {
		step("kest-healthy.service: " + err.Error())
		return failed(OutcomeChecksFailed)
	}
	return done(OutcomeSwitched)
}

// checkSystem resolves to to a store path and reads its host config; a
// system without one doesn't import the host module.
func (h Host) checkSystem(to string) (string, HostConfig, error) {
	var cfg HostConfig
	resolved, err := filepath.EvalSymlinks(to)
	if err != nil {
		return "", cfg, fmt.Errorf("system %s: %w", to, err)
	}
	if filepath.Dir(resolved) != h.StoreDir {
		return "", cfg, fmt.Errorf("system %s is not a store path", to)
	}
	if _, err := os.Stat(filepath.Join(resolved, "bin/switch-to-configuration")); err != nil {
		return "", cfg, fmt.Errorf("system %s has no bin/switch-to-configuration", to)
	}
	data, err := os.ReadFile(filepath.Join(resolved, "etc/kest/host.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", cfg, fmt.Errorf("system %s does not import kest.nixosModules.host", to)
	}
	if err != nil {
		return "", cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", cfg, fmt.Errorf("system %s: etc/kest/host.json: %w", to, err)
	}
	return resolved, cfg, nil
}

func (h Host) write(rec SwitchRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(h.StateDir, ".switch.json.*")
	if err != nil {
		return fmt.Errorf("writing switch.json: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing switch.json: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing switch.json: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing switch.json: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(h.StateDir, "switch.json")); err != nil {
		return fmt.Errorf("writing switch.json: %w", err)
	}
	return nil
}
