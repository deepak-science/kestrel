# VM test for `kest deploy` on a nixos: deploy: a client builds a system, copies
# it to a host over SSH, switches the host through the activator, confirms over
# a new connection and writes the record; a deploy of another name is refused
# until --take-over.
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
    next = "${nodes.host.system.build.toplevel}/specialisation/next";
    # As in the diff test: a flake with no inputs, whose system wraps `next`, so
    # the copy, the switch and the checks are real and only the build stands in.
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
              ln -s ${next}/etc/os-release $out/etc/os-release
              ln -s ${next}/sw $out/sw
              printf '#!/bin/sh\nexec ${next}/bin/switch-to-configuration "$@"\n' > $out/bin/switch-to-configuration
              chmod +x $out/bin/switch-to-configuration
            ''' ];
          };
          # What kest versions evaluates: the release of the system it wraps.
          nixosConfigurations.app.config.system.nixos = {
            release = "${nodes.host.system.nixos.release}";
            version = "${nodes.host.system.nixos.version}";
          };
        };
      }
    '';
    kestconfig =
      name:
      pkgs.writeText "kestconfig-${name}" ''
        project: shop
        targets:
          app-vm:
            host: host
        deploys:
          ${name}:
            nixos: nixos#app
            target: app-vm
      '';
  in
  {
    name = "kest-deploy";
    nodes = {
      client = {
        environment.systemPackages = [
          kest
          pkgs.busybox
          # kest asks git whether the flake is in a work tree.
          pkgs.git
        ];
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
        kest.checks.units = [ "app.service" ];
        systemd.services.app = {
          wantedBy = [ "multi-user.target" ];
          serviceConfig.ExecStart = "${pkgs.coreutils}/bin/sleep infinity";
        };
        specialisation.next.configuration.systemd.services.app.serviceConfig.ExecStart =
          pkgs.lib.mkForce "${pkgs.coreutils}/bin/sleep 1000000";
      };
    };
    testScript = ''
      import json

      start_all()
      host.wait_for_unit("sshd.service")
      client.wait_for_unit("multi-user.target")
      client.succeed("install -m 600 ${keys.snakeOilPrivateKey} /root/key")
      client.succeed("mkdir -p /root/proj/nixos")
      client.succeed("cp ${flake} /root/proj/nixos/flake.nix")
      host.wait_for_unit("app.service")
      nxt = host.succeed("readlink -f ${next}").strip()

      def deploy(name, *flags):
          client.succeed("cp ${kestconfig "app"} /root/proj/.kestconfig")
          if name != "app":
              client.succeed(f"sed -i 's/^  app:$/  {name}:/' /root/proj/.kestconfig")
          cmd = " ".join(["kest deploy", name, "--force", *flags])
          return client.execute(f"cd /root/proj && HOME=/root {cmd} 2>&1")

      def record():
          return json.loads(host.succeed("cat /var/lib/kest/record.json"))

      with subtest("deploy switches the host, confirms, and records ok"):
          status, out = deploy("app")
          assert status == 0, out
          assert "app → app-vm (host)" in out, out
          assert "kest-activate: confirmed" in out, out
          assert host.succeed("readlink -f /run/current-system").strip() == nxt
          host.succeed("systemctl cat app.service | grep -q 'sleep 1000000'")
          sw = json.loads(host.succeed("cat /var/lib/kest/switch.json"))
          assert sw["state"] == "done" and sw["outcome"] == "switched", sw
          new = sw["to"]
          assert f"app: app-vm switched to {new}" in out, out
          assert host.succeed("readlink -f /nix/var/nix/profiles/system").strip() == new
          rec = record()
          assert rec["result"] == "ok" and rec["deploy"] == "app" and rec["project"] == "shop", rec
          assert rec["store_path"] == new and rec["activation"] == "switch" and rec["generation"] >= 1, rec
          host.fail("systemctl status kest-switch.service")
          assert host.succeed("stat -c %a /var/lib/kest/record.json").strip() == "600"

      with subtest("status --records and --changed=applied read the record back"):
          def kest(args):
              return client.succeed(f"cd /root/proj && HOME=/root kest {args} 2>/dev/null")

          rows = json.loads(kest("status app --records --json"))["rows"]
          row = next(r for r in rows if r["kind"] == "deploy" and r["name"] == "app")
          assert row["last_apply"]["value"] == "ok" and row["changed"]["value"] == "no", row
          assert kest("deploy --changed=applied --list").strip() == "", "selected with nothing changed"
          client.succeed("echo '# edited' >> /root/proj/nixos/flake.nix")
          assert kest("deploy --changed=applied --list").split() == ["app"], "flake edit not selected"
          client.succeed("cp ${flake} /root/proj/nixos/flake.nix")

      # The wrapper's switch runs next's, which makes /run/current-system next itself:
      # the host runs next and its profile boots the wrapper, the system the flake evaluates to.
      with subtest("drift reads the profile's system as a pending reboot, and drifts once the flake evaluates to another"):
          status, out = client.execute("cd /root/proj && HOME=/root kest drift app 2>&1")
          assert status == 0, out
          assert "CLEAN (reboot pending)" in out and f"the host runs {nxt}" in out, out
          client.succeed("sed -i 's/nixos-system-app/nixos-system-app-next/' /root/proj/nixos/flake.nix")
          status, out = client.execute("cd /root/proj && HOME=/root kest drift app 2>&1")
          assert status == 2, out
          assert "DRIFT" in out and f"running   {nxt}" in out and f"profile   {new}" in out, out
          assert f"the running system is not the one the record names ({new}): changed outside kest" in out, out
          client.succeed("cp ${flake} /root/proj/nixos/flake.nix")

      with subtest("versions reads the running release and evaluates the flake's"):
          doc = json.loads(kest("versions app --json"))
          row = doc["deploys"]["nixos"][0]
          assert row["deploy"] == "app" and not row.get("errors"), row
          assert row["running"]["release"] == "${nodes.host.system.nixos.release}", row
          assert row["running"]["version"] == row["evaluated"]["version"] == "${nodes.host.system.nixos.version}", row

      with subtest("another deploy name is refused before anything changes"):
          before = host.succeed("cat /var/lib/kest/record.json")
          status, out = deploy("renamed")
          assert status != 0, out
          assert "host app-vm is deployed by shop/app; --take-over makes it this deploy's" in out, out
          assert host.succeed("cat /var/lib/kest/record.json") == before

      with subtest("--take-over makes it that deploy's"):
          status, out = deploy("renamed", "--take-over")
          assert status == 0, out
          rec = record()
          assert rec["result"] == "ok" and rec["deploy"] == "renamed", rec
          assert rec["previous_owner"] == {"project": "shop", "deploy": "app"}, rec
          assert rec["last_ok"] is None, rec
    '';
  }
)
