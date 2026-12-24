// Package nixhost is kest's side of a NixOS host: the SSH and Nix commands it runs against one.
// Every command goes through a Runner, so tests substitute a fake and run no SSH or Nix.
package nixhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/activator"
	"github.com/deepak-science/kestrel/internal/runner"
)

// Protocols are the kest-activate protocol versions this kest speaks.
var Protocols = []int{activator.ProtocolVersion}

// Activator is kest-activate in the host's current system, the path its sudo rule allows.
const Activator = "/run/current-system/sw/bin/kest-activate"

// sshOpts keep every SSH call unattended: no password or host-key prompt, and a bounded connect.
var sshOpts = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}

// sshUnreachable is ssh's own exit code, as opposed to the remote command's.
const sshUnreachable = 255

// Cmd is one local command.
type Cmd struct {
	Name string
	Args []string
	Env  map[string]string
	// Dir is the working directory; empty inherits.
	Dir string
	// Stream shows stderr as the command runs, for long builds and copies, and still captures it.
	Stream bool
	// Stdin is the command's whole input; empty gives it none.
	Stdin string
}

// Output is a finished command's captured output. ExitCode is -1 when it did not start.
type Output struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner runs a command to completion; err is non-nil when it did not start or exited non-zero.
type Runner interface {
	Run(ctx context.Context, c Cmd) (Output, error)
}

// Exec runs commands for real, capturing output without streaming it.
type Exec struct{}

// Run implements Runner.
func (Exec) Run(ctx context.Context, c Cmd) (Output, error) {
	res, err := runner.RunWithOpts(c.Name, c.Args, runner.Options{
		Context:       ctx,
		Dir:           c.Dir,
		Env:           c.Env,
		Stdin:         strings.NewReader(c.Stdin),
		CaptureStdout: true,
		Silent:        true,
		CaptureStderr: c.Stream,
		SilentStderr:  !c.Stream,
	})
	if res == nil {
		return Output{ExitCode: -1}, err
	}
	return Output{Stdout: res.Stdout, Stderr: res.Stderr, ExitCode: res.ExitCode}, err
}

// Host is one SSH destination, as a host: target names it.
type Host struct {
	Dest    string
	Run     Runner
	Timeout time.Duration
}

// New returns a Host that runs real commands.
func New(dest string) Host { return Host{Dest: dest, Run: Exec{}, Timeout: time.Minute} }

// ErrUnreachable marks a failure of SSH itself rather than of the command it ran.
var ErrUnreachable = errors.New("ssh could not reach the host")

// checkDest refuses a destination ssh or nix would read as an option.
func (h Host) checkDest() error {
	if h.Dest == "" || strings.HasPrefix(h.Dest, "-") || strings.ContainsFunc(h.Dest, func(r rune) bool { return r <= ' ' || r == '/' }) {
		return fmt.Errorf("host %q is not an SSH destination", h.Dest)
	}
	return nil
}

func (h Host) run(ctx context.Context, c Cmd) (Output, error) {
	if h.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.Timeout)
		defer cancel()
	}
	return h.Run.Run(ctx, c)
}

// SSH runs a command on the host. The remote shell joins its words, so each is quoted.
// A failure of SSH itself wraps ErrUnreachable.
func (h Host) SSH(ctx context.Context, remote ...string) (Output, error) {
	return h.ssh(ctx, sshCall{}, remote...)
}

// sshCall is how one SSH call differs from the default: extra ssh options, and input for the remote command.
type sshCall struct {
	opts  []string
	stdin string
}

func (h Host) ssh(ctx context.Context, call sshCall, remote ...string) (Output, error) {
	if err := h.checkDest(); err != nil {
		return Output{ExitCode: -1}, err
	}
	quoted := make([]string, len(remote))
	for i, w := range remote {
		quoted[i] = shellQuote(w)
	}
	args := append(append(slices.Clone(sshOpts), call.opts...), "--", h.Dest, strings.Join(quoted, " "))
	out, err := h.run(ctx, Cmd{Name: "ssh", Args: args, Stdin: call.stdin})
	if err != nil {
		if out.ExitCode == sshUnreachable || out.ExitCode == -1 {
			return out, fmt.Errorf("%w: %s", ErrUnreachable, runner.ErrorExcerpt(out.Stderr, err))
		}
		return out, fmt.Errorf("%s: %s", strings.Join(remote, " "), runner.ErrorExcerpt(out.Stderr, err))
	}
	return out, nil
}

