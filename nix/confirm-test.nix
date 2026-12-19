# VM test for confirm-or-revert over SSH: a client confirms a switch on a
# fresh connection, then switches the host to a system whose firewall shuts
# SSH out, can't confirm, and the host reverts on its own.
{ pkgs, hostModule }:
let
  keys = import (pkgs.path + "/nixos/tests/ssh-keys.nix") pkgs;
in
pkgs.testers.runNixOSTest {
  name = "kest-activate-confirm";
  nodes = {
    client = { };
    host = {
      imports = [ hostModule ];
      services.openssh.enable = true;
      users.users.kest.openssh.authorizedKeys.keys = [ keys.snakeOilPublicKey ];
      kest.confirmTimeout = "15s";
      specialisation = {
        next.configuration = { };
        lockout.configuration.services.openssh.openFirewall = false;
      };
    };
  };
  testScript = ''
    import json
    import shlex

    start_all()
    host.wait_for_unit("sshd.service")
    client.wait_for_unit("multi-user.target")
    client.succeed(
        "install -m 600 ${keys.snakeOilPrivateKey} /root/key"
    )

    def ssh(cmd, timeout=10):
        return (
            f"ssh -n -i /root/key -o BatchMode=yes -o StrictHostKeyChecking=no "
            f"-o UserKnownHostsFile=/dev/null -o ConnectTimeout={timeout} kest@host {shlex.quote(cmd)}"
        )

    def path(p):
        return host.succeed(f"readlink -f {p}").strip()

    def start(to):
        client.succeed(ssh(
            f"sudo -n /run/current-system/sw/bin/systemd-run --unit=kest-switch --collect --quiet "
            f"{to}/sw/bin/kest-activate switch {to}"
        ))

    def record():
        return json.loads(client.succeed(ssh("cat /var/lib/kest/switch.json")))

    def ended():
        host.wait_until_succeeds("test \"$(systemctl show -p LoadState --value kest-switch.service)\" = not-found", timeout=120)

    base = path("/run/current-system")
    nxt = path(f"{base}/specialisation/next")
    lockout = path(f"{base}/specialisation/lockout")
    client.succeed(ssh("true"))

    with subtest("confirmed over a new connection"):
        start(nxt)
        client.wait_until_succeeds(ssh("grep -q '\"state\":\"awaiting-confirm\"' /var/lib/kest/switch.json"), timeout=60)
        out = client.succeed(ssh(f"sudo -n /run/current-system/sw/bin/kest-activate confirm {nxt}"))
        assert json.loads(out)["outcome"] == "switched", out
        ended()
        rec = record()
        assert rec["state"] == "done" and rec["outcome"] == "switched", rec
        assert path("/run/current-system") == nxt

    with subtest("a switch that shuts SSH out is reverted"):
        start(lockout)
        host.wait_until_succeeds("grep -q '\"state\":\"awaiting-confirm\"' /var/lib/kest/switch.json", timeout=60)
        client.fail(ssh("true", timeout=3))
        ended()
        assert path("/run/current-system") == nxt, "current-system"
        assert path("/nix/var/nix/profiles/system") == nxt, "system profile"
        client.wait_until_succeeds(ssh("true", timeout=3), timeout=60)
        rec = record()
        assert rec["from"] == nxt and rec["to"] == lockout, rec
        assert rec["state"] == "done" and rec["outcome"] == "reverted", rec
  '';
}
