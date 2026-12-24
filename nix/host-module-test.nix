# VM test for kest.nixosModules.host.
{ pkgs, hostModule }:
pkgs.testers.runNixOSTest {
  name = "kest-host-module";
  nodes = {
    default = {
      imports = [ hostModule ];
    };
    existing = {
      imports = [ hostModule ];
      users.users.deploy.isNormalUser = true;
      kest = {
        user = "deploy";
        createUser = false;
      };
    };
    sudors = {
      imports = [ hostModule ];
      security.sudo-rs.enable = true;
    };
  };
  testScript = ''
    import json

    start_all()

    for machine, user in [(default, "kest"), (existing, "deploy"), (sudors, "kest")]:
        machine.wait_for_unit("multi-user.target")

        def as_user(cmd):
            return f"su {user} -c {cmd!r}"

        with subtest(f"{machine.name}: kest-activate version"):
            out = machine.succeed(as_user("kest-activate version"))
            assert json.loads(out) == {"protocol": 1, "features": ["switch-boot", "switch-generation", "save"]}, out
            machine.fail(as_user("kest-activate nope"))

        with subtest(f"{machine.name}: login shell"):
            machine.succeed(as_user("true"))
            shell = machine.succeed(f"getent passwd {user} | cut -d: -f7").strip()
            assert not shell.endswith("nologin"), shell

        with subtest(f"{machine.name}: sudo rule"):
            machine.succeed(as_user("sudo -n /run/current-system/sw/bin/kest-activate version"))
            machine.succeed(as_user("sudo -n systemd-run --wait --collect true"))
            machine.fail(as_user("sudo -n true"))
            machine.fail(as_user("sudo -n id"))

        with subtest(f"{machine.name}: nix trust"):
            out = machine.succeed(as_user(
                "nix --extra-experimental-features nix-command store info --store daemon --json"
            ))
            assert json.loads(out).get("trusted") == 1, out

        with subtest(f"{machine.name}: state directories"):
            machine.succeed("test -d /var/lib/kest")
            machine.succeed("test -d /nix/var/nix/gcroots/kest")
            machine.succeed("test \"$(stat -c %U /var/lib/kest)\" = root")

    existing.succeed("id deploy")
    existing.fail("id kest")
    sudors.succeed("sudo --version | grep -q sudo-rs")
  '';
}
