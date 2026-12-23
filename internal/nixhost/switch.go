package nixhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/deepak-science/kestrel/internal/activator"
)

const (
	// SwitchUnit is the transient unit the activator's switch runs in; systemd refuses a second while one is loaded.
	SwitchUnit = "kest-switch.service"
	switchJSON = "/var/lib/kest/switch.json"
	// SwitchLog holds the last switch's output. The deploy user can't read the system journal, and can read this.
	SwitchLog = "/var/lib/kest/switch.log"
)

// ErrSwitchRunning marks a start refused because a kest-switch unit is already loaded on the host.
var ErrSwitchRunning = errors.New("a switch is already running on the host (" + SwitchUnit + ")")

// SwitchArgs are how a switch is started beyond the path it switches to.
type SwitchArgs struct {
	// ActivatorFrom is the system whose kest-activate runs the switch; empty is the new system's own.
	ActivatorFrom string
	// Boot makes the path the next boot's system only (switch --boot).
	Boot bool
	// Generation is the profile's existing generation that holds the path (switch --generation).
	Generation int
}

// StartSwitch starts `<system>/sw/bin/kest-activate switch [flags] <path>` as root in the kest-switch transient unit and returns once it runs.
// The unit isn't this SSH session's: it goes on if the connection drops, and --collect unloads it when it ends, failed or not.
func (h Host) StartSwitch(ctx context.Context, storePath string, args SwitchArgs) error {
	from := args.ActivatorFrom
	if from == "" {
		from = storePath
	}
	for _, p := range []string{storePath, from} {
		if !IsStorePath(p) {
			return fmt.Errorf("%q is not a store path", p)
		}
	}
	remote := []string{"sudo", "-n", systemdRun,
		"--unit=" + SwitchUnit, "--collect", "--quiet", "--service-type=exec",
		"--property=StandardOutput=truncate:" + SwitchLog, "--property=StandardError=inherit",
		"--", from + "/sw/bin/kest-activate", "switch"}
	if args.Boot {
		remote = append(remote, "--boot")
	}
	if args.Generation > 0 {
		remote = append(remote, "--generation", strconv.Itoa(args.Generation))
	}
	out, err := h.SSH(ctx, append(remote, storePath)...)
	if err != nil {
		if strings.Contains(out.Stderr, "already loaded") {
			return ErrSwitchRunning
		}
		return fmt.Errorf("starting %s: %w", SwitchUnit, err)
	}
	return nil
}

// SwitchStatus is one look at a switch on the host.
type SwitchStatus struct {
	// Running is that the kest-switch unit is loaded and not yet ended.
	Running bool
	// Record is switch.json, nil when there is none.
	Record *activator.SwitchRecord
	// Log is SwitchLog from the offset asked for.
	Log string
}

// PollSwitch reads the unit's state, then switch.json, then SwitchLog from byte offset on.
// In that order, a unit seen ended has already written the switch.json read after it.
func (h Host) PollSwitch(ctx context.Context, offset int) (SwitchStatus, error) {
	script := fmt.Sprintf("systemctl show -P ActiveState %s; cat %s 2>/dev/null || echo; tail -c +%d %s 2>/dev/null; true",
		SwitchUnit, switchJSON, offset+1, SwitchLog)
	out, err := h.SSH(ctx, "sh", "-c", script)
	if err != nil {
		return SwitchStatus{}, err
	}
	state, rest, ok1 := strings.Cut(out.Stdout, "\n")
	record, log, ok2 := strings.Cut(rest, "\n")
	if !ok1 || !ok2 {
		return SwitchStatus{}, fmt.Errorf("reading the switch: unexpected output %q", strings.TrimSpace(out.Stdout))
	}
	var s SwitchStatus
	switch strings.TrimSpace(state) {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		s.Running = true
	}
	if record = strings.TrimSpace(record); record != "" {
		var rec activator.SwitchRecord
		if err := json.Unmarshal([]byte(record), &rec); err != nil {
			return SwitchStatus{}, fmt.Errorf("%s: %w", switchJSON, err)
		}
		s.Record = &rec
	}
	s.Log = log
	return s, nil
}

// freshConnection keeps a confirm off any connection ssh_config would share: a confirm that gets through proves a new one can.
var freshConnection = []string{"-o", "ControlMaster=no", "-o", "ControlPath=none"}

// Confirm runs `kest-activate confirm <path>` over a new SSH connection and returns the switch's final record.
// It fails when no switch is awaiting a confirm for that path.
func (h Host) Confirm(ctx context.Context, storePath string) (activator.SwitchRecord, error) {
	out, err := h.ssh(ctx, sshCall{opts: freshConnection}, "sudo", "-n", Activator, "confirm", storePath)
	if err != nil {
		return activator.SwitchRecord{}, err
	}
	var rec activator.SwitchRecord
	if err := json.Unmarshal([]byte(out.Stdout), &rec); err != nil {
		return activator.SwitchRecord{}, fmt.Errorf("kest-activate confirm: unreadable output: %w", err)
	}
	return rec, nil
}

// ErrRecordChanged marks a record write refused because the file's hash was no longer the one expected.
var ErrRecordChanged = errors.New("the host's record changed since kest read it")

// WriteRecord replaces the host's deploy record through `sudo kest-activate record`, only if the file's hash is still expected ("" for no file).
// It returns the file's hash after the write.
func (h Host) WriteRecord(ctx context.Context, expected string, content []byte) (string, error) {
	req, err := json.Marshal(activator.RecordRequest{Expected: expected, Content: content})
	if err != nil {
		return "", err
	}
	out, err := h.ssh(ctx, sshCall{stdin: string(req)}, "sudo", "-n", Activator, "record")
	if err != nil {
		if out.ExitCode == activator.ExitLostRace {
			return "", ErrRecordChanged
		}
		return "", err
	}
	var res activator.RecordResult
	if err := json.Unmarshal([]byte(out.Stdout), &res); err != nil || !res.Swapped {
		return "", fmt.Errorf("kest-activate record: unexpected output %q", strings.TrimSpace(out.Stdout))
	}
	return res.Hash, nil
}
