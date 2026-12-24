package deploy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deepak-science/kestrel/internal/activator"
	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// fakeHost is a host as a nixos deploy sees it over SSH: its record file, and one switch that goes through the activator's states.
type fakeHost struct {
	record []byte
	hash   string
	// outcome is how the switch ends; awaits is that it waits for a confirm first.
	outcome string
	awaits  bool
	// refuse is an activator that exits without writing switch.json.
	refuse bool
	// busy is a kest-switch unit already running before the deploy.
	busy bool
	// dropPolls is how many polls after the start fail as unreachable.
	dropPolls int
	// confirmFails is how many confirms don't get through; confirmRejected is a host that refuses every confirm.
	confirmFails    int
	confirmRejected bool
	// timerAfter is how many awaiting-confirm polls pass before the revert timer wins; 0 is never.
	timerAfter int
	// overtake is another deploy writing the record while this one runs.
	overtake   bool
	buildFails bool
	// oldActivator is an activator that lists no features; noModule is a rollback target without the host module.
	oldActivator bool
	noModule     bool
	// pathGone is a host whose store no longer has builtSys.
	pathGone bool
	// to is the path the switch goes to: builtSys unless a rollback sets it. startLine is the command that started it.
	to        string
	startLine string
	// systems are what successive reads of the host's system print, the last one repeated; empty is liveSys running, builtSys at generation 42.
	systems     []string
	recordFails bool

	steps     []string
	writes    []Record
	stdins    []string
	phase     int
	started   time.Time
	confirm   int
	confirmed bool
	awaited   int
}

func (f *fakeHost) reply(step, out string) (nixhost.Output, error) {
	f.steps = append(f.steps, step)
	return nixhost.Output{Stdout: out}, nil
}

func (f *fakeHost) fail(step string, code int, stderr string) (nixhost.Output, error) {
	f.steps = append(f.steps, step)
	return nixhost.Output{Stderr: stderr, ExitCode: code}, fmt.Errorf("exit status %d", code)
}

func (f *fakeHost) switchRecord(state, outcome string) string {
	to := f.to
	if to == "" {
		to = builtSys
	}
	rec := activator.SwitchRecord{From: liveSys, To: to, State: state, Outcome: outcome, Started: f.started}
	if strings.Contains(f.startLine, " --boot ") {
		rec.Activation = activator.ActivationBoot
	}
	b, _ := json.Marshal(rec)
	return string(b)
}

const priorSwitch = `{"from":"/nix/store/x","to":"` + builtSys + `","state":"done","outcome":"switched","started":"2026-12-01T00:00:00Z"}`

func (f *fakeHost) Run(_ context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	switch {
	case strings.Contains(line, "kest-activate version"):
		if f.oldActivator {
			return f.reply("version", `{"protocol":1}`)
		}
		return f.reply("version", `{"protocol":1,"features":["switch-boot","switch-generation"]}`)
	case strings.Contains(line, "record --read"):
		if f.recordFails {
			return f.fail("read", 1, "sudo: a password is required")
		}
		b, _ := json.Marshal(activator.RecordRead{Content: f.record, Hash: f.hash})
		return f.reply("read", string(b))
	case strings.HasSuffix(line, "kest-activate record"):
		var req activator.RecordRequest
		if err := json.Unmarshal([]byte(c.Stdin), &req); err != nil {
			return f.fail("write", 2, err.Error())
		}
		f.stdins = append(f.stdins, c.Stdin)
		if f.overtake && len(f.writes) == 1 {
			f.hash = "sha256:" + strings.Repeat("f", 64)
		}
		if req.Expected != f.hash {
			return f.fail("write", activator.ExitLostRace, "record.json changed since it was read")
		}
		var rec Record
		if err := json.Unmarshal(req.Content, &rec); err != nil {
			return f.fail("write", 2, err.Error())
		}
		f.record, f.hash = req.Content, activator.HashRecord(req.Content)
		f.writes = append(f.writes, rec)
		return f.reply("write:"+rec.Result, fmt.Sprintf(`{"swapped":true,"hash":%q}`, f.hash))
	case c.Name == "nix" && strings.Contains(line, " build "):
		if f.buildFails {
			return f.fail("build", 1, "error: attribute 'myapp-vm' missing")
		}
		return f.reply("build", builtSys+"\n")
	case c.Name == "nix" && strings.Contains(line, " copy "):
		return f.reply("copy", "")
	case strings.Contains(line, "systemd-run") && strings.Contains(line, "kest-switch"):
		f.phase, f.started, f.startLine = 1, time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), line
		return f.reply("start", "")
	case strings.Contains(line, "systemctl show"):
		return f.poll()
	case strings.Contains(line, "kest-activate confirm"):
		f.confirm++
		if f.confirm <= f.confirmFails {
			return f.fail("confirm", 255, "ssh: connect to host myapp-vm port 22: Connection timed out")
		}
		if f.confirmRejected {
			return f.fail("confirm", 1, "kest-activate: no switch is awaiting a confirm for "+builtSys)
		}
		f.phase, f.confirmed = 3, true
		return f.reply("confirm", f.switchRecord(activator.StateDone, f.outcome))
	case strings.Contains(line, "-*-link"):
		return f.reply("generations", "system-40-link "+oldSys+"\nsystem-41-link "+liveSys+"\nsystem-42-link "+builtSys+"\n")
	case strings.Contains(line, "cat /etc/machine-id"):
		return f.reply("machine-id", testMachineID+"\n")
	case strings.HasSuffix(line, "test -e "+builtSys):
		if f.pathGone {
			return f.fail("has-path", 1, "")
		}
		return f.reply("has-path", "")
	case strings.Contains(line, "test -e"):
		if f.noModule {
			return f.fail("module", 1, "")
		}
		return f.reply("module", "")
	case strings.Contains(line, "readlink"):
		if len(f.systems) == 0 {
			return f.reply("system", liveSys+"\n"+builtSys+"\nsystem-42-link\n")
		}
		out := f.systems[0]
		if len(f.systems) > 1 {
			f.systems = f.systems[1:]
		}
		return f.reply("system", out)
	}
	return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s", line)
}