func shellSafe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:@,+", r)
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !shellSafe(r) }) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// MachineID reads the host's /etc/machine-id, which also proves SSH reaches it.
func (h Host) MachineID(ctx context.Context) (string, error) {
	out, err := h.SSH(ctx, "cat", "/etc/machine-id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out.Stdout)
	if id == "" {
		return "", fmt.Errorf("/etc/machine-id is empty")
	}
	return id, nil
}

// StoreInfo is what `nix store ping --json` reports about the host's store.
// Trusted is nil when the host's Nix doesn't say.
type StoreInfo struct {
	URL     string
	Version string
	Trusted *bool
}

// UnmarshalJSON reads trusted as Nix prints it, 0 or 1, or as a bool.
func (s *StoreInfo) UnmarshalJSON(b []byte) error {
	var raw struct {
		URL     string          `json:"url"`
		Version string          `json:"version"`
		Trusted json.RawMessage `json:"trusted"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*s = StoreInfo{URL: raw.URL, Version: raw.Version}
	switch strings.TrimSpace(string(raw.Trusted)) {
	case "1", "true":
		t := true
		s.Trusted = &t
	case "0", "false":
		t := false
		s.Trusted = &t
	}
	return nil
}

// StoreURL is the store nix copy writes to on the host.
func (h Host) StoreURL() string { return "ssh-ng://" + h.Dest }

// PingStore reaches the host's Nix store as nix copy would and reports whether the SSH user is trusted there.
func (h Host) PingStore(ctx context.Context) (StoreInfo, error) {
	if err := h.checkDest(); err != nil {
		return StoreInfo{}, err
	}
	out, err := h.run(ctx, Cmd{
		Name: "nix",
		Args: []string{"--extra-experimental-features", "nix-command", "store", "ping", "--json", "--store", h.StoreURL()},
		Env:  map[string]string{"NIX_SSHOPTS": strings.Join(sshOpts, " ")},
	})
	if err != nil {
		return StoreInfo{}, fmt.Errorf("nix store ping: %s", runner.ErrorExcerpt(out.Stderr, err))
	}
	var info StoreInfo
	if err := json.Unmarshal([]byte(out.Stdout), &info); err != nil {
		return StoreInfo{}, fmt.Errorf("nix store ping: unreadable output: %w", err)
	}
	return info, nil
}

// ErrNoActivator marks a current system without kest-activate, one that doesn't import kest.nixosModules.host.
var ErrNoActivator = errors.New("no kest-activate in the current system")

// shell exit code for a command that isn't there.
const notFound = 127

// ActivatorProtocol runs `kest-activate version` from the host's current system and returns its protocol.
func (h Host) ActivatorProtocol(ctx context.Context) (int, error) {
	v, err := h.ActivatorVersion(ctx, "")
	return v.Protocol, err
}

// ActivatorVersion runs `kest-activate version` from a system on the host: system's, or the current system's when system is "".
func (h Host) ActivatorVersion(ctx context.Context, system string) (activator.VersionOutput, error) {
	bin := Activator
	if system != "" {
		if !IsStorePath(system) {
			return activator.VersionOutput{}, fmt.Errorf("%q is not a store path", system)
		}
		bin = system + "/sw/bin/kest-activate"
	}
	out, err := h.SSH(ctx, bin, "version")
	if err != nil {
		if out.ExitCode == notFound {
			return activator.VersionOutput{}, ErrNoActivator
		}
		return activator.VersionOutput{}, err
	}
	var v activator.VersionOutput
	if err := json.Unmarshal([]byte(out.Stdout), &v); err != nil || v.Protocol == 0 {
		return activator.VersionOutput{}, fmt.Errorf("kest-activate version: unreadable output %q", strings.TrimSpace(out.Stdout))
	}
	return v, nil
}

// KnownProtocol reports whether this kest speaks protocol p.
func KnownProtocol(p int) bool { return slices.Contains(Protocols, p) }

// ReadRecord reads the host's deploy record through `sudo kest-activate record --read`.
// A host with no record returns an empty Hash.
func (h Host) ReadRecord(ctx context.Context) (activator.RecordRead, error) {
	out, err := h.SSH(ctx, "sudo", "-n", Activator, "record", "--read")
	if err != nil {
		return activator.RecordRead{}, err
	}
	var rec activator.RecordRead
	if err := json.Unmarshal([]byte(out.Stdout), &rec); err != nil {
		return activator.RecordRead{}, fmt.Errorf("kest-activate record --read: unreadable output: %w", err)
	}
	return rec, nil
}
