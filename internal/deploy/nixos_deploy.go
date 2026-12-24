package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/deepak-science/kestrel/internal/activator"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// NixosApply is how one nixos deploy runs beyond its config.
type NixosApply struct {
	// Diffed is the diff a --confirm showed: the switch takes its store path, and the fingerprint must still be its own. Nil builds afresh.
	Diffed *ExecResult
	// Saved is the saved diff deploy --saved switches to, as Diffed, once the host is the one it was saved on and still has its path.
	Saved *SavedDiff
	// TakeOver replaces the owner the host's record names.
	TakeOver bool
	// Boot makes the system the one the host boots next, without activating it: no health unit, revert timer or confirm.
	Boot bool
	// Rollback switches to an existing generation of the host's system profile instead of building: RollbackTo, or with 0 the previous one.
	// It builds nothing and runs no deploy scripts, and never restores data.
	Rollback   bool
	RollbackTo int
	Who        RecordWriter
}

// rollbackDataNote is said by every rollback, asked for or automatic.
const rollbackDataNote = "a rollback never restores data: if the new system changed state (a migration on start), restore it from what kest-pre-switch.target took"

// How kest follows a switch. Tests shorten them.
var (
	switchPoll = time.Second
	// switchLost is how long the host may stay unreachable before kest stops following the switch; the activator decides on its own meanwhile.
	switchLost = 5 * time.Minute
)

