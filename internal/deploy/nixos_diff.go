package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// NixosRunner runs every Nix and SSH command a nixos deploy runs; tests swap in a fake.
var NixosRunner nixhost.Runner = nixhost.Exec{}

// importsHostModule reports whether a built system imports kest.nixosModules.host, which writes etc/kest/host.json.
var importsHostModule = func(storePath string) bool {
	_, err := os.Stat(filepath.Join(storePath, "etc", "kest", "host.json"))
	return err == nil
}

// NixosDiff is kest diff for a nixos deploy: build the system, copy it to the host, then show the closure diff and what dry-activate would do.
// A build equal to the host's current system is already there, so it stops before the copy, and is Unchanged unless the profile boots another system.
func NixosDiff(cfg *config.Config, name string, d config.Deploy, pol Policy) (*ExecResult, error) {
	if err := d.Validate(name); err != nil {
		return nil, err
	}
	t, ok := cfg.Targets[d.Target]
	if !ok {
		return nil, fmt.Errorf("target %q not configured (check your .kestconfig targets)", d.Target)
	}
	ctx := context.Background()
	h := nixhost.New(t.Host)
	h.Run = NixosRunner
	out, stdout := pol.out(), pol.stdout()
	p := func(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	if pol.PrintContext {
		p(out, "%s → %s (%s)\n", name, d.Target, t.Host)
	}

	// Before the build, so a host kest can't deploy fails while nothing has been built or copied.
	if err := checkActivator(ctx, h); err != nil {
		return nil, fmt.Errorf("host %s: %w", d.Target, err)
	}
	if warning := ownerWarning(ctx, cfg, h, name, d.Target); warning != "" {
		p(out, "warning: %s\n", warning)
	}

	flake, attr, _ := strings.Cut(d.Nixos, "#")
	path, err := nixhost.Build(ctx, NixosRunner, cfg.ProjectDir(), nixhost.Toplevel(cfg.ProjectPath(flake), attr))
	if err != nil {
		return nil, err
	}
	if !importsHostModule(path) {
		return nil, fmt.Errorf("%s doesn't import kest.nixosModules.host, so kest couldn't deploy it or revert the next one", path)
	}
	sys, err := h.System(ctx)
	if err != nil {
		return nil, err
	}
	current := "  current  " + sys.Current
	if sys.Generation > 0 && sys.Profile == sys.Current {
		current += fmt.Sprintf("  (generation %d)", sys.Generation)
	}
	p(stdout, "%s\n", current)
	if sys.Profile != "" && sys.Profile != sys.Current {
		p(stdout, "  boot     %s  (the profile: a reboot runs it)\n", sys.Profile)
	}
	p(stdout, "  new      %s\n", path)
	res := &ExecResult{StorePath: path}
	if path == sys.Current {
		// A host with no profile boots what it was started from, so only a profile naming another system is a change.
		if sys.Profile == "" || sys.Profile == path {
			p(stdout, "\n  no changes\n")
			res.Unchanged = true
		} else {
			p(stdout, "\n  running system unchanged; a deploy resets the boot profile to it\n")
		}
		return res, nil
	}

	if err := h.Copy(ctx, path); err != nil {
		return nil, err
	}
	closure, err := h.DiffClosures(ctx, path)
	if err != nil {
		return nil, err
	}
	activate, err := h.DryActivate(ctx, path)
	if err != nil {
		return nil, err
	}
	p(stdout, "\n")
	if !printIndented(stdout, closure) {
		p(stdout, "  no package changes\n")
	}
	p(stdout, "\n")
	if !printIndented(stdout, activate) {
		p(stdout, "  dry-activate printed nothing\n")
	}
	return res, nil
}

// printIndented writes each non-blank line of s indented, and reports whether there was one.
func printIndented(w io.Writer, s string) bool {
	printed := false
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimRight(line, " \t\r"); line != "" {
			_, _ = fmt.Fprintf(w, "  %s\n", line)
			printed = true
		}
	}
	return printed
}

func checkActivator(ctx context.Context, h nixhost.Host) error {
	p, err := h.ActivatorProtocol(ctx)
	switch {
	case errors.Is(err, nixhost.ErrNoActivator):
		return fmt.Errorf("the host's current system has no kest-activate; import kest.nixosModules.host and nixos-rebuild once by hand")
	case err != nil:
		return err
	case !nixhost.KnownProtocol(p):
		return fmt.Errorf("the host's kest-activate speaks protocol %d, which this kest doesn't", p)
	}
	return nil
}

// ownerWarning is why the host's record makes a deploy refuse, or "": diff changes nothing that runs, so it only warns.
func ownerWarning(ctx context.Context, cfg *config.Config, h nixhost.Host, name, target string) string {
	rec, err := h.ReadRecord(ctx)
	if err != nil {
		return "could not read the host's record: " + err.Error()
	}
	if rec.Hash == "" {
		return ""
	}
	owner, mine, err := HostOwner(cfg, name, rec.Content)
	switch {
	case err != nil:
		return "the host's record: " + err.Error()
	case !mine:
		return fmt.Sprintf("host %s is deployed by %s/%s; deploy would refuse it without --take-over", target, owner.Project, owner.Deploy)
	}
	return ""
}
