package activator

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	Host
	calls []string
	// fail holds suffixes of command lines that exit non-zero.
	fail []string
}

// newFakeHost makes a store with an old system (current), a new one, and one
// without the host module.
func newFakeHost(t *testing.T, rollback bool) (h *fakeHost, from, to string) {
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
			cfg, _ := json.Marshal(HostConfig{RollbackOnFailure: rollback})
			mustWrite(t, filepath.Join(p, "etc/kest/host.json"), string(cfg))
		}
		return p
	}
	from, to = system("aaa-old", true), system("bbb-new", true)
	system("ccc-plain", false)
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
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
			h.calls = append(h.calls, call)
			for _, f := range h.fail {
				if strings.HasSuffix(call, f) {
					return errors.New("exit status 1")
				}
			}
			return nil
		},
	}
	return h, from, to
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

func TestSwitchOutcomes(t *testing.T) {
	const (
		pre     = "bbb-new/sw/bin/systemctl start kest-pre-switch.target"
		setNew  = "bbb-new/sw/bin/nix-env -p /profile --set {to}"
		stc     = "bbb-new/bin/switch-to-configuration switch"
		healthy = "bbb-new/sw/bin/systemctl start kest-healthy.service"
		setOld  = "bbb-new/sw/bin/nix-env -p /profile --set {from}"
		stcOld  = "aaa-old/bin/switch-to-configuration switch"
	)
	tests := []struct {
		name     string
		rollback bool
		fail     []string
		outcome  string
		calls    []string
	}{
		{"switched", false, nil, OutcomeSwitched, []string{pre, setNew, stc, healthy}},
		{"pre-switch fails", false, []string{pre}, OutcomePreSwitchFailed, []string{pre}},
		{"pre-switch fails, rollbackOnFailure", true, []string{pre}, OutcomePreSwitchFailed, []string{pre}},
		{"profile fails", true, []string{setNew}, OutcomeSwitchFailed, []string{pre, setNew}},
		{"switch fails", false, []string{stc}, OutcomeSwitchFailed, []string{pre, setNew, stc}},
		{"switch fails, rollbackOnFailure", true, []string{stc}, OutcomeRolledBack, []string{pre, setNew, stc, setOld, stcOld}},
		{"checks fail", false, []string{healthy}, OutcomeChecksFailed, []string{pre, setNew, stc, healthy}},
		{"checks fail, rollbackOnFailure", true, []string{healthy}, OutcomeRolledBack, []string{pre, setNew, stc, healthy, setOld, stcOld}},
		{"revert fails", true, []string{healthy, stcOld}, OutcomeRollbackFailed, []string{pre, setNew, stc, healthy, setOld, stcOld}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, from, to := newFakeHost(t, tt.rollback)
			expand := strings.NewReplacer("{to}", to, "{from}", from).Replace
			for _, f := range tt.fail {
				h.fail = append(h.fail, expand(f))
			}
			var want []string
			for _, c := range tt.calls {
				want = append(want, expand(c))
			}

			var stdout, stderr bytes.Buffer
			code := h.run([]string{"switch", to}, &stdout, &stderr)
			if wantCode := map[bool]int{true: 0, false: 1}[tt.outcome == OutcomeSwitched]; code != wantCode {
				t.Errorf("exit %d, want %d; stderr:\n%s", code, wantCode, stderr.String())
			}
			if !reflect.DeepEqual(h.calls, want) {
				t.Errorf("calls:\n  %s\nwant:\n  %s", strings.Join(h.calls, "\n  "), strings.Join(want, "\n  "))
			}

			wantRec := SwitchRecord{From: from, To: to, State: StateDone, Outcome: tt.outcome, Started: h.Now(), Finished: h.Now()}
			var printed, written SwitchRecord
			if err := json.Unmarshal(stdout.Bytes(), &printed); err != nil {
				t.Fatalf("stdout %q: %v", stdout.String(), err)
			}
			data, err := os.ReadFile(filepath.Join(h.StateDir, "switch.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &written); err != nil {
				t.Fatal(err)
			}
			if printed != wantRec || written != wantRec {
				t.Errorf("printed %+v\nwritten %+v\nwant    %+v", printed, written, wantRec)
			}
		})
	}
}

func TestSwitchRecordWhileSwitching(t *testing.T) {
	h, from, to := newFakeHost(t, false)
	var during SwitchRecord
	run := h.Run
	h.Run = func(name string, args ...string) error {
		data, err := os.ReadFile(filepath.Join(h.StateDir, "switch.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &during); err != nil {
			t.Fatal(err)
		}
		return run(name, args...)
	}
	if _, err := h.Switch(to, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	want := SwitchRecord{From: from, To: to, State: StateSwitching, Started: h.Now()}
	if during != want {
		t.Errorf("switch.json during the switch = %+v, want %+v", during, want)
	}
}

func TestSwitchRefused(t *testing.T) {
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(outside, "bin/switch-to-configuration"), "")
	for name, tc := range map[string]struct{ path, msg string }{
		"missing":   {"zzz-missing", "no such file"},
		"no stc":    {"ddd-empty", "has no bin/switch-to-configuration"},
		"no module": {"ccc-plain", "does not import kest.nixosModules.host"},
		"not store": {outside, "not a store path"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := newFakeHost(t, false)
			if err := os.MkdirAll(filepath.Join(h.StoreDir, "ddd-empty"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := tc.path
			if !filepath.IsAbs(path) {
				path = filepath.Join(h.StoreDir, path)
			}
			var stdout, stderr bytes.Buffer
			if code := h.run([]string{"switch", path}, &stdout, &stderr); code != 1 {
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
	h, _, to := newFakeHost(t, false)
	link := filepath.Join(filepath.Dir(h.StateDir), "result")
	if err := os.Symlink(to, link); err != nil {
		t.Fatal(err)
	}
	rec, err := h.Switch(link, &bytes.Buffer{})
	if err != nil || rec.To != to || rec.Outcome != OutcomeSwitched {
		t.Errorf("Switch(%s) = %+v, %v; want To %s, switched", link, rec, err, to)
	}
}
