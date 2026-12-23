package nixhost

import (
	"context"
	"encoding/json"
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

// configAttr is the installable for an attribute of a nixosConfiguration: <flake dir>#nixosConfigurations."<name>".config.<attr>.
func configAttr(flakeDir, name, attr string) string {
	return fmt.Sprintf("%s#nixosConfigurations.%q.config.%s", flakeDir, name, attr)
}

// EvalOutPath evaluates a nixosConfiguration's system out path on this machine, without building it.
// Evaluation still fetches the flake's inputs, but never writes a flake.lock into the work tree.
func EvalOutPath(ctx context.Context, r Runner, dir, flakeDir, name string) (string, error) {
	args := append(append([]string{}, nixFeatures...), "eval", "--no-write-lock-file", "--raw", configAttr(flakeDir, name, "system.build.toplevel.outPath"))
	out, err := r.Run(ctx, Cmd{Name: "nix", Args: args, Dir: dir})
	if err != nil {
		return "", fmt.Errorf("nix eval: %s", runner.ErrorExcerpt(out.Stderr, err))
	}
	p := strings.TrimSpace(out.Stdout)
	if !IsStorePath(p) {
		return "", fmt.Errorf("nix eval printed no store path: %q", p)
	}
	return p, nil
}

// Release is a NixOS system's version: config.system.nixos's release (26.11) and version (26.11.20261201.abc1234),
// and the nixpkgs revision it was built from, empty when that isn't known.
type Release struct {
	Release  string `json:"release"`
	Version  string `json:"version"`
	Revision string `json:"revision,omitempty"`
}

// EvalRelease evaluates a nixosConfiguration's release on this machine, without building it.
func EvalRelease(ctx context.Context, r Runner, dir, flakeDir, name string) (Release, error) {
	args := append(append([]string{}, nixFeatures...), "eval", "--no-write-lock-file", "--json", configAttr(flakeDir, name, "system.nixos"),
		"--apply", "n: { inherit (n) release version; revision = n.revision or null; }")
	out, err := r.Run(ctx, Cmd{Name: "nix", Args: args, Dir: dir})
	if err != nil {
		return Release{}, fmt.Errorf("nix eval: %s", runner.ErrorExcerpt(out.Stderr, err))
	}
	var rel Release
	if err := json.Unmarshal([]byte(out.Stdout), &rel); err != nil || rel.Release == "" {
		return Release{}, fmt.Errorf("nix eval: unreadable release %q", strings.TrimSpace(out.Stdout))
	}
	return rel, nil
}

// Release reads the current system's release from its os-release, and the nixpkgs revision from its nixos-version, which a system with
// system.disableInstallerTools lacks.
func (h Host) Release(ctx context.Context) (Release, error) {
	// One line per key, whatever order os-release lists them in.
	script := fmt.Sprintf(`f=%[1]s/etc/os-release; printf '%%s\n' "$(sed -n 's/^VERSION_ID=//p' $f)" "$(sed -n 's/^BUILD_ID=//p' $f)"; %[1]s/sw/bin/nixos-version --json 2>/dev/null || echo`, currentSystem)
	out, err := h.SSH(ctx, "sh", "-c", script)
	if err != nil {
		return Release{}, err
	}
	lines := strings.Split(strings.TrimSuffix(out.Stdout, "\n"), "\n")
	if len(lines) != 3 || lines[0] == "" {
		return Release{}, fmt.Errorf("reading the host's release: unexpected output %q", strings.TrimSpace(out.Stdout))
	}
	unquote := func(s string) string { return strings.Trim(s, `"'`) }
	rel := Release{Release: unquote(lines[0]), Version: unquote(lines[1])}
	if strings.TrimSpace(lines[2]) != "" {
		var v struct {
			NixpkgsRevision string `json:"nixpkgsRevision"`
		}
		if err := json.Unmarshal([]byte(lines[2]), &v); err != nil {
			return Release{}, fmt.Errorf("nixos-version --json: unreadable output %q", lines[2])
		}
		rel.Revision = v.NixpkgsRevision
	}
	return rel, nil
}
