package nixhost

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/activator"
)

func TestStartSwitch(t *testing.T) {
	f := ok("")
	if err := (Host{Dest: "myapp-vm", Run: f}).StartSwitch(context.Background(), sysB, SwitchArgs{}); err != nil {
		t.Fatal(err)
	}
	want := "sudo -n /run/current-system/sw/bin/systemd-run --unit=kest-switch.service --collect --quiet --service-type=exec " +
		"--property=StandardOutput=truncate:/var/lib/kest/switch.log --property=StandardError=inherit -- " + sysB + "/sw/bin/kest-activate switch " + sysB
	if got := f.calls[0].Args[len(f.calls[0].Args)-1]; got != want {
		t.Errorf("ran\n %s\nwant\n %s", got, want)
	}
	busy := exit(1, "Failed to start transient service unit: Unit kest-switch.service was already loaded or has a fragment file.\n")
	if err := (Host{Dest: "myapp-vm", Run: busy}).StartSwitch(context.Background(), sysB, SwitchArgs{}); !errors.Is(err, ErrSwitchRunning) {
		t.Errorf("busy: %v", err)
	}
	if err := (Host{Dest: "myapp-vm", Run: ok("")}).StartSwitch(context.Background(), sysB+"/bin", SwitchArgs{}); err == nil {
		t.Error("not a store path: no error")
	}
}

func TestPollSwitch(t *testing.T) {
	rec := `{"from":"` + sysA + `","to":"` + sysB + `","state":"awaiting-confirm","started":"2026-12-23T10:00:00Z"}`
	f := ok("active\n" + rec + "\nkest-activate: one\nkest-activate: two\n")
	s, err := Host{Dest: "myapp-vm", Run: f}.PollSwitch(context.Background(), 120)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Running || s.Record == nil || s.Record.State != activator.StateAwaitingConfirm || s.Record.To != sysB || s.Log != "kest-activate: one\nkest-activate: two\n" {
		t.Errorf("status %+v", s)
	}
	if script := f.calls[0].Args[len(f.calls[0].Args)-1]; !strings.Contains(script, "tail -c +121 /var/lib/kest/switch.log") {
		t.Errorf("script %s", script)
	}
	// A collected unit reads inactive, and a host that never switched has no switch.json.
	s, err = Host{Dest: "myapp-vm", Run: ok("inactive\n\n")}.PollSwitch(context.Background(), 0)
	if err != nil || s.Running || s.Record != nil || s.Log != "" {
		t.Errorf("no switch: %+v, %v", s, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("inactive")}).PollSwitch(context.Background(), 0); err == nil {
		t.Error("truncated output: no error")
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("active\n{\n")}).PollSwitch(context.Background(), 0); err == nil {
		t.Error("broken switch.json: no error")
	}
}

func TestConfirm(t *testing.T) {
	f := ok(`{"from":"` + sysA + `","to":"` + sysB + `","state":"done","outcome":"switched","started":"2026-12-23T10:00:00Z"}` + "\n")
	rec, err := Host{Dest: "myapp-vm", Run: f}.Confirm(context.Background(), sysB)
	if err != nil || rec.Outcome != activator.OutcomeSwitched {
		t.Fatalf("%+v, %v", rec, err)
	}
	args := strings.Join(f.calls[0].Args, " ")
	if !strings.HasPrefix(args, "-o BatchMode=yes -o ConnectTimeout=10 -o ControlMaster=no -o ControlPath=none -- myapp-vm ") {
		t.Errorf("ssh %s", args)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: exit(1, "kest-activate: no switch is awaiting a confirm\n")}).Confirm(context.Background(), sysB); err == nil || !strings.Contains(err.Error(), "no switch is awaiting") {
		t.Errorf("not awaiting: %v", err)
	}
}

func TestWriteRecord(t *testing.T) {
	hash := activator.HashRecord([]byte("new\n"))
	f := ok(`{"swapped":true,"hash":"` + hash + `"}`)
	got, err := Host{Dest: "myapp-vm", Run: f}.WriteRecord(context.Background(), "", []byte("new\n"))
	if err != nil || got != hash {
		t.Fatalf("%s, %v", got, err)
	}
	var req activator.RecordRequest
	if err := json.Unmarshal([]byte(f.calls[0].Stdin), &req); err != nil || req.Expected != "" || string(req.Content) != "new\n" {
		t.Errorf("stdin %q: %v", f.calls[0].Stdin, err)
	}
	if last := f.calls[0].Args[len(f.calls[0].Args)-1]; last != "sudo -n /run/current-system/sw/bin/kest-activate record" {
		t.Errorf("ran %s", last)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: exit(activator.ExitLostRace, "")}).WriteRecord(context.Background(), "sha256:x", nil); !errors.Is(err, ErrRecordChanged) {
		t.Errorf("lost race: %v", err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok(`{"swapped":false,"hash":""}`)}).WriteRecord(context.Background(), "", nil); err == nil {
		t.Error("not swapped: no error")
	}
}

func TestStartSwitchArgs(t *testing.T) {
	f := ok("")
	if err := (Host{Dest: "myapp-vm", Run: f}).StartSwitch(context.Background(), sysA, SwitchArgs{ActivatorFrom: sysB, Boot: true, Generation: 40}); err != nil {
		t.Fatal(err)
	}
	want := "-- " + sysB + "/sw/bin/kest-activate switch --boot --generation 40 " + sysA
	if got := f.calls[0].Args[len(f.calls[0].Args)-1]; !strings.HasSuffix(got, want) {
		t.Errorf("ran\n %s\nwant it to end\n %s", got, want)
	}
	if err := (Host{Dest: "myapp-vm", Run: ok("")}).StartSwitch(context.Background(), sysA, SwitchArgs{ActivatorFrom: "/tmp/x"}); err == nil {
		t.Error("activator not in a store path: no error")
	}
}
