package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/nixhost"
)

// doctorHostRunner runs every host probe and the git-ignore check; tests swap in a fake.
var doctorHostRunner nixhost.Runner = nixhost.Exec{}

const doctorHostTimeout = time.Minute

// hostTargetNames lists the config's host: targets, sorted.
func hostTargetNames(c *config.Config) []string {
	var names []string
	for _, n := range c.TargetNames() {
		if c.Targets[n].IsHost() {
			names = append(names, n)
		}
	}
	return names
}

// nixosDeployOn is the target's one nixos: deploy, or "".
func nixosDeployOn(c *config.Config, target string) string {
	for _, n := range c.DeploysForTarget(target) {
		if c.Deploys[n].Kind() == config.DeployNixos {
			return n
		}
	}
	return ""
}

type hostReport struct {
	section   checkSection
	machineID string
}

// checkDoctorHosts probes each host: target in the order a deploy needs: SSH, Nix trust for the copy, then the activator's protocol.
// It warns when two targets reach one machine.
func checkDoctorHosts(c *config.Config) []checkSection {
	if c == nil {
		return nil
	}
	names := hostTargetNames(c)
	reports := make([]hostReport, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i] = probeHost(c, name)
		}()
	}
	wg.Wait()

	byID := map[string][]string{}
	for i, r := range reports {
		if r.machineID != "" {
			byID[r.machineID] = append(byID[r.machineID], names[i])
		}
	}
	sections := make([]checkSection, len(reports))
	for i, r := range reports {
		var others []string
		for _, n := range byID[r.machineID] {
			if n != names[i] {
				others = append(others, n)
			}
		}
		if len(others) > 0 {
			r.section.checks = append(r.section.checks, checkResult{
				status: statusWarn,
				label:  "Machine ID",
				detail: "same /etc/machine-id as target " + strings.Join(others, ", ") + " — two host: targets reach one machine",
			})
		}
		sections[i] = r.section
	}
	return sections
}

func probeHost(c *config.Config, target string) hostReport {
	dest := c.Targets[target].Host
	h := nixhost.Host{Dest: dest, Run: doctorHostRunner, Timeout: doctorHostTimeout}
	ctx := context.Background()
	rep := hostReport{section: checkSection{name: fmt.Sprintf("Host %s (%s)", target, dest)}}
	add := func(r checkResult) { rep.section.checks = append(rep.section.checks, r) }
	nixosDeploy := nixosDeployOn(c, target)

	id, err := h.MachineID(ctx)
	if err != nil {
		add(checkResult{status: statusFail, label: "SSH", detail: err.Error()})
		for _, l := range []string{"Nix trust", "kest-activate", "Record owner"} {
			add(checkResult{status: statusSkip, label: l, detail: "— needs SSH"})
		}
	} else {
		rep.machineID = id
		add(checkResult{status: statusPass, label: "SSH", detail: "reaches " + dest})
		add(checkNixTrust(ctx, h))
		activatorCheck := checkActivator(ctx, h)
		add(activatorCheck)
		switch {
		case nixosDeploy == "":
			add(checkResult{status: statusSkip, label: "Record owner", detail: "— no nixos: deploy on this target"})
		case activatorCheck.status != statusPass:
			add(checkResult{status: statusSkip, label: "Record owner", detail: "— needs kest-activate"})
		default:
			add(checkRecordOwner(ctx, c, h, target, nixosDeploy))
		}
	}
	if nixosDeploy != "" {
		add(checkFlakeNix(c, nixosDeploy))
	}
	return rep
}

func checkNixTrust(ctx context.Context, h nixhost.Host) checkResult {
	info, err := h.PingStore(ctx)
	switch {
	case err != nil:
		return checkResult{status: statusFail, label: "Nix trust", detail: err.Error()}
	case info.Trusted == nil:
		return checkResult{status: statusWarn, label: "Nix trust", detail: h.StoreURL() + " doesn't report trust — nix copy needs the SSH user to be a Nix trusted user"}
	case !*info.Trusted:
		return checkResult{status: statusFail, label: "Nix trust", detail: "the SSH user is not a Nix trusted user on the host, which nix copy needs — kest.nixosModules.host trusts kest.user"}
	}
	detail := h.StoreURL()
	if info.Version != "" {
		detail += ", Nix " + info.Version
	}
	return checkResult{status: statusPass, label: "Nix trust", detail: detail}
}

