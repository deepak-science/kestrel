# NixOS host deploys — design

Status: **proposal, not agreed.** Nothing here is built. It sketches how kest
could deploy an app that ships as a NixOS host configuration instead of as
Kubernetes objects. Open questions, each with a recommended default, are at the
end.

## Problem

Some apps run as their own NixOS VM rather than on a cluster. The motivating
case is a single-purpose app VM whose NixOS configuration lives in a flake in
the same repo as the `.kestconfig`. That repo deploys it in three pieces today,
and kest drives only two of them:

| Piece | Owned by | Run as |
|---|---|---|
| The VM shell, its first disk and its backup job | a terraform root (a hypervisor provider) | `kest plan` / `kest apply` |
| The route into the VM from the cluster's ingress | a manifest deploy | `kest deploy` |
| Everything inside the guest: the app, its NixOS module, units, firewall | the flake (`nixosConfigurations.<host>`) | `nixos-rebuild switch --flake .#<host> --target-host <host> --sudo`, by hand |

How the root and the flake fit together today:

- The root uploads a disk image built from the flake
  (`nix build .#nixosConfigurations.<host>.config.system.build.images.qemu-efi`)
  and creates the VM from it. The upload has `ignore_changes`, so the image is
  read only on the first create. After first boot, `nixos-rebuild` owns the
  guest.
- Secrets reach the VM out of band. A `just` recipe reads them from a
  parameter store, writes them over SSH to root-only files the units read
  (`EnvironmentFile=`, systemd `LoadCredential=`), and restarts the units that
  read them. They never enter the Nix store.
- The guest config sets key-only SSH, passwordless sudo for `wheel`, and
  `wheel` as Nix trusted users, which is what `nixos-rebuild --target-host`
  needs to copy and activate unattended.

So the guest is the one piece of the app with no guards, no record, no
`--changed`, no drift check and no CI path. A rebuild from a dirty tree, or
from a laptop that is behind the default branch, leaves no trace.

## How it fits kest's model

kest has two kinds of thing today:

- **Roots** (`init`, `plan`, `apply`): terraform. State lives in the backend;
  kest keeps a local record of the last apply (`swoop` state, keyed by
  checkout).
