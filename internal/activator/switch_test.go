package activator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeHost struct {
	Host
	mu    sync.Mutex
	calls []string
	// fail holds suffixes of command lines that exit non-zero.
	fail []string
	// block holds suffixes of command lines that never return.
	block []string
}

func (h *fakeHost) Calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

// newFakeHost makes a store with an old system (current), a new one, and one
// without the host module.
func newFakeHost(t *testing.T, cfg HostConfig) (h *fakeHost, from, to string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "store")
	system := func(name string, withModule bool) string {
		p := filepath.Join(store, name)
		mustWrite(t, filepath.Join(p, "bin/switch-to-configuration"), "")
		if withModule {
			data, _ := json.Marshal(cfg)
			mustWrite(t, filepath.Join(p, "etc/kest/host.json"), string(data))
		}
		return p
	}
	from, to = system("aaa-old", true), system("bbb-new", true)
	system("ccc-plain", false)
	// Short, so the confirm socket's path fits a sun_path.
	state, err := os.MkdirTemp("", "kest")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	current := filepath.Join(root, "current-system")
	if err := os.Symlink(from, current); err != nil {
		t.Fatal(err)
	}
	h = &fakeHost{}
	h.Host = Host{
		StoreDir:      store,
		CurrentSystem: current,
		Profile:       "/profile",
		StateDir:      state,
		Now:           func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
		Run: func(name string, args ...string) error {
			call := strings.TrimPrefix(strings.Join(append([]string{name}, args...), " "), store+"/")
			h.mu.Lock()
			h.calls = append(h.calls, call)
			fail, block := h.fail, h.block
			h.mu.Unlock()
			for _, b := range block {
				if strings.HasSuffix(call, b) {
					select {}
				}
			}
			for _, f := range fail {
				if strings.HasSuffix(call, f) {
					return errors.New("exit status 1")
				}
			}
			return nil
		},
	}
	return h, from, to
}

func hostConfig(rollback bool, checks, confirm string) HostConfig {
	return HostConfig{RollbackOnFailure: rollback, ChecksTimeout: checks, ConfirmTimeout: confirm}
}

func mustWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readSwitchJSON(t *testing.T, h *fakeHost) SwitchRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.StateDir, "switch.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec SwitchRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

type switchResult struct {
	code           int
	stdout, stderr string
}

// startSwitch runs the switch verb in the background.
func startSwitch(h *fakeHost, to string) <-chan switchResult {
	res := make(chan switchResult, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := h.run([]string{"switch", to}, nil, &stdout, &stderr)
		res <- switchResult{code, stdout.String(), stderr.String()}
	}()
	return res
}

// awaitingConfirm waits until switch.json says the switch awaits a confirm.
func awaitingConfirm(t *testing.T, h *fakeHost) SwitchRecord {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(h.StateDir, "switch.json"))
		if err != nil {
			continue
		}
		var rec SwitchRecord
		if json.Unmarshal(data, &rec) == nil && rec.State == StateAwaitingConfirm {
			return rec
		}
	}
	t.Fatal("switch never reached awaiting-confirm")
	return SwitchRecord{}
}

func waitSwitch(t *testing.T, res <-chan switchResult) switchResult {
	t.Helper()
	select {
	case r := <-res:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("switch didn't end")
		return switchResult{}
	}
}

const (
	callPre     = "bbb-new/sw/bin/systemctl start kest-pre-switch.target"
	callSetNew  = "bbb-new/sw/bin/nix-env -p /profile --set {to}"
	callSTC     = "bbb-new/bin/switch-to-configuration switch"
	callHealthy = "bbb-new/sw/bin/systemctl start kest-healthy.service"
	callSetOld  = "bbb-new/sw/bin/nix-env -p /profile --set {from}"
	callSTCOld  = "aaa-old/bin/switch-to-configuration switch"
)

