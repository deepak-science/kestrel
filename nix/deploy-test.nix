# VM test for `kest deploy` on a nixos: deploy: a client builds a system, copies
# it to a host over SSH, switches the host through the activator, confirms over
# a new connection and writes the record; a deploy of another name is refused
# until --take-over. Then --boot installs a system for the next boot only, and
# --rollback moves the host back through its profile's generations, and diff
# --save keeps a system that deploy --saved switches to.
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
    base = nodes.host.system.build.toplevel;
    next = "${base}/specialisation/next";
    # As in the diff test: a flake with no inputs, whose systems wrap `next` (app)
    # and the host's own system (base), so the copy, the switch and the checks are
    # real and only the build stands in.
    wrap = attr: sys: ''
      nixosConfigurations.${attr}.config.system.build.toplevel = derivation {
        name = "nixos-system-${attr}";
        system = "${pkgs.stdenv.hostPlatform.system}";
        builder = "${pkgs.busybox}/bin/sh";
        args = [ "-c" '''
          PATH=${pkgs.busybox}/bin
          mkdir -p $out/bin $out/etc/kest
          cp ${sys}/etc/kest/host.json $out/etc/kest/host.json
          ln -s ${sys}/etc/os-release $out/etc/os-release
          ln -s ${sys}/sw $out/sw
          printf '#!/bin/sh\nexec ${sys}/bin/switch-to-configuration "$@"\n' > $out/bin/switch-to-configuration
          chmod +x $out/bin/switch-to-configuration
        ''' ];
      };
      # What kest versions evaluates: the release of the system it wraps.
      nixosConfigurations.${attr}.config.system.nixos = {
        release = "${nodes.host.system.nixos.release}";
        version = "${nodes.host.system.nixos.version}";
      };
    '';
    flake = pkgs.writeText "flake.nix" ''
      {
        outputs = { self }: {
          ${wrap "app" next}
          ${wrap "base" base}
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
        system.extraDependencies = [ base ];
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
        # The VM boots its kernel directly; a GRUB install onto its test disk fails, and --boot runs one.
        boot.loader.grub.enable = false;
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

      def deploy(name, *flags, attr="app", verb="deploy"):
          client.succeed("cp ${kestconfig "app"} /root/proj/.kestconfig")
          if name != "app":
              client.succeed(f"sed -i 's/^  app:$/  {name}:/' /root/proj/.kestconfig")
          client.succeed(f"sed -i 's/nixos#app$/nixos#{attr}/' /root/proj/.kestconfig")
          force = ["--force"] if verb == "deploy" else []
          cmd = " ".join(["timeout 300 kest", verb, name, *force, *flags])
          status, out = client.execute(f"cd /root/proj && HOME=/root {cmd} 2>&1")
          if status == 124:
              print(host.execute("cat /var/lib/kest/switch.log; systemctl status kest-switch.service; ps -ef")[1])
          return status, out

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

      def current():
          return host.succeed("readlink -f /run/current-system").strip()

      def profile():
          link = host.succeed("readlink /nix/var/nix/profiles/system").strip()
          return int(link.removeprefix("system-").removesuffix("-link")), host.succeed("readlink -f /nix/var/nix/profiles/system").strip()

      new_gen, new_path = profile()

      with subtest("--rollback with no earlier generation is refused before anything changes"):
          before = host.succeed("cat /var/lib/kest/record.json")
          status, out = deploy("renamed", "--rollback")
          assert status != 0, out
          assert f"no generation before {new_gen} holds another system" in out, out
          assert host.succeed("cat /var/lib/kest/record.json") == before

      with subtest("--boot installs a system for the next boot and leaves the running one"):
          status, out = deploy("renamed", "--boot", attr="base")
          assert status == 0, out
          assert "awaiting-confirm" not in out and "kest-healthy" not in out, out
          assert current() == nxt
          boot_gen, boot_path = profile()
          assert boot_gen > new_gen and boot_path != new_path, (boot_gen, boot_path)
          assert f"app-vm boots {boot_path} from its next reboot" in out, out
          sw = json.loads(host.succeed("cat /var/lib/kest/switch.json"))
          assert sw["outcome"] == "switched" and sw["activation"] == "boot", sw
          rec = record()
          assert rec["result"] == "ok" and rec["activation"] == "boot", rec
          assert rec["store_path"] == boot_path and rec["generation"] == boot_gen, rec
          status, out = client.execute("cd /root/proj && HOME=/root kest drift renamed 2>&1")
          assert status == 0 and "CLEAN (reboot pending)" in out, out

      with subtest("--rollback moves the profile back to the previous generation, through the checks and the confirm"):
          status, out = deploy("renamed", "--rollback")
          assert status == 0, out
          assert f"rolling app-vm back to generation {new_gen}" in out and "a rollback never restores data" in out, out
          assert "kest-activate: confirmed" in out, out
          assert profile() == (new_gen, new_path)
          assert current() == nxt
          rec = record()
          assert rec["result"] == "ok" and rec["activation"] == "switch", rec
          assert rec["store_path"] == new_path and rec["generation"] == new_gen, rec
          assert rec["flags"]["rollback"] == new_gen and rec["fingerprint"] == "" and rec["commit"] == "", rec
          listed = client.succeed("cd /root/proj && HOME=/root kest deploy --changed=applied --list 2>/dev/null")
          assert listed.split() == ["renamed"], "a rolled-back host not selected"

      with subtest("--rollback switches a live system back"):
          status, out = deploy("renamed", attr="base")
          assert status == 0, out
          base_gen, base_path = profile()
          assert base_path == boot_path and current() != nxt
          status, out = deploy("renamed", "--rollback")
          assert status == 0, out
          assert profile() == (new_gen, new_path)
          assert current() == nxt
          host.succeed("systemctl cat app.service | grep -q 'sleep 1000000'")

      with subtest("--rollback and --boot are refused in a batch"):
          status, out = client.execute("cd /root/proj && HOME=/root kest deploy --all --force --rollback 2>&1")
          assert status != 0 and "--rollback needs one named deploy" in out, out
          status, out = client.execute("cd /root/proj && HOME=/root kest deploy --all --force --boot 2>&1")
          assert status != 0 and "--boot needs one named deploy" in out, out

      saved_root = "/nix/var/nix/gcroots/kest/saved"
      saved_file = "/root/proj/.kest/saved/renamed.json"

      with subtest("diff --save writes the saved diff and roots its path on the host"):
          status, out = deploy("renamed", "--save", attr="base", verb="diff")
          assert status == 0, out
          saved = json.loads(client.succeed(f"cat {saved_file}"))
          assert saved["store_path"] == boot_path and saved["deploy"] == "renamed", saved
          assert saved["machine_id"] == host.succeed("cat /etc/machine-id").strip(), saved
          assert saved["fingerprint"].startswith("v1-"), saved
          assert host.succeed(f"readlink {saved_root}").strip() == boot_path
          assert f"kest deploy renamed --saved switches to it" in out, out

      with subtest("deploy --saved refuses another host's saved diff, or one whose path is gone"):
          before = host.succeed("cat /var/lib/kest/record.json")
          other_id = "f" * 32
          client.succeed(f"sed 's/\"machine_id\": \"[^\"]*\"/\"machine_id\": \"{other_id}\"/' {saved_file} > /root/other.json")
          status, out = deploy("renamed", "--saved=/root/other.json", attr="base")
          assert status != 0 and "the saved diff is for the host with machine-id" in out, out
          gone = "/nix/store/" + "a" * 32 + "-nixos-system-gone"
          client.succeed(f"sed 's|\"store_path\": \"[^\"]*\"|\"store_path\": \"{gone}\"|' {saved_file} > /root/gone.json")
          status, out = deploy("renamed", "--saved=/root/gone.json", attr="base")
          assert status != 0 and "saved path is gone from the host, run diff --save again" in out, out
          assert host.succeed("cat /var/lib/kest/record.json") == before
          assert host.succeed(f"readlink {saved_root}").strip() == boot_path

      with subtest("deploy --saved switches to the saved path without building, and the activator drops the root"):
          status, out = deploy("renamed", "--saved", attr="base")
          assert status == 0, out
          assert "kest-activate: dropped the saved root" in out, out
          host.fail(f"test -L {saved_root}")
          rec = record()
          assert rec["result"] == "ok" and rec["store_path"] == boot_path, rec
          assert rec["fingerprint"] == saved["fingerprint"], rec

      with subtest("--saved is refused in a batch"):
          status, out = client.execute("cd /root/proj && HOME=/root kest deploy --all --force --saved 2>&1")
          assert status != 0 and "--saved needs one named deploy" in out, out
    '';
  }
)
