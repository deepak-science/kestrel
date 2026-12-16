# NixOS host deploys — design

Status: **proposal, not agreed.** Nothing here is built. It sketches how kest
could deploy an app that ships as a NixOS host configuration instead of as
Kubernetes objects. [How deep the problem is](#how-deep-the-problem-is) and
[The deeper shape](#the-deeper-shape) carry the argument; the sections after
them are detail. Open questions, each with a recommended default, are at the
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

## How deep the problem is

A set of Kubernetes manifests and a NixOS host are declarative in different
places. The system itself is more declarative on NixOS: a store path is a
content hash of every package, unit and config file, where manifests name
mutable image tags and charts. Everything around the system is less so:

| Layer | Declarative? | Kubernetes has | A NixOS host has |
|---|---|---|---|
| The system: packages, units, `/etc` | fully, content-addressed | manifests, image tags | a store path |
| The transition from old to new | no: a one-shot imperative step | controllers that reconcile, retry and roll out | `switch-to-configuration`, run once, on the one machine it changes |
| After the transition | — | a reconcile loop that keeps converging | nothing: the host is as current as its last switch |
| Boot vs live | — | n/a | the profile (next boot) and `/run/current-system` (now) can differ |
| App state | no | PVCs, separate from the pod by construction | `/var/lib` on the same root disk, migrated one-way on start |
| Secrets | partly | Secret objects, mounted | files outside the store, copied by hand |
| Identity: host keys, machine-id, address | born once | the cluster's | set at the VM's birth from the bootstrap image |
| The machine: CPU, disk, NIC | yes | the cluster's | a terraform root |

So the gap is not describing the host, which the flake already does exactly.
The gap is everything Kubernetes does *between* declarations: an orchestrator
that carries out the transition, checks it, undoes it, and remembers what
happened, and a place for state that is apart from the system. Most of the
edge cases later in this doc (lockout, deploying the host kest runs on, two
deploys racing, a record left stale, a saved path collected) are symptoms of
running that transition from a remote client over one SSH session with
nothing on the host keeping state.

Deploying a new image per change (the AMI pattern) answers the transition by
replacing the machine. It brings back what Nix avoids: a build and upload of a
whole disk per change, a registry of images, a new identity per deploy, and
state that has to live somewhere else first. Nix copies only the store paths
the host doesn't already have and switches in place, so the image stays what
it is now, the way a host is born.

## The deeper shape

Four mechanisms, each of which removes a class of edge cases rather than
handling them one at a time.

### 1. The unit of deploy is a store path

Every verb is about one store path, the system's toplevel, the way a
container deploy is about an image digest. `diff` produces one, `--confirm`
and `--saved` carry one, the activator switches to one, the record names one,
`drift` compares one with the host's, and `--rollback` names an older one.
The flake and git are how a path is made, not what is deployed. "Reviewed ==
applied" is then a comparison of two hashes, not a rule about when to
evaluate.

### 2. An activator on the host, shipped as a NixOS module

kest's flake exports a NixOS module (`kest.nixosModules.host`) that a host
imports. It declares everything a kest-managed host needs: the deploy user,
its sudo rule and Nix trust, `/var/lib/kest` for records and locks, a GC-root
directory, and an activator program, `kest-activate`, that is part of the
system closure.

kest, the client, builds the path, copies it, and starts
`kest-activate <path> <metadata>` from the **new** closure in a transient
unit (`systemd-run --unit=kest-switch`). The activator does the rest on the
host, as one state machine:

```
lock → mark record attempting → pre-switch hook → set profile → switch
     → checks → arm revert timer → wait for confirm → record ok | revert → record failed / rolled back
```

kest streams the unit's journal, and, for confirm-or-revert, opens a new SSH
connection after the switch to confirm. What this removes:

| Edge case in the earlier draft | Gone because |
|---|---|
| kest killed mid-deploy when it runs on the target host | the transient unit isn't kest's process and isn't in the system config, so the switch doesn't touch it |
| SSH dropping mid-switch | the activator finishes, checks and records on its own; kest reattaches to the unit's journal |
| lockout by a network, SSH or firewall change | the revert timer runs on the host and needs no connection to fire |
| two deploys racing on one host | `kest-switch` is one unit name per host and systemd won't start it twice |
| a record left at the wrong state | one program on the host writes `attempting`, `ok`, `failed` and `rolled back`; a killed activator leaves `attempting` |
| doctor probes for trusted users, sudo and record dirs | the module declares them; doctor checks only that the host's current system imports the module |
| the activator and the checks drifting from the system they check | both come from the closure being activated |

Running the activator from the new closure is what deploy-rs does; the
difference is that the node list, selection, guards and records stay kest's.
A new system that doesn't import the module is refused before the switch,
since nothing would be left on the host to record or revert the next one.

### 3. Checks and hooks live in the host's config

The checks (`units:`, `http:`, settle time), the rollback-on-failure choice
and the pre-switch hook are module options in the host's Nix config,
`kest.checks.*`, `kest.rollbackOnFailure` and `kest.preSwitch`, rather than
keys in `.kestconfig`. The host knows its units and ports, the check ships
with the version it checks, and a change to a check is a change to the
closure, so it shows up in `diff` and `drift` like any other.
`.kestconfig` keeps only where (`target`) and what (`nixos:`).

### 4. State is declared apart from the system

The one part a switch can't undo is data. The module declares it:
`kest.state.paths` (the app's data dir) and `kest.state.backup` (a command,
for an app that has its own backup). The activator runs the backup before a
switch, when the closure diff touches a unit that owns a state path.

How far rollback reaches depends on where state lives, which is a host
layout choice, not a kest one:

| State on | Before a switch | `--rollback` restores |
|---|---|---|
| the root disk (today) | the app's backup command, to the same disk | the system only; data needs a manual restore |
| its own LVM thin volume, ZFS dataset or btrfs subvolume | a filesystem snapshot, taken by the activator | the system and the data together, from the snapshot taken before that switch |
| its own disk the VM can lose and get back | either | either, and image replacement becomes possible, though still not recommended |

The second row is the deep answer to one-way migrations: a rollback that
takes data back to the moment before the switch. It needs the host's storage
laid out for it, so it is an open question, not a default.

### What stays edge-case handling

Everything about kest's own surface: which config keys and flags apply to a
`nixos:` deploy, the `host:` target rules, one `nixos:` deploy per host, the
fingerprint's inputs, and the saved file's location. Those are listed in the
sections below and are ordinary validation.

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

**Recommended: B, with the switch done by the activator** from
[the deeper shape](#2-an-activator-on-the-host-shipped-as-a-nixos-module):
kest builds and copies, and `kest-activate` sets the profile and switches on
the host. A is a possible stepping stone, but most of the edge-case rules
below exist only because A switches from a remote client, so it is worth
skipping.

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

The activator answers this: the switch, the checks, any rollback and the
record write run on the host inside the `kest-switch` transient unit, which
kest waits on and whose journal it streams. The deploy survives the loss of
kest's own process or SSH session, so deploying the host kest runs on is
allowed. Only with option A, if it were built as a stepping stone, would kest
need to refuse that case, by comparing the remote `/etc/machine-id` with the
local one.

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
2. The deploy's own `deploy_scripts` (out-of-band secrets go here; see below).
3. Build and copy (no-ops when the paths are already there).
4. On the host, `kest-activate` from the new closure, in the `kest-switch`
   unit: lock, mark the record, pre-switch backup or snapshot, set the system
   profile, `switch-to-configuration switch`, smoke checks (below), arm the
   revert timer. kest streams its journal.
5. kest confirms over a new SSH connection; the activator writes the record.
6. `post_deploy_scripts`.

A `--boot` flag runs `switch-to-configuration boot` instead, for changes that
shouldn't activate live (a kernel, or a unit that can't be restarted under
load). The record says `boot`, and `drift` reads it as reboot pending
(below), until the host is rebooted into it.

### Smoke checks

`switch-to-configuration` exiting 0 is too weak a success signal on its own.
It reports units that are failed when activation ends, and a `Type=simple`
unit with `Restart=on-failure` that crashes right after it starts (a failed
migration on start, for example) is then `activating (auto-restart)` or
briefly `active`, not failed. Two optional checks, which the activator runs
after the switch. They are options of kest's module in the host's config
([mechanism 3](#3-checks-and-hooks-live-in-the-hosts-config)), not
`.kestconfig` keys:

```nix
# the host's configuration.nix (sketch)
imports = [ kest.nixosModules.host ];
kest = {
  checks.units = [ "myapp.service" ];
  checks.http = "http://127.0.0.1:8080/health";
  checks.settle = "20s";
  rollbackOnFailure = false;   # the default; see below
  state.paths = [ "/var/lib/myapp" ];
  state.backup = "myapp-admin --backup";
};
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
- **`kest.rollbackOnFailure = true`** opts a host into rolling back when its
  smoke checks fail, on both binaries. It is for hosts without one-way state
  changes, or whose state is on a snapshot-capable volume (below). The deploy
  still exits non-zero and the record says `rolled back`.
- **A rollback across a schema change needs a restore,** unless the state is
  on its own snapshot-capable volume, in which case the activator restores the
  snapshot it took before that switch
  ([mechanism 4](#4-state-is-declared-apart-from-the-system)). Otherwise the
  output of `--rollback` and of an automatic rollback says a restore is needed.
- **Backup before deploy** is `kest.state.backup`, which the activator runs
  before a switch that touches a unit owning a state path. Until a host
  imports the module, a `deploy_scripts` entry that runs the app's backup
  command over `ssh "$KEST_HOST"` does the same. Either way the backup lands
  on the VM's own disk, so it covers a bad migration, not a lost VM; the
  VM-level backup the root manages covers that, as volume snapshots do for
  clusters.
- **Confirm-or-revert.** After the switch and checks, the activator arms a
  timer that rolls back to the previous generation unless kest confirms over a
  new SSH connection. This is the only protection against a change to SSH,
  the firewall or the network that locks kest out, and it works when kest
  can't reach the host. It is independent of `rollbackOnFailure`: reverting a
  system nobody can reach is always the better outcome. With the activator it
  is a few lines, so it belongs in the first version.

## Secrets

kest doesn't move secrets to hosts. The deep answer is to make secrets part of
the closure, encrypted: sops-nix or agenix put the ciphertext in the store and
decrypt it on the host with the host's own key at activation. A rotated
secret is then a new store path, so `diff` shows it, the switch restarts what
reads it by NixOS's own rules, and rollback takes the old secret back with
the old system. Every rule below about ordering and restarts exists only for
secrets kept out of band, and goes away for a host that moves to this.

The rules for out-of-band secrets in the meantime:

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
- **sops-nix or agenix** need no help from kest. A host already pulling from
  a parameter store can move secret by secret.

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
    left on the new system unless `kest.rollbackOnFailure` is set. With it,
    the record says `result: rolled back`, with the store path of the
    generation it went back to, and keeps `last_ok`.
  - `ok` is written once `deploy` is about to exit 0, after the post-deploy
    scripts.
  - Only `kest-activate` writes the file, under the host's lock: kest calls
    it to mark, the `kest-switch` unit writes the switch's outcome, and kest
    calls it again to finish. One program owns the format and the
    transitions, on the machine the record describes.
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
  `host:` reads as changed. Checks and hooks are in the flake, so they are
  covered by the first item.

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
| `-- <args>` passthrough | refused: kest runs several commands (build, copy, the activator), so there is no single one to give them to, and `--option`-style Nix settings belong in the user's Nix config |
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
  runner on that network. It may be the host it deploys, since the switch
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

- **One-way migrations.** The deepest one. Rolling the system back doesn't
  roll data back unless state is on a snapshot-capable volume, and an app
  that doesn't refuse a newer schema runs against it silently. That is why
  rollback on a failed check is opt-in per host, and why state layout is an
  open question.
- **The activator is root code on every host.** It is small, but a bug in it
  can leave a host half-switched. It ships in the closure it activates, so a
  broken activator is fixed by deploying a fixed one with `nixos-rebuild`
  from a console, the break-glass path. The client and the activator talk
  through a versioned command line and JSON, and kest refuses an activator
  whose protocol version it doesn't know.
- **Bootstrapping.** A host has to import the module before kest can deploy
  it. A new host gets it from its bootstrap image. An existing host gets one
  `nixos-rebuild switch` by hand that adds the import, after which kest takes
  over.
- **Restart loops read as success.** A unit that crashes and restarts can be
  `active` at the moment it is checked; `checks.units` needs the settle
  period, and `checks.http` is the better check.
- **Eval cost.** Evaluating a NixOS system takes seconds to tens of seconds
  and fetches inputs on a cold cache. `drift` over many hosts gets slow, and
  `list` must never evaluate.
- **Store garbage.** `diff` copies closures to the host; frequent diffs grow
  the store until `nix.gc` runs. Saved paths are rooted until deployed.
- **No reconciler.** Nothing converges a host between deploys. That is
  accepted: the closure can't drift on its own, and `drift` catches a hand
  rebuild. What can drift is state and out-of-band secrets, which is why both
  have mechanisms of their own above.
- **A second kind of target.** Every code path that assumes a target is a
  cluster (`snapshot`, records, orphan reporting, `roots:` bindings,
  `profile use`, `exec`) needs to refuse or skip a `host:` target cleanly; the
  table under [A `host:` target](#a-host-target) is the list to work from.

## Order of work, if agreed

1. `nixos:` source and `host:` target in config, with validation, the flag
   table and `doctor`; no inherited `helm.deploy_scripts`.
2. `kest.nixosModules.host` and `kest-activate`: lock, record, switch, checks,
   confirm-or-revert. Testable on its own in a NixOS VM test in kest's flake.
3. The client: `diff` (build, copy, dry-activate, closure diff) and `deploy`
   (build, copy, start the activator, stream, confirm), with guards, scripts
   and the no-changes result for `--confirm`.
4. Records read back; the shared fingerprint; `list`, `status`, `drift`,
   `--changed=applied`.
5. `diff --save` / `deploy --saved`, `--rollback`, `--boot`.
6. State: `kest.state.backup`, then filesystem snapshots for hosts whose
   state is on its own volume.

## Open questions

Each with the default this doc recommends; none is decided.

1. **A deploy source or a new kind of thing?** Default: a third deploy source,
   `nixos:`, beside `chart:` and `manifests:`, so every deploy command and
   selector carries over.
2. **Delivery.** Default: build and copy from kest, switch through an
   activator on the host (option B with mechanism 2). No first version that
   wraps `nixos-rebuild`.
3. **Ship a NixOS module from kest's flake?** Default: yes,
   `kest.nixosModules.host`, imported by every kest-managed host. It is a new
   kind of output for kest, and the price of moving the transition onto the
   host.
4. **Checks and hooks: host config or `.kestconfig`?** Default: module
   options in the host's config, so they ship with the system they check.
5. **Where the host lives in config: `host:` on a target, or on the deploy?**
   Default: on a target, so `--target` and `kest list` group by host as they
   do by cluster.
6. **Reviewed == applied.** Default: `deploy --confirm` switches to the path
   its diff built, for people; `diff --save` / `deploy --saved` for CI, with
   the saved file at a git-ignored `.kest/saved/<deploy>.json` (or
   `--save=<file>`) and a GC root on the host until the deploy.
7. **Rollback on a failed smoke check.** Default: off;
   `kest.rollbackOnFailure = true` opts in a host without one-way state, or
   with its state on a snapshot-capable volume.
8. **State layout.** Default: no change for existing hosts (backup command
   before the switch); new hosts with a database put it on its own LVM thin
   volume or dataset, so rollback can include data.
9. **Secrets.** Default: kest moves none; move hosts to sops-nix or agenix so
   secrets are part of the closure; until then a `deploy_scripts` entry with
   `KEST_HOST` copies them before the switch and restarts what reads them.
10. **Where the record lives.** Default: a JSON file per deploy under
    `/var/lib/kest/records/` on the host, written only by `kest-activate`.
11. **CI for a LAN-only host.** Default: kestci on a self-hosted runner on that
    network with its own SSH key per host; no pull-based deploys.
12. **Grouping the root, the NixOS deploy and the route as one app.** Default:
    not here; it is the "groups and order" item in the roadmap's fleet section.
