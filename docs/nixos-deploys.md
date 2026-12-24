# NixOS host deploys — design

Status: **built.** Every slice under [Order of work](#order-of-work) is done:
kest diffs, deploys, rolls back and checks drift on a host, and the user guide
is [NixOS appliance hosts](deploy.md#nixos-appliance-hosts) in deploy.md, with
an example appliance in
[examples/nixos-appliance](examples/nixos-appliance/). This doc describes
how kest deploys an app that ships as a NixOS host configuration instead of as
Kubernetes objects, for the [scope](#scope) below. [How deep the problem
is](#how-deep-the-problem-is) and [The deeper shape](#the-deeper-shape) carry
the argument; the sections after them are detail. What was decided is under
[Decisions](#decisions), the details each slice settled under [Details
open](#details-open), and the build order under [Order of
work](#order-of-work).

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

## Scope

**In scope: single-use appliance hosts.** One NixOS host, VM or bare metal,
that runs one application or service: a media server, a job server, an app
VM like `myapp-vm` in the [config sketch](#how-it-fits-kests-model). The host exists for the app, so the host's system
*is* the app's deploy:

- one `nixos:` deploy per host, and one host per `nixos:` deploy;
- the app's health is the host's health, so the host's checks are the app's
  checks;
- the app's state is the host's state, so one pre-switch hook (the app's
  backup or a snapshot of its volume) covers it;
- one rollback policy per host is one rollback policy per app.

**Out of scope:**

- **A NixOS host that runs a hypervisor.** A switch there restarts the
  hypervisor's units and, through them, every guest; a revert takes them all
  down again; and the guests' own lifecycles are a second set of state the
  host's checks can't speak for. The guests themselves can be in scope, each
  as its own appliance.
- **A general multi-purpose box.** Several apps sharing one system means
  several owners of one `switch-to-configuration`, several checks and
  rollback policies for one transition, and a deploy of one app that
  restarts another. kest's model gives each of those apps its own deploy,
  which one system can't honour.

kest can't tell what a system runs, so it doesn't inspect a host for these.
It enforces the part it can see: **the host records which deploy owns it**
(one record per host, [What kest keeps](#what-kest-keeps)), and a deploy from
another project, or under another name, is refused unless it takes the host
over explicitly. Nothing else in the design exists to serve the out-of-scope
cases: no per-app checks, no partial switch, no per-deploy state on the host.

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

Five mechanisms. Each is placed at the layer that already owns the concern, and
each removes a class of edge cases rather than handling them one at a time.

| Concern | Owner | Mechanism |
|---|---|---|
| what is deployed | Nix | 1. a store path |
| the transition on the host | the host | 2. an activator, shipped as a NixOS module |
| the deploy record and selection | kest | the manifest record's lifecycle, unchanged |
| health, hooks and state | the host's systemd units | 3. two units the activator starts, and nothing more |
| secrets | the host's config | 4. encrypted in the closure |
| which keys and flags mean something | kest's config | 5. each kind declares what it accepts |

### 1. The unit of deploy is a store path

Every verb is about one store path, the system's toplevel, the way a
container deploy is about an image digest. `diff` produces one, `--confirm`
and `--saved` carry one, the activator switches to one, the record names one,
`drift` compares one with the host's, and `--rollback` names an older one.
The flake and git are how a path is made, not what is deployed.

"Reviewed == applied" is then a comparison of two hashes: the path the diff
built is the path the switch gets, and nothing evaluates in between. What
guards the inputs between the two is the deploy's fingerprint, which hashes
files and needs no evaluation ([below](#reviewed--applied)).

### 2. An activator on the host, shipped as a NixOS module

kest's flake exports a NixOS module (`kest.nixosModules.host`) that a host
imports. It declares what a kest-managed host needs: the deploy user, its
sudo rule and Nix trust, `/var/lib/kest`, a GC-root directory, the two units
of mechanism 3, and `kest-activate`, a small program in the system closure.

The activator owns **the transition and nothing else**. kest builds the path,
copies it, and starts `kest-activate switch <path>` from the **new** closure
in a transient unit:

```
systemd-run --unit=kest-switch --collect --property=… <new path>/sw/bin/kest-activate switch <path> …
```

On the host, as one state machine:

```
start kest-pre-switch.target ─ fails → outcome pre-switch-failed (nothing changed)
  → set profile → switch-to-configuration switch
  → arm revert timer: checks.timeout + confirmTimeout   (every branch below leaves the new system live)
  → switch failed ? failure switch-failed : start kest-healthy.service, which can fail as checks-failed
      ├ a failure, rollbackOnFailure → revert → outcome rolled-back (rollback-failed if the revert fails)
      └ otherwise → state awaiting-confirm, re-arm timer: confirmTimeout, wait for `confirm <path>`
           ├ no confirm before the timer → revert → outcome reverted
           └ confirmed → outcome switched, or the failure's outcome
  → on switched: drop the saved-path GC root if it points at <path>
```

The timer is armed straight after the switch, before the checks, because a
system that breaks SSH or the network is also likely to fail its checks.
Without `rollbackOnFailure` a failed check still leaves the new system live,
so it still needs a confirm over a fresh connection to stay; unconfirmed, it
is reverted like any other. With `--boot` nothing new runs until a reboot, so
there is no timer, no health unit and no confirm.

The timer's length is the host's, so the checks can never eat the confirm
window. At the switch it is armed for `kest.checks.timeout` plus
`kest.confirmTimeout`, which covers a health unit that hangs. On entering
`awaiting-confirm` it is re-armed for `kest.confirmTimeout` alone (default
`2min`), the time kest has to open a new connection and confirm, however
long the checks took.

The interface between kest and the activator is four verbs, each taking and
printing JSON:

| Verb | Run by kest | Does |
|---|---|---|
| `kest-activate version` | over SSH, from the current system | prints the activator's protocol version; kest refuses one it doesn't know, before copying anything |
| `kest-activate switch <path> …` | in the `kest-switch` transient unit, from the new closure | the state machine above; writes `/var/lib/kest/switch.json` |
| `kest-activate confirm <path>` | over a **new** SSH connection, from the current system | wakes the waiting `kest-switch`; fails if that unit isn't in `awaiting-confirm` for that path |
| `kest-activate record [--read]` | over SSH, from the current system | compare-and-swap of the deploy record ([What kest keeps](#what-kest-keeps)); `--read` prints it and its hash |

`confirm` is the one call whose transport matters: running it on a fresh
connection is what proves the host is still reachable, so it can't be a
message on the session that started the switch.

From kest's side: start the unit and stream its journal; wait until the
activator reports `awaiting-confirm` (or ends); open a new SSH connection and
run `confirm`; wait for the unit to end; read the outcome from
`/var/lib/kest/switch.json`. `--collect` unloads the unit when it ends,
failed or not, so a failed deploy never leaves a loaded `kest-switch` that
blocks the next one; the outcome is in the file, not the unit.

The activator does not write the deploy record, run scripts, take backups or
decide what healthy means. Those belong to the layers in the table above.

What this removes:

| Edge case | Gone because |
|---|---|
| kest killed mid-deploy when it runs on the target host | the transient unit isn't kest's process and isn't in the system config, so the switch doesn't touch it |
| SSH dropping mid-switch | the activator finishes, checks and writes its outcome on its own; kest reattaches to the unit, or reads `switch.json` on the next run |
| lockout by a network, SSH or firewall change | the revert timer runs on the host and needs no connection to fire |
| two switches overlapping on one host | one unit name per host; systemd won't start a second `kest-switch` while one runs |
| the activator and the checks drifting from the system they check | both come from the closure being activated |

Two whole deploys overlapping (each with its scripts and record writes) are
the caller's to prevent, as they are for manifest deploys: a CI concurrency
group per app. kest's final record write is a compare-and-swap, so an
overtaken deploy loses the write and warns ([records.md](records.md#failures)
has the same rule). No lock spans SSH sessions.

Running the activator from the new closure is what deploy-rs does; the
difference is that the node list, selection, guards and records stay kest's.
A new system that doesn't import the module is refused before the switch,
since nothing would be left on the host to revert the next one.

### 3. Health, hooks and state are systemd units the host defines

kest's interface to the host's own policy is two units the module declares
and the host's config fills in:

- **`kest-pre-switch.target`**, started before the switch. The host attaches
  whatever must happen first by making a unit `requiredBy` it: the app's
  backup command as a oneshot, a snapshot unit from an existing module
  (sanoid or ZFS auto-snapshot, btrbk, snapper), or nothing. If the target
  fails, the activator stops before changing anything. It runs on the
  current system, which owns the data the new one will migrate.
- **`kest-healthy.service`**, a oneshot started after the switch. The
  module generates it from `kest.checks.units` (as `Requisite=` and `After=`)
  and `kest.checks.http` (a `curl` loop on the host), with its own
  `TimeoutStartSec=` from `kest.checks.timeout`. The activator's whole check
  is "start it; did it succeed".

Readiness is systemd's, not kest's. A unit with `Type=notify` that signals
ready only after its migrations, or an `ExecStartPost=` probe, makes "active"
mean ready, and `Requisite=` on it means the oneshot fails while it isn't
active. It is not `Requires=`, which starts a unit that is down and passes
once that start job succeeds; for a `Type=simple` unit that is as soon as it
execs, so a unit that crashed after the switch would pass. A `Type=simple` unit has no readiness signal; for it, `checks.http` is
the check, and the guide says so.

The checks ship with the closure they check, so a change to a check shows in
`diff` and `drift` like any other change. `.kestconfig` keeps only where
(`target`) and what (`nixos:`).

**State stays with the host's tools.** kest declares no state paths and takes
no snapshots; the pre-switch target is the one hook. How far a rollback can
reach is then a host-layout choice:

| State on | A pre-switch unit can | After a bad migration |
|---|---|---|
| the root disk (today) | run the app's backup command, to the same disk | `--rollback` the system, then restore from the backup by hand |
| its own volume or dataset | take a filesystem snapshot through an existing module | `--rollback` the system, then roll the volume back to the snapshot by hand |

`--rollback` never restores data. A data restore discards every write since
the snapshot, so it stays an explicit step in a runbook, not a side effect of
a system rollback.

### 4. Secrets are part of the closure

sops-nix or agenix put the ciphertext in the store and decrypt it on the host
with the host's own key at activation. A rotated secret is then a new store
path: `diff` shows it, the switch restarts what reads it by NixOS's own
rules, and `--rollback` takes the old secret back with the old system. The
rules under [Secrets](#secrets) exist only for secrets still kept out of
band.

### 5. Each kind declares what it accepts

A `host:` target is a second kind of target and `nixos:` a third kind of
deploy, and many keys and executor flags were written for a cluster. Listing,
per key and per flag, what a host does with it is the edge-case approach.
Instead each target kind and each deploy kind declares the config keys and
**executor flags** it accepts, and one check handles everything else, naming
the kind:

```
myapp: --wait-timeout does not apply to a nixos deploy (accepted: --boot, --rollback, --saved, --take-over)
```

Executor flags are the ones that change how a deploy is carried out, in two
groups:

- **Tuning flags** adjust a deploy that would run anyway: `--wait`,
  `--wait-timeout`, `--wait-all`, `--snapshot*`, `--force-conflicts`,
  `-- <args>`.
- **Single-deploy modes** change what the deploy does: `--only`, and the new
  `--rollback`, `--boot`, `--save`, `--saved` and `--take-over`. Each needs one named
  deploy; a generation number, a saved file or a takeover means something for
  one deploy, not for a batch.

Selection (`--target`, `--all`, `--changed`), output (`--list`, `--json`),
guard (`--force`, `--confirm`) and global flags (`-e`, `--config`, `-v`) are
kind-independent and never checked.

- **Keys** on a target or deploy that its kind doesn't accept are refused by
  `Validate`. Project-wide defaults (top-level `record_namespace:`,
  `snapshot:`, `helm.deploy_scripts`) apply only to kinds that accept the key,
  so a `nixos:` deploy neither inherits nor trips over them. Keys elsewhere
  that name a deploy get the same check: `removed:` and `drift.ignore` (which
  names helm deploys) refuse a `nixos:` deploy; `drift.exclude_deploys`
  accepts any kind, since drift applies to all of them.
- **Flags** count only when the user set them (cobra's `Changed`), so a
  default such as `--wait=true` never trips the check. One value rule is
  stated rather than derived: `--wait=false` is not accepted by `nixos:`,
  whose checks and any rollback are the host's.
  - With one deploy named, a flag its kind doesn't accept is refused before
    anything runs.
  - A single-deploy mode is refused in any batch (`--all`, `--changed`, or a
    glob that matches more than one deploy, even if `--target` narrows it
    to one), as `--only` is today, whatever kinds the run selects. A glob
    that matches one deploy is a single deploy, as on master.
  - In a multi-deploy run (`--all`, `--changed`, or a glob matching several
    deploys; `--target` narrows either) a tuning flag applies to the selected deploys whose kind accepts it, and kest prints
    which deploys ignored it. It is refused only when no selected deploy
    accepts it. An appliance project always pairs a `nixos:` deploy with a
    manifest route, so `kestci deploy --changed --wait-timeout=10m` has to
    keep working when both changed; the printed list keeps the skip visible.
- **Commands** that need a cluster (`kest snapshot`, `kest exec`,
  `kest profile use`, a `roots:` binding, anything that resolves a kube
  context) refuse a `host:` target by name; a sweep across targets skips it
  and says so.

What each kind accepts is under [A `host:` target](#a-host-target) and
[Flags and config on a `nixos:` deploy](#flags-and-config-on-a-nixos-deploy).
The same declaration lets the existing kinds drop their own one-off checks
(such as `prune` on a helm deploy).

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

So a NixOS host is deployed through a third deploy source, `nixos:`, beside
`chart:` and `manifests:`, and a target that names a host instead of a
cluster.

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
- **One `nixos:` deploy per `host:` target**, which is the [scope](#scope)
  stated as config: a host has one system, each `switch-to-configuration`
  replaces all of it, and an appliance's system is its one app. `Validate`
  refuses a second `nixos:` deploy on the same target, and `kest doctor` warns
  when two `host:` targets resolve to the same machine (the `/etc/machine-id`
  probe under [`kest doctor` for a host](#kest-doctor-for-a-host)).

### A `host:` target

A target sets `cluster:` or `host:`, not both. Under
[mechanism 5](#5-each-kind-declares-what-it-accepts) a `host:` target
accepts:

| Key | Meaning |
|---|---|
| `host` | the SSH destination (`~/.ssh/config` Host, or `user@host`) |
| `records` | as for other targets, narrowest wins: `false` writes no new record and marks an existing one `off` ([What kest keeps](#what-kest-keeps)) |
| `aws_account`, `region` | an AWS profile for deploy scripts, as on a cluster target |

Everything else (`cluster`, `kubeconfig`, `snapshot`, `record_namespace`) is
refused. `--target <name>` selects the host's one `nixos:` deploy on every
command that takes it, as it selects a cluster's deploys.

### Deploy scripts

One rule: **`deploy_scripts` and `post_deploy_scripts` are for work that
needs the client's credentials**, such as fetching out-of-band secrets from a
parameter store or notifying something off the host. Anything that runs on
the host belongs in a unit on `kest-pre-switch.target`
([mechanism 3](#3-health-hooks-and-state-are-systemd-units-the-host-defines)).
A `nixos:` deploy runs only its own scripts: `helm.deploy_scripts` is the
project's default for cluster deploys (migrations through
`kubectl --context "$KUBE_CTX"` and the like), only the cluster kinds accept
it, so it doesn't reach a host ([mechanism 5](#5-each-kind-declares-what-it-accepts)).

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

**Decided: B, with the switch done by the activator** ([decision 2](#decisions))
from [the deeper shape](#2-an-activator-on-the-host-shipped-as-a-nixos-module):
kest builds and copies, and `kest-activate` sets the profile and switches on
the host.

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
the host, or the paths to be signed by a key the host trusts. The module makes
the deploy user trusted, but the copy runs before any activator, so a host
that doesn't import the module yet (or has it misconfigured) fails here first.
kest doesn't sign paths.

### `kest doctor` for a host

Three probes, in the order a deploy needs them: SSH reaches the host; the SSH
user is a Nix trusted user there (`nix store ping --store ssh-ng://<host>`
and a trust probe), since the copy needs it; and the host's current system
imports the module with an activator protocol version this kest knows
(`kest-activate version`). It also warns when two `host:` targets have the
same `/etc/machine-id`, when the host's record names another project or
deploy as its owner, and when `.kest/saved/` is not git-ignored in the
project; and it fails when the `nixos:` deploy's flake path holds no
`flake.nix`. Built in slice 7; how each probe runs is under [Details
open](#details-open).

### Where the switch runs

On the host, in the activator's transient unit
([mechanism 2](#2-an-activator-on-the-host-shipped-as-a-nixos-module)). That
is also why kest may run on the host it deploys (from a job runner on that
host, or a self-hosted CI runner placed there to reach a LAN-only network):
the switch isn't kest's process, so restarting kest doesn't stop it.

## Diff, deploy, rollback, smoke checks

### `kest diff myapp` (the plan)

1. Build the toplevel. A deploy whose built path equals the host's
   `/run/current-system` stops here, and reports **no changes** unless the
   system profile boots another system, which a deploy still resets.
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
  `--save` can use it without evaluating again, along with the fingerprint
  taken at diff time.
- Built in slice 8; how each step runs is under [Details open](#details-open).

### Reviewed == applied

`kest diff` and `kest deploy` are separate runs, and each evaluates the flake
afresh. If git or an unlocked input moves between them, a plain `deploy`
switches to a path nobody reviewed. Two ways to close that, matching what
roots have, and both follow one rule: **neither evaluates again**. Each
switches to the path the diff built, and each recomputes the deploy's
fingerprint after its deploy scripts and refuses if it differs from the
fingerprint taken at diff time. The fingerprint hashes what Nix copies for
the flake (in git, the whole work tree's tracked files) and the deploy's
config ([below](#inputs-and-fingerprint)), so a script that writes into what
Nix copies fails the deploy instead of being silently left out, and no
evaluation is needed to tell.

- **`deploy --confirm`**: one run builds, shows the diff, asks, and switches.
  On master, `diffAndConfirm` runs its own diff `Execute`, then the deploy
  scripts run, then a second `Execute` does the apply, and nothing passes what
  the diff saw to the apply. For a `nixos:` deploy the diff result carries the
  store path and the fingerprint, and the apply takes both from it.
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
    `/nix/var/nix/gcroots/kest/saved` (one per host) as a symlink to the store path, so
    `nix.gc` can't collect it. The next `diff --save` replaces that root. The
    activator removes it only after switching to the very path it points at,
    since the system profile roots that path from then on. A deploy of
    another path, or a `--rollback`, leaves it alone, so the saved path stays
    deployable.
  - `deploy --saved` reads the file and refuses when the deploy's
    fingerprint already differs from the saved one, when the host's
    machine-id differs, or with "saved path is gone from the host, run diff
    --save again" when the store path is missing there, all before the
    record mark and the deploy scripts. Otherwise it runs the deploy
    scripts, checks the fingerprint again as above, and switches to that
    path.

### `kest deploy myapp` (the apply)

kest owns the steps that need the client and the record; the activator owns
the transition in the middle.

1. Guards, as for any deploy: CI, clean worktree, default branch for prod.
2. Read the record on the host; refuse if it names another owner (unless
   `--take-over`); mark it `attempting` (or `off`, with records off). This
   comes before anything changes the host.
3. The deploy's own `deploy_scripts` (out-of-band secrets; see below).
4. Build and copy, or take the path from `--confirm` / `--saved`; check the
   fingerprint.
5. Start the activator in `kest-switch` and stream it: pre-switch target,
   switch, revert timer, `kest-healthy.service`.
6. When it reports `awaiting-confirm`, run `kest-activate confirm <path>`
   over a new SSH connection; then wait for the unit to end and read the
   outcome from `/var/lib/kest/switch.json`.
7. `post_deploy_scripts`.
8. Write the record: `ok` when every step passed, `failed` or `rolled back`
   otherwise.

Built in slice 9; how each step runs is under [Details open](#details-open).

A `--boot` flag has the activator run `switch-to-configuration boot` instead,
for changes that shouldn't activate live (a kernel, or a unit that can't be
restarted under load). It skips the health unit and the revert timer, since
nothing new runs yet. The record says `boot`, and `drift` reads it as reboot
pending (below), until the host is rebooted into it.

### Smoke checks

`switch-to-configuration` exiting 0 is too weak a success signal on its own.
It reports units that are failed when activation ends, and a `Type=simple`
unit with `Restart=on-failure` that crashes right after it starts (a failed
migration on start, for example) is then `activating (auto-restart)` or
briefly `active`, not failed. The checks are `kest-healthy.service`
([mechanism 3](#3-health-hooks-and-state-are-systemd-units-the-host-defines)),
declared in the host's config:

```nix
# the host's configuration.nix (sketch)
imports = [ kest.nixosModules.host ];
kest = {
  checks.units = [ "myapp.service" ];             # Requisite= and After= on the oneshot
  checks.http = "http://127.0.0.1:8080/health";   # curl on the host until 2xx
  checks.timeout = "2min";                        # the oneshot's TimeoutStartSec=
  confirmTimeout = "2min";                        # the default: time to confirm once checks are done
  rollbackOnFailure = false;                      # the default; see below
};
# Backup first: the app's backup command as a oneshot on the pre-switch target.
systemd.services.myapp-pre-switch-backup = {
  serviceConfig.Type = "oneshot";
  script = "myapp-admin --backup";
  requiredBy = [ "kest-pre-switch.target" ];
  before = [ "kest-pre-switch.target" ];
};
```

- `checks.http` runs on the host, so it reaches a port the firewall keeps
  closed to everything else. It is the recommended check for any app with a
  health endpoint, and the only meaningful one for a `Type=simple` unit.
- The timeout is the host's (`checks.timeout`). `--wait-timeout` is refused for
  a `nixos:` deploy, and so is `--wait=false`: the host
  declared its checks, and with `rollbackOnFailure` on, skipping them would
  silently skip its rollback too.

### Rollback

Rollback is never automatic by default. The app this is designed for runs its
database migrations on every start and doesn't refuse a schema newer than it
knows. Rolling its system back after a migration starts the old binary
against the new schema; it may well pass its checks, and the result is worse
than the failed deploy.

- **`kest deploy myapp --rollback`** switches to the previous system
  generation (`--rollback=<n>` to a given one) through the same activator,
  guards, checks and record. It undoes the system, never data. The profile
  moves back to that generation instead of gaining a new one, and so does
  every revert, so "previous" keeps meaning the one before, not the system
  that just failed ([how it runs](#details-open)).
- **`kest.rollbackOnFailure = true`** opts a host into rolling back when
  `kest-healthy.service` fails. It is for hosts without one-way state
  changes. The deploy still exits non-zero and the record says `rolled back`.
- **A rollback across a schema change needs a data restore**, which is an
  explicit step from whatever the pre-switch unit took
  ([mechanism 3](#3-health-hooks-and-state-are-systemd-units-the-host-defines)).
  The output of `--rollback` and of an automatic rollback says so.
- **Confirm-or-revert.** Straight after the switch, before the checks, the
  activator arms a timer that rolls back to the previous generation unless
  kest runs `kest-activate confirm <path>` over a new SSH connection. It is
  armed on every branch that leaves the new system live, including failed
  checks without `rollbackOnFailure`: a confirmed run then records
  `checks-failed` and stays, an unconfirmed one is `reverted`. The window is
  `checks.timeout` + `confirmTimeout` from the switch, then re-armed to
  `confirmTimeout` once the checks are done, so a slow but healthy check
  never runs into it. This is the
  only protection against a change to SSH, the firewall or the network that
  locks kest out, and it works when kest can't reach the host. It is
  independent of `rollbackOnFailure`: reverting a system nobody can reach is
  always the better outcome. With the activator it is a few lines, and it
  lands in slice 5, before any client deploy ([Order of work](#order-of-work)).

## Secrets

kest doesn't move secrets to hosts. The deep answer is
[mechanism 4](#4-secrets-are-part-of-the-closure): encrypted in the closure.
The rules for out-of-band secrets in the meantime:

- **Nothing secret in the flake.** The Nix store is world-readable on the host
  and in every cache the closure goes through. `kest doctor` can't check that,
  so the guide says it.
- **Out-of-band copies go in `deploy_scripts`, before the switch.** They need
  the client's parameter-store credentials, which is what deploy scripts are
  for. Only that order works. After the switch is too late: a version that
  needs a new secret fails its checks before a post-deploy script could write
  it. Before the switch is not enough by itself: `switch-to-configuration`
  restarts only units whose definition changed, so a unit that is unchanged
  keeps the old secret. So the script restarts the units that read a file
  whose content it changed, as today's recipe does. Or the unit sets
  `restartTriggers` on a rotation counter kept in git (never the secret or its
  hash, which would land in the world-readable store), so a rotation changes
  the unit and the switch restarts it.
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
- **The switch outcome**, `/var/lib/kest/switch.json`, is the activator's:
  from-path, to-path, outcome and time of the last switch. kest reads it; it
  is not the record.
- **The deploy record** is kest's: one small JSON file per host,
  `/var/lib/kest/record.json`, with the fields a ConfigMap record has
  (project, deploy, commit, fingerprint, kest version, `ci` or `local`, time,
  result, `last_ok`) plus the store path, the generation and `switch` or
  `boot`. One file, not one per deploy, because an appliance has one deploy
  ([scope](#scope)).
- **The record names the host's owner.** `deploy` (and `--rollback`) refuse
  when the record's `project` and `deploy` aren't this deploy's: "host app-vm
  is deployed by `<project>/<deploy>`". A second project, or a renamed
  deploy, pointing at the same appliance would otherwise find no record of
  its own, go ahead, and leave two records, `drift` results and
  `--changed=applied` answers that disagree. `--take-over` replaces the owner
  explicitly; the record keeps the previous owner for `kest status`. `diff`
  only warns, since it changes nothing that runs.
- **One writer per file.** kest writes the record through
  `kest-activate record` of the host's current system: a compare-and-swap of
  opaque bytes (write if the file's hash is still the one kest read), with
  no knowledge of the format. The file is root-only, so kest reads it the
  same way, with `kest-activate record --read`. So the activator version on the host never
  matters to the record, and the record format is kest's alone, as the
  ConfigMap's is. The swap is what [records.md](records.md#failures) does
  with a `resourceVersion`.
- **The lifecycle is the manifest record's**, since a stale record is the
  unsafe case here too:
  - kest reads the record and marks it `result: attempting`, keeping the
    previous good record as `last_ok`, before anything changes the host
    (step 2 above). A record that exists and can't be marked stops the deploy.
  - With `records: false`, a record found on the host is marked `result: off`
    at the same point, and the deploy stops if it can't be. `off` reads as
    unknown, so turning records back on can't trust a record that went stale
    while they were off. With no record there, nothing is written.
  - A failed deploy writes `result: failed` with the attempted commit and
    store path, and keeps `last_ok`. Failed means the command failed: a
    failed pre-switch target, a failed health unit (`checks-failed`, with the
    new system still live), or a failed post-deploy script. When the
    activator went back to the previous system (`rolled-back` under
    `rollbackOnFailure`, or `reverted` for want of a confirm), the record
    says `result: rolled back`, with the store path the host is back on, and
    keeps `last_ok`.
  - `ok` is written once `deploy` is about to exit 0, after the post-deploy
    scripts.
  - A run killed midway leaves `attempting`, which reads as unknown.
  - `diff`, `diff --save` and a declined `--confirm` write nothing.
- **A deploy not done by kest** (a hand `nixos-rebuild`) reads as unknown the
  same way a foreign `helm upgrade` does: the record's store path no longer
  matches the system profile.
- **`--changed=applied`** reads the record on the host and selects the deploy
  when the record is missing, `attempting`, `failed`, `rolled back` or `off`,
  when its fingerprint differs, and when its store path differs from the
  system profile (unknown, as above).
- `system.configurationRevision` (set from the flake's `self.rev`, or
  `self.dirtyRev`) is the commit on the system itself, readable with
  `nixos-version --configuration-revision`. It's a flake setting, not kest's;
  the guide recommends it, and `kest status` shows it when the record is
  missing.

Locally, kest keeps only the file `diff --save` writes.

### Inputs and fingerprint

The same enumerator as every other deploy ([records.md](records.md#fingerprint)),
so `--changed=<ref>` and the fingerprint agree:

- what Nix copies for the flake: for a flake in a git work tree, every file
  git tracks in that work tree, not only under the flake directory, since a
  flake in a subdirectory can import `../shared/common.nix`; outside git,
  every file under the flake directory. Either way that includes
  `flake.lock`;
- the deploy's `deploy_scripts` and `post_deploy_scripts`;
- the deploy's and its target's entries in `.kestconfig`, so a change to
  `host:` reads as changed. Checks and hooks are in the flake, so they are
  covered by the first item.

A bump of an input from another repo shows as a lock change. A `path:` input
outside the project isn't tracked, as what a deploy script reads isn't. One
flake serving several hosts marks every host changed on any edit to it,
including another host's config, and a flake in a subdirectory of a git
repository marks its hosts changed on an edit to any tracked file in the
repository. That is accepted as conservative: telling which hosts an edit
reaches would mean evaluating each one.

## Flags and config on a `nixos:` deploy

What a `nixos:` deploy accepts, under
[mechanism 5](#5-each-kind-declares-what-it-accepts); everything else is
refused, naming the kind.

| Accepted | On a `nixos:` deploy |
|---|---|
| keys `nixos`, `target`, `records`, `deploy_scripts`, `post_deploy_scripts` | as described above |
| `--confirm` | diff, ask, then switch to the store path the diff built, without evaluating again; refuses if the fingerprint changed after the deploy scripts |
| `--target`, `--all`, `--changed=<ref>` | as for any deploy |
| `--changed=applied` | reads the record on the host instead of the cluster |
| new: `--boot`, `--rollback[=<n>]`, `diff --save`, `deploy --saved`, `--take-over` | `nixos:` only; single-deploy modes (`--boot`, `--rollback`, `--save`, `--saved`, `--take-over`) need one named deploy and are refused in any batch (`--all`, `--changed`, or a glob that matches more than one deploy) |

Selection, output, guard and global flags (`--list`, `--json`, `--force`,
`-e`, `--config`, `-v`, …) are kind-independent and work as for any deploy.

Some refusals are worth knowing the reason for, since the flag looks as if it
should apply. A tuning flag is refused for a single named deploy and
ignored, with a printed note, for a `nixos:` deploy in a multi-deploy run.
`--only` is a single-deploy mode, so it is refused in any batch (`--all`,
`--changed`, or a glob that matches more than one deploy) as today, and a `nixos:` deploy doesn't accept it, so
it is refused for one named deploy too. A key is always refused by `Validate`:

- `--wait=false`, `--wait-timeout`: the checks, their timeout and any rollback
  are the host's ([mechanism 3](#3-health-hooks-and-state-are-systemd-units-the-host-defines)).
- `--only`: a system can't be partly switched.
- `--snapshot` and the `snapshot_*` keys: a host backs up or snapshots with a
  unit on `kest-pre-switch.target`.
- `repo`, `version`: pinning NixOS inputs is `flake.lock`'s job.
- `-- <args>`: kest runs several commands (build, copy, the activator), so
  there is no single one to pass them to; Nix settings belong in the user's
  Nix config.
- a `removed:` entry naming a `nixos:` deploy: removing a host's config
  deletes nothing on the host. Taking an appliance out of service is a
  terraform change to its root.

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
- Built in slice 11; how `drift` and `versions` run is under
  [Details open](#details-open).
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
kest deploy myapp --take-over      # deploy a host whose record names another owner
kest deploy myapp --rollback=39    # a given generation
kest deploy --target app-vm        # the host's nixos deploy
kest deploy --changed              # nixos deploys among the rest

kest list                          # deploys table: KIND nixos, TARGET app-vm
kest status --records              # last deploy from the host's record
kest drift                         # evaluated toplevel vs current system and profile
kest versions myapp                # NixOS release, nixpkgs rev: live vs git
kest doctor                        # ssh, Nix trust for the copy, module imported

kestci deploy myapp                # CI: same, no prompts
```

No new top-level verb. `--rollback`, `--boot`, `--take-over` and `--saved` on `deploy` and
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
  roll data back, and an app that doesn't refuse a newer schema runs against
  it silently. That is why rollback on a failed check is opt-in per host, why
  a data restore is always explicit, and why the pre-switch target exists.
  The most useful fix is in the app: refusing to start on a schema newer than
  it knows turns a silent bad rollback into a failed health check.
- **The activator is root code on every host.** It is small, but a bug in it
  can leave a host half-switched. It ships in the closure it activates, so a
  broken activator is fixed by deploying a fixed one with `nixos-rebuild`
  from a console, the break-glass path. kest and the activator talk through a
  command line of four verbs (`version`, `switch`, `confirm`, `record`) and
  JSON, and kest refuses an activator whose protocol version it doesn't know.
- **Bootstrapping.** A host has to import the module before kest can deploy
  it. A new host gets it from its bootstrap image. An existing host gets one
  `nixos-rebuild switch` by hand that adds the import, after which kest takes
  over.
- **Readiness.** A `Type=simple` unit that crashes and restarts can be
  `active` at the moment it is checked. `checks.units` is only as good as the
  unit's own readiness signal (`Type=notify`, `ExecStartPost=`); without one,
  `checks.http` is the check.
- **Eval cost.** Evaluating a NixOS system takes seconds to tens of seconds
  and fetches inputs on a cold cache. `drift` over many hosts gets slow, and
  `list` must never evaluate.
- **Store garbage.** `diff` copies closures to the host; frequent diffs grow
  the store until `nix.gc` runs. A saved path is rooted until it is deployed
  or replaced.
- **No reconciler.** Nothing converges a host between deploys. That is
  accepted: the closure can't drift on its own, and `drift` catches a hand
  rebuild. What can drift is state and out-of-band secrets, which the host's
  own tools and mechanism 4 cover.
- **A second kind of target.** Every code path that assumes a target is a
  cluster (`snapshot`, records, orphan reporting, `roots:` bindings,
  `profile use`, `exec`) has to go through
  [mechanism 5](#5-each-kind-declares-what-it-accepts) rather than read
  `cluster:` directly. A path that bypasses it is the bug to look for in
  review.
- **Scope creep.** A host that starts as an appliance can grow a second app.
  Nothing stops that, and the design's promises (one owner of the switch, one
  set of checks, one rollback policy) quietly stop holding. The guide says so;
  the fix is a second appliance.

## Decisions

**Where these were agreed.** On 2026-12-17 the project owner, in the
direction for this revision (given with the task that queued it, not on a
PR), set the [scope](#scope), asked for the deeper design, and said to take
the recommended default for each of the twelve open questions unless the
narrower scope changed the answer. Those twelve follow. The scope changed no
outcome; where it changed the reasoning, the entry says so.

1. **A deploy source, not a new kind of thing.** A third deploy source,
   `nixos:`, beside `chart:` and `manifests:`, so every deploy command and
   selector carries over.
2. **Delivery: build, copy, activator.** kest builds and copies; an activator
   on the host switches (option B with mechanism 2). No first version that
   wraps `nixos-rebuild`.
3. **kest's flake ships a NixOS module**, `kest.nixosModules.host`, imported
   by every kest-managed host.
4. **Who owns what.** The activator owns the transition and its outcome file;
   kest owns the deploy record, with the manifest lifecycle, written through a
   format-blind compare-and-swap; the host's units own health, pre-switch work
   and state.
5. **Checks and hooks live in the host's config**, as `kest-healthy.service`
   and units on `kest-pre-switch.target`; `deploy_scripts` only for work that
   needs the client's credentials. *Scope:* on an appliance the host's checks
   and the app's checks are the same thing, so there is no per-app check to
   want in `.kestconfig`.
6. **The host lives on a target**, `host:` beside `cluster:`, so `--target`,
   `kest list` and the target's `aws_account` work as they do for a cluster.
   *Scope:* with one `nixos:` deploy per host, grouping by host is no longer
   part of the reason; consistency with cluster targets and the target-level
   keys are.
7. **Reviewed == applied.** Neither `--confirm` nor `--saved` evaluates again;
   both switch to the path the diff built and refuse if the fingerprint
   changed after the deploy scripts. `--saved` reads a git-ignored
   `.kest/saved/<deploy>.json` (or `--save=<file>`), and the path keeps a GC
   root on the host until it is deployed or replaced.
8. **Rollback on a failed check is off by default**; `kest.rollbackOnFailure
   = true` opts in a host without one-way state changes. `--rollback` never
   restores data. *Scope:* a per-host switch is exactly a per-app switch on an
   appliance, so it is set at the right granularity with no per-app override.
9. **State layout is advice, not a kest feature.** Existing hosts run the
   app's backup command on the pre-switch target; new hosts with a database
   put it on its own volume and snapshot it there with an existing NixOS
   module. *Scope:* one app means one pre-switch hook covers the host's
   state; there is no ordering between several apps' backups to design.
10. **Secrets: kest moves none.** Hosts move to sops-nix or agenix so secrets
    are part of the closure; until then a `deploy_scripts` entry with
    `KEST_HOST` copies them before the switch and restarts what reads them.
11. **CI for a LAN-only host**: kestci on a self-hosted runner on that network
    with its own SSH key per host; no pull-based deploys.
12. **Grouping the root, the NixOS deploy and the route as one app**: not
    here; it is the "groups and order" item in the roadmap's fleet section.
    *Scope:* an appliance is always that same three-piece shape (root, one
    `nixos:` deploy, route), which makes it a clean first case for that item.

**Confirmed by the owner after the doc merged (2026-12-17).** These follow
from the direction (deeper mechanisms, appliance scope) and were proposed in
the revision before being agreed:

- [Mechanism 5](#5-each-kind-declares-what-it-accepts): one accept-list of
  keys and executor flags per kind, in place of the per-key and per-flag rule
  tables.
- One record per host that names its owner, with `--take-over`
  ([What kest keeps](#what-kest-keeps)), in place of a record per deploy.
- `kest-activate version` as a fourth activator verb.

## Details open

Left for the slice that builds each one, not blocking the design:

- Nothing: each detail was settled by the slice that built it, below.

Settled by the slice that built them:

- **The activator's protocol version** (slice 3) is one integer, starting at
  1. `kest-activate version` prints `{"protocol":1}`. It is bumped on any
  change to a verb's arguments or output that an older kest can't read;
  adding an optional output field is not a bump. kest lists the versions it
  speaks and refuses any other.
- **The deploy user** (slice 3) is `kest.user`, default `kest`. The module
  creates it as a system user with the default login shell, unless
  `kest.createUser = false`, which takes a user the host's config already
  declares. Its SSH key is the host's own `users.users.<name>.openssh`
  setting; the module adds no key option. Its sudo rule, set for both
  `security.sudo` and `security.sudo-rs`, is passwordless for
  `/run/current-system/sw/bin/systemd-run` and
  `/run/current-system/sw/bin/kest-activate` only. `systemd-run` as root is
  root on the host, which is the grant the switch needs anyway
  ([CI](#ci-kestci)); the narrow rule documents what kest runs, and is not a
  boundary.
- **`/var/lib/kest` and the GC-root directory** (slice 3),
  `/nix/var/nix/gcroots/kest`, are root-owned `0755`; the activator writes
  both, as root.
- **The `nixos:` flake ref** (slice 2) is checked at load, without Nix or
  the filesystem: exactly one `#`; the flake path is a relative directory in
  the project (no `:` scheme or URL such as `github:` or `path:`, not
  absolute, no `..` out of the root once cleaned, no `?` query, no
  whitespace); the name is one plain
  `nixosConfigurations` attribute, with no `.` or whitespace. Whether the path
  holds a `flake.nix` is checked by `kest doctor` for a host (slice 7).
- **`checks.http`** (slice 4) is one URL or `null`; the check passes on any
  2xx. A list, or other status codes, can be added later as a new type
  without breaking a host that sets one URL.
- **`switch`'s outcomes** (slice 4) are `switched`, `pre-switch-failed`,
  `switch-failed`, `checks-failed`, `rolled-back` and `rollback-failed`;
  slice 5 added `reverted`. `switch-to-configuration` exiting non-zero (it
  exits 4 when a unit fails to start) is `switch-failed`, a failure like a
  failed check: the new system stays live, or is switched back under
  `rollbackOnFailure`, and the health unit doesn't run. A failure to set the
  profile is also `switch-failed`, with nothing changed. A revert sets the
  profile back to the system that was live before the switch (from slice 12,
  by moving it back to its generation when it held that system), then runs
  that system's `switch-to-configuration switch`.
- **`switch.json`** (slice 4) holds `from` and `to` (store paths), `state`
  (`switching`, `awaiting-confirm` from slice 5, then `done`), `outcome` once
  done, `started` and `finished` (UTC, RFC 3339), and from slice 12
  `activation: "boot"` for a `--boot` switch, and `reverted_to` once a revert
  ran: the system it put back, which for a `--boot` is the profile's, not
  the running one, and which the record's `store_path` names on `rolled back`.
  It is written,
  atomically, when the switch starts, when it starts awaiting a confirm, and
  when it ends. `switch` prints the
  final record on stdout and exits 0 only on `switched`. A path refused
  before anything runs (not a store path, no `switch-to-configuration`, no
  host module, or a timeout that isn't a finite span) writes nothing and
  exits 1.
- **What `switch` reads from the new system** (slices 4 and 5):
  `rollbackOnFailure`, `checksTimeout` and `confirmTimeout` from
  `<path>/etc/kest/host.json`, which the module writes; its absence is how a
  system without the module is refused. It runs `systemctl` and `nix-env`
  from `<path>/sw/bin`, so it doesn't depend on the transient unit's `PATH`.
- **The revert timer** (slice 5) is a deadline in the `kest-switch` process
  itself, the process that waits for the confirm, armed when
  `switch-to-configuration` returns. `kest.checks.timeout` and
  `kest.confirmTimeout` are systemd time spans and must be finite and
  greater than zero, since the window is their sum. If the timer fires while
  the health unit still runs, the switch reverts without waiting for it. A
  revert for want of a confirm is `reverted`; one that fails is
  `rollback-failed`, as under `rollbackOnFailure`. The timer lives only as
  long as that process: a reboot inside the window boots the new system,
  which is the profile, and nothing reverts it.
- **`confirm`** (slice 5) talks to the waiting switch over
  `/var/lib/kest/confirm.sock`, a root-only Unix socket that exists only
  while the switch is `awaiting-confirm`. It sends the resolved store path;
  the switch accepts only its own `to`, writes the final record and replies
  with it, and `confirm` prints that record and exits 0, whatever the
  outcome (a confirmed `checks-failed` stays live and is still a failure).
  It exits 1 when no switch is awaiting a confirm or the path is another
  system. A confirm that races the timer is either accepted before the
  revert starts or told the switch is no longer awaiting one.
- **`kest-pre-switch.target`** (slice 4) is `StopWhenUnneeded=`, so it is
  inactive again after each start and the next switch reruns the units
  required by it.
- **The record file** (slice 6) is root-owned and `0600`, so the deploy user reads it only through `sudo kest-activate record --read`. `switch.json` holds store
  paths, a state and times, nothing a store listing doesn't show, so it
  stays `0644`.
- **`record --read`** (slice 6) takes no stdin and prints
  `{"content": "<base64>", "hash": "<hash>"}`: the file's bytes and their
  `sha256:<64 lowercase hex digits>`, the hash a swap compares. With no
  file it prints `{"content": "", "hash": ""}`; an empty file has the hash
  of no bytes, so the two are told apart by `hash`. It exits 0 for both
  and 1 on any other failure (without sudo, the file can't be read), with
  nothing on stdout. It takes no lock: the file is only ever replaced by a
  rename, so one read sees one whole version. The activator still doesn't
  parse the content.
- **`record`** (slice 6) with no arguments reads one JSON object on
  stdin: `{"expected": "<hash>", "content": "<base64>"}`. `expected` is
  the `hash` `record --read` printed, or `""` for no file;
  `content` is the new file's bytes, at most 1 MiB, and may be empty but not
  missing. `record` prints
  `{"swapped": <bool>, "hash": "<hash>"}`, where `hash` is the file's after
  the call: the new content's on a swap, otherwise the current file's, or
  `""` when there is none. It exits 0 on a swap; 3 when the file's hash
  isn't `expected` (an overtaken deploy, which warns), leaving the file as
  it is; 2 on a malformed request (an uppercase hash among them) or any
  argument but `--read`; and 1 on any other failure, with nothing on stdout
  and the file unchanged. A failure to sync the directory once the new file
  is renamed into place is still a swap: exit 0, the swapped result, and a
  warning on stderr. An empty `expected` swaps only when there is no file,
  so two first deploys can't both write. The compare and the write hold an
  `flock` on `/var/lib/kest/record.lock` (root, `0600`), so two swaps on
  one host can't interleave; the write is a synced temp file in
  `/var/lib/kest`, renamed over `record.json`, leaving it root-owned and
  `0600`. Only root can write either, so `record` without sudo fails with
  1. `switch.json` uses the same write, at `0644`.
- **The protocol stays 1** with `switch`, `confirm` and `record` added: no kest client calls any
  verb but `version` until slice 9, so verbs added before then are part of
  protocol 1. Slice 7's `kest doctor` also calls `record --read`, which
  doesn't change that: the verb was already part of protocol 1. Slice 8's
  `kest diff` calls the same two verbs, and runs dry-activate through
  `systemd-run` rather than a new verb. Slice 9's `kest deploy` is the first
  client of `switch`, `confirm` and `record`, all already in protocol 1, so it
  stays 1. Slice 12 adds `switch --boot` and `switch --generation <n>`, and an
  optional `features` list to `version`'s output, and it stays 1 too: an
  older kest never passes the flags and reads the same output, and an older
  activator refuses them with exit 2 before anything runs. kest reads
  `features` (`switch-boot`, `switch-generation`) from the activator that
  will run the switch, and refuses a mode it doesn't list, so it never has to
  read that exit.
- **How `kest doctor` probes a host** (slice 7). Every SSH call is
  `ssh -o BatchMode=yes -o ConnectTimeout=10 -- <host> <command>`, so a
  missing key or unknown host key fails instead of prompting; a `host:` that
  is empty, starts with `-`, or holds whitespace or `/` is refused before
  anything runs. All of kest's SSH and Nix commands go through one package
  (`internal/nixhost`), behind a runner the tests replace.
  - *SSH* is `cat /etc/machine-id`, which both proves the connection and
    reads the id the duplicate warning compares. ssh's own exit 255 is a
    failure to reach the host. When it fails, the probes that need SSH are
    skipped; the flake check still runs.
  - *Nix trust* is `nix store ping --json --store ssh-ng://<host>`, with
    `NIX_SSHOPTS` carrying the same SSH options. Its `trusted` field is the
    trust probe: `0` fails (the copy would be refused), and a host Nix too
    old to report it warns.
  - *The activator* is `/run/current-system/sw/bin/kest-activate version`,
    the path the sudo rule names. Exit 127 means the current system doesn't
    import the module. A protocol kest doesn't list fails.
  - *The record owner* is `sudo -n kest-activate record --read`, run only
    once the protocol is known. The content is read as kest's record
    (`project`, `deploy`), and matched as a ConfigMap record is: the deploy
    name must agree, and a project left empty on either side matches. Any
    mismatch, an unreadable record or a failed read is a warning, since
    `deploy` (slice 9) is what refuses.
  - *The flake* fails when `<flake path>/flake.nix` doesn't exist. It is a
    failure, not a warning: no build can succeed without it.
  - *The duplicate machine-id* warns on each host target whose id another
    host target also printed.
  - *`.kest/saved/`* is checked per `nixos:` deploy with
    `git check-ignore -q -- .kest/saved/<deploy>.json` in the project, a
    warning in the Project section when any isn't ignored. It moved here
    from slice 13 so a project is told before it has a saved file to commit.
    Outside a git repo there is nothing to check. A project with no `host:`
    target gets neither this check nor any host section, so a cluster-only
    project's doctor output is unchanged.
- **How `kest diff` runs** (slice 8), through the same `internal/nixhost`
  runner and SSH options as `kest doctor`, in this order:
  - *The activator* is probed first, as `kest-activate version`: no
    activator, or a protocol kest doesn't list, fails before anything is
    built or copied. The record is then read as doctor reads it, and another
    owner, or a record that can't be read, is a warning.
  - *The build* is `nix build --no-link --print-out-paths
    <flake dir>#nixosConfigurations."<name>".config.system.build.toplevel`,
    run in the project with the flake dir made absolute (a bare relative
    name would be read as a registry flake), streaming Nix's output. A built
    system without `etc/kest/host.json` doesn't import the module and is
    refused, as `switch` would refuse it.
  - *The host's system* is `readlink -f` of `/run/current-system` and of the
    system profile, and the profile's `system-<n>-link`, for the generation.
    A host with no profile (a VM booted straight from a closure) shows none.
    A built path equal to the current system copies nothing, since the host
    already has it. It is **no changes**, which `deploy --confirm` will read,
    when the profile is that path too, or the host has no profile and so
    boots what it was started from. A profile naming another system (after a
    `nixos-rebuild boot`, say) is a change: the diff says a deploy resets the
    boot profile to the running system.
  - *The copy* is `nix copy --no-check-sigs --to ssh-ng://<host>`. A local
    build is unsigned, and the host's daemon accepts `--no-check-sigs` only
    from a trusted user, so Nix trust stays the guard.
  - *The closure diff* is `nix store diff-closures /run/current-system <path>`
    on the host, from `/run/current-system/sw/bin/nix`; `nvd` isn't used.
  - *Dry-activate* is `sudo -n systemd-run --unit=kest-dry-activate --collect
    --pipe --wait --quiet --service-type=exec -- <path>/bin/switch-to-configuration
    dry-activate`. `switch-to-configuration` needs root even to dry-run, and
    `systemd-run` is what the sudo rule already allows, so no verb is added
    and the protocol stays 1. The fixed unit name keeps two from overlapping.
  - Output: the header (`<deploy> → <target> (<host>)`) on stderr; the
    current, boot (when the profile differs) and new paths, the closure diff
    and the dry-activate lines on stdout, indented. A kernel change shows as a
    package change; kest adds no "reboot needed" note.
- **How `kest deploy` runs** (slice 9), through the same `internal/nixhost`
  runner and SSH options as `diff`, in this order:
  - *The activator* is probed as for `diff`. A `kest-switch` unit already
    running on the host is refused here, before the record is marked.
  - *The owner check and mark.* The record is read with `record --read`. One
    that names another deploy, or whose content isn't a kest record, is
    refused unless `--take-over`; so is a read that fails. Then the record is
    swapped to `attempting` with the hash just read (or `off` with records
    off, when one exists). A lost swap stops the deploy. With records off,
    a record already this deploy's is kept with `result: off`; a takeover
    (of another owner's record, or an unreadable one) writes a new `off`
    record naming this deploy, with `previous_owner` when there was one, so
    the old owner is refused next time as it would be with records on.
  - *The deploy scripts* run as for a cluster deploy, with `KEST_HOST` (the
    target's `host:`) and the target's AWS profile, and without `KUBE_CTX` or
    `KUBECONFIG`.
  - *The fingerprint* is taken after the scripts. `--confirm` refuses when it
    differs from the one `diff` took before its build; a plain deploy records
    it. It covers the flake's files from slice 10.
  - *The build and copy* are `diff`'s. `--confirm` skips both and switches to
    the diff's path, which the diff already copied (or which is the running
    system).
  - *The switch* is `sudo -n systemd-run --unit=kest-switch.service --collect
    --quiet --service-type=exec --property=StandardOutput=truncate:/var/lib/kest/switch.log
    --property=StandardError=inherit -- <path>/sw/bin/kest-activate switch
    <path>`. The deploy user isn't in `systemd-journal`, so the activator's
    output goes to `/var/lib/kest/switch.log` (`0644`, truncated per switch)
    rather than the journal, and kest streams that file. systemd refuses a
    second `kest-switch` while one is loaded.
  - *Following the switch* is a poll each second, each a new SSH call that
    reads the unit's `ActiveState`, then `switch.json`, then the log from
    where the last poll stopped. Reading the unit first means a unit seen
    ended has already written the `switch.json` read after it. The switch is
    this deploy's when `switch.json`'s `to` is its path and its `started`
    differs from the record there before the start; a unit that ends without
    one wrote nothing, so it was refused before anything ran. A poll that
    can't reach the host is retried for five minutes before kest gives up and
    says the host decides on its own.
  - *The confirm* is `sudo -n kest-activate confirm <path>` with `-o
    ControlMaster=no -o ControlPath=none` added, so an `ssh_config` that
    multiplexes connections can't carry it over an old one. A confirm that
    can't reach the host is tried again on each later poll that still shows
    `awaiting-confirm` for this path, each over a fresh connection, with one
    warning. A confirm the host refuses (no switch awaiting it, or the revert
    timer first) is a warning and isn't retried. Either way the outcome is
    read from `switch.json`.
  - *The outcome* maps to the record: `switched` is `ok` once the post-deploy
    scripts pass; `rolled-back` and `reverted` are `rolled back`, naming the
    system the host is back on (`from`); every other outcome, a failed
    post-deploy script, or a deploy that stops after the mark is `failed`,
    naming the attempted path. Every outcome but `switched` exits non-zero,
    and a rollback's message says a rollback never restores data.
  - *The final write* is a swap with the hash of kest's own mark. A lost swap
    (another deploy wrote since) is a warning and writes nothing, as for a
    ConfigMap record; so is any other failed write.
- **The host record's fields** (slice 9) are the ConfigMap record's, plus
  `store_path`, `generation` (the system profile's, when the profile is that
  path) and `activation` (`switch`, or `boot` from slice 12), all omitted
  from cluster records, and `previous_owner` (`project`, `deploy`) once a
  `--take-over` replaced one. A takeover starts with no `last_ok`; later
  deploys by the same owner carry `previous_owner` and `last_ok` forward.
  The new result `rolled back` reads, like `failed`, as not ok.
- **The fingerprint's flake files** (slice 10) are what Nix copies for the
  flake. In a git work tree that is the whole work tree, not the flake
  directory alone, since a flake in a subdirectory can import from `../`:
  the files `git ls-files --cached` lists from the work tree's root (so a new
  file counts once it is staged, as Nix sees it, and an untracked one
  doesn't). Outside git it is every file under the flake directory but
  `.git`. Each is labelled by its path from that root. A symlink counts by
  its target, not followed, as Nix copies it. A tracked file deleted from the
  work tree and a submodule's directory are left out. Only `git rev-parse`
  failing with "not a git repository" reads as outside git; any other
  failure, such as git missing or refusing the repository as not a
  `safe.directory`, is an error, since walking the directory instead would
  hash files Nix doesn't copy. The same root is what `--changed=<ref>`
  selects on, so any changed file under it selects the deploy; that includes
  an untracked one, which the fingerprint leaves out, and errs toward
  selecting. A flake directory that is a symlink, or sits behind one, is
  refused by `--changed` as any symlinked input is; one whose path crosses a
  symlink inside its work tree is refused by the fingerprint too, since git
  would then place the work tree's root wrongly.
- **Reading the record back** (slice 10), for `status --records` and
  `--changed=applied`, is the activator probe and `record --read`, over the
  same runner and SSH options as `diff`. A record that is missing, another
  deploy's or project's, unreadable, or not `ok` is changed, as a ConfigMap
  record would be, and so is one whose fingerprint differs. Only a record
  that would otherwise read as unchanged costs a third call, `readlink -f` of
  the system profile: a profile that isn't the record's `store_path` (a hand
  `nixos-rebuild`, or a host with no profile) is changed. A host that can't
  be reached is that deploy's reason, not a failure of the command. A deploy
  with `records: false` is refused by `--changed=applied`, as for any kind,
  and shows the record unknown in `status`.
- **How `kest drift` runs** (slice 11), through the same `internal/nixhost`
  runner and SSH options as `diff`:
  - *The evaluation* is `nix eval --raw
    <flake>#nixosConfigurations."<name>".config.system.build.toplevel.outPath`
    in the project, on the client, with `--no-write-lock-file`: a flake with
    no `flake.lock` stays without one, so a sweep changes neither the work
    tree nor the deploy's fingerprint. A failed evaluation is the deploy's
    error.
  - *The host* is `diff`'s `readlink` of `/run/current-system` and the
    system profile. No activator probe: reading two symlinks needs none.
  - *The result*: the running system is `CLEAN`; the profile alone is
    `CLEAN (reboot pending)`, `status: clean` with `reboot_pending: true` in
    `--json`, so the exit code treats it as clean. A clean host whose profile
    boots another system says so in the detail. Anything else is `DRIFT`,
    with the evaluated, running and (when it differs) profile paths.
  - *The record line*, only on `DRIFT`, costs one more call, `record
    --read`. The record's `store_path` equal to the running system is "git
    moved on"; another path is "changed outside kest". A missing record,
    another deploy's or an unreadable one, or a failed read, says that
    instead; none of them fails the check.
- **How `kest versions` runs** (slice 11). It is the one part of `versions`
  that leaves the project: per `nixos:` deploy, one SSH call and one local
  evaluation, no build.
  - *Running*: `VERSION_ID` and `BUILD_ID` from
    `/run/current-system/etc/os-release` (`config.system.nixos.release` and
    `.version`), and `nixpkgsRevision` from the current system's
    `nixos-version --json`. A system without `nixos-version`
    (`system.disableInstallerTools`) has no revision, which is not an error.
  - *Evaluated*: `nix eval --no-write-lock-file --json` of
    `config.system.nixos`, applied to its
    `release`, `version` and `revision` (`null` when nixpkgs isn't from git).
  - *Output*: two rows per deploy, `running` and `evaluated`, with release,
    version and the revision to 12 characters; `--json` has the full
    revision. A note names deploys whose two sides differ in version or (both
    known) revision. A side that can't be read shows `unread` and a note
    with the reason; `versions` still exits 0, as it does for any deploy.
    The deploys half's `schema` is 2, since `nixos` lists these rows instead
    of names.
- **How `--boot` runs** (slice 12). kest passes `switch --boot <path>`, once
  `version` from the built system's activator lists `switch-boot`; an older
  one is refused before the switch, with the record `failed`. The activator
  runs the pre-switch target, sets the profile and runs
  `switch-to-configuration boot`, and ends: `switched` on success, otherwise
  `switch-failed`, or under `rollbackOnFailure` a revert: the profile goes
  back to the generation it was on before, with `--switch-generation`, and
  that system's `switch-to-configuration boot` runs, so a pending boot from an
  earlier `--boot` stays the next boot (only a profile that wasn't on a
  generation link falls back to `--set` of the running system). There is
  no health unit, revert timer, confirm socket or `awaiting-confirm`, since
  the running system doesn't change. Everything else (owner check, scripts,
  build, fingerprint, `--confirm`) is a plain deploy's, and the record says
  `activation: boot`.
- **How `--rollback` runs** (slice 12).
  - *Which generation.* kest lists the profile's `system-<n>-link`s
    (`readlink -f` of each) and reads the profile's own generation.
    `--rollback=<n>` takes generation `n` if it exists. A bare `--rollback`
    takes the newest generation numbered below the profile's whose path is
    not the profile's path, so duplicates of the current system are skipped.
    No generations, no readable profile generation (a bare `--rollback`
    only), or nothing earlier holding another system is refused, as is a
    generation without `etc/kest/host.json`, all before the record is
    marked.
  - *The profile moves back, it doesn't grow.* The activator takes
    `switch --generation <n> <path>`, checks that `system-<n>-link` resolves
    to `<path>` (refused, writing nothing, if not), and sets the profile with
    `nix-env --switch-generation <n>` instead of `--set`, as `nixos-rebuild
    --rollback` does. Every revert of a live switch does the same when the profile's
    generation held the running system before the switch, and adds a
    generation with `--set` only when it didn't (a pending `--boot`). Without
    that, a revert would add a generation holding the old system, and the
    previous one would then be the system that just failed. Generations
    above the profile's stay until the next `--set` adds one after the
    highest.
  - *Whose activator.* The current system's, from its resolved store path,
    since the generation's own may predate `--generation`; kest refuses one
    whose `version` doesn't list `switch-generation`. The health unit and
    `host.json` are still the generation's, read from `<path>`. With
    `--boot` as well, the activator also needs `switch-boot`, and runs
    `switch-to-configuration boot` of the generation.
  - *What else runs.* The guards, the owner check and `--take-over`, the
    mark, the switch, its checks and confirm-or-revert, and the final record,
    as for a deploy. Nothing is built or copied, and neither
    `deploy_scripts` nor `post_deploy_scripts` run, since they belong to
    what git builds now, not to the generation. `--diff` and `--confirm` are
    refused with it.
  - *The record* has `flags.rollback: <n>`, the generation's `store_path`
    and `generation`, and no `commit` or `fingerprint`, since the system
    isn't what any commit builds now. `--changed=applied` and `status`
    read it as changed ("last deploy rolled back to generation n") until a
    deploy from git replaces it.
  - *The output* says the rollback never restores data, when it starts and
    when it ends, naming the generation and path.
- **How `diff --save` and `deploy --saved` run** (slice 13), through the
  same `internal/nixhost`.
  - *The flags* are `--save[=<file>]` on `diff` (and `deploy --diff`) and
    `--saved[=<file>]` on `deploy`, on both binaries; with no file, each is
    `.kest/saved/<deploy>.json` under the project, and a file given is read
    as a path from the working directory. Both are single-deploy modes and
    `nixos:` only, so they are refused in any batch and on a cluster deploy.
    `--save` on a run that doesn't only diff is refused, as is `--saved`
    with `--diff`, `--confirm` or `--rollback`.
  - *The saved file* is JSON: `deploy`, `target`, `store_path`, `commit`
    (HEAD, for the reader), `fingerprint`, `machine_id` and `saved_at`
    (UTC, RFC 3339). `--saved` refuses one that names another deploy or
    target, or lacks a store path, fingerprint or machine-id, before
    anything reaches the host. A commit other than HEAD is only a note,
    since the fingerprint is the check.
  - *The root* is made by a new verb, `sudo -n kest-activate save <path>`,
    from the current system, since the GC-root directory is root's. It
    resolves the path, refuses one that isn't a system importing the host
    module (as `switch` does), and replaces
    `/nix/var/nix/gcroots/kest/saved` with a symlink to it through a rename.
    `version` lists `save` for it; `diff --save` checks that before the
    build, and refuses an older activator. The machine-id is read and the
    root made after the diff, then the file is written, so a failed root
    leaves no file to deploy.
  - *`deploy --saved`* checks the fingerprint twice. After the activator
    probe and the busy check, and before the record mark, it fingerprints
    the inputs and refuses a mismatch ("run kest diff <app> --save again"),
    since a saved diff may be days old and an edit since the save is the
    common way it goes stale; then it reads `/etc/machine-id` and runs
    `test -e <path>`. After the deploy scripts it goes on as `--confirm`
    does, with the saved path and fingerprint in place of the diff's, so a
    script that writes into the inputs still fails the deploy, its advice
    naming `diff --save`.
  - *Dropping the root.* When a switch ends `switched` (live or `--boot`),
    the activator removes the root if it points at the path it switched to;
    `switch --generation` (a `--rollback`) never does. A lock file in
    `/var/lib/kest` serialises the drop with `save`, so a drop never removes
    a newer save's root. An activator from before slice 13 doesn't drop it,
    and the next `--save` replaces it.

## Order of work

Small slices, each one reviewable PR, each leaving master working and safe.
Slices 1–2 are config only; 3–6 are the host side, testable on their own in NixOS VM
tests in kest's flake; 7 onward wire the client to it. Nothing is usable end
to end until slice 9, and confirm-or-revert (slice 5) lands before it.

1. **Done. First slice: accept-lists per kind (mechanism 5), for today's kinds.**
   One declaration per target and deploy kind, one check for keys and
   executor flags, and the existing one-off checks (such as `prune` on a helm
   deploy, and `--only` refused in any batch (`--all`, `--changed`, or a glob that matches more than one deploy) as a single-deploy mode) moved onto it. No behaviour change. It comes first so that a
   `host:` target never exists on master without the refusals: without them
   a target with no `cluster:` resolves an empty kube context, and kubectl
   acts on whatever context is current.
   Its two open questions were later settled as refusals: a manifest deploy refuses the helm keys (`repo`, `version`, `release_name`, `set`, `values`), and a helm deploy refuses `--wait-timeout`, `--wait-all` and `--force-conflicts`.
2. **Done. `nixos:` source and `host:` target in config**, as new entries in the
   accept-lists. `Validate` checks kind agreement and one `nixos:` deploy per
   `host:` target; cluster-only commands refuse or skip a `host:` target;
   `kest list` shows KIND `nixos` and the host target; `diff` and `deploy` on
   a `nixos:` deploy refuse with "not implemented yet". No SSH, no Nix.
   The single-deploy modes `--boot`, `--rollback`, `--saved` and
   `--take-over` arrive with the slices that build them, so a `nixos:`
   deploy takes no executor flag but `--wait` until then. The `--wait=false`
   value rule is a pseudo-flag in the tuning list, so it goes through the
   same check and batch note as any other.
3. **Done. Module skeleton.** `kest.nixosModules.host`: deploy user, sudo rule, Nix
   trust, `/var/lib/kest`, the GC-root directory, and `kest-activate version`.
   A VM test imports it.
4. **Done. Activator `switch`, without confirm.** `kest-pre-switch.target`, profile,
   `switch-to-configuration`, `kest-healthy.service` from `kest.checks.*`,
   `rollbackOnFailure`, `switch.json`. VM tests for each outcome.
5. **Done. Confirm-or-revert.** The revert timer, its re-arm on `awaiting-confirm`,
   `kest-activate confirm`. A VM test where the new system breaks SSH and the
   host reverts.
6. **Done. Activator `record`.** The format-blind compare-and-swap, with a VM test
   for a lost race.
7. **Done. `kest doctor` for a host.** SSH, Nix trust, module and protocol version,
   duplicate machine-id, the record's owner, the flake path holds a `flake.nix`,
   and the `.kest/saved/` git-ignore check brought forward from slice 13.
8. **Done. `kest diff`.** Build, copy, dry-activate, closure diff; the no-changes
   result. A VM test diffs a host from a client over SSH.
9. **Done. `kest deploy`.** Guards, owner check and `--take-over`, record mark, scripts, build and copy, start and
   stream the activator, confirm, final record; `--confirm` carrying the
   path and fingerprint from the diff. A VM test deploys a host from a client
   over SSH, then refuses a deploy of another name until `--take-over`.
10. **Done. Fingerprint and records read back.** The shared enumerator for `nixos:`
    inputs; `status --records`, `--changed=applied`. A VM test reads the record
    back after a deploy, and selects the deploy once its flake is edited.
11. **Done. `drift` and `versions`.** `nix eval` of the toplevel's out path
    against the host's running system and profile; the NixOS release and
    nixpkgs revision, running and evaluated. The deploy VM test runs both
    after a deploy: drift reads a profile that boots the evaluated system as
    a pending reboot, and a flake that evaluates to another system as drift.
12. **Done. `--rollback` and `--boot`.** `switch --boot` and `switch
    --generation <n>` in the activator, with an optional `features` list in
    `version`; a revert moves the profile back to its generation. The VM test
    deploys with `--boot`, then rolls back through the profile's generations,
    once cancelling the pending boot and once switching a live system back.
13. **Done. `diff --save` / `deploy --saved`**, with the GC root. (The
    `kest doctor` check that `.kest/saved/` is git-ignored landed in slice 7.)
    `kest-activate save` makes the root, and a switch to the saved path
    drops it. The deploy VM test saves a diff, refuses it on a changed
    machine-id and a missing path, deploys it, and checks the root is gone.
14. **Done. User guide and example.** [NixOS appliance
    hosts](deploy.md#nixos-appliance-hosts) in deploy.md (scope,
    bootstrapping, checks and the pre-switch unit, secrets, rollback,
    `--boot`, `--take-over`, drift, versions, status, CI), and
    [examples/nixos-appliance](examples/nixos-appliance/): a `.kestconfig`
    with a host target, the `nixos:` deploy and a manifest route, and a flake
    whose host imports the module, with `kest.checks.*` and a pre-switch
    backup unit. [examples/ci/github-nixos-saved-diff.yml](examples/ci/github-nixos-saved-diff.yml)
    carries `diff --save` to `deploy --saved` as an artifact between jobs. A
    Go test loads the example's `.kestconfig` with the validator, and the
    `example-appliance` flake check evaluates its system against the host
    module.