func (f *fakeHost) poll() (nixhost.Output, error) {
	if f.phase > 0 && f.dropPolls > 0 {
		f.dropPolls--
		return f.fail("poll", 255, "ssh: connect to host myapp-vm port 22: No route to host")
	}
	step := func(running bool, rec, log string) (nixhost.Output, error) {
		state := "inactive"
		if running {
			state = "active"
		}
		return f.reply("poll", state+"\n"+rec+"\n"+log)
	}
	switch f.phase {
	case 0:
		return step(f.busy, priorSwitch, "old log\n")
	case 1:
		if f.refuse {
			return step(false, priorSwitch, "kest-activate: system does not import kest.nixosModules.host\n")
		}
		f.phase = 2
		return step(true, f.switchRecord(activator.StateSwitching, ""), "kest-activate: switch-to-configuration switch\n")
	case 2:
		if f.awaits && !f.confirmed && (f.timerAfter == 0 || f.awaited < f.timerAfter) {
			f.awaited++
			return step(true, f.switchRecord(activator.StateAwaitingConfirm, ""), "kest-activate: awaiting-confirm\n")
		}
		f.phase = 4
		return step(false, f.switchRecord(activator.StateDone, f.outcome), "kest-activate: outcome "+f.outcome+"\n")
	case 3:
		f.phase = 4
		return step(true, f.switchRecord(activator.StateDone, f.outcome), "kest-activate: confirmed\n")
	}
	return step(false, f.switchRecord(activator.StateDone, f.outcome), "")
}

