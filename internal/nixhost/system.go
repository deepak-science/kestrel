package nixhost

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/deepak-science/kestrel/internal/runner"
)

const (
	currentSystem = "/run/current-system"
	systemProfile = "/nix/var/nix/profiles/system"
	// The sudo rule allows systemd-run at this path only.
	systemdRun = "/run/current-system/sw/bin/systemd-run"
	hostNix    = "/run/current-system/sw/bin/nix"
)

var nixFeatures = []string{"--extra-experimental-features", "nix-command flakes"}

// Toplevel is the installable for a nixos: deploy's system: <flake dir>#nixosConfigurations."<name>".config.system.build.toplevel.
// flakeDir must be absolute, or nix reads a bare name as a registry flake.
func Toplevel(flakeDir, name string) string {
	return fmt.Sprintf("%s#nixosConfigurations.%q.config.system.build.toplevel", flakeDir, name)
}

// Build builds an installable on this machine and returns its out path. Build output streams to stderr, with no timeout.
func Build(ctx context.Context, r Runner, dir, installable string) (string, error) {
	args := append(append([]string{}, nixFeatures...), "build", "--no-link", "--print-out-paths", installable)
	out, err := r.Run(ctx, Cmd{Name: "nix", Args: args, Dir: dir, Stream: true})
	if err != nil {
		return "", fmt.Errorf("nix build: %s", runner.ErrorExcerpt(out.Stderr, err))
	}
	lines := strings.Fields(out.Stdout)
	if len(lines) == 0 || !IsStorePath(lines[len(lines)-1]) {
		return "", fmt.Errorf("nix build printed no store path: %q", strings.TrimSpace(out.Stdout))
	}
	return lines[len(lines)-1], nil
}

// IsStorePath reports whether p is a top-level path in /nix/store.
func IsStorePath(p string) bool {
	return strings.HasPrefix(p, "/nix/store/") && path.Dir(p) == "/nix/store" && path.Clean(p) == p
}

// System is what the host runs now and what it boots next.
type System struct {
	Current string
	// Profile is empty when the host has no system profile.
	Profile string
	// Generation is the profile's generation number, 0 when it can't be read.
	Generation int
}

var generationLink = regexp.MustCompile(`^system-(\d+)-link$`)

// System reads /run/current-system and the system profile.
func (h Host) System(ctx context.Context) (System, error) {
	// A host that was never switched into a profile, such as a VM booted straight from a closure, has none: an empty line.
	script := fmt.Sprintf("readlink -f %s; readlink -e %s || echo; readlink %s || echo", currentSystem, systemProfile, systemProfile)
	out, err := h.SSH(ctx, "sh", "-c", script)
	if err != nil {
		return System{}, err
	}
	lines := strings.Split(strings.TrimSuffix(out.Stdout, "\n"), "\n")
	if len(lines) != 3 || !IsStorePath(lines[0]) {
		return System{}, fmt.Errorf("reading the host's system: unexpected output %q", strings.TrimSpace(out.Stdout))
	}
	s := System{Current: lines[0], Profile: lines[1]}
	if m := generationLink.FindStringSubmatch(lines[2]); m != nil {
		s.Generation, _ = strconv.Atoi(m[1])
	}
	return s, nil
}

// Copy copies a store path's closure to the host's store, as the SSH user. Progress streams to stderr, with no timeout.
func (h Host) Copy(ctx context.Context, storePath string) error {
	if err := h.checkDest(); err != nil {
		return err
	}
	// A local build is unsigned; the host's daemon honours --no-check-sigs only for a trusted user, which the module makes kest.user.
	args := append(append([]string{}, nixFeatures...), "copy", "--no-check-sigs", "--to", h.StoreURL(), storePath)
	out, err := h.Run.Run(ctx, Cmd{Name: "nix", Args: args, Env: map[string]string{"NIX_SSHOPTS": strings.Join(sshOpts, " ")}, Stream: true})
	if err != nil {
		return fmt.Errorf("nix copy: %s", runner.ErrorExcerpt(out.Stderr, err))
	}
	return nil
}

var ansiEscape = regexp.MustCompile("\x1b\\[[0-9;]*m")

// DiffClosures runs `nix store diff-closures` on the host, from the current system to storePath, which must already be there.
func (h Host) DiffClosures(ctx context.Context, storePath string) (string, error) {
	out, err := h.SSH(ctx, hostNix, "--extra-experimental-features", "nix-command", "store", "diff-closures", currentSystem, storePath)
	if err != nil {
		return "", err
	}
	return ansiEscape.ReplaceAllString(out.Stdout, ""), nil
}

// DryActivate runs the new system's `switch-to-configuration dry-activate` as root, which lists the units a switch would stop, restart, start and reload.
// It runs through systemd-run, the one root command the deploy user's sudo rule allows besides kest-activate, under a fixed unit name so two can't overlap.
// The output is stdout and stderr together, in order.
func (h Host) DryActivate(ctx context.Context, storePath string) (string, error) {
	if !IsStorePath(storePath) {
		return "", fmt.Errorf("%q is not a store path", storePath)
	}
	script := strings.Join([]string{
		"sudo", "-n", systemdRun, "--unit=kest-dry-activate", "--collect", "--pipe", "--wait", "--quiet", "--service-type=exec", "--",
		shellQuote(storePath + "/bin/switch-to-configuration"), "dry-activate", "2>&1",
	}, " ")
	out, err := h.SSH(ctx, "sh", "-c", script)
	if err != nil {
		if strings.TrimSpace(out.Stdout) != "" {
			return "", fmt.Errorf("switch-to-configuration dry-activate: %w\n%s", err, strings.TrimSpace(out.Stdout))
		}
		return "", fmt.Errorf("switch-to-configuration dry-activate: %w", err)
	}
	return out.Stdout, nil
}

// Generation is one of the system profile's generations.
type Generation struct {
	Number int
	Path   string
}

// Generations lists the system profile's generations, oldest first; a host with no profile has none.
func (h Host) Generations(ctx context.Context) ([]Generation, error) {
	script := fmt.Sprintf(`for l in %s-*-link; do [ -L "$l" ] && printf '%%s %%s\n' "${l##*/}" "$(readlink -f "$l")"; done; true`, systemProfile)
	out, err := h.SSH(ctx, "sh", "-c", script)
	if err != nil {
		return nil, err
	}
	var gens []Generation
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		if line == "" {
			continue
		}
		name, path, _ := strings.Cut(line, " ")
		m := generationLink.FindStringSubmatch(name)
		if m == nil || !IsStorePath(path) {
			return nil, fmt.Errorf("reading the system generations: unexpected line %q", line)
		}
		n, _ := strconv.Atoi(m[1])
		gens = append(gens, Generation{Number: n, Path: path})
	}
	slices.SortFunc(gens, func(a, b Generation) int { return a.Number - b.Number })
	return gens, nil
}