- **Deploys** (`diff`, `deploy`): a `deploys:` entry with exactly one source
  (`chart:` or `manifests:`), which picks the executor (`config.DeployHelm`,
  `config.DeployManifest`), bound to one `targets:` entry. Records live next to
  what was deployed (a helm release's labels, a ConfigMap).

A NixOS host is a **deploy**, not a root:

- It is "apply this config to that place", with a desired state in git and a
  live state on the host. It has no plan/state split of its own. The NixOS
  system profile already holds what terraform state would hold: the current
  generation and the previous ones.
- `kest diff` / `kest deploy`, `--changed`, `drift`, `list`, `status`, the
  guards and kestci's posture carry over, with the exceptions listed under
  [Flags and config on a `nixos:` deploy](#flags-and-config-on-a-nixos-deploy).
- The VM shell stays a root. Terraform is good at "a VM with this disk,
  memory and NIC exists" and bad at "this software runs inside it".

So the proposal is a third deploy source, `nixos:`, beside `chart:` and
`manifests:`, and a target that names a host instead of a cluster.

```yaml
# .kestconfig (sketch)
targets:
  app-vm:
    host: myapp-vm            # an ssh destination: ~/.ssh/config Host, or user@host
deploys:
  myapp:
    nixos: nixos#myapp-vm     # flake ref, relative to the project root
    target: app-vm
  myapp-route:
    manifests: k8s-manifests/myapp
    target: my-cluster
```

- `nixos:` is a flake reference to one `nixosConfigurations` attribute,
  `<flake path>#<name>`. Exactly one of `chart:`, `manifests:` or `nixos:` is
  set, as today.
- A deploy's kind and its target's kind must agree (`nixos:` needs a `host:`
  target, `chart:` and `manifests:` a cluster one), checked by `Validate` and
  `kest doctor`.
- **One `nixos:` deploy per `host:` target.** A host has one system, and each
  `switch-to-configuration` replaces all of it, so two `nixos:` deploys to one
  host would undo each other and `drift` would report one of them as DRIFT
  forever. `Validate` refuses a second `nixos:` deploy on the same target, and
  `kest doctor` warns when two `host:` targets resolve to the same machine (the
  `/etc/machine-id` probe under [Where the switch runs](#where-the-switch-runs)).

### A `host:` target

A target sets `cluster:` or `host:`, not both. Every place that reads a target
today assumes a cluster, so each needs a rule:

| Where | With a `host:` target |
|---|---|
| `cluster`, `kubeconfig`, `snapshot`, `record_namespace` on the target | refused by `Validate`: they mean nothing on a host |
| `records` at the top level, on the target, or on the deploy | honoured, narrowest wins as for other deploys: `false` writes no record file on the host |
| top-level `record_namespace:` and `snapshot:` defaults | ignored for `nixos:` deploys, not refused: they are project-wide, and the project's cluster deploys still use them |
| `aws_account`, `region` on the target | honoured: they give deploy scripts an AWS profile, as on a cluster target |
| a `roots: <path>: target:` binding | refused: a binding makes the target's cluster the root's `KUBE_CTX`, and a host has none |
| `kest profile use <target>`, `kest exec` | refused, naming the target as a host. Both are slated for removal (roadmap, "Profiles go"), so they get no host behaviour |
| `kest use` | unaffected: it switches kube contexts and takes no target |
| `--target <name>` on `deploy`, `diff`, `list`, `status`, `drift`, `versions` | selects the host's one `nixos:` deploy, as it selects a cluster's deploys |
| `kest snapshot --target <name>` | skips a host target and says so |

### Deploy scripts

- A `nixos:` deploy runs only its own `deploy_scripts:` and
  `post_deploy_scripts:`. It **does not inherit `helm.deploy_scripts`**: those
  are the project's cluster scripts (migrations through
  `kubectl --context "$KUBE_CTX"` and the like), and running them on a host
  deploy would be wrong at best.
- Scripts get `KEST_DEPLOY`, `KEST_TARGET` and `KEST_SCRIPT_PHASE` as today,
  `KEST_HOST` (the SSH destination), and the AWS profile a target with
  `aws_account` resolves. `KUBE_CTX` and `KUBECONFIG` are not set. A script
  that calls `kubectl` anyway acts on the current context; the deploy guide
  says so, since kest can't tell what a script calls.

## Build and delivery

Four ways to get a new system onto the host:

| | How | Who builds | Rollback | Fit |
|---|---|---|---|---|
| **A. `nixos-rebuild --target-host`** | kest shells out to `nixos-rebuild switch --flake <ref> --target-host <host> --sudo` | the machine running kest | `--rollback` | least code; kest can't see between build and switch |
| **B. Build, copy, switch** | kest runs the three steps `nixos-rebuild` runs: `nix build` the toplevel, `nix copy --to ssh-ng://<host>`, then on the host `nix-env -p /nix/var/nix/profiles/system --set <path>` and `<path>/bin/switch-to-configuration switch` | the machine running kest | previous generation | kest knows the exact store path it switches to; more code |
| **C. deploy-rs / colmena as the executor** | kest shells out to `deploy` or `colmena apply` | either | deploy-rs's magic rollback | a second config schema and a second tool to install |
| **D. Replace the VM from a new image** | the root's image upload stops ignoring changes; a new image means a new VM | the machine running kest | the old image | immutable, but loses whatever state isn't on a separate disk |

**Recommended: B**, with A as the first cut if B's extra code isn't wanted yet.

- B is what `nixos-rebuild` does, split at the points kest needs: the store
  path is known before the switch, so it can be shown, saved, compared and
  recorded. That is what makes `diff --save` / `deploy --saved` possible
  (below); it doesn't by itself tie a deploy to an earlier diff.
- `nixos-rebuild` stays the break-glass path, and B leaves the host in the
  same state `nixos-rebuild` would: a new system generation and an activated
  config. A host deployed by kest can be rebuilt by hand and the other way
  round.
- C brings magic rollback (activation is undone unless a fresh SSH connection
  confirms it within a timeout), which is the strongest guard against locking
  yourself out. But deploy-rs and colmena each want their own node list, which
  would duplicate `targets:`. The rollback is worth copying (below), the tool
  isn't worth wrapping.
- D fits stateless hosts. An app VM with a database on its root disk loses it
  on replace, and every deploy becomes a terraform apply on the VM shell. It
  stays the way a host is born (the root's bootstrap image), not how it
  changes.

### Where the build runs

On the machine running kest (a laptop or the CI runner), never on the host:
single-purpose VMs are small, and a NixOS build can take more memory than the
app does. `nixos-rebuild --build-host` and remote builders are the user's
Nix configuration, not kest's; kest doesn't add a flag for them.

Building needs every flake input fetchable. An input from a private repo
needs credentials on the building machine, which matters most in CI (below).

### Copy

`nix copy --to ssh-ng://<host>` needs the SSH user to be a Nix trusted user on
the host, or the paths to be signed by a key the host trusts. The guest config
above already makes `wheel` trusted. kest documents the requirement and
`kest doctor` checks it (`nix store ping --store ssh-ng://<host>` plus a
trusted-user probe); kest doesn't sign paths.

### Where the switch runs

`switch-to-configuration` restarts every unit whose definition changed. If
kest itself runs on the host it is deploying (from a job runner unit on that
VM, or a self-hosted CI runner placed there to reach a LAN-only network), the
switch can kill the process doing the deploy before its checks, rollback or
record.

- **First cut (A):** refuse when the SSH destination is the local machine,
  by comparing the remote `/etc/machine-id` with the local one.
- **With B:** run the switch, the smoke checks, any rollback and the record
  write on the host inside one transient unit
  (`systemd-run --unit=kest-switch …`, one fixed name per host), and have kest wait on that
  unit and stream its journal. The deploy then survives the loss of kest's own
  process or SSH session, and the same unit is the natural home for
  confirm-or-revert (below). With this, deploying the local host is allowed.

## Diff, deploy, rollback, smoke checks

### `kest diff myapp` (the plan)

1. Build the toplevel. A deploy whose built path equals the host's
   `/run/current-system` stops here and reports **no changes**.
2. Copy the closure to the host.
3. On the host, `<new path>/bin/switch-to-configuration dry-activate`, which
   prints the units it would stop, restart, start and reload, with no change.
4. A closure diff: package versions added, removed and changed, from
   `nix store diff-closures /run/current-system <new path>` run on the host,
   where both closures now are. (`nvd` prints the same thing more readably, at
   the cost of another dependency.)

```
myapp → app-vm (myapp-vm)
  current  /nix/store/…-nixos-system-myapp-vm-26.11.20261201.abc1234  (generation 41)
  new      /nix/store/…-nixos-system-myapp-vm-26.11.20261210.def5678

  myapp: 1.6.0 → 1.7.0
  openssl: 3.5.1 → 3.5.2
  linux: 6.12.60 → 6.12.62  (reboot needed to take effect)

  would restart: myapp.service, sshd.service
  would start:   myapp-backup.timer
```

- **Exit codes as `kest diff` has today:** 0 with or without changes,
  non-zero only on an error. (kest already turns `kubectl diff`'s exit 1 into
  success; see [deploy.md](deploy.md).)
- **No changes is reported by the executor**, as a manifest diff's is, so
  `deploy --confirm` skips the apply for a `nixos:` deploy too. Today
  `diffAndConfirm` checks for `DeployManifest` only; it would check the
  executor's result instead.
- Copying in `diff` writes to the host's store, but changes nothing that runs,
  and the paths are garbage once `nix.gc` runs (unless `--save` roots them,
  below); that is the price of a dry-activate on the real host.
- **The diff result carries the built store path**, so `--confirm` and
  `--save` can use it without evaluating again.

### Reviewed == applied

`kest diff` and `kest deploy` are separate runs, and each evaluates the flake
afresh. If git or an unlocked input moves between them, a plain `deploy`
switches to a path nobody reviewed. Two ways to close that, matching what
roots have:

- **`deploy --confirm`**: one run builds, shows the diff, asks, and switches.
  On master, `diffAndConfirm` runs its own diff `Execute`, then the deploy
  scripts run, then a second `Execute` does the apply, and nothing passes what
  the diff saw to the apply. For a `nixos:` deploy that second call would
  evaluate and build again, so an edit while the prompt waits, or a deploy
  script that writes into the flake dir, would change what gets switched. So
  under `--confirm` the apply takes the store path from the diff result and
  switches to it without evaluating again. A check after the deploy scripts
  re-evaluates and refuses if the path now differs, so a script that edits the
  flake fails loudly instead of being silently left out.
- **`diff --save` / `deploy --saved`**, the deploy analog of `plan --save` /
  `apply --saved`, for CI and for a diff reviewed in one run and applied in
  another:
  - `diff --save` writes a small file with the built store path, the commit,
    the deploy's fingerprint and the host's `/etc/machine-id`. By default it
    goes to `.kest/saved/<deploy>.json` in the project (git-ignored;
    `kest doctor` checks that it is), and `--save=<file>` puts it elsewhere.
    A plan job can upload that file as an artifact, and an apply job on
    another runner can download it. `plan --save` puts its planfile in the
    root's `.terraform/` for the same reason.
  - `diff --save` also roots the path on the host,
    `/nix/var/nix/gcroots/kest/<deploy>` as a symlink to the store path, so
    `nix.gc` can't collect it. The next `diff --save` replaces that root, and
    a deploy (saved or not) removes it once it has switched, since the system
    profile roots the path from then on.
  - `deploy --saved` reads the file. It refuses when the deploy's fingerprint
    has changed since or the host's machine-id differs, as `apply --saved`
    refuses a stale plan, and refuses with "saved path is gone from the host,
    run diff --save again" when the store path is missing there. Otherwise it
    switches to that path without evaluating.

### `kest deploy myapp` (the apply)

1. Guards, as for any deploy: CI, clean worktree, default branch for prod.
2. The deploy's own `deploy_scripts` (secrets go here; see below).
3. Build and copy (no-ops when the paths are already there).
4. Set the system profile, then `switch-to-configuration switch`.
5. Smoke checks (below).
6. `post_deploy_scripts`, then the record.

A `--boot` flag runs `switch-to-configuration boot` instead, for changes that
shouldn't activate live (a kernel, or a unit that can't be restarted under
load). The record says `boot`, and `drift` reads it as reboot pending
(below), until the host is rebooted into it.

### Smoke checks

`switch-to-configuration` exiting 0 is too weak a success signal on its own.
It reports units that are failed when activation ends, and a `Type=simple`
unit with `Restart=on-failure` that crashes right after it starts (a failed
migration on start, for example) is then `activating (auto-restart)` or
briefly `active`, not failed. Two optional checks, run after the switch:

```yaml
deploys:
  myapp:
    nixos: nixos#myapp-vm
    target: app-vm
    check:
      units: [myapp.service]
      http: http://127.0.0.1:8080/health
      settle: 20s
      rollback: false          # the default; see below
```

- **`units:`** passes when each unit is `ActiveState=active` and its
  `NRestarts` hasn't moved for the whole `settle` period (default 15s), read
  with `systemctl show -p ActiveState,NRestarts`. A unit that is active at one
  instant and restarting the next fails it.
- **`http:`** runs `curl` on the host, so it reaches a port the firewall keeps
  closed to everything else, and passes on a 2xx within `--wait-timeout`. It
  is the stronger check and the recommended one for any app with a health
  endpoint.
- Both run inside `--wait-timeout`, the same flag and default as a manifest
  rollout wait.

### Rollback

Rollback is never automatic by default. The app this is designed for runs its
database migrations on every start and doesn't refuse a schema newer than it
knows. Rolling its system back after a migration starts the old binary
against the new schema; it may well pass its checks, and the result is worse
than the failed deploy.

- **`kest deploy myapp --rollback`** switches to the previous system
  generation (`--rollback=<n>` to a given one) under the same guards, smoke
  checks and record. It undoes the system, not data.
- **`check.rollback: true`** opts one deploy into rolling back when its smoke
  checks fail, on both binaries. It is for deploys without one-way state
  changes. The deploy still exits non-zero and the record says `rolled back`.
- **A rollback across a schema change needs a restore.** The guide says so,
  and so does the output of `--rollback` and of an automatic rollback.
- **Backup before deploy** is a `deploy_scripts` entry that runs the app's
  backup command on the host over `ssh "$KEST_HOST"`. No new setting. The
  backup lands on the VM's own disk, so it covers a bad migration, not a lost
  VM; the VM-level backup the root manages covers that, as volume snapshots
  do for clusters.
- **Connectivity.** deploy-rs's magic rollback can be built from parts: the
  transient unit that runs the switch (above) also arms a timer that rolls
  back to the previous generation unless kest confirms over a new SSH
  connection after the switch. This is the only protection against a change to
  SSH, the firewall or the network that locks kest out, and the only one that
  works when kest can't reach the host. It is independent of
  `check.rollback`: reverting a system nobody can reach is always the better
  outcome. Whether it's in the first cut is an open question.

## Secrets

kest doesn't move secrets to hosts. The rules it does hold:

- **Nothing secret in the flake.** The Nix store is world-readable on the host
  and in every cache the closure goes through. `kest doctor` can't check that,
  so the guide says it.
- **Out-of-band copies go in `deploy_scripts`, before the switch.** Only that
  order works. After the switch is too late: a version that needs a new secret
  fails its smoke check before a post-deploy script could write it. Before the
  switch is not enough by itself: `switch-to-configuration` restarts only
  units whose definition changed, so a unit that is unchanged keeps the old
  secret. So the script restarts the units that read a file whose content it
  changed, as today's recipe does. Or the unit sets `restartTriggers` on a
  rotation counter kept in git (never the secret or its hash, which would land
  in the world-readable store), so a rotation changes the unit and the switch
  restarts it.
- **sops-nix or agenix** keep encrypted secrets in the flake and decrypt them on
  the host with its own key, restarting what reads them. They need no help
  from kest and are the better long-run answer for anything that isn't already
  in a parameter store.

Rejected: a kest-native `secrets:` block that reads a parameter store and
writes files over SSH. It makes kest a secret distributor with its own
permission model, for a job a short script already does.

## What kest keeps

On the host, as a record does for a cluster:

- **The live system** is `/run/current-system`; the system profile
  `/nix/var/nix/profiles/system` is what the next boot runs; generations are
  `/nix/var/nix/profiles/system-*-link`. Nothing kest writes is needed to know
  what runs.
- **The record** is a small JSON file per deploy on the host,
  `/var/lib/kest/records/<deploy>.json`, written as root, with the fields a
  ConfigMap record has (project, deploy, commit, fingerprint, kest version,
  `ci` or `local`, time, result, `last_ok`) plus the store path, the
  generation and `switch` or `boot`. Read with `ssh <host> cat`.
  `records: false` writes none.
- **It follows the manifest record's lifecycle**
  ([records.md](records.md#failures)), since a stale record is the unsafe
  case here too:
  - The record is read and marked `result: attempting`, with the previous
    good record kept as `last_ok`, before anything changes the host: ahead of
    the deploy scripts, not just ahead of the switch. A record that exists
    and can't be marked stops the deploy.
  - A failed deploy writes `result: failed` with the attempted commit and
    store path, and keeps `last_ok`. Failed means the command failed: a smoke
    check that fails after a clean switch is a failed deploy, and the host is
    left on the new system unless `check.rollback: true`. With it, the record
    says `result: rolled back`, with the store path of the generation it went
    back to, and keeps `last_ok`.
  - `ok` is written once `deploy` is about to exit 0, after the post-deploy
    scripts.
  - A run killed midway leaves `attempting`, which reads as unknown.
  - `diff`, `diff --save` and a declined `--confirm` write nothing.
- **A deploy not done by kest** (a hand `nixos-rebuild`) reads as unknown the
  same way a foreign `helm upgrade` does: the record's store path no longer
  matches the system profile.
- **`--changed=applied`** reads the record on the host and selects the deploy
  when the record is missing, `attempting`, `failed` or `rolled back`, when
  its fingerprint differs, and when its store path differs from the system
  profile (unknown, as above).
- `system.configurationRevision` (set from the flake's `self.rev`, or
  `self.dirtyRev`) is the commit on the system itself, readable with
  `nixos-version --configuration-revision`. It's a flake setting, not kest's;
  the guide recommends it, and `kest status` shows it when the record is
  missing.

Locally, kest keeps only the file `diff --save` writes.

### Inputs and fingerprint

The same enumerator as every other deploy ([records.md](records.md#fingerprint)),
so `--changed=<ref>` and the fingerprint agree:

- the flake directory's git-tracked files (all a flake can see), read
  recursively, including `flake.lock`;
- the deploy's `deploy_scripts` and `post_deploy_scripts`;
- the deploy's and its target's entries in `.kestconfig`, so a change to
  `check:` or `host:` reads as changed.

A bump of an input from another repo shows as a lock change. A `path:` input
outside the project isn't tracked, as what a deploy script reads isn't. One
flake serving several hosts marks every host changed on any edit to it,
including another host's config. That is accepted as conservative: telling
which hosts an edit reaches would mean evaluating each one.

## Flags and config on a `nixos:` deploy

| Flag or key | On a `nixos:` deploy |
|---|---|
| `--confirm` | applies: diff, ask, then switch to the store path the diff built, without evaluating again |
| `--target`, `--all`, `--changed=<ref>` | apply |
| `--changed=applied` | applies: reads the record on the host instead of the cluster |
| `--wait`, `--wait-timeout` | apply: `--wait=false` skips smoke checks; the timeout bounds them |
| `--wait-all` | refused: it is about cluster workloads |
| `--only` | refused: a system can't be partly switched |
| `--force-conflicts` | refused: server-side apply only |
| `--snapshot`, `--snapshot-timeout`, `--snapshot-keep`; `snapshot_on_deploy` and the other `snapshot_*` keys | refused: volume snapshots are a cluster feature; back up in `deploy_scripts` |
| `namespace`, `values`, `set`, `prune`, `prune_protected`, `prune_limit`, `inventory`, `record_namespace`, `server_side` on the deploy | refused by `Validate`, as it refuses manifest-only keys such as `prune` on a helm deploy now |
| `repo`, `version`, `release_name` on the deploy | refused: helm-only. Pinning NixOS inputs is `flake.lock`'s job |
| `records` on the deploy | honoured (see [A `host:` target](#a-host-target)) |
| `-- <args>` passthrough | refused in the first cut. With option A they could reach `nixos-rebuild`; with B there is no single command to give them to, and `--option`-style Nix settings belong in the user's Nix config |
| new: `--boot`, `--rollback[=<n>]`, `diff --save`, `deploy --saved` | `nixos:` only |
| a `removed:` entry naming a `nixos:` deploy | refused: removing a host's config deletes nothing on the host. Taking a host out of service is a terraform change to its root |

## Drift, status, versions

- **`kest drift`** evaluates the toplevel's out path
  (`nix eval --raw <ref>.config.system.build.toplevel.outPath`, no build) and
  reads both `/run/current-system` and `/nix/var/nix/profiles/system` over
  SSH:

  | Evaluated path equals | Result |
  |---|---|
  | the current system | `CLEAN` |
  | the profile, not the current system | `CLEAN (reboot pending)`, after a `--boot` deploy |
  | neither | `DRIFT`, with both paths |

  Evaluation still fetches every input, so a sweep needs the same credentials
  a build does. The detail line says whether the live path is the one the
  record names (git moved on) or not (someone rebuilt by hand).
- **`kest status`**, with `--records`: last deploy from the record; `CHANGED`
  from the fingerprint, as for other deploys.
- **`kest versions`**: the NixOS release and nixpkgs revision of the current
  system, and of the evaluated one.
- **`kest snapshot`** doesn't apply to a `nixos:` deploy and says so.

## CI (kestci)

Same posture as any deploy: exact or glob names, ambient credentials, guards
always on, no prompts. What a runner needs:

- **Nix**, with flakes on.
- **SSH to the host**, as a user that can `sudo` the switch and is a Nix
  trusted user there. The key and host key come from the environment
  (`SSH_AUTH_SOCK`, `~/.ssh/config`, `known_hosts`); kestci reads no key path
  from config.
- **Fetch access to every flake input**, including private ones.
- **Network reach to the host**, which for a LAN-only VM means a self-hosted
  runner on that network, and not on the host it deploys unless the switch
  runs in a transient unit (above).

Trust: a runner that can switch a host's system can run anything as root on
it. That is a narrower grant than root on the hypervisor and the same as a
cluster deploy identity with cluster-admin, but it should be a deliberate
choice per host. The existing guards (default branch, clean worktree) apply;
branch protection and who can push to the default branch are the real gate,
as with OIDC for AWS.

## CLI sketch

```
kest diff myapp                    # build, copy, dry-activate, closure diff; exits 0
kest diff myapp --save             # also write .kest/saved/myapp.json, root the path on the host
kest deploy myapp --confirm        # diff, ask, switch to that path
kest deploy myapp --saved          # switch to the saved path; refuse if inputs changed
kest deploy myapp                  # build and switch; smoke checks; record
kest deploy myapp --boot           # activate on next boot
kest deploy myapp --rollback       # previous generation
kest deploy myapp --rollback=39    # a given generation
kest deploy --target app-vm        # the host's nixos deploy
kest deploy --changed              # nixos deploys among the rest

kest list                          # deploys table: KIND nixos, TARGET app-vm
kest status --records              # last deploy from the host's record
kest drift                         # evaluated toplevel vs current system and profile
kest versions myapp                # NixOS release, nixpkgs rev: live vs git
kest doctor                        # ssh, trusted user, nix on PATH

kestci deploy myapp                # CI: same, no prompts
```

No new top-level verb. `--rollback`, `--boot` and `--saved` on `deploy` and
`--save` on `diff` are the new modes, for `nixos:` deploys only; helm has its
own `helm rollback`, and a manifest deploy's rollback is a revert in git.

## Alternatives considered

- **A root, not a deploy.** A terraform provider or a `null_resource` running
  `nixos-rebuild`. That puts the guest's lifecycle in terraform state, plans
  that can't show what would change inside the guest, and a resource that
  re-runs on any trigger change. Rejected.
- **The host pulls (`system.autoUpgrade`).** The host rebuilds from the
  flake on a timer. No inbound SSH, no runner on the LAN. But it needs
  credentials for a private flake on the host, deploys whatever is on the
  branch at timer time with no diff and no gate, and kest could only observe.
  A fine fit for a host where those are acceptable; kest's `drift` and
  `status` still work against it unchanged.
- **Wrap deploy-rs or colmena.** Above, under delivery: a second node schema.
- **Replace the VM per deploy.** Above, under delivery: loses state.
- **Leave it to `just` recipes.** What exists today. Works, but gives the
  guest none of what kest gives the other two pieces of the same app.

## Risks

- **Lockout.** A change to SSH, users, the firewall or networking can leave
  kest unable to reach the host to roll back. Only confirm-or-revert covers
  it; until that is built, the guide says to deploy such changes with
  `--boot` and a console at hand.
- **One-way migrations.** Rolling the system back doesn't roll data back, and
  an app that doesn't refuse a newer schema runs against it silently. This is
  why rollback on a failed check is opt-in per deploy.
- **Restart loops read as success.** A unit that crashes and restarts can be
  `active` at the moment it is checked; `units:` needs the settle period, and
  `http:` is the better check.
- **Deploying the host kest runs on.** The switch can kill the deploy midway;
  refused in the first cut, run in a transient unit with B.
- **Eval cost.** Evaluating a NixOS system takes seconds to tens of seconds
  and fetches inputs on a cold cache. `drift` over many hosts gets slow, and
  `list` must never evaluate.
- **Store garbage.** `diff` copies closures to the host; frequent diffs grow
  the store until `nix.gc` runs.
- **Concurrency.** Two runs of the host's deploy (a laptop and CI, say)
  race on the system profile. `nix-env --set` is atomic but the switch isn't.
  The lock is per host, not per deploy: a `flock` on
  `/var/lib/kest/switch.lock` in the first cut, then the fixed unit name
  `kest-switch`, which systemd won't start twice. With one `nixos:` deploy per
  host the two are the same today; naming it per host keeps it right if that
  rule ever loosens.
- **A second kind of target.** Every code path that assumes a target is a
  cluster (`snapshot`, records, orphan reporting, `roots:` bindings,
  `profile use`, `exec`) needs to refuse or skip a `host:` target cleanly; the
  table under [A `host:` target](#a-host-target) is the list to work from.

## Order of work, if agreed

1. `nixos:` source and `host:` target in config, with validation, the flag
   table and `doctor`; no inherited `helm.deploy_scripts`.
2. `diff` and `deploy` via `nixos-rebuild` (option A), guards, scripts, the
   local-host refusal, and the no-changes result for `--confirm`.
3. Records on the host, the shared fingerprint; `list`, `status`, `drift`.
4. Build, copy, switch (option B) in a transient unit; `diff --save` /
   `deploy --saved`; `--rollback`, `--boot`; smoke checks.
5. Confirm-or-revert.

## Open questions

Each with the default this doc recommends; none is decided.

1. **A deploy source or a new kind of thing?** Default: a third deploy source,
   `nixos:`, beside `chart:` and `manifests:`, so every deploy command and
   selector carries over.
2. **Delivery: wrap `nixos-rebuild` (A) or run build/copy/switch (B)?**
   Default: B, shipped after a first cut on A.
3. **Where the host lives in config: `host:` on a target, or on the deploy?**
   Default: on a target, so `--target` and `kest list` group by host as they
   do by cluster.
4. **Reviewed == applied.** Default: `deploy --confirm` switches to the path
   its diff built, for people; `diff --save` / `deploy --saved` for CI, with
   the saved file at a git-ignored `.kest/saved/<deploy>.json` (or
   `--save=<file>`) and a GC root on the host until the deploy.
5. **Rollback on a failed smoke check.** Default: off on both binaries;
   `check.rollback: true` opts a deploy without one-way state changes in.
6. **Confirm-or-revert in the first cut?** Default: no; `--boot` and a
   documented warning until it exists.
7. **Deploying the host kest runs on.** Default: refused in the first cut;
   allowed once the switch runs in a transient unit on the host.
8. **Secrets.** Default: kest moves none; a `deploy_scripts` entry with
   `KEST_HOST` copies them before the switch and restarts what reads them;
   sops-nix or agenix for new secrets.
9. **Backup before deploy.** Default: no new setting; a `deploy_scripts` entry
   runs the app's backup command over SSH, with the VM-level backup as the
   copy off the disk.
10. **Where the record lives.** Default: a JSON file per deploy under
    `/var/lib/kest/records/` on the host.
11. **CI for a LAN-only host.** Default: kestci on a self-hosted runner on that
    network, not on the host itself, with its own SSH key per host; no
    pull-based deploys.
12. **Grouping the root, the NixOS deploy and the route as one app.** Default:
    not here; it is the "groups and order" item in the roadmap's fleet section.