// hostProject is a project on disk with one nixos deploy, so the fingerprint and scripts are real.
func hostProject(t *testing.T, deployYAML string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	conf := "project: shop\ntargets:\n  app-vm:\n    host: myapp-vm\ndeploys:\n  myapp:\n    nixos: nixos#myapp-vm\n    target: app-vm\n" + deployYAML
	path := filepath.Join(dir, ".kestconfig")
	if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "nixos"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nixos", "flake.nix"), []byte("{ outputs = _: { }; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sources.Project = path
	return cfg
}

func writeScript(t *testing.T, cfg *config.Config, name, body string) {
	t.Helper()
	p := filepath.Join(cfg.ProjectDir(), name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func runNixosDeploy(t *testing.T, f *fakeHost, cfg *config.Config, opts NixosApply) (string, error) {
	t.Helper()
	useFakeNix(t, nil, true)
	NixosRunner = f
	poll, lost := switchPoll, switchLost
	switchPoll, switchLost = 0, time.Hour
	t.Cleanup(func() { switchPoll, switchLost = poll, lost })
	if f.outcome == "" {
		f.outcome = activator.OutcomeSwitched
	}
	res, err := ResolveHost(cfg, "app-vm")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	opts.Who = RecordWriter{By: "kest", Version: "test"}
	err = NixosDeploy(cfg, "myapp", cfg.Deploys["myapp"], res, Policy{PrintContext: true, Out: &out}, opts)
	return out.String(), err
}

func results(writes []Record) string {
	var r []string
	for _, w := range writes {
		r = append(r, w.Result)
	}
	return strings.Join(r, ",")
}

func TestNixosDeploy_Switched(t *testing.T) {
	f := &fakeHost{awaits: true}
	cfg := hostProject(t, "")
	out, err := runNixosDeploy(t, f, cfg, NixosApply{})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "version,poll,read,write:attempting,build,copy,poll,start,poll,poll,confirm,poll,poll,system,write:ok"
	if got := strings.Join(f.steps, ","); got != want {
		t.Errorf("steps\n got %s\nwant %s", got, want)
	}
	for _, s := range []string{"myapp → app-vm (myapp-vm)\n", "kest-activate: switch-to-configuration switch\nkest-activate: awaiting-confirm\nkest-activate: confirmed\n", "myapp: app-vm switched to " + builtSys + "\n"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "old log") {
		t.Errorf("printed the previous switch's log:\n%s", out)
	}
	final := f.writes[len(f.writes)-1]
	if final.Project != "shop" || final.Deploy != "myapp" || final.Target != "app-vm" || final.StorePath != builtSys ||
		final.Generation != 42 || final.Activation != "switch" || final.By != "kest" || final.LastOK != nil || !strings.HasPrefix(final.Fingerprint, "v1-") {
		t.Errorf("final record %+v", final)
	}
}

// A record this deploy wrote before: its last good deploy is kept while the new one is attempted, and dropped once it is ok.
func TestNixosDeploy_KeepsLastOK(t *testing.T) {
	prior := []byte(`{"schema":1,"project":"shop","deploy":"myapp","result":"ok","store_path":"` + liveSys + `","previous_owner":{"project":"old","deploy":"app"}}`)
	f := &fakeHost{record: prior, hash: activator.HashRecord(prior), outcome: activator.OutcomeChecksFailed, awaits: true}
	_, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if err == nil || !strings.Contains(err.Error(), "kest-healthy.service failed on app-vm; the new system stays live") {
		t.Fatalf("err = %v", err)
	}
	if got := results(f.writes); got != "attempting,failed" {
		t.Fatalf("writes %s", got)
	}
	for _, w := range f.writes {
		if w.LastOK == nil || w.LastOK.StorePath != liveSys || w.LastOK.Result != ResultOK || w.PreviousOwner == nil || w.PreviousOwner.Project != "old" {
			t.Errorf("record %+v", w)
		}
	}
	if f.writes[1].StorePath != builtSys {
		t.Errorf("a failed check leaves the new system live: %s", f.writes[1].StorePath)
	}
}

func TestNixosDeploy_Outcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		f      *fakeHost
		result string
		path   string
		want   string
	}{
		"pre-switch failed": {&fakeHost{outcome: activator.OutcomePreSwitchFailed}, ResultFailed, builtSys, "kest-pre-switch.target failed on app-vm, so nothing was switched"},
		"switch failed":     {&fakeHost{outcome: activator.OutcomeSwitchFailed, awaits: true}, ResultFailed, builtSys, "switch-to-configuration failed on app-vm"},
		"rolled back":       {&fakeHost{outcome: activator.OutcomeRolledBack}, ResultRolledBack, liveSys, "rollbackOnFailure switched it back to " + liveSys + "; a rollback never restores data"},
		"reverted":          {&fakeHost{outcome: activator.OutcomeReverted, awaits: true, confirmFails: 99, timerAfter: 3}, ResultRolledBack, liveSys, "no confirm reached app-vm in time, so it reverted to " + liveSys},
		"rollback failed":   {&fakeHost{outcome: activator.OutcomeRollbackFailed}, ResultFailed, builtSys, "may be on either system"},
		"unknown outcome":   {&fakeHost{outcome: "exploded"}, ResultFailed, builtSys, `an outcome this kest doesn't know: "exploded"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runNixosDeploy(t, tc.f, hostProject(t, ""), NixosApply{})
			if err == nil || !strings.HasPrefix(err.Error(), "myapp: ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
			final := tc.f.writes[len(tc.f.writes)-1]
			if final.Result != tc.result || final.StorePath != tc.path {
				t.Errorf("final record %s %s, want %s %s", final.Result, final.StorePath, tc.result, tc.path)
			}
		})
	}
}

// A confirm that doesn't get through is retried while the switch awaits it; once the timer wins, the outcome is the host's.
func TestNixosDeploy_ConfirmFails(t *testing.T) {
	f := &fakeHost{outcome: activator.OutcomeReverted, awaits: true, confirmFails: 99, timerAfter: 3}
	out, _ := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if strings.Count(out, "warning: confirm: ssh could not reach the host") != 1 || f.confirm != 3 {
		t.Errorf("confirms %d, output:\n%s", f.confirm, out)
	}
}

func TestNixosDeploy_ConfirmRetried(t *testing.T) {
	f := &fakeHost{outcome: activator.OutcomeSwitched, awaits: true, confirmFails: 1}
	out, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if err != nil {
		t.Fatalf("err = %v, output:\n%s", err, out)
	}
	if f.confirm != 2 || !strings.Contains(out, "retrying while the switch awaits it") {
		t.Errorf("confirms %d, output:\n%s", f.confirm, out)
	}
	if final := f.writes[len(f.writes)-1]; final.Result != ResultOK || final.StorePath != builtSys {
		t.Errorf("final record %s %s", final.Result, final.StorePath)
	}
}

// A confirm the host refuses is not retried.
func TestNixosDeploy_ConfirmRejected(t *testing.T) {
	f := &fakeHost{outcome: activator.OutcomeReverted, awaits: true, confirmRejected: true, timerAfter: 3}
	out, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if err == nil || !strings.Contains(err.Error(), "no confirm reached app-vm in time") {
		t.Errorf("err = %v", err)
	}
	if f.confirm != 1 || !strings.Contains(out, "warning: confirm: ") {
		t.Errorf("confirms %d, output:\n%s", f.confirm, out)
	}
}

// The confirm goes over a connection of its own: no ssh_config multiplexing onto one already open.
func TestNixosDeploy_ConfirmOnFreshConnection(t *testing.T) {
	var confirm nixhost.Cmd
	rec := &recordingRunner{Runner: &fakeHost{awaits: true}, saw: func(c nixhost.Cmd) {
		if strings.Contains(strings.Join(c.Args, " "), "confirm") {
			confirm = c
		}
	}}
	f := rec.Runner.(*fakeHost)
	f.outcome = activator.OutcomeSwitched
	useFakeNix(t, nil, true)
	NixosRunner = rec
	poll := switchPoll
	switchPoll = 0
	t.Cleanup(func() { switchPoll = poll })
	cfg := hostProject(t, "")
	res, _ := ResolveHost(cfg, "app-vm")
	if err := NixosDeploy(cfg, "myapp", cfg.Deploys["myapp"], res, Policy{Out: &bytes.Buffer{}}, NixosApply{}); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(confirm.Args, " ")
	if !strings.Contains(args, "-o ControlMaster=no -o ControlPath=none -- myapp-vm sudo -n /run/current-system/sw/bin/kest-activate confirm "+builtSys) {
		t.Errorf("confirm ran ssh %s", args)
	}
}

type recordingRunner struct {
	nixhost.Runner
	saw func(nixhost.Cmd)
}

func (r *recordingRunner) Run(ctx context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	r.saw(c)
	return r.Runner.Run(ctx, c)
}

// SSH dropping while the host switches: kest keeps polling until the host is back.
func TestNixosDeploy_ReattachesAfterDrop(t *testing.T) {
	f := &fakeHost{awaits: true, dropPolls: 3}
	out, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Count(out, "warning: lost the host") != 1 {
		t.Errorf("output:\n%s", out)
	}
}

func TestNixosDeploy_LostHost(t *testing.T) {
	f := &fakeHost{awaits: true, dropPolls: 1000}
	useFakeNix(t, nil, true)
	NixosRunner = f
	poll, lost := switchPoll, switchLost
	switchPoll, switchLost = 0, 0
	t.Cleanup(func() { switchPoll, switchLost = poll, lost })
	f.outcome = activator.OutcomeSwitched
	cfg := hostProject(t, "")
	res, _ := ResolveHost(cfg, "app-vm")
	err := NixosDeploy(cfg, "myapp", cfg.Deploys["myapp"], res, Policy{Out: &bytes.Buffer{}}, NixosApply{})
	if err == nil || !strings.Contains(err.Error(), "it confirms or reverts on its own") {
		t.Errorf("err = %v", err)
	}
	if got := results(f.writes); got != "attempting,failed" {
		t.Errorf("writes %s", got)
	}
}

// An activator that ends without writing switch.json: the previous switch's record is not read as this one's.
func TestNixosDeploy_ActivatorRefused(t *testing.T) {
	f := &fakeHost{refuse: true}
	out, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if err == nil || !strings.Contains(err.Error(), "ended without switching") {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out, "does not import kest.nixosModules.host") {
		t.Errorf("the activator's log isn't shown:\n%s", out)
	}
}

// Refusals before anything changes the host write no record, or only the mark, and never start a switch.
func TestNixosDeploy_RefusedBeforeSwitch(t *testing.T) {
	other := []byte(`{"schema":1,"project":"other","deploy":"theirs","result":"ok"}`)
	for name, tc := range map[string]struct {
		f      *fakeHost
		want   string
		writes string
	}{
		"busy":          {&fakeHost{busy: true}, "a switch is already running on the host (kest-switch.service)", ""},
		"other owner":   {&fakeHost{record: other, hash: activator.HashRecord(other)}, "host app-vm is deployed by other/theirs; --take-over makes it this deploy's", ""},
		"unreadable":    {&fakeHost{record: []byte("{"), hash: activator.HashRecord([]byte("{"))}, "the host's record is unreadable", ""},
		"can't read":    {&fakeHost{recordFails: true}, "can't read the host's record, so the deploy stops before changing anything", ""},
		"build failure": {&fakeHost{buildFails: true}, "nix build: error: attribute 'myapp-vm' missing", "attempting,failed"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runNixosDeploy(t, tc.f, hostProject(t, ""), NixosApply{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
			if got := results(tc.f.writes); got != tc.writes {
				t.Errorf("writes %q, want %q", got, tc.writes)
			}
			if strings.Contains(strings.Join(tc.f.steps, ","), "start") {
				t.Error("started a switch")
			}
		})
	}
}

func TestNixosDeploy_TakeOver(t *testing.T) {
	other := []byte(`{"schema":1,"project":"other","deploy":"theirs","result":"ok","store_path":"` + liveSys + `"}`)
	f := &fakeHost{record: other, hash: activator.HashRecord(other)}
	if _, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{TakeOver: true}); err != nil {
		t.Fatal(err)
	}
	for _, w := range f.writes {
		if w.Deploy != "myapp" || w.Project != "shop" || w.LastOK != nil || w.PreviousOwner == nil || *w.PreviousOwner != (RecordOwner{Project: "other", Deploy: "theirs"}) {
			t.Errorf("record %+v", w)
		}
	}
	// An unreadable record is replaced too.
	f = &fakeHost{record: []byte("{"), hash: activator.HashRecord([]byte("{"))}
	if _, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{TakeOver: true}); err != nil || results(f.writes) != "attempting,ok" {
		t.Errorf("unreadable record: %v, writes %s", err, results(f.writes))
	}
}

// With records off, a record on the host is marked off before anything changes, and nothing else is written.
func TestNixosDeploy_RecordsOff(t *testing.T) {
	prior := []byte(`{"schema":1,"project":"shop","deploy":"myapp","result":"ok"}`)
	f := &fakeHost{record: prior, hash: activator.HashRecord(prior)}
	if _, err := runNixosDeploy(t, f, hostProject(t, "    records: false\n"), NixosApply{}); err != nil {
		t.Fatal(err)
	}
	if got := results(f.writes); got != "off" {
		t.Errorf("writes %s", got)
	}
	f = &fakeHost{}
	if _, err := runNixosDeploy(t, f, hostProject(t, "    records: false\n"), NixosApply{}); err != nil || len(f.writes) != 0 {
		t.Errorf("no record: %v, writes %s", err, results(f.writes))
	}
}

// Another deploy writing the record meanwhile wins: this one's final write is refused and it warns.
func TestNixosDeploy_Overtaken(t *testing.T) {
	f := &fakeHost{overtake: true}
	out, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{})
	if err != nil {
		t.Fatal(err)
	}
	if got := results(f.writes); got != "attempting" || !strings.Contains(out, "another deploy overtook it; its ok result isn't written") {
		t.Errorf("writes %s, output:\n%s", got, out)
	}
}

func TestNixosDeploy_Scripts(t *testing.T) {
	cfg := hostProject(t, "    deploy_scripts: [scripts/pre.sh]\n    post_deploy_scripts: [scripts/post.sh]\n")
	env := filepath.Join(cfg.ProjectDir(), "env.txt")
	writeScript(t, cfg, "scripts/pre.sh", `echo "$KEST_SCRIPT_PHASE $KEST_DEPLOY $KEST_TARGET $KEST_HOST ${KUBE_CTX-unset}" >> `+env+"\n")
	writeScript(t, cfg, "scripts/post.sh", `echo "$KEST_SCRIPT_PHASE $KEST_HOST" >> `+env+"\n")
	f := &fakeHost{awaits: true}
	if _, err := runNixosDeploy(t, f, cfg, NixosApply{}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(env)
	if string(got) != "pre myapp app-vm myapp-vm unset\npost myapp-vm\n" {
		t.Errorf("scripts saw %q", got)
	}

	// A failing post-deploy script fails the deploy after the switch.
	writeScript(t, cfg, "scripts/post.sh", "exit 3\n")
	f = &fakeHost{awaits: true}
	_, err := runNixosDeploy(t, f, cfg, NixosApply{})
	if err == nil || !strings.HasPrefix(err.Error(), "myapp switched, but post-deploy script scripts/post.sh failed") || results(f.writes) != "attempting,failed" {
		t.Errorf("err %v, writes %s", err, results(f.writes))
	}

	// A failing deploy script stops it before the build.
	writeScript(t, cfg, "scripts/pre.sh", "exit 1\n")
	f = &fakeHost{}
	if _, err := runNixosDeploy(t, f, cfg, NixosApply{}); err == nil || strings.Contains(strings.Join(f.steps, ","), "build") || results(f.writes) != "attempting,failed" {
		t.Errorf("err %v, steps %v", err, f.steps)
	}
}

// --confirm switches to the path the diff built, without building again, while the inputs are what the diff fingerprinted.
func TestNixosDeploy_Confirmed(t *testing.T) {
	cfg := hostProject(t, "    deploy_scripts: [scripts/pre.sh]\n    post_deploy_scripts: [scripts/post.sh]\n")
	writeScript(t, cfg, "scripts/pre.sh", "true\n")
	writeScript(t, cfg, "scripts/post.sh", "true\n")
	fp, err := nixosFingerprint(cfg, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHost{awaits: true}
	if _, err := runNixosDeploy(t, f, cfg, NixosApply{Diffed: &ExecResult{StorePath: builtSys, Fingerprint: fp}}); err != nil {
		t.Fatal(err)
	}
	if steps := strings.Join(f.steps, ","); strings.Contains(steps, "build") || strings.Contains(steps, "copy") {
		t.Errorf("built or copied again: %s", steps)
	}
	if final := f.writes[len(f.writes)-1]; final.Fingerprint != fp || final.StorePath != builtSys || final.Result != ResultOK {
		t.Errorf("final record %+v", final)
	}

	// A deploy script that writes into the inputs makes the diff stale.
	writeScript(t, cfg, "scripts/pre.sh", "echo '# changed' >> scripts/post.sh\n")
	f = &fakeHost{}
	_, err = runNixosDeploy(t, f, cfg, NixosApply{Diffed: &ExecResult{StorePath: builtSys, Fingerprint: fp}})
	if err == nil || !strings.Contains(err.Error(), "its inputs changed since the diff") {
		t.Errorf("err = %v", err)
	}
	if steps := strings.Join(f.steps, ","); strings.Contains(steps, "start") || results(f.writes) != "attempting,failed" {
		t.Errorf("steps %s, writes %s", steps, results(f.writes))
	}

	// So does one that writes into the flake.
	writeScript(t, cfg, "scripts/post.sh", "true\n")
	writeScript(t, cfg, "scripts/pre.sh", "echo '# changed' >> nixos/flake.nix\n")
	if fp, err = nixosFingerprint(cfg, "myapp"); err != nil {
		t.Fatal(err)
	}
	_, err = runNixosDeploy(t, &fakeHost{}, cfg, NixosApply{Diffed: &ExecResult{StorePath: builtSys, Fingerprint: fp}})
	if err == nil || !strings.Contains(err.Error(), "its inputs changed since the diff") {
		t.Errorf("flake written: err = %v", err)
	}
}

// The record goes to the activator as the request `record` reads: the expected hash and the content in base64.
func TestNixosDeploy_RecordRequest(t *testing.T) {
	f := &fakeHost{}
	if _, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{}); err != nil {
		t.Fatal(err)
	}
	var first struct {
		Expected string `json:"expected"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal([]byte(f.stdins[0]), &first); err != nil || first.Expected != "" {
		t.Fatalf("first request %s: %v", f.stdins[0], err)
	}
	if b, err := base64.StdEncoding.DecodeString(first.Content); err != nil || !strings.Contains(string(b), `"result":"attempting"`) {
		t.Errorf("content %q: %v", b, err)
	}
}

// A takeover with records off still makes the host this deploy's: the off record names it, so the old owner is refused next time.
func TestNixosDeploy_RecordsOffTakeOver(t *testing.T) {
	other := []byte(`{"schema":1,"project":"other","deploy":"theirs","result":"ok"}`)
	for name, tc := range map[string]struct {
		record   []byte
		previous *RecordOwner
	}{
		"other owner": {other, &RecordOwner{Project: "other", Deploy: "theirs"}},
		"unreadable":  {[]byte("{"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeHost{record: tc.record, hash: activator.HashRecord(tc.record)}
			cfg := hostProject(t, "    records: false\n")
			if _, err := runNixosDeploy(t, f, cfg, NixosApply{TakeOver: true}); err != nil {
				t.Fatal(err)
			}
			if got := results(f.writes); got != "off" {
				t.Fatalf("writes %s", got)
			}
			w := f.writes[0]
			if w.Project != "shop" || w.Deploy != "myapp" || w.Target != "app-vm" {
				t.Errorf("off record names %s/%s", w.Project, w.Deploy)
			}
			if (w.PreviousOwner == nil) != (tc.previous == nil) || (w.PreviousOwner != nil && *w.PreviousOwner != *tc.previous) {
				t.Errorf("previous_owner %+v, want %+v", w.PreviousOwner, tc.previous)
			}
			if _, mine, err := HostOwner(cfg, "myapp", f.record); err != nil || !mine {
				t.Errorf("the host isn't this deploy's after the takeover: %v", err)
			}
			other := *cfg
			other.Project = "other"
			if _, mine, _ := HostOwner(&other, "theirs", f.record); mine {
				t.Error("the old owner still passes the owner check")
			}
		})
	}
}

// rollbackHost is a host running liveSys at generation 41, with oldSys at 40 and builtSys, abandoned, at 42.
func rollbackHost() *fakeHost {
	return &fakeHost{awaits: true, to: oldSys, systems: []string{
		liveSys + "\n" + liveSys + "\nsystem-41-link\n",
		oldSys + "\n" + oldSys + "\nsystem-40-link\n",
	}}
}

func TestNixosDeploy_Rollback(t *testing.T) {
	f := rollbackHost()
	cfg := hostProject(t, "    deploy_scripts: [scripts/pre.sh]\n    post_deploy_scripts: [scripts/post.sh]\n")
	writeScript(t, cfg, "scripts/pre.sh", "#!/bin/sh\nexit 1\n")
	writeScript(t, cfg, "scripts/post.sh", "#!/bin/sh\nexit 1\n")
	out, err := runNixosDeploy(t, f, cfg, NixosApply{Rollback: true})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "version,poll,system,generations,module,version,read,write:attempting,poll,start,poll,poll,confirm,poll,poll,system,write:ok"
	if got := strings.Join(f.steps, ","); got != want {
		t.Errorf("steps\n got %s\nwant %s", got, want)
	}
	if want := "-- " + liveSys + "/sw/bin/kest-activate switch --generation 40 " + oldSys; !strings.HasSuffix(f.startLine, want) {
		t.Errorf("started %q, want it to end %q", f.startLine, want)
	}
	for _, s := range []string{
		"myapp: rolling app-vm back to generation 40 (" + oldSys + "); a rollback never restores data",
		"myapp: app-vm rolled back to generation 40 (" + oldSys + "); a rollback never restores data",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	final := f.writes[len(f.writes)-1]
	if final.StorePath != oldSys || final.Generation != 40 || final.Flags.Rollback != 40 || final.Fingerprint != "" || final.Commit != "" || final.Activation != "switch" {
		t.Errorf("final record %+v", final)
	}
}

func TestNixosDeploy_RollbackTo(t *testing.T) {
	f := rollbackHost()
	f.to = builtSys
	if _, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{Rollback: true, RollbackTo: 42}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(f.startLine, "switch --generation 42 "+builtSys) {
		t.Errorf("started %q", f.startLine)
	}
}

// A rollback that can't go ahead stops before the record is marked.
func TestNixosDeploy_RollbackRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		f    func() *fakeHost
		to   int
		want string
	}{
		"no such generation": {rollbackHost, 7, "the host has no generation 7 (it has 40, 41, 42)"},
		"no profile": {func() *fakeHost {
			f := rollbackHost()
			f.systems = []string{liveSys + "\n\n\n"}
			return f
		}, 0, "can't tell which generation the system profile is on"},
		"nothing before": {func() *fakeHost {
			f := rollbackHost()
			f.systems = []string{oldSys + "\n" + oldSys + "\nsystem-40-link\n"}
			return f
		}, 0, "no generation before 40 holds another system"},
		"no module": {func() *fakeHost {
			f := rollbackHost()
			f.noModule = true
			return f
		}, 0, "generation 40 (" + oldSys + ") doesn't import kest.nixosModules.host"},
		"old activator": {func() *fakeHost {
			f := rollbackHost()
			f.oldActivator = true
			return f
		}, 0, "kest-activate in " + liveSys + " is from before --rollback"},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.f()
			_, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{Rollback: true, RollbackTo: tc.to})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if len(f.writes) != 0 || f.startLine != "" {
				t.Errorf("writes %v, start %q; want none", f.writes, f.startLine)
			}
		})
	}
}

