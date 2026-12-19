# VM test for `kest-activate switch`: one switch per outcome, between
# specialisations of one host.
{ pkgs, hostModule }:
pkgs.testers.runNixOSTest {
  name = "kest-activate-switch";
  nodes.machine =
    { pkgs, ... }:
    let
      failingCheck = {
        http = "http://127.0.0.1:8081/";
        timeout = "5s";
      };
    in
    {
      imports = [ hostModule ];
      # On the base system, so every specialisation has it too.
      systemd.services.test-pre-switch = {
        serviceConfig.Type = "oneshot";
        script = ''
          echo ran >> /var/lib/pre-switch.log
          test ! -e /run/fail-pre-switch
        '';
        requiredBy = [ "kest-pre-switch.target" ];
        before = [ "kest-pre-switch.target" ];
      };
      specialisation = {
        good.configuration = {
          systemd.services.app = {
            wantedBy = [ "multi-user.target" ];
            serviceConfig.ExecStart = "${pkgs.busybox}/bin/busybox httpd -f -p 127.0.0.1:8080 -h ${pkgs.writeTextDir "index.html" "ok"}";
          };
          kest.checks = {
            units = [ "app.service" ];
            http = "http://127.0.0.1:8080/";
          };
        };
        badcheck.configuration.kest.checks = failingCheck;
        rollback.configuration.kest = {
          checks = failingCheck;
          rollbackOnFailure = true;
        };
        badunit.configuration.systemd.services.broken = {
          wantedBy = [ "multi-user.target" ];
          serviceConfig = {
            Type = "oneshot";
            ExecStart = "${pkgs.coreutils}/bin/false";
          };
        };
        # A listed unit that is down: Requires= would start it and pass.
        notrunning.configuration = {
          systemd.services.down.serviceConfig.ExecStart = "${pkgs.coreutils}/bin/sleep infinity";
          kest.checks.units = [ "down.service" ];
        };
      };
    };
  testScript = ''
    import json

    machine.wait_for_unit("multi-user.target")

    def path(p):
        return machine.succeed(f"readlink -f {p}").strip()

    base = path("/run/current-system")
    spec = {n: path(f"{base}/specialisation/{n}") for n in ["good", "badcheck", "rollback", "badunit", "notrunning"]}

    def switch(to, outcome, live):
        """Switch as kest does, and check the outcome and what runs after it."""
        before = path("/run/current-system")
        status, _ = machine.execute(
            "su kest -c 'sudo -n systemd-run --unit=kest-switch --collect --wait --quiet "
            f"{to}/sw/bin/kest-activate switch {to}'"
        )
        assert (status == 0) == (outcome == "switched"), f"exit {status} for {outcome}"
        rec = json.loads(machine.succeed("cat /var/lib/kest/switch.json"))
        assert rec["from"] == before and rec["to"] == to, rec
        assert rec["state"] == "done" and rec["outcome"] == outcome, rec
        assert path("/run/current-system") == live, "current-system"
        assert path("/nix/var/nix/profiles/system") == live, "system profile"
        # --collect unloads the unit whether or not it failed.
        machine.succeed("test \"$(systemctl show -p LoadState --value kest-switch.service)\" = not-found")

    def pre_switch_runs():
        return int(machine.succeed("wc -l < /var/lib/pre-switch.log").strip())

    with subtest("switched"):
        switch(spec["good"], "switched", spec["good"])
        machine.succeed("systemctl is-active app.service")
        assert pre_switch_runs() == 1

    with subtest("pre-switch-failed leaves the system as it was"):
        machine.succeed("touch /run/fail-pre-switch")
        switch(spec["badcheck"], "pre-switch-failed", spec["good"])
        machine.succeed("rm /run/fail-pre-switch")
        assert pre_switch_runs() == 2

    with subtest("checks-failed leaves the new system live"):
        switch(spec["badcheck"], "checks-failed", spec["badcheck"])
        assert pre_switch_runs() == 3

    with subtest("rolled-back under rollbackOnFailure"):
        switch(spec["rollback"], "rolled-back", spec["badcheck"])

    with subtest("switch-failed when a unit fails to start"):
        switch(spec["badunit"], "switch-failed", spec["badunit"])

    with subtest("checks-failed when a listed unit isn't active"):
        switch(spec["notrunning"], "checks-failed", spec["notrunning"])
        machine.fail("systemctl is-active down.service")
  '';
}
