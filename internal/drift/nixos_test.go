package drift

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

const (
	runningSys = "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-nixos-system-myapp-vm"
	bootSys    = "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-nixos-system-myapp-vm"
)

// bootPending evaluates to the system the host's profile boots, while it still runs another.
type bootPending struct{}

func (bootPending) Run(_ context.Context, c nixhost.Cmd) (nixhost.Output, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	switch {
	case c.Name == "nix" && strings.Contains(line, " eval ") && strings.Contains(line, " --raw "):
		return nixhost.Output{Stdout: bootSys}, nil
	case c.Name == "ssh" && strings.Contains(line, "readlink"):
		return nixhost.Output{Stdout: runningSys + "\n" + bootSys + "\nsystem-8-link\n"}, nil
	}
	return nixhost.Output{ExitCode: 1}, fmt.Errorf("unexpected command %s", line)
}

// A nixos deploy is checked against its host, needs no cluster, and its host is not swept for orphans.
func TestSweep_Nixos(t *testing.T) {
	prev := deploy.NixosRunner
	deploy.NixosRunner = bootPending{}
	t.Cleanup(func() { deploy.NixosRunner = prev })
	cfg := &config.Config{
		Targets: map[string]config.TargetConfig{"app-vm": {Host: "myapp-vm"}},
		Deploys: map[string]config.Deploy{"myapp": {Nixos: "nixos#myapp-vm", Target: "app-vm"}},
	}
	orphans := func(target string) (deploy.OrphanReport, error) {
		t.Errorf("orphans looked for on host target %q", target)
		return deploy.OrphanReport{}, nil
	}
	items := Sweep{Cfg: cfg, Progress: io.Discard, Orphans: orphans}.Run(nil, []string{"myapp"})
	if len(items) != 1 || items[0].Status != Clean || !items[0].RebootPending || items[0].Target != "app-vm" {
		t.Fatalf("items = %+v", items)
	}
	var out bytes.Buffer
	PrintTable(&out, items)
	if want := "deploy  myapp  CLEAN (reboot pending)  the system profile boots it; the host runs " + runningSys; !strings.Contains(out.String(), want) {
		t.Errorf("table:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "1 checked: 1 clean, 0 drifted, 0 errored") || Result(items) != nil {
		t.Errorf("tally:\n%s", out.String())
	}
}
