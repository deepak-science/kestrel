package nixhost

import (
	"context"
	"slices"
	"strings"
	"testing"
)

const (
	sysA = "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-nixos-system-myapp-vm-26.11"
	sysB = "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-nixos-system-myapp-vm-26.11"
)

func TestToplevel(t *testing.T) {
	got := Toplevel("/src/proj/nixos", "myapp-vm")
	if want := `/src/proj/nixos#nixosConfigurations."myapp-vm".config.system.build.toplevel`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestIsStorePath(t *testing.T) {
	for p, want := range map[string]bool{
		sysA:                   true,
		sysA + "/bin":          false,
		"/nix/store/":          false,
		"/nix/store/../etc":    false,
		"nix/store/abc-x":      false,
		"/tmp/abc-nixos-x":     false,
		"/nix/store/abc-x/../": false,
	} {
		if IsStorePath(p) != want {
			t.Errorf("IsStorePath(%q) = %v", p, !want)
		}
	}
}

func TestBuild(t *testing.T) {
	f := ok("warning: something\n" + sysB + "\n")
	got, err := Build(context.Background(), f, "/src/proj", "x#y")
	if err != nil || got != sysB {
		t.Fatalf("got %q, %v", got, err)
	}
	c := f.calls[0]
	want := []string{"--extra-experimental-features", "nix-command flakes", "build", "--no-link", "--print-out-paths", "x#y"}
	if c.Name != "nix" || !slices.Equal(c.Args, want) || c.Dir != "/src/proj" || !c.Stream {
		t.Errorf("ran %+v", c)
	}
	if _, err := Build(context.Background(), exit(1, "error: flake has no nixosConfigurations.y"), "", "x#y"); err == nil || !strings.Contains(err.Error(), "no nixosConfigurations") {
		t.Errorf("failed build: %v", err)
	}
	if _, err := Build(context.Background(), ok("\n"), "", "x#y"); err == nil {
		t.Error("no path: no error")
	}
}

func TestSystem(t *testing.T) {
	f := ok(sysA + "\n" + sysA + "\nsystem-41-link\n")
	s, err := Host{Dest: "myapp-vm", Run: f}.System(context.Background())
	if err != nil || s != (System{Current: sysA, Profile: sysA, Generation: 41}) {
		t.Fatalf("got %+v, %v", s, err)
	}
	if args := f.calls[0].Args; args[len(args)-1] != "sh -c 'readlink -f /run/current-system; readlink -e /nix/var/nix/profiles/system || echo; readlink /nix/var/nix/profiles/system || echo'" {
		t.Errorf("remote command %q", args[len(args)-1])
	}
	s, err = Host{Dest: "myapp-vm", Run: ok(sysA + "\n" + sysB + "\n/nix/store/odd\n")}.System(context.Background())
	if err != nil || s.Profile != sysB || s.Generation != 0 {
		t.Errorf("boot pending: %+v, %v", s, err)
	}
	s, err = Host{Dest: "myapp-vm", Run: ok(sysA + "\n\n\n")}.System(context.Background())
	if err != nil || s != (System{Current: sysA}) {
		t.Errorf("no profile: %+v, %v", s, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("\n")}).System(context.Background()); err == nil {
		t.Error("empty output: no error")
	}
}

func TestCopy(t *testing.T) {
	f := ok("")
	if err := (Host{Dest: "kest@myapp-vm", Run: f}).Copy(context.Background(), sysB); err != nil {
		t.Fatal(err)
	}
	c := f.calls[0]
	want := []string{"--extra-experimental-features", "nix-command flakes", "copy", "--no-check-sigs", "--to", "ssh-ng://kest@myapp-vm", sysB}
	if c.Name != "nix" || !slices.Equal(c.Args, want) || c.Env["NIX_SSHOPTS"] != "-o BatchMode=yes -o ConnectTimeout=10" || !c.Stream {
		t.Errorf("ran %+v", c)
	}
	if err := (Host{Dest: "-oProxyCommand=x", Run: f}).Copy(context.Background(), sysB); err == nil || len(f.calls) != 1 {
		t.Errorf("option-like dest: %v", err)
	}
}

func TestDiffClosures(t *testing.T) {
	f := ok("myapp: 1.6.0 \x1b[33;1m→\x1b[0m 1.7.0\n")
	got, err := Host{Dest: "myapp-vm", Run: f}.DiffClosures(context.Background(), sysB)
	if err != nil || got != "myapp: 1.6.0 → 1.7.0\n" {
		t.Errorf("got %q, %v", got, err)
	}
	if args := f.calls[0].Args; args[len(args)-1] != "/run/current-system/sw/bin/nix --extra-experimental-features nix-command store diff-closures /run/current-system "+sysB {
		t.Errorf("remote command %q", args[len(args)-1])
	}
}

func TestDryActivate(t *testing.T) {
	f := ok("would restart the following units: myapp.service\n")
	got, err := Host{Dest: "myapp-vm", Run: f}.DryActivate(context.Background(), sysB)
	if err != nil || !strings.Contains(got, "myapp.service") {
		t.Fatalf("got %q, %v", got, err)
	}
	remote := f.calls[0].Args[len(f.calls[0].Args)-1]
	if !strings.HasPrefix(remote, "sh -c 'sudo -n /run/current-system/sw/bin/systemd-run --unit=kest-dry-activate ") ||
		!strings.HasSuffix(remote, sysB+"/bin/switch-to-configuration dry-activate 2>&1'") {
		t.Errorf("remote command %q", remote)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: f}).DryActivate(context.Background(), "/tmp/x; rm -rf /"); err == nil || len(f.calls) != 1 {
		t.Errorf("non-store path: %v", err)
	}
	failed := exit(1, "")
	failed.out.Stdout = "sudo: a password is required\n"
	if _, err := (Host{Dest: "myapp-vm", Run: failed}).DryActivate(context.Background(), sysB); err == nil || !strings.Contains(err.Error(), "a password is required") {
		t.Errorf("failure: %v", err)
	}
}

