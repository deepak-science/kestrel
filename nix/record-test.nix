# VM test for `kest-activate record` over SSH: create, read, swap, a lost
# race against a second writer, and a caller without root.
{ pkgs, hostModule }:
let
  keys = import (pkgs.path + "/nixos/tests/ssh-keys.nix") pkgs;
in
pkgs.testers.runNixOSTest {
  name = "kest-activate-record";
  nodes = {
    client = { };
    host = {
      imports = [ hostModule ];
      services.openssh.enable = true;
      users.users.kest.openssh.authorizedKeys.keys = [ keys.snakeOilPublicKey ];
    };
  };
  testScript = ''
    import base64
    import hashlib
    import json
    import shlex

    start_all()
    host.wait_for_unit("sshd.service")
    client.wait_for_unit("multi-user.target")
    client.succeed(
        "install -m 600 ${keys.snakeOilPrivateKey} /root/key"
    )

    RECORD = "/var/lib/kest/record.json"
    ACTIVATE = "/run/current-system/sw/bin/kest-activate"

    def ssh(cmd, stdin=False):
        flags = "" if stdin else "-n "
        return (
            f"ssh {flags}-i /root/key -o BatchMode=yes -o StrictHostKeyChecking=no "
            f"-o UserKnownHostsFile=/dev/null -o ConnectTimeout=10 kest@host {shlex.quote(cmd)}"
        )

    def h(content):
        return "sha256:" + hashlib.sha256(content.encode()).hexdigest()

    def request(expected, content):
        return json.dumps({"expected": expected, "content": base64.b64encode(content.encode()).decode()})

    def record(expected, content, sudo=True):
        """Swaps over SSH and returns the exit code and the parsed result."""
        cmd = f"sudo -n {ACTIVATE} record" if sudo else f"{ACTIVATE} record"
        status, out = client.execute(f"printf %s {shlex.quote(request(expected, content))} | {ssh(cmd, stdin=True)}")
        return status, (json.loads(out) if out.strip() else None)

    def read_raw(sudo=True):
        """Reads the record as kest does, over SSH through `record --read`."""
        cmd = f"sudo -n {ACTIVATE} record --read" if sudo else f"{ACTIVATE} record --read"
        status, out = client.execute(ssh(cmd))
        return status, (json.loads(out) if out.strip() else None)

    def read():
        """The record's content, or None when there is none; checks the hash."""
        status, res = read_raw()
        assert status == 0, (status, res)
        if res["hash"] == "":
            assert res["content"] == "", res
            return None
        content = base64.b64decode(res["content"]).decode()
        assert res["hash"] == h(content), res
        return content

    def inode():
        return host.succeed(f"stat -c %i {RECORD}").strip()

    client.succeed(ssh("true"))

    with subtest("no record: read reports none, an empty expected hash creates it"):
        assert read_raw() == (0, {"content": "", "hash": ""}), read_raw()
        status, res = record("", "v1")
        assert status == 0 and res == {"swapped": True, "hash": h("v1")}, (status, res)
        assert read() == "v1"

    with subtest("root-only reads and writes"):
        assert host.succeed(f"stat -c '%U %G %a' {RECORD}").strip() == "root root 600"
        client.fail(ssh(f"cat {RECORD}"))
        status, res = read_raw(sudo=False)
        assert status == 1 and res is None, (status, res)
        status, res = record(h("v1"), "not-root", sudo=False)
        assert status == 1 and res is None, (status, res)
        assert read() == "v1"

    with subtest("a swap from the hash kest read replaces the file by rename"):
        before = inode()
        _, seen = read_raw()
        status, res = record(seen["hash"], "v2")
        assert status == 0 and res == {"swapped": True, "hash": h("v2")}, (status, res)
        assert read() == "v2"
        assert inode() != before, "record.json rewritten in place"
        assert host.succeed(f"stat -c '%U %G %a' {RECORD}").strip() == "root root 600"
        host.fail("ls -A /var/lib/kest | grep -q '^\\.record\\.json\\.'")

    with subtest("lost race: a second writer swaps between read and swap"):
        _, seen = read_raw()
        theirs = request(seen["hash"], "theirs")
        host.succeed(f"printf %s {shlex.quote(theirs)} | {ACTIVATE} record")
        status, res = record(seen["hash"], "ours")
        assert status == 3 and res == {"swapped": False, "hash": h("theirs")}, (status, res)
        assert read() == "theirs"

    with subtest("an empty expected hash loses to an existing record"):
        status, res = record("", "fresh")
        assert status == 3 and res == {"swapped": False, "hash": h("theirs")}, (status, res)
        assert read() == "theirs"

    with subtest("a record removed since it was read"):
        _, seen = read_raw()
        host.succeed(f"rm {RECORD}")
        status, res = record(seen["hash"], "ours")
        assert status == 3 and res == {"swapped": False, "hash": ""}, (status, res)
        assert read() is None
  '';
}