func checkActivator(ctx context.Context, h nixhost.Host) checkResult {
	p, err := h.ActivatorProtocol(ctx)
	switch {
	case errors.Is(err, nixhost.ErrNoActivator):
		return checkResult{status: statusFail, label: "kest-activate", detail: "not in the current system — import kest.nixosModules.host and nixos-rebuild once by hand"}
	case err != nil:
		return checkResult{status: statusFail, label: "kest-activate", detail: err.Error()}
	case !nixhost.KnownProtocol(p):
		return checkResult{status: statusFail, label: "kest-activate", detail: fmt.Sprintf("protocol %d, and this kest speaks %s", p, protocolList())}
	}
	return checkResult{status: statusPass, label: "kest-activate", detail: fmt.Sprintf("protocol %d", p)}
}

func protocolList() string {
	s := make([]string, len(nixhost.Protocols))
	for i, p := range nixhost.Protocols {
		s[i] = fmt.Sprint(p)
	}
	return strings.Join(s, ", ")
}

func checkRecordOwner(ctx context.Context, c *config.Config, h nixhost.Host, target, name string) checkResult {
	rec, err := h.ReadRecord(ctx)
	if err != nil {
		return checkResult{status: statusWarn, label: "Record owner", detail: "could not read the record: " + err.Error()}
	}
	if rec.Hash == "" {
		return checkResult{status: statusPass, label: "Record owner", detail: "no record yet"}
	}
	owner, mine, err := deploy.HostOwner(c, name, rec.Content)
	switch {
	case err != nil:
		return checkResult{status: statusWarn, label: "Record owner", detail: err.Error()}
	case !mine:
		return checkResult{status: statusWarn, label: "Record owner", detail: fmt.Sprintf("host %s is deployed by %s/%s — deploy refuses it without --take-over", target, owner.Project, owner.Deploy)}
	}
	return checkResult{status: statusPass, label: "Record owner", detail: name}
}

func checkFlakeNix(c *config.Config, name string) checkResult {
	flake, _, _ := strings.Cut(c.Deploys[name].Nixos, "#")
	p := filepath.Join(c.ProjectPath(flake), "flake.nix")
	if _, err := os.Stat(p); err != nil {
		return checkResult{status: statusFail, label: "Flake", detail: fmt.Sprintf("%s: no flake.nix in %s", name, flake)}
	}
	return checkResult{status: statusPass, label: "Flake", detail: fmt.Sprintf("%s: %s", name, filepath.Join(flake, "flake.nix"))}
}

// checkSavedIgnored warns when the file diff --save would write for a nixos: deploy is not git-ignored; nil when there are none, or no git repo to ask.
func checkSavedIgnored(c *config.Config) *checkResult {
	var exposed []string
	for _, name := range c.DeployNames() {
		if c.Deploys[name].Kind() != config.DeployNixos {
			continue
		}
		rel := filepath.Join(".kest", "saved", name+".json")
		out, err := doctorHostRunner.Run(context.Background(), nixhost.Cmd{Name: "git", Args: []string{"-C", c.ProjectDir(), "check-ignore", "-q", "--", rel}})
		switch {
		case err == nil:
		case out.ExitCode == 1:
			exposed = append(exposed, rel)
		default:
			// Not a git repo, or no git: nothing to commit the file to by mistake.
			return nil
		}
	}
	if len(exposed) == 0 {
		return nil
	}
	return &checkResult{status: statusWarn, label: ".kest/saved/ is not git-ignored", detail: strings.Join(exposed, ", ") + " — add .kest/saved/ to .gitignore"}
}
