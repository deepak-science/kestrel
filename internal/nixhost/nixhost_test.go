package nixhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

type fakeRunner struct {
	calls []Cmd
	out   Output
	err   error
}

func (f *fakeRunner) Run(_ context.Context, c Cmd) (Output, error) {
	f.calls = append(f.calls, c)
	return f.out, f.err
}

func ok(stdout string) *fakeRunner { return &fakeRunner{out: Output{Stdout: stdout}} }

func exit(code int, stderr string) *fakeRunner {
	return &fakeRunner{out: Output{ExitCode: code, Stderr: stderr}, err: fmt.Errorf("exit status %d", code)}
}

func TestSSH_Argv(t *testing.T) {
	f := ok("")
	h := Host{Dest: "kest@myapp-vm", Run: f}
	if _, err := h.SSH(context.Background(), "echo", "it's here", "/etc/machine-id"); err != nil {
		t.Fatal(err)
	}
	want := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", "kest@myapp-vm", `echo 'it'\''s here' /etc/machine-id`}
	if c := f.calls[0]; c.Name != "ssh" || !slices.Equal(c.Args, want) {
		t.Errorf("ran %s %q, want ssh %q", c.Name, c.Args, want)
	}
}

func TestSSH_RefusesOptionLikeDest(t *testing.T) {
	for _, dest := range []string{"", "-oProxyCommand=x", "my host", "a/b"} {
		f := ok("")
		if _, err := (Host{Dest: dest, Run: f}).SSH(context.Background(), "true"); err == nil || len(f.calls) != 0 {
			t.Errorf("dest %q: err %v, %d calls", dest, err, len(f.calls))
		}
	}
}

func TestSSH_Unreachable(t *testing.T) {
	_, err := Host{Dest: "myapp-vm", Run: exit(255, "ssh: connect to host myapp-vm port 22: Connection refused\n")}.SSH(context.Background(), "true")
	if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "Connection refused") {
		t.Errorf("err = %v", err)
	}
	_, err = Host{Dest: "myapp-vm", Run: exit(1, "")}.SSH(context.Background(), "false")
	if err == nil || errors.Is(err, ErrUnreachable) {
		t.Errorf("remote exit 1: err = %v", err)
	}
}

func TestMachineID(t *testing.T) {
	id, err := Host{Dest: "myapp-vm", Run: ok("0123abcd\n")}.MachineID(context.Background())
	if err != nil || id != "0123abcd" {
		t.Errorf("id %q, err %v", id, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("\n")}).MachineID(context.Background()); err == nil {
		t.Error("empty machine-id read as an id")
	}
}

func TestPingStore(t *testing.T) {
	f := ok(`{"trusted":1,"url":"ssh-ng://myapp-vm","version":"2.31.2"}`)
	info, err := Host{Dest: "myapp-vm", Run: f}.PingStore(context.Background())
	if err != nil || info.Trusted == nil || !*info.Trusted || info.Version != "2.31.2" {
		t.Fatalf("info %+v, err %v", info, err)
	}
	c := f.calls[0]
	if c.Name != "nix" || !slices.Contains(c.Args, "ssh-ng://myapp-vm") || !strings.Contains(c.Env["NIX_SSHOPTS"], "BatchMode=yes") {
		t.Errorf("ran %s %q env %v", c.Name, c.Args, c.Env)
	}
	for out, want := range map[string]string{
		`{"trusted":0,"url":"u"}`:     "false",
		`{"trusted":true,"url":"u"}`:  "true",
		`{"url":"u","version":"2.3"}`: "nil",
	} {
		info, err := Host{Dest: "myapp-vm", Run: ok(out)}.PingStore(context.Background())
		got := "nil"
		if info.Trusted != nil {
			got = fmt.Sprint(*info.Trusted)
		}
		if err != nil || got != want {
			t.Errorf("%s: trusted %s, err %v; want %s", out, got, err, want)
		}
	}
	if _, err := (Host{Dest: "myapp-vm", Run: exit(1, "error: cannot connect to 'myapp-vm'\n")}).PingStore(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot connect") {
		t.Errorf("failed ping: err = %v", err)
	}
}

func TestActivatorProtocol(t *testing.T) {
	f := ok(`{"protocol":1}` + "\n")
	p, err := Host{Dest: "myapp-vm", Run: f}.ActivatorProtocol(context.Background())
	if err != nil || p != 1 {
		t.Errorf("protocol %d, err %v", p, err)
	}
	if remote := f.calls[0].Args[len(f.calls[0].Args)-1]; remote != Activator+" version" {
		t.Errorf("remote command %q", remote)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: exit(127, "sh: kest-activate: not found")}).ActivatorProtocol(context.Background()); !errors.Is(err, ErrNoActivator) {
		t.Errorf("missing activator: err = %v", err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("garbage")}).ActivatorProtocol(context.Background()); err == nil {
		t.Error("garbage read as a protocol")
	}
	if !KnownProtocol(1) || KnownProtocol(2) {
		t.Error("KnownProtocol should know 1 only")
	}
}

func TestActivatorVersionOfSystem(t *testing.T) {
	f := ok(`{"protocol":1,"features":["switch-boot"]}` + "\n")
	v, err := Host{Dest: "myapp-vm", Run: f}.ActivatorVersion(context.Background(), sysB)
	if err != nil || v.Protocol != 1 || !slices.Equal(v.Features, []string{"switch-boot"}) {
		t.Errorf("version %+v, err %v", v, err)
	}
	if remote := f.calls[0].Args[len(f.calls[0].Args)-1]; remote != sysB+"/sw/bin/kest-activate version" {
		t.Errorf("remote command %q", remote)
	}
}

func TestReadRecord(t *testing.T) {
	f := ok(`{"content":"eyJkZXBsb3kiOiJteWFwcCJ9","hash":"sha256:00"}`)
	rec, err := Host{Dest: "myapp-vm", Run: f}.ReadRecord(context.Background())
	if err != nil || string(rec.Content) != `{"deploy":"myapp"}` || rec.Hash != "sha256:00" {
		t.Errorf("rec %+v, err %v", rec, err)
	}
	if remote := f.calls[0].Args[len(f.calls[0].Args)-1]; remote != "sudo -n "+Activator+" record --read" {
		t.Errorf("remote command %q", remote)
	}
	rec, err = Host{Dest: "myapp-vm", Run: ok(`{"content":"","hash":""}`)}.ReadRecord(context.Background())
	if err != nil || rec.Hash != "" {
		t.Errorf("no record: %+v, %v", rec, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: exit(1, "sudo: a password is required")}).ReadRecord(context.Background()); err == nil {
		t.Error("failed read returned no error")
	}
}