func TestSwitchOutcomes(t *testing.T) {
	tests := []struct {
		name     string
		rollback bool
		fail     []string
		// confirm: the switch awaits a confirm, and the test sends one.
		confirm bool
		outcome string
		calls   []string
	}{
		{"switched", false, nil, true, OutcomeSwitched, []string{callPre, callSetNew, callSTC, callHealthy}},
		{"pre-switch fails", false, []string{callPre}, false, OutcomePreSwitchFailed, []string{callPre}},
		{"pre-switch fails, rollbackOnFailure", true, []string{callPre}, false, OutcomePreSwitchFailed, []string{callPre}},
		{"profile fails", true, []string{callSetNew}, false, OutcomeSwitchFailed, []string{callPre, callSetNew}},
		{"switch fails", false, []string{callSTC}, true, OutcomeSwitchFailed, []string{callPre, callSetNew, callSTC}},
		{"switch fails, rollbackOnFailure", true, []string{callSTC}, false, OutcomeRolledBack, []string{callPre, callSetNew, callSTC, callSetOld, callSTCOld}},
		{"checks fail", false, []string{callHealthy}, true, OutcomeChecksFailed, []string{callPre, callSetNew, callSTC, callHealthy}},
		{"checks fail, rollbackOnFailure", true, []string{callHealthy}, false, OutcomeRolledBack, []string{callPre, callSetNew, callSTC, callHealthy, callSetOld, callSTCOld}},
		{"revert fails", true, []string{callHealthy, callSTCOld}, false, OutcomeRollbackFailed, []string{callPre, callSetNew, callSTC, callHealthy, callSetOld, callSTCOld}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, from, to := newFakeHost(t, hostConfig(tt.rollback, "1min", "1min"))
			expand := strings.NewReplacer("{to}", to, "{from}", from).Replace
			for _, f := range tt.fail {
				h.fail = append(h.fail, expand(f))
			}
			var want []string
			for _, c := range tt.calls {
				want = append(want, expand(c))
			}

			res := startSwitch(h, to)
			wantRec := SwitchRecord{From: from, To: to, State: StateDone, Outcome: tt.outcome, Started: h.Now(), Finished: h.Now()}
			if tt.outcome == OutcomeRolledBack || tt.outcome == OutcomeReverted || tt.outcome == OutcomeRollbackFailed {
				wantRec.RevertedTo = from
			}
			if tt.confirm {
				awaiting := awaitingConfirm(t, h)
				if wantAwaiting := (SwitchRecord{From: from, To: to, State: StateAwaitingConfirm, Started: h.Now()}); awaiting != wantAwaiting {
					t.Errorf("switch.json while awaiting = %+v, want %+v", awaiting, wantAwaiting)
				}
				var stdout, stderr bytes.Buffer
				if code := h.run([]string{"confirm", to}, nil, &stdout, &stderr); code != 0 {
					t.Fatalf("confirm exit %d; stderr:\n%s", code, stderr.String())
				}
				var confirmed SwitchRecord
				if err := json.Unmarshal(stdout.Bytes(), &confirmed); err != nil || confirmed != wantRec {
					t.Errorf("confirm printed %q (%v), want %+v", stdout.String(), err, wantRec)
				}
			}
			r := waitSwitch(t, res)
			if wantCode := map[bool]int{true: 0, false: 1}[tt.outcome == OutcomeSwitched]; r.code != wantCode {
				t.Errorf("exit %d, want %d; stderr:\n%s", r.code, wantCode, r.stderr)
			}
			if got := h.Calls(); !reflect.DeepEqual(got, want) {
				t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}

			var printed SwitchRecord
			if err := json.Unmarshal([]byte(r.stdout), &printed); err != nil {
				t.Fatalf("stdout %q: %v", r.stdout, err)
			}
			if written := readSwitchJSON(t, h); printed != wantRec || written != wantRec {
				t.Errorf("printed %+v\nwritten %+v\nwant    %+v", printed, written, wantRec)
			}
			if _, err := os.Stat(filepath.Join(h.StateDir, confirmSocket)); !os.IsNotExist(err) {
				t.Errorf("confirm socket left after the switch: %v", err)
			}
		})
	}
}