// NixosDeploy is kest deploy for a nixos deploy, after the guards: owner check and record mark, deploy scripts, build and copy (or the diffed path),
// the switch in the kest-switch unit, a confirm over a new connection, post-deploy scripts, and the final record.
// A saved diff is checked against the host before the mark, then switched to as a diffed path is.
// A rollback picks a generation before the mark and then only switches to it: no scripts, build or copy.
// res is ResolveHost's, for the scripts. Any outcome but switched is an error.
func NixosDeploy(cfg *config.Config, name string, d config.Deploy, res Resolution, pol Policy, opts NixosApply) error {
	if err := d.Validate(name); err != nil {
		return err
	}
	ctx := context.Background()
	h := nixhost.New(res.Host)
	h.Run = NixosRunner
	out := pol.out()
	if pol.PrintContext {
		_, _ = fmt.Fprintf(out, "%s → %s (%s)\n", name, d.Target, res.Host)
	}
	if err := checkActivator(ctx, h); err != nil {
		return fmt.Errorf("host %s: %w", d.Target, err)
	}
	// Before the record mark, so a host busy with another switch is refused while nothing has changed.
	busy, err := h.PollSwitch(ctx, 0)
	if err == nil && busy.Running {
		err = nixhost.ErrSwitchRunning
	}
	if err != nil {
		return fmt.Errorf("host %s: %w", d.Target, err)
	}
	if opts.Saved != nil {
		// Checked again after the deploy scripts, which may write into the inputs.
		fp, err := nixosFingerprint(cfg, name)
		switch {
		case err != nil:
			return fmt.Errorf("%s: can't fingerprint its inputs to check them against the saved diff: %w", name, err)
		case fp != opts.Saved.Fingerprint:
			return fmt.Errorf("%s: its inputs changed since the diff --save, so the saved system may no longer be what they build; run kest diff %s --save again", name, name)
		}
		if err := checkSaved(ctx, h, *opts.Saved); err != nil {
			return fmt.Errorf("host %s: %w", d.Target, err)
		}
		_, _ = io.WriteString(out, savedCommitNote(cfg, name, *opts.Saved))
		opts.Diffed = &ExecResult{StorePath: opts.Saved.StorePath, Fingerprint: opts.Saved.Fingerprint}
	}
	sw := nixhost.SwitchArgs{Boot: opts.Boot}
	var back nixhost.Generation
	if opts.Rollback {
		var sys nixhost.System
		if back, sys, err = rollbackGeneration(ctx, h, opts.RollbackTo); err != nil {
			return fmt.Errorf("host %s: %w", d.Target, err)
		}
		// The current system's activator runs it: the generation's own may predate the flags this kest passes.
		sw.ActivatorFrom, sw.Generation, opts.RollbackTo = sys.Current, back.Number, back.Number
		if err := activatorTakes(ctx, h, sys.Current, sw); err != nil {
			return fmt.Errorf("host %s: %w", d.Target, err)
		}
		_, _ = fmt.Fprintf(out, "%s: rolling %s back to generation %d (%s); %s\n", name, d.Target, back.Number, back.Path, rollbackDataNote)
	}
	rec, err := startHostRecord(ctx, cfg, name, d, h, pol, opts)
	if err != nil {
		return err
	}

	path, err := func() (string, error) {
		if opts.Rollback {
			return back.Path, nil
		}
		if err := RunScripts(cfg, name, d, res, pol, PhasePre, cfg.EffectiveDeployScriptsForDeploy(d)); err != nil {
			return "", err
		}
		// After the scripts, so the record names the inputs the system was built from.
		fp, fpErr := nixosFingerprint(cfg, name)
		if opts.Diffed != nil {
			switch {
			case fpErr != nil:
				return "", fmt.Errorf("%s: can't fingerprint its inputs to check them against the diff: %w", name, fpErr)
			case fp != opts.Diffed.Fingerprint && opts.Saved != nil:
				return "", fmt.Errorf("%s: a deploy script changed its inputs (it wrote into the flake or the config), so the saved system may no longer be what they build; run kest diff %s --save again", name, name)
			case fp != opts.Diffed.Fingerprint:
				return "", fmt.Errorf("%s: its inputs changed since the diff (a deploy script wrote into the flake or the config?), so the reviewed system may no longer be what they build; run the diff again", name)
			}
			rec.rec.Fingerprint = fp
			return opts.Diffed.StorePath, nil
		}
		rec.rec.Fingerprint = fp
		path, err := buildSystem(ctx, cfg, d)
		if err != nil {
			return "", err
		}
		return path, h.Copy(ctx, path)
	}()
	rec.rec.StorePath = path
	if err != nil {
		rec.finish(ctx, ResultFailed)
		return err
	}

	if opts.Boot && !opts.Rollback {
		// The built system's activator runs the switch, and one from before --boot would refuse it.
		if err := activatorTakes(ctx, h, path, sw); err != nil {
			rec.finish(ctx, ResultFailed)
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	final, err := runSwitch(ctx, h, path, sw, out)
	if err != nil {
		rec.finish(ctx, ResultFailed)
		return err
	}
	result, err := switchResult(name, d.Target, final)
	if result == ResultRolledBack {
		rec.rec.StorePath = final.Restored()
	}
	if sys, sysErr := h.System(ctx); sysErr == nil && sys.Profile == rec.rec.StorePath {
		rec.rec.Generation = sys.Generation
	}
	// A rollback's post-deploy scripts would be the ones for the system git builds now, not the generation's.
	if err == nil && !opts.Rollback {
		if err = RunScripts(cfg, name, d, res, pol, PhasePost, d.PostDeployScripts); err != nil {
			result, err = ResultFailed, fmt.Errorf("%s switched, but %w", name, err)
		}
	}
	rec.finish(ctx, result)
	switch {
	case err != nil:
	case opts.Boot:
		_, _ = fmt.Fprintf(out, "%s: %s boots %s from its next reboot, and runs %s until then\n", name, d.Target, path, final.From)
	case opts.Rollback:
		_, _ = fmt.Fprintf(out, "%s: %s rolled back to generation %d (%s); %s\n", name, d.Target, opts.RollbackTo, path, rollbackDataNote)
	default:
		_, _ = fmt.Fprintf(out, "%s: %s switched to %s\n", name, d.Target, path)
	}
	return err
}

// rollbackGeneration is the generation --rollback switches to, with the host's system: generation n, or with n 0 the newest before the
// profile's own that holds another system. It refuses a generation whose system doesn't import the host module.
func rollbackGeneration(ctx context.Context, h nixhost.Host, n int) (nixhost.Generation, nixhost.System, error) {
	sys, err := h.System(ctx)
	if err != nil {
		return nixhost.Generation{}, sys, err
	}
	gens, err := h.Generations(ctx)
	if err != nil {
		return nixhost.Generation{}, sys, err
	}
	if len(gens) == 0 {
		return nixhost.Generation{}, sys, errors.New("the host's system profile has no generations to roll back to")
	}
	var back nixhost.Generation
	switch {
	case n > 0:
		i := slices.IndexFunc(gens, func(g nixhost.Generation) bool { return g.Number == n })
		if i < 0 {
			var have []string
			for _, g := range gens {
				have = append(have, strconv.Itoa(g.Number))
			}
			return nixhost.Generation{}, sys, fmt.Errorf("the host has no generation %d (it has %s)", n, strings.Join(have, ", "))
		}
		back = gens[i]
	case sys.Generation == 0:
		return nixhost.Generation{}, sys, errors.New("can't tell which generation the system profile is on, so there is no previous one; name one with --rollback=<n>")
	default:
		for _, g := range slices.Backward(gens) {
			if g.Number < sys.Generation && g.Path != sys.Profile {
				back = g
				break
			}
		}
		if back.Number == 0 {
			return nixhost.Generation{}, sys, fmt.Errorf("no generation before %d holds another system", sys.Generation)
		}
	}
	if _, err := h.SSH(ctx, "test", "-e", back.Path+"/etc/kest/host.json"); err != nil {
		if errors.Is(err, nixhost.ErrUnreachable) {
			return nixhost.Generation{}, sys, err
		}
		return nixhost.Generation{}, sys, fmt.Errorf("generation %d (%s) doesn't import kest.nixosModules.host, so kest can't switch to it; roll it back by hand", back.Number, back.Path)
	}
	return back, sys, nil
}

// activatorTakes refuses a switch whose flags the kest-activate of system doesn't take.
func activatorTakes(ctx context.Context, h nixhost.Host, system string, sw nixhost.SwitchArgs) error {
	var want []string
	if sw.Boot {
		want = append(want, activator.FeatureBoot)
	}
	if sw.Generation > 0 {
		want = append(want, activator.FeatureGeneration)
	}
	if len(want) == 0 {
		return nil
	}
	v, err := h.ActivatorVersion(ctx, system)
	if err != nil {
		return fmt.Errorf("kest-activate in %s: %w", system, err)
	}
	flag := map[string]string{activator.FeatureBoot: "--boot", activator.FeatureGeneration: "--rollback"}
	for _, f := range want {
		if !slices.Contains(v.Features, f) {
			return fmt.Errorf("kest-activate in %s is from before %s; deploy a system built with a newer kest flake input first", system, flag[f])
		}
	}
	return nil
}

// nixosFingerprint is the fingerprint a nixos deploy's record carries.
func nixosFingerprint(cfg *config.Config, name string) (string, error) {
	f, err := NewFingerprinter(cfg)
	if err != nil {
		return "", err
	}
	return f.Of(name)
}

// buildSystem builds the deploy's toplevel and refuses a system that doesn't import the host module.
func buildSystem(ctx context.Context, cfg *config.Config, d config.Deploy) (string, error) {
	flake, attr, _ := strings.Cut(d.Nixos, "#")
	path, err := nixhost.Build(ctx, NixosRunner, cfg.ProjectDir(), nixhost.Toplevel(cfg.ProjectPath(flake), attr))
	if err != nil {
		return "", err
	}
	if !importsHostModule(path) {
		return "", fmt.Errorf("%s doesn't import kest.nixosModules.host, so kest couldn't deploy it or revert the next one", path)
	}
	return path, nil
}

// switchResult is the record result and the error for a switch's outcome.
func switchResult(name, target string, sw activator.SwitchRecord) (string, error) {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("%s: %s", name, fmt.Sprintf(format, a...))
	}
	switch sw.Outcome {
	case activator.OutcomeSwitched:
		return ResultOK, nil
	case activator.OutcomePreSwitchFailed:
		return ResultFailed, fail("kest-pre-switch.target failed on %s, so nothing was switched", target)
	case activator.OutcomeSwitchFailed:
		if sw.Activation == activator.ActivationBoot {
			return ResultFailed, fail("switch-to-configuration boot failed on %s (see the log above); it still runs %s, and its profile points at %s unless that couldn't be set, so check its bootloader before a reboot", target, sw.From, sw.To)
		}
		return ResultFailed, fail("switch-to-configuration failed on %s (see the log above); the host is on %s unless the profile couldn't be set", target, sw.To)
	case activator.OutcomeChecksFailed:
		return ResultFailed, fail("kest-healthy.service failed on %s; the new system stays live (rollbackOnFailure is off)", target)
	case activator.OutcomeRolledBack:
		return ResultRolledBack, fail("the new system failed on %s, and rollbackOnFailure switched it back to %s; %s", target, sw.Restored(), rollbackDataNote)
	case activator.OutcomeReverted:
		return ResultRolledBack, fail("no confirm reached %s in time, so it reverted to %s; %s", target, sw.Restored(), rollbackDataNote)
	case activator.OutcomeRollbackFailed:
		return ResultFailed, fail("switching %s back to %s failed, so it may be on either system; look at it from a console", target, sw.Restored())
	}
	return ResultFailed, fail("the switch ended with an outcome this kest doesn't know: %q", sw.Outcome)
}

// runSwitch starts the activator on the host, streams its log, confirms over a new connection when it awaits one, and returns its final record.
func runSwitch(ctx context.Context, h nixhost.Host, path string, args nixhost.SwitchArgs, out io.Writer) (activator.SwitchRecord, error) {
	before, err := h.PollSwitch(ctx, 0)
	if err != nil {
		return activator.SwitchRecord{}, err
	}
	if before.Running {
		return activator.SwitchRecord{}, nixhost.ErrSwitchRunning
	}
	if err := h.StartSwitch(ctx, path, args); err != nil {
		return activator.SwitchRecord{}, err
	}
	w := switchWatch{h: h, path: path, out: out}
	if before.Record != nil {
		w.prior = before.Record.Started
	}
	// confirming is that a confirm is still to be tried: at first, and again after one that didn't reach the host.
	confirming, warned := true, false
	for {
		s, err := w.poll(ctx)
		if err != nil {
			return activator.SwitchRecord{}, err
		}
		rec := s.Record
		mine := rec != nil && rec.To == path && !rec.Started.Equal(w.prior)
		switch {
		case !s.Running && mine && rec.State == activator.StateDone:
			return *rec, nil
		case !s.Running:
			if !mine {
				return activator.SwitchRecord{}, fmt.Errorf("kest-activate switch %s ended without switching (see the log above)", path)
			}
			return activator.SwitchRecord{}, fmt.Errorf("kest-activate switch ended in state %s, without an outcome; %s says no more", rec.State, nixhost.SwitchLog)
		case mine && rec.State == activator.StateAwaitingConfirm && confirming:
			_, err := h.Confirm(ctx, path)
			switch {
			case err == nil:
				confirming = false
			case errors.Is(err, nixhost.ErrUnreachable):
				if !warned {
					_, _ = fmt.Fprintf(out, "warning: confirm: %v; retrying while the switch awaits it\n", err)
					warned = true
				}
			default:
				// The host refused it (no switch awaiting, or the revert timer won): the outcome is the host's, in switch.json.
				_, _ = fmt.Fprintf(out, "warning: confirm: %v\n", err)
				confirming = false
			}
		}
	}
}

// switchWatch follows one switch's log and state.
type switchWatch struct {
	h     nixhost.Host
	path  string
	out   io.Writer
	prior time.Time
	// offset is how much of the log has been printed.
	offset int
	polled bool
}

// poll waits a poll interval (none the first time), reads the switch, and prints the log that is new. An unreachable host is retried for switchLost.
func (w *switchWatch) poll(ctx context.Context) (nixhost.SwitchStatus, error) {
	var since time.Time
	for {
		if w.polled {
			time.Sleep(switchPoll)
		}
		w.polled = true
		s, err := w.h.PollSwitch(ctx, w.offset)
		if err == nil {
			_, _ = io.WriteString(w.out, s.Log)
			w.offset += len(s.Log)
			return s, nil
		}
		if since.IsZero() {
			since = time.Now()
			_, _ = fmt.Fprintf(w.out, "warning: lost the host while it switches (%v); retrying\n", err)
		}
		if time.Since(since) >= switchLost {
			return nixhost.SwitchStatus{}, fmt.Errorf("lost the host for %s while it switched to %s; it confirms or reverts on its own, and %s will say which: %w", switchLost, w.path, "/var/lib/kest/switch.json", err)
		}
	}
}

// hostRecord carries a nixos deploy's record on the host from the mark before anything changes to the final write.
type hostRecord struct {
	h   nixhost.Host
	out io.Writer
	// on is records on: the final write happens.
	on  bool
	rec Record
	// hash is the record file's after kest's last write to it, "" for no file.
	hash string
}

// startHostRecord reads the host's record, refuses one another deploy owns (unless TakeOver), and marks it attempting, or off with records off.
func startHostRecord(ctx context.Context, cfg *config.Config, name string, d config.Deploy, h nixhost.Host, pol Policy, opts NixosApply) (*hostRecord, error) {
	r := &hostRecord{h: h, out: pol.out(), on: cfg.RecordsOn(d)}
	read, err := h.ReadRecord(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: can't read the host's record, so the deploy stops before changing anything: %w", name, err)
	}
	r.hash = read.Hash
	var prior *Record
	// replacing is a --take-over of a record that is another deploy's, or unreadable.
	replacing := false
	if read.Hash != "" {
		owner, mine, err := HostOwner(cfg, name, read.Content)
		switch {
		case err != nil && !opts.TakeOver:
			return nil, fmt.Errorf("%s: the host's record is unreadable (%v), so it can't tell who owns %s; --take-over replaces it", name, err, d.Target)
		case err == nil && !mine && !opts.TakeOver:
			return nil, fmt.Errorf("%s: host %s is deployed by %s/%s; --take-over makes it this deploy's", name, d.Target, owner.Project, owner.Deploy)
		case err != nil:
			replacing = true
		case err == nil && !mine:
			replacing = true
			r.rec.PreviousOwner = &RecordOwner{Project: owner.Project, Deploy: owner.Deploy}
		case err == nil:
			prior = &owner
		}
	}

	if !r.on {
		var off Record
		switch {
		case replacing:
			// The host is this deploy's from now on, so the off record names it: left naming the old owner, it would let that owner back in without --take-over.
			previous := r.rec.PreviousOwner
			off = newRecord(cfg, name, d, pol, nil, opts.Who, r.out)
			off.PreviousOwner = previous
		case prior != nil:
			off = *prior
		default:
			return r, nil
		}
		off.Result = ResultOff
		if err := r.write(ctx, off); err != nil {
			return nil, fmt.Errorf("%s: records are off, and the host's record can't be marked off, so the deploy stops before changing anything: %w", name, err)
		}
		return r, nil
	}

	previous := r.rec.PreviousOwner
	r.rec = newRecord(cfg, name, d, pol, nil, opts.Who, r.out)
	r.rec.Activation = "switch"
	if opts.Boot {
		r.rec.Activation = activator.ActivationBoot
	}
	if opts.Rollback {
		// The system is a generation already on the host, not what git builds now, so the record names no commit or fingerprint.
		r.rec.Commit, r.rec.Dirty, r.rec.Fingerprint = "", false, ""
		r.rec.Flags.Rollback = opts.RollbackTo
	}
	r.rec.PreviousOwner = previous
	if prior != nil && !replacing {
		// The same owner as before: its last good deploy and the owner it took over from carry on.
		r.rec.PreviousOwner = prior.PreviousOwner
		r.rec.LastOK = prior.LastOK
		if prior.Result == ResultOK {
			last := *prior
			last.LastOK = nil
			r.rec.LastOK = &last
		}
	}
	attempt := r.rec
	attempt.Result = ResultAttempting
	if err := r.write(ctx, attempt); err != nil {
		return nil, fmt.Errorf("%s: the host's record can't be marked as in progress, so the deploy stops before changing anything: %w", name, err)
	}
	return r, nil
}

func (r *hostRecord) write(ctx context.Context, rec Record) error {
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	hash, err := r.h.WriteRecord(ctx, r.hash, append(body, '\n'))
	if err != nil {
		return err
	}
	r.hash = hash
	return nil
}

// finish writes how the deploy ended. A failed write is a warning: the deploy is done, and a record left attempting reads as unknown.
func (r *hostRecord) finish(ctx context.Context, result string) {
	if !r.on {
		return
	}
	rec := r.rec
	rec.Result = result
	rec.At = recordNow().UTC().Format(time.RFC3339)
	if result == ResultOK {
		rec.LastOK = nil
	}
	if err := r.write(ctx, rec); err != nil {
		if errors.Is(err, nixhost.ErrRecordChanged) {
			_, _ = fmt.Fprintf(r.out, "warning: %s: the host's record changed while this deploy ran, so another deploy overtook it; its %s result isn't written\n", rec.Deploy, result)
			return
		}
		_, _ = fmt.Fprintf(r.out, "warning: %s: the host's record wasn't written, so it reads as unknown: %v\n", rec.Deploy, err)
	}
}
