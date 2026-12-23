package deploy

import (
	"context"
	"fmt"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// NixosDrift compares the system the flake evaluates to, unbuilt, with what the host runs and what its profile boots.
// Equal to the running system is clean; equal only to the profile is clean with a reboot pending; neither is drift.
func NixosDrift(cfg *config.Config, name string, d config.Deploy) (DriftReport, error) {
	if err := d.Validate(name); err != nil {
		return DriftReport{}, err
	}
	t, ok := cfg.Targets[d.Target]
	if !ok {
		return DriftReport{}, fmt.Errorf("target %q not configured (check your .kestconfig targets)", d.Target)
	}
	ctx := context.Background()
	h := nixhost.New(t.Host)
	h.Run = NixosRunner
	flake, attr, _ := strings.Cut(d.Nixos, "#")
	evaluated, err := nixhost.EvalOutPath(ctx, NixosRunner, cfg.ProjectDir(), cfg.ProjectPath(flake), attr)
	if err != nil {
		return DriftReport{}, err
	}
	sys, err := h.System(ctx)
	if err != nil {
		return DriftReport{}, fmt.Errorf("host %s: %w", d.Target, err)
	}
	switch {
	case evaluated == sys.Current:
		if sys.Profile != "" && sys.Profile != sys.Current {
			return DriftReport{Details: []string{"the system profile boots another system: " + sys.Profile}}, nil
		}
		return DriftReport{}, nil
	case evaluated == sys.Profile:
		return DriftReport{RebootPending: true, Details: []string{"the system profile boots it; the host runs " + sys.Current}}, nil
	}
	rep := DriftReport{Drift: true, Details: []string{"evaluated " + evaluated, "running   " + sys.Current}}
	if sys.Profile != "" && sys.Profile != sys.Current {
		rep.Details = append(rep.Details, "profile   "+sys.Profile)
	}
	rep.Details = append(rep.Details, recordAgreement(ctx, cfg, h, name, sys.Current))
	return rep, nil
}

// recordAgreement says whether the running system is the one this deploy's record on the host names:
// if it is, git moved on since the deploy; if not, the host was changed outside kest.
func recordAgreement(ctx context.Context, cfg *config.Config, h nixhost.Host, name, current string) string {
	read, err := h.ReadRecord(ctx)
	switch {
	case err != nil:
		return "can't read the host's record: " + firstLine(err.Error())
	case read.Hash == "":
		return "no record on the host: nothing says what kest deployed"
	}
	rec, mine, err := HostOwner(cfg, name, read.Content)
	switch {
	case err != nil:
		return "the host's record: " + err.Error()
	case !mine:
		return fmt.Sprintf("the host's record is %s/%s's, not this deploy's", rec.Project, rec.Deploy)
	case rec.StorePath == current:
		return fmt.Sprintf("the running system is the one the record names (%s at %s): git moved on", rec.Commit[:min(7, len(rec.Commit))], rec.At)
	}
	return fmt.Sprintf("the running system is not the one the record names (%s): changed outside kest", rec.StorePath)
}