func TestSwitchRevertsWithoutConfirm(t *testing.T) {
	tests := []struct {
		name    string
		checks  string
		fail    []string
		block   []string
		outcome string
		calls   []string
	}{
		{"healthy", "1min", nil, nil, OutcomeReverted, []string{callPre, callSetNew, callSTC, callHealthy, callSetOld, callSTCOld}},
		{"checks failed", "1min", []string{callHealthy}, nil, OutcomeReverted, []string{callPre, callSetNew, callSTC, callHealthy, callSetOld, callSTCOld}},
		{"switch failed", "1min", []string{callSTC}, nil, OutcomeReverted, []string{callPre, callSetNew, callSTC, callSetOld, callSTCOld}},
		{"checks hang", "10ms", nil, []string{callHealthy}, OutcomeReverted, []string{callPre, callSetNew, callSTC, callHealthy, callSetOld, callSTCOld}},
		{"revert fails", "1min", []string{callSTCOld}, nil, OutcomeRollbackFailed, []string{callPre, callSetNew, callSTC, callHealthy, callSetOld, callSTCOld}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, from, to := newFakeHost(t, hostConfig(false, tt.checks, "20ms"))
			expand := strings.NewReplacer("{to}", to, "{from}", from).Replace
			for _, f := range tt.fail {
				h.fail = append(h.fail, expand(f))
			}
			h.block = tt.block
			var want []string
			for _, c := range tt.calls {
				want = append(want, expand(c))
			}

			r := waitSwitch(t, startSwitch(h, to))
			if r.code != 1 {
				t.Errorf("exit %d, want 1", r.code)
			}
			if got := h.Calls(); !reflect.DeepEqual(got, want) {
				t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
			wantRec := SwitchRecord{From: from, To: to, State: StateDone, Outcome: tt.outcome, Started: h.Now(), Finished: h.Now()}
			if tt.outcome == OutcomeRolledBack || tt.outcome == OutcomeReverted || tt.outcome == OutcomeRollbackFailed {
				wantRec.RevertedTo = from
			}
			if written := readSwitchJSON(t, h); written != wantRec {
				t.Errorf("written %+v, want %+v", written, wantRec)
			}

			var stderr bytes.Buffer
			if code := h.run([]string{"confirm", to}, nil, &bytes.Buffer{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "no switch is awaiting a confirm") {
				t.Errorf("confirm after the revert: exit %d, stderr %q", code, stderr.String())
			}
		})
	}
}

func TestConfirmWrongPath(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	res := startSwitch(h, to)
	awaitingConfirm(t, h)

	var stdout, stderr bytes.Buffer
	if code := h.run([]string{"confirm", from}, nil, &stdout, &stderr); code != 1 {
		t.Errorf("confirm of the old system: exit %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "not "+from) || stdout.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	if rec := readSwitchJSON(t, h); rec.State != StateAwaitingConfirm {
		t.Errorf("state after a rejected confirm = %q", rec.State)
	}

	// A symlink to the new system confirms it.
	link := filepath.Join(filepath.Dir(h.CurrentSystem), "result")
	if err := os.Symlink(to, link); err != nil {
		t.Fatal(err)
	}
	if code := h.run([]string{"confirm", link}, nil, &bytes.Buffer{}, &stderr); code != 0 {
		t.Errorf("confirm: exit %d; stderr %q", code, stderr.String())
	}
	if r := waitSwitch(t, res); r.code != 0 {
		t.Errorf("switch exit %d; stderr:\n%s", r.code, r.stderr)
	}
}

func TestConfirmWithoutSwitch(t *testing.T) {
	h, _, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	var stdout, stderr bytes.Buffer
	if code := h.run([]string{"confirm", to}, nil, &stdout, &stderr); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "no switch is awaiting a confirm") || stdout.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func TestSwitchRecordWhileSwitching(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	first := make(chan SwitchRecord, 1)
	run := h.Run
	h.Run = func(name string, args ...string) error {
		var rec SwitchRecord
		if data, err := os.ReadFile(filepath.Join(h.StateDir, "switch.json")); err == nil {
			_ = json.Unmarshal(data, &rec)
		}
		select {
		case first <- rec:
		default:
		}
		return run(name, args...)
	}
	res := startSwitch(h, to)
	awaitingConfirm(t, h)
	during := <-first
	want := SwitchRecord{From: from, To: to, State: StateSwitching, Started: h.Now()}
	if during != want {
		t.Errorf("switch.json during the switch = %+v, want %+v", during, want)
	}
	if code := h.run([]string{"confirm", to}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Errorf("confirm exit %d", code)
	}
	waitSwitch(t, res)
}

func TestSwitchRefused(t *testing.T) {
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(outside, "bin/switch-to-configuration"), "")
	for name, tc := range map[string]struct {
		path string
		cfg  HostConfig
		msg  string
	}{
		"missing":          {"zzz-missing", hostConfig(false, "1min", "1min"), "no such file"},
		"no stc":           {"ddd-empty", hostConfig(false, "1min", "1min"), "has no bin/switch-to-configuration"},
		"no module":        {"ccc-plain", hostConfig(false, "1min", "1min"), "does not import kest.nixosModules.host"},
		"not store":        {outside, hostConfig(false, "1min", "1min"), "not a store path"},
		"checks infinity":  {"bbb-new", hostConfig(false, "infinity", "1min"), "kest.checks.timeout"},
		"no confirm span":  {"bbb-new", hostConfig(false, "1min", ""), "kest.confirmTimeout"},
		"zero confirm":     {"bbb-new", hostConfig(false, "1min", "0"), "kest.confirmTimeout"},
		"bad confirm unit": {"bbb-new", hostConfig(false, "1min", "2 fortnights"), "kest.confirmTimeout"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := newFakeHost(t, tc.cfg)
			if err := os.MkdirAll(filepath.Join(h.StoreDir, "ddd-empty"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := tc.path
			if !filepath.IsAbs(path) {
				path = filepath.Join(h.StoreDir, path)
			}
			var stdout, stderr bytes.Buffer
			if code := h.run([]string{"switch", path}, nil, &stdout, &stderr); code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			if !strings.Contains(stderr.String(), tc.msg) {
				t.Errorf("stderr %q, want %q", stderr.String(), tc.msg)
			}
			if stdout.Len() != 0 || len(h.calls) != 0 {
				t.Errorf("stdout %q, calls %q; want none", stdout.String(), h.calls)
			}
			if _, err := os.Stat(filepath.Join(h.StateDir, "switch.json")); !os.IsNotExist(err) {
				t.Errorf("switch.json written for a refused switch: %v", err)
			}
		})
	}
}

func TestSwitchResolvesSymlink(t *testing.T) {
	h, _, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	link := filepath.Join(filepath.Dir(h.CurrentSystem), "result")
	if err := os.Symlink(to, link); err != nil {
		t.Fatal(err)
	}
	res := make(chan SwitchRecord, 1)
	go func() {
		rec, err := h.Switch(link, SwitchOptions{}, &bytes.Buffer{})
		if err != nil {
			t.Error(err)
		}
		res <- rec
	}()
	awaitingConfirm(t, h)
	if _, err := h.Confirm(to); err != nil {
		t.Fatal(err)
	}
	if rec := <-res; rec.To != to || rec.Outcome != OutcomeSwitched {
		t.Errorf("Switch(%s) = %+v; want To %s, switched", link, rec, to)
	}
}

func TestParseTimespan(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"2min":       2 * time.Minute,
		"90":         90 * time.Second,
		"1min 30s":   90 * time.Second,
		"1min30s":    90 * time.Second,
		"1.5h":       90 * time.Minute,
		"500ms":      500 * time.Millisecond,
		" 5 seconds": 5 * time.Second,
		"1d 2h":      26 * time.Hour,
	} {
		if got, err := parseTimespan(in); err != nil || got != want {
			t.Errorf("parseTimespan(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "0s", "infinity", "2 fortnights", "min", "-5s", "5s junk"} {
		if got, err := parseTimespan(in); err == nil {
			t.Errorf("parseTimespan(%q) = %v, want an error", in, got)
		}
	}
}

// withProfile gives the fake host a system profile with these generations, pointing at current.
func withProfile(t *testing.T, h *fakeHost, gens map[int]string, current int) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(h.CurrentSystem), "profiles")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.Profile = filepath.Join(dir, "system")
	for n, path := range gens {
		if err := os.Symlink(path, h.generationLink(n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(fmt.Sprintf("system-%d-link", current), h.Profile); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchBoot(t *testing.T) {
	const (
		bootSTC    = "bbb-new/bin/switch-to-configuration boot"
		bootSTCOld = "aaa-old/bin/switch-to-configuration boot"
	)
	tests := []struct {
		name     string
		rollback bool
		fail     []string
		outcome  string
		calls    []string
	}{
		{"switched", false, nil, OutcomeSwitched, []string{callPre, callSetNew, bootSTC}},
		{"pre-switch fails", false, []string{callPre}, OutcomePreSwitchFailed, []string{callPre}},
		{"boot fails", false, []string{bootSTC}, OutcomeSwitchFailed, []string{callPre, callSetNew, bootSTC}},
		{"boot fails, rollbackOnFailure", true, []string{bootSTC}, OutcomeRolledBack, []string{callPre, callSetNew, bootSTC, callSetOld, bootSTCOld}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A confirm window this short would revert a live switch before the test could confirm it.
			h, from, to := newFakeHost(t, hostConfig(tt.rollback, "1min", "1ms"))
			expand := strings.NewReplacer("{to}", to, "{from}", from).Replace
			for _, f := range tt.fail {
				h.fail = append(h.fail, expand(f))
			}
			var want []string
			for _, c := range tt.calls {
				want = append(want, expand(c))
			}
			var stdout, stderr bytes.Buffer
			code := h.run([]string{"switch", "--boot", to}, nil, &stdout, &stderr)
			if wantCode := map[bool]int{true: 0, false: 1}[tt.outcome == OutcomeSwitched]; code != wantCode {
				t.Errorf("exit %d, want %d; stderr:\n%s", code, wantCode, stderr.String())
			}
			if got := h.Calls(); !reflect.DeepEqual(got, want) {
				t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
			wantRec := SwitchRecord{From: from, To: to, State: StateDone, Outcome: tt.outcome, Started: h.Now(), Finished: h.Now(), Activation: ActivationBoot}
			if tt.outcome == OutcomeRolledBack || tt.outcome == OutcomeReverted || tt.outcome == OutcomeRollbackFailed {
				wantRec.RevertedTo = from
			}
			if written := readSwitchJSON(t, h); written != wantRec {
				t.Errorf("written %+v, want %+v", written, wantRec)
			}
		})
	}
}

func TestSwitchGeneration(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	withProfile(t, h, map[int]string{40: to, 41: from}, 41)
	res := make(chan switchResult, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := h.run([]string{"switch", "--generation", "40", to}, nil, &stdout, &stderr)
		res <- switchResult{code, stdout.String(), stderr.String()}
	}()
	awaitingConfirm(t, h)
	if code := h.run([]string{"confirm", to}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Errorf("confirm exit %d", code)
	}
	if r := waitSwitch(t, res); r.code != 0 {
		t.Errorf("exit %d; stderr:\n%s", r.code, r.stderr)
	}
	want := []string{callPre, "bbb-new/sw/bin/nix-env -p " + h.Profile + " --switch-generation 40", callSTC, callHealthy}
	if got := h.Calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestSwitchRevertMovesProfileBack(t *testing.T) {
	for name, args := range map[string][]string{"new path": {"switch"}, "generation": {"switch", "--generation", "42"}} {
		t.Run(name, func(t *testing.T) {
			h, from, to := newFakeHost(t, hostConfig(false, "1min", "20ms"))
			withProfile(t, h, map[int]string{41: from, 42: to}, 41)
			var stderr bytes.Buffer
			if code := h.run(append(args, to), nil, &bytes.Buffer{}, &stderr); code != 1 {
				t.Errorf("exit %d, want 1; stderr:\n%s", code, stderr.String())
			}
			set := "bbb-new/sw/bin/nix-env -p " + h.Profile + " --set " + to
			if len(args) > 1 {
				set = "bbb-new/sw/bin/nix-env -p " + h.Profile + " --switch-generation 42"
			}
			want := []string{callPre, set, callSTC, callHealthy, "bbb-new/sw/bin/nix-env -p " + h.Profile + " --switch-generation 41", callSTCOld}
			if got := h.Calls(); !reflect.DeepEqual(got, want) {
				t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
			if rec := readSwitchJSON(t, h); rec.Outcome != OutcomeReverted {
				t.Errorf("outcome %q, want reverted", rec.Outcome)
			}
		})
	}
}

func TestSwitchRevertAddsGenerationWhenProfileIsElsewhere(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(false, "1min", "20ms"))
	// The profile boots another system than the running one, as after a --boot.
	withProfile(t, h, map[int]string{41: from, 42: to}, 42)
	if code := h.run([]string{"switch", to}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if got := h.Calls(); !slices.Contains(got, "bbb-new/sw/bin/nix-env -p "+h.Profile+" --set "+from) {
		t.Errorf("calls %q: want the revert to --set the running system", got)
	}
}

func TestSwitchGenerationRefused(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(false, "1min", "1min"))
	withProfile(t, h, map[int]string{41: from}, 41)
	for _, gen := range []string{"41", "7"} {
		var stdout, stderr bytes.Buffer
		if code := h.run([]string{"switch", "--generation", gen, to}, nil, &stdout, &stderr); code != 1 {
			t.Errorf("generation %s: exit %d, want 1", gen, code)
		}
		if !strings.Contains(stderr.String(), "generation "+gen+" of "+h.Profile+" is not "+to) {
			t.Errorf("generation %s: stderr %q", gen, stderr.String())
		}
	}
	if len(h.calls) != 0 {
		t.Errorf("calls %q; want none", h.calls)
	}
	if _, err := os.Stat(filepath.Join(h.StateDir, "switch.json")); !os.IsNotExist(err) {
		t.Errorf("switch.json written for a refused switch: %v", err)
	}
}

// A failed --boot under rollbackOnFailure puts back the system the profile boots, which isn't the running one while an earlier --boot is pending.
func TestSwitchBootRevertsToPendingBoot(t *testing.T) {
	h, from, to := newFakeHost(t, hostConfig(true, "1min", "1min"))
	pending := filepath.Join(h.StoreDir, "ccc-plain")
	withProfile(t, h, map[int]string{41: from, 42: pending}, 42)
	h.fail = []string{"bbb-new/bin/switch-to-configuration boot"}
	if code := h.run([]string{"switch", "--boot", to}, nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	want := []string{
		callPre, "bbb-new/sw/bin/nix-env -p " + h.Profile + " --set " + to, "bbb-new/bin/switch-to-configuration boot",
		"bbb-new/sw/bin/nix-env -p " + h.Profile + " --switch-generation 42", "ccc-plain/bin/switch-to-configuration boot",
	}
	if got := h.Calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if rec := readSwitchJSON(t, h); rec.Outcome != OutcomeRolledBack || rec.From != from || rec.RevertedTo != pending || rec.Restored() != pending {
		t.Errorf("record %+v", rec)
	}
}
