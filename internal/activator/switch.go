package activator

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	OutcomeReverted        = "reverted"
)

// States of a switch: switching while the activator runs, awaiting-confirm
// while it waits for `confirm`, done once Outcome is set.
const (
	StateSwitching       = "switching"
	StateAwaitingConfirm = "awaiting-confirm"
	StateDone            = "done"
)

// SwitchRecord is /var/lib/kest/switch.json, and what `switch` prints when it ends.
type SwitchRecord struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	State    string    `json:"state"`
	Outcome  string    `json:"outcome,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	// Activation is "boot" for a --boot switch, which leaves the running system as it is; empty for a live switch.
	Activation string `json:"activation,omitempty"`
	// RevertedTo is the system a revert set the host back to: From, or for a --boot the system the profile held before.
	RevertedTo string `json:"reverted_to,omitempty"`
}

// Restored is the system a revert put back: RevertedTo, or From from an activator that doesn't write it.
func (r SwitchRecord) Restored() string {
	if r.RevertedTo != "" {
		return r.RevertedTo
	}
	return r.From
}

// ActivationBoot is SwitchRecord.Activation for a --boot switch.
const ActivationBoot = "boot"

// SwitchOptions are the switch verb's flags.
type SwitchOptions struct {
	// Boot installs the system as the next boot's, with switch-to-configuration boot: no health unit, revert timer or confirm.
	Boot bool
	// Generation, when set, is the system profile's existing generation that holds the path; the profile moves back to it
	// instead of gaining a new generation, so the one before it stays the previous one.
	Generation int
}

// HostConfig is etc/kest/host.json in a system closure, written by the host module.
type HostConfig struct {
	RollbackOnFailure bool `json:"rollbackOnFailure"`
	// ChecksTimeout and ConfirmTimeout are systemd time spans.
	ChecksTimeout  string `json:"checksTimeout"`
	ConfirmTimeout string `json:"confirmTimeout"`
}

// hostSettings is a HostConfig with its time spans parsed.
type hostSettings struct {
	rollbackOnFailure bool
	checksTimeout     time.Duration
	confirmTimeout    time.Duration
}

// Host is the paths and commands a switch acts on; the fields are fixed on a
// real host and replaced in tests.
type Host struct {
	StoreDir      string
	CurrentSystem string
	Profile       string
	StateDir      string
	// GCRootDir holds the GC roots kest keeps, such as the saved root; empty keeps none.
	GCRootDir string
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
		GCRootDir:     "/nix/var/nix/gcroots/kest",
		Run: func(name string, args ...string) error {
			cmd := exec.Command(name, args...)
			cmd.Stdout = stderr
			cmd.Stderr = stderr
			return cmd.Run()
		},
		Now: func() time.Time { return time.Now().UTC() },
	}
}

// Switch moves the host to the system at to and runs its checks. A failure
// under rollbackOnFailure switches back at once; every other branch that
// leaves the new system live waits for `confirm` and switches back if none
// arrives in time. With opts.Boot it only makes to the system the next boot
// runs: nothing new runs, so there are no checks and no confirm. An error
// means the switch was refused before anything ran; every other result is in
// the returned record, which is also written to switch.json.
func (h Host) Switch(to string, opts SwitchOptions, log io.Writer) (SwitchRecord, error) {
	to, cfg, err := h.checkSystem(to)
	if err != nil {
		return SwitchRecord{}, err
	}
	if opts.Generation > 0 {
		if held, err := filepath.EvalSymlinks(h.generationLink(opts.Generation)); err != nil || held != to {
			return SwitchRecord{}, fmt.Errorf("generation %d of %s is not %s", opts.Generation, h.Profile, to)
		}
	}
	from, err := filepath.EvalSymlinks(h.CurrentSystem)
	if err != nil {
		return SwitchRecord{}, fmt.Errorf("reading the current system: %w", err)
	}
	// A revert puts back what the switch replaced: the running system for a live switch, the profile's system for a boot,
	// which differ while an earlier --boot is pending. It moves the profile back to backGen when that generation holds it,
	// rather than adding a generation, so the system that failed stays out of the way of a later --rollback.
	back, backGen := from, h.profileGeneration()
	held, err := filepath.EvalSymlinks(h.generationLink(backGen))
	switch {
	case backGen == 0 || err != nil:
		backGen = 0
	case opts.Boot:
		back = held
	case held != from:
		backGen = 0
	}
	verb := "switch"
	rec := SwitchRecord{From: from, To: to, State: StateSwitching, Started: h.Now()}
	if opts.Boot {
		verb, rec.Activation = "boot", ActivationBoot
	}
	if err := h.write(rec); err != nil {
		return SwitchRecord{}, err
	}

	// The new closure's tools, so the switch doesn't depend on the unit's PATH.
	systemctl := filepath.Join(to, "sw/bin/systemctl")
	nixEnv := filepath.Join(to, "sw/bin/nix-env")
	step := func(msg string) { _, _ = fmt.Fprintf(log, "kest-activate: %s\n", msg) }
	setProfile := func(path string, gen int) error {
		if gen > 0 {
			step(fmt.Sprintf("setting the system profile to generation %d (%s)", gen, path))
			return h.Run(nixEnv, "-p", h.Profile, "--switch-generation", strconv.Itoa(gen))
		}
		step("setting the system profile to " + path)
		return h.Run(nixEnv, "-p", h.Profile, "--set", path)
	}

	done := func(outcome string) (SwitchRecord, error) {
		// A --rollback leaves the saved root alone, so the saved system stays deployable.
		if outcome == OutcomeSwitched && opts.Generation == 0 {
			if dropped, err := h.dropSaved(to); err != nil {
				step("dropping the saved root: " + err.Error())
			} else if dropped {
				step("dropped the saved root: the system profile holds " + to + " now")
			}
		}
		step("outcome " + outcome)
		rec.State, rec.Outcome, rec.Finished = StateDone, outcome, h.Now()
		return rec, h.write(rec)
	}
	revert := func(outcome string) (SwitchRecord, error) {
		step("reverting to " + back)
		rec.RevertedTo = back
		if err := setProfile(back, backGen); err != nil {
			step("setting the profile back: " + err.Error())
			return done(OutcomeRollbackFailed)
		}
		if err := h.Run(filepath.Join(back, "bin/switch-to-configuration"), verb); err != nil {
			step("switching back: " + err.Error())
			return done(OutcomeRollbackFailed)
		}
		return done(outcome)
	}

	step("starting kest-pre-switch.target")
	if err := h.Run(systemctl, "start", "kest-pre-switch.target"); err != nil {
		step("kest-pre-switch.target: " + err.Error())
		return done(OutcomePreSwitchFailed)
	}
	if err := setProfile(to, opts.Generation); err != nil {
		step("setting the profile: " + err.Error())
		return done(OutcomeSwitchFailed)
	}
	step("switch-to-configuration " + verb)
	switchErr := h.Run(filepath.Join(to, "bin/switch-to-configuration"), verb)

	if opts.Boot {
		switch {
		case switchErr == nil:
			return done(OutcomeSwitched)
		case cfg.rollbackOnFailure:
			step("switch-to-configuration: " + switchErr.Error())
			step("rollbackOnFailure")
			return revert(OutcomeRolledBack)
		default:
			step("switch-to-configuration: " + switchErr.Error())
			return done(OutcomeSwitchFailed)
		}
	}

	window := cfg.checksTimeout + cfg.confirmTimeout
	step(fmt.Sprintf("revert timer armed: %s", window))
	timer := time.NewTimer(window)
	defer timer.Stop()

	var failure string
	if switchErr != nil {
		step("switch-to-configuration: " + switchErr.Error())
		failure = OutcomeSwitchFailed
	} else {
		step("starting kest-healthy.service")
		checked := make(chan error, 1)
		go func() { checked <- h.Run(systemctl, "start", "kest-healthy.service") }()
		select {
		case err := <-checked:
			if err != nil {
				step("kest-healthy.service: " + err.Error())
				failure = OutcomeChecksFailed
			}
		case <-timer.C:
			step("revert timer fired during the checks")
			return revert(OutcomeReverted)
		}
	}
	if failure != "" && cfg.rollbackOnFailure {
		step("rollbackOnFailure")
		return revert(OutcomeRolledBack)
	}

	confirms, err := h.listen()
	if err != nil {
		step("listening for a confirm: " + err.Error())
		return revert(OutcomeReverted)
	}
	defer confirms.close()
	timer.Reset(cfg.confirmTimeout)
	rec.State = StateAwaitingConfirm
	if err := h.write(rec); err != nil {
		step(err.Error())
	}
	step(fmt.Sprintf("%s: run `kest-activate confirm %s` within %s", StateAwaitingConfirm, to, cfg.confirmTimeout))

	outcome := OutcomeSwitched
	if failure != "" {
		outcome = failure
	}
	for {
		select {
		case <-timer.C:
			confirms.close()
			step("no confirm before the revert timer")
			return revert(OutcomeReverted)
		case req := <-confirms.requests:
			if req.path != to {
				req.reject(fmt.Sprintf("the switch awaiting a confirm is to %s, not %s", to, req.path))
				continue
			}
			confirms.close()
			step("confirmed")
			final, err := done(outcome)
			req.accept(final)
			return final, err
		}
	}
}

// generationLink is the system profile's link for generation n, as nix-env names it.
func (h Host) generationLink(n int) string {
	return filepath.Join(filepath.Dir(h.Profile), fmt.Sprintf("%s-%d-link", filepath.Base(h.Profile), n))
}

// profileGeneration is the generation the system profile points at, 0 when there is no profile or it isn't a generation link.
func (h Host) profileGeneration() int {
	link, err := os.Readlink(h.Profile)
	if err != nil {
		return 0
	}
	num, prefixed := strings.CutPrefix(filepath.Base(link), filepath.Base(h.Profile)+"-")
	num, suffixed := strings.CutSuffix(num, "-link")
	if !prefixed || !suffixed {
		return 0
	}
	n, err := strconv.Atoi(num)
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// checkSystem resolves to to a store path and reads its host config; a
// system without one doesn't import the host module.
func (h Host) checkSystem(to string) (string, hostSettings, error) {
	var settings hostSettings
	resolved, err := filepath.EvalSymlinks(to)
	if err != nil {
		return "", settings, fmt.Errorf("system %s: %w", to, err)
	}
	if filepath.Dir(resolved) != h.StoreDir {
		return "", settings, fmt.Errorf("system %s is not a store path", to)
	}
	if _, err := os.Stat(filepath.Join(resolved, "bin/switch-to-configuration")); err != nil {
		return "", settings, fmt.Errorf("system %s has no bin/switch-to-configuration", to)
	}
	data, err := os.ReadFile(filepath.Join(resolved, "etc/kest/host.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", settings, fmt.Errorf("system %s does not import kest.nixosModules.host", to)
	}
	if err != nil {
		return "", settings, err
	}
	var cfg HostConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", settings, fmt.Errorf("system %s: etc/kest/host.json: %w", to, err)
	}
	settings.rollbackOnFailure = cfg.RollbackOnFailure
	if settings.checksTimeout, err = parseTimespan(cfg.ChecksTimeout); err != nil {
		return "", settings, fmt.Errorf("system %s: kest.checks.timeout: %w", to, err)
	}
	if settings.confirmTimeout, err = parseTimespan(cfg.ConfirmTimeout); err != nil {
		return "", settings, fmt.Errorf("system %s: kest.confirmTimeout: %w", to, err)
	}
	return resolved, settings, nil
}

func (h Host) write(rec SwitchRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := writeAtomic(h.StateDir, "switch.json", append(data, '\n'), 0o644); err != nil && !errors.Is(err, errAfterRename) {
		return err
	}
	return nil
}