func TestGenerations(t *testing.T) {
	f := ok("system-9-link " + sysA + "\nsystem-10-link " + sysB + "\n")
	gens, err := Host{Dest: "myapp-vm", Run: f}.Generations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []Generation{{9, sysA}, {10, sysB}}; !slices.Equal(gens, want) {
		t.Errorf("generations %v, want %v", gens, want)
	}
	if gens, err := (Host{Dest: "myapp-vm", Run: ok("")}).Generations(context.Background()); err != nil || len(gens) != 0 {
		t.Errorf("no profile: %v, %v", gens, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("system-x-link " + sysA + "\n")}).Generations(context.Background()); err == nil {
		t.Error("garbage: no error")
	}
}

func TestEvalOutPath(t *testing.T) {
	f := ok(sysB)
	got, err := EvalOutPath(context.Background(), f, "/src/proj", "/src/proj/nixos", "myapp-vm")
	if err != nil || got != sysB {
		t.Fatalf("got %q, %v", got, err)
	}
	c := f.calls[0]
	want := []string{"--extra-experimental-features", "nix-command flakes", "eval", "--no-write-lock-file", "--raw", `/src/proj/nixos#nixosConfigurations."myapp-vm".config.system.build.toplevel.outPath`}
	if c.Name != "nix" || !slices.Equal(c.Args, want) || c.Dir != "/src/proj" {
		t.Errorf("ran %+v", c)
	}
	if _, err := EvalOutPath(context.Background(), ok("«derivation»"), "", "x", "y"); err == nil {
		t.Error("no store path: no error")
	}
	if _, err := EvalOutPath(context.Background(), exit(1, "error: attribute 'y' missing"), "", "x", "y"); err == nil || !strings.Contains(err.Error(), "attribute 'y' missing") {
		t.Errorf("failed eval: %v", err)
	}
}

func TestEvalRelease(t *testing.T) {
	f := ok(`{"release":"26.11","revision":null,"version":"26.11pre-git"}`)
	got, err := EvalRelease(context.Background(), f, "/src/proj", "/src/proj/nixos", "myapp-vm")
	if err != nil || got != (Release{Release: "26.11", Version: "26.11pre-git"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	args := strings.Join(f.calls[0].Args, " ")
	if !strings.Contains(args, `eval --no-write-lock-file --json /src/proj/nixos#nixosConfigurations."myapp-vm".config.system.nixos --apply`) {
		t.Errorf("ran %s", args)
	}
	if _, err := EvalRelease(context.Background(), ok("{}"), "", "x", "y"); err == nil {
		t.Error("no release: no error")
	}
}

func TestHostRelease(t *testing.T) {
	f := ok("\"26.11\"\n26.11.20261201.abc1234\n{\"nixosVersion\":\"26.11.20261201.abc1234\",\"nixpkgsRevision\":\"abc1234\"}\n")
	got, err := Host{Dest: "myapp-vm", Run: f}.Release(context.Background())
	if err != nil || got != (Release{Release: "26.11", Version: "26.11.20261201.abc1234", Revision: "abc1234"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if c := f.calls[0]; c.Name != "ssh" || !strings.Contains(strings.Join(c.Args, " "), "/run/current-system/etc/os-release") {
		t.Errorf("ran %+v", c)
	}
	// No nixos-version in the system: the release without a revision.
	got, err = Host{Dest: "myapp-vm", Run: ok("26.11\n26.11.20261201.abc1234\n\n")}.Release(context.Background())
	if err != nil || got.Revision != "" || got.Version != "26.11.20261201.abc1234" {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: ok("\n")}).Release(context.Background()); err == nil {
		t.Error("no os-release: no error")
	}
}