func TestNixosDeploy_Boot(t *testing.T) {
	f := &fakeHost{}
	cfg := hostProject(t, "")
	out, err := runNixosDeploy(t, f, cfg, NixosApply{Boot: true})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "version,poll,read,write:attempting,build,copy,version,poll,start,poll,poll,system,write:ok"
	if got := strings.Join(f.steps, ","); got != want {
		t.Errorf("steps\n got %s\nwant %s", got, want)
	}
	if want := "-- " + builtSys + "/sw/bin/kest-activate switch --boot " + builtSys; !strings.HasSuffix(f.startLine, want) {
		t.Errorf("started %q, want it to end %q", f.startLine, want)
	}
	if !strings.Contains(out, "myapp: app-vm boots "+builtSys+" from its next reboot, and runs "+liveSys+" until then\n") {
		t.Errorf("output:\n%s", out)
	}
	final := f.writes[len(f.writes)-1]
	if final.Activation != "boot" || final.StorePath != builtSys || final.Generation != 42 || !strings.HasPrefix(final.Fingerprint, "v1-") {
		t.Errorf("final record %+v", final)
	}
}

func TestNixosDeploy_BootFails(t *testing.T) {
	f := &fakeHost{outcome: activator.OutcomeSwitchFailed}
	_, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{Boot: true})
	if err == nil || !strings.Contains(err.Error(), "switch-to-configuration boot failed on app-vm") || !strings.Contains(err.Error(), "still runs "+liveSys) {
		t.Errorf("err = %v", err)
	}
	if final := f.writes[len(f.writes)-1]; final.Result != ResultFailed || final.Activation != "boot" {
		t.Errorf("final record %+v", final)
	}
}

// A built system whose activator predates --boot is refused before the switch starts.
func TestNixosDeploy_BootOldActivator(t *testing.T) {
	f := &fakeHost{oldActivator: true}
	_, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{Boot: true})
	if err == nil || !strings.Contains(err.Error(), "kest-activate in "+builtSys+" is from before --boot") {
		t.Errorf("err = %v", err)
	}
	if f.startLine != "" || results(f.writes) != "attempting,failed" {
		t.Errorf("start %q, writes %s", f.startLine, results(f.writes))
	}
}

func TestNixosDeploy_RollbackBoot(t *testing.T) {
	f := rollbackHost()
	f.awaits = false
	if _, err := runNixosDeploy(t, f, hostProject(t, ""), NixosApply{Rollback: true, Boot: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(f.startLine, liveSys+"/sw/bin/kest-activate switch --boot --generation 40 "+oldSys) {
		t.Errorf("started %q", f.startLine)
	}
	if final := f.writes[len(f.writes)-1]; final.Activation != "boot" || final.Flags.Rollback != 40 {
		t.Errorf("final record %+v", final)
	}
}
