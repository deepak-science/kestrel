# VM test for `kest diff` on a nixos: deploy: a client builds a system, copies
# it to a host over SSH, and shows the closure diff and dry-activate, with the
# host left running what it ran.
{
  pkgs,
  hostModule,
  kest,
}:
let
  keys = import (pkgs.path + "/nixos/tests/ssh-keys.nix") pkgs;
in
pkgs.testers.runNixOSTest (
  { nodes, ... }:
  let
    # The host's own specialisation, so dry-activate runs a real switch-to-configuration.
    next = "${nodes.host.system.build.toplevel}/specialisation/next";
    # A flake with no inputs builds offline. Its system wraps `next`: the copy and
    # dry-activate are real, and only the build is a stand-in for evaluating NixOS.
    flake = pkgs.writeText "flake.nix" ''
      {
        outputs = { self }: {
          nixosConfigurations.app.config.system.build.toplevel = derivation {
            name = "nixos-system-app";
            system = "${pkgs.stdenv.hostPlatform.system}";
            builder = "${pkgs.busybox}/bin/sh";
            args = [ "-c" '''
              PATH=${pkgs.busybox}/bin
              mkdir -p $out/bin $out/etc/kest
              cp ${next}/etc/kest/host.json $out/etc/kest/host.json
              printf '#!/bin/sh\nexec ${next}/bin/switch-to-configuration "$@"\n' > $out/bin/switch-to-configuration
              chmod +x $out/bin/switch-to-configuration
            ''' ];
          };
        };
      }
    '';
    kestconfig = pkgs.writeText "kestconfig" ''
      targets:
        app-vm:
          host: host
      deploys:
        app:
          nixos: nixos#app
          target: app-vm
    '';
  in
  {
    name = "kest-diff";
    nodes = {
      client = {
        environment.systemPackages = [
          kest
          pkgs.busybox
          # kest asks git whether the flake is in a work tree.
          pkgs.git
        ];
        # The stand-in builder runs a store path it doesn't declare as an input.
        nix.settings.sandbox = false;
        nix.settings.experimental-features = [
          "nix-command"
          "flakes"
        ];
        system.extraDependencies = [ next ];
        programs.ssh.extraConfig = ''
          Host host
            User kest
            IdentityFile /root/key
            StrictHostKeyChecking no
            UserKnownHostsFile /dev/null
        '';
      };
      host = {
        imports = [ hostModule ];
        services.openssh.enable = true;
        users.users.kest.openssh.authorizedKeys.keys = [ keys.snakeOilPublicKey ];
        systemd.services.app = {
          wantedBy = [ "multi-user.target" ];
          serviceConfig.ExecStart = "${pkgs.coreutils}/bin/sleep infinity";
        };
        specialisation.next.configuration.systemd.services.app.serviceConfig.ExecStart =
          pkgs.lib.mkForce "${pkgs.coreutils}/bin/sleep 1000000";
      };
    };
    testScript = ''
      start_all()
      host.wait_for_unit("sshd.service")
      client.wait_for_unit("multi-user.target")
      client.succeed("install -m 600 ${keys.snakeOilPrivateKey} /root/key")
      client.succeed("mkdir -p /root/proj/nixos")
      client.succeed("cp ${flake} /root/proj/nixos/flake.nix")
      client.succeed("cp ${kestconfig} /root/proj/.kestconfig")
      host.wait_for_unit("app.service")
      before = host.succeed("readlink -f /run/current-system").strip()
      app_pid = host.succeed("systemctl show -P MainPID app.service").strip()

      with subtest("diff builds, copies, and shows the closure diff and dry-activate"):
          status, out = client.execute("cd /root/proj && HOME=/root kest diff app 2>/tmp/stderr")
          err = client.succeed("cat /tmp/stderr")
          assert status == 0, err
          assert "app → app-vm (host)" in err, err
          assert f"current  {before}" in out, out
          assert "would stop the following units: app.service" in out, out
          assert "would start the following units: app.service" in out, out
          assert "bash: 5" in out and " → ∅" in out, out
          new = [l.split()[1] for l in out.splitlines() if l.strip().startswith("new ")][0]
          host.succeed(f"test -x {new}/bin/switch-to-configuration")

      with subtest("the host still runs what it ran"):
          assert host.succeed("readlink -f /run/current-system").strip() == before
          # A test VM boots without a system profile, and diff must not set one.
          host.fail("test -e /nix/var/nix/profiles/system")
          assert host.succeed("systemctl show -P MainPID app.service").strip() == app_pid
          host.succeed("systemctl cat app.service | grep -q 'sleep infinity'")
          host.fail("systemctl status kest-dry-activate.service")
          host.fail("test -e /var/lib/kest/record.json")
    '';
  }
)
