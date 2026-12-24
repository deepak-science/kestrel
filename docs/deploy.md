# `kest deploy` — app deploys (helm charts, raw manifests, NixOS hosts)

`kest deploy` applies an **app** to a resolved cluster, picking its executor
automatically: a helm chart (`helm upgrade --install`) or a directory of raw
manifests (`kubectl apply -f`). It's the cluster-agnostic, multi-app path —
kind, k3s, bare named contexts, EKS — with the same target resolution, guard
stack, and ambient-vs-profile policy that `kest swoop` uses for terraform.

It's built for "a bunch of apps, each its own chart or manifest set, on whatever
cluster" — each `deploys:` entry names one app and one source. For the design
rationale see [deploy-routines.md](deploy-routines.md). A third kind, a
`nixos:` deploy, ships a single-use appliance host's NixOS system over SSH;
its guide is [NixOS appliance hosts](#nixos-appliance-hosts).

## Config

Apps go under `deploys:` in `.kestconfig`. Each entry sets **exactly one**
source — `chart:` (helm) or `manifests:` (kubectl):

```yaml
deploys:
  # 1. local in-repo chart (a shared chart, or per-app — your call)
  homepage:
    chart: charts/app                 # local path, oci:// ref, or repo chart name
    values: [deploys/homepage.yaml]   # values files, layered in order (project-root relative)
    namespace: homepage               # optional; adds --create-namespace
    target: homelab

  # 2. third-party chart from a repo
  authentik:
    chart: authentik/authentik
    repo: https://charts.goauthentik.io
    version: "2024.10.1"
    values: [deploys/authentik.yaml]
    set:                              # optional inline --set overrides
      authentik.error_reporting.enabled: "false"
    target: homelab

  # 3. raw manifests (applied in NN- filename order, like kubectl apply -f dir/)
  gitea:
    manifests: k8s-manifests/gitea
    target: homelab

targets:
  homelab:
    cluster: my-cluster               # a named kube context (kind, k3s, …),
                                      # resolved via kubernetes.contexts or used
                                      # literally — not necessarily an EKS ARN
    kubeconfig: iac-live/cluster/kubeconfig   # optional explicit kubeconfig
```

Fields, per deploy:

| Field | Executor | Meaning |
| --- | --- | --- |
| `chart` | helm | local path, `oci://…` ref, or chart name (with `repo`) |
| `repo` | helm | chart repository URL (`--repo`) |
| `version` | helm | chart version (`--version`) |
| `release_name` | helm | helm release name (default: the deploy's key) |
| `values` | helm | values files, project-root relative, layered in order |
| `set` | helm | inline `--set key=value` overrides |
| `manifests` | kubectl | directory or file applied with `kubectl apply -f` |
| `server_side` | kubectl | apply and diff with `--server-side --field-manager=kest` (default `true`; see below) |
| `namespace` | both | `--namespace` (+ `--create-namespace` for helm) |
| `target` | both | **required** — key in `targets:` |
| `deploy_scripts` | both | override `helm.deploy_scripts` (`nil` = inherit, `[]` = skip) |
| `post_deploy_scripts` | both | scripts run after a successful apply and its rollout wait; not inherited ([below](#deploy-scripts)) |
| `snapshot_class` | both | VolumeSnapshotClass for `kest snapshot` / `--snapshot` (default: per-driver default class) |
| `snapshot_skip` | both | PVCs to leave out of snapshots: globs on the PVC name, or `namespace/name` |
| `snapshot_keep` | both | keep the newest N ready kest snapshots per PVC and delete older ones (default: top-level `snapshot.keep`; unset or `0` keeps all) |
| `snapshot_on_deploy` | both | snapshot before every apply, as if `--snapshot` were passed (default: top-level `snapshot.on_deploy`, else `false`) |

Each kind of deploy declares the keys it accepts, and a key its kind doesn't
accept is refused, naming the kind: `prune: true` on a helm deploy fails with
`deploy "homepage": prune does not apply to a helm deploy; helm deletes what a
chart stops rendering`. The kubectl-only keys (`server_side`,
`record_namespace`, `inventory`, `prune`, `prune_protected`, `prune_limit`) are
refused on a helm deploy; `server_side: false` and `inventory: false` ask for
nothing and pass. The helm keys (`repo`, `version`, `release_name`, `set`,
`values`) are refused on a manifest deploy, since kubectl applies the
manifests as they are.

### NixOS hosts (`nixos:` and `host:`)

A third deploy kind, for a single-use appliance host whose system is a NixOS
flake. This is the reference: the keys, the flags, and the steps `doctor`,
`diff` and `deploy` take. How to use it (scope, bootstrapping a host,
secrets, CI) is the guide under [NixOS appliance hosts](#nixos-appliance-hosts),
and the design is [nixos-deploys.md](nixos-deploys.md).

```yaml
targets:
  app-vm:
    host: myapp-vm            # an SSH destination: ~/.ssh/config Host, or user@host
deploys:
  myapp:
    nixos: nixos#myapp-vm     # <flake path>#<nixosConfigurations name>, relative to the project root
    target: app-vm
```

- A `host:` target accepts `host`, `records`, `aws_account` and `region`. It
  sets `cluster:` or `host:`, never both, and `kubeconfig`, `snapshot` and
  `record_namespace` are refused.
- A `nixos:` deploy accepts `nixos`, `target`, `records`, `deploy_scripts` and
  `post_deploy_scripts`. The cluster defaults `helm.deploy_scripts` and
  `snapshot:` don't reach it. It takes no executor flag but `--wait`,
  `--take-over`, `--rollback`, `--boot`, and `diff --save` and
  `deploy --saved`, and all but `--wait` need one named deploy;
  `--wait=false`, `--wait-timeout`, `--only`, `--snapshot*` and `-- <args>` are
  refused, naming the reason, and in a batch they are noted as ignored by it.
- A `nixos:` deploy needs a `host:` target and a `chart:` or `manifests:`
  deploy a cluster one; a host target has one `nixos:` deploy at most.
- `removed:` and `drift.ignore` refuse a `nixos:` deploy (and `removed:` a
  host target); `drift.exclude_deploys` takes one.
- `kest list` shows it with KIND `nixos` and RECORD `host`. `snapshot`
  refuses it, and skips it in a batch. A drift sweep checks it against its
  host: `CLEAN`, `CLEAN (reboot pending)` or `DRIFT`
  ([drift.md](drift.md#nixos-deploys)). `versions` prints the NixOS release
  and nixpkgs revision the host runs and the flake evaluates to.
  `status --records` and `--changed=applied` read its record back from the
  host: it is changed when the record isn't an `ok` one of this deploy, its
  fingerprint differs, or the system profile isn't the store path it names.
- `kest diff` (and `kestci deploy --diff`) on a `nixos:` deploy, alone or in a
  batch:
  1. checks the host's `kest-activate` protocol, and warns when the host's
     record names another owner;
  2. builds `<flake>#nixosConfigurations."<name>".config.system.build.toplevel`
     on the machine running kest, and refuses a system that doesn't import
     `kest.nixosModules.host`;
  3. stops when that is the host's `/run/current-system`, which already holds
     it: with **no changes** when the system profile is the same path or the
     host has none, otherwise noting that a deploy resets the boot profile to
     it;
  4. otherwise copies the closure to the host (`nix copy --no-check-sigs --to
     ssh-ng://<host>`), and prints `nix store diff-closures` from the current
     system and the new system's `switch-to-configuration dry-activate`, run as
     root through `sudo systemd-run`.

  It exits 0 with or without changes. The copy writes to the host's store but
  changes nothing that runs; the paths are garbage for the host's `nix.gc`.
- `kest deploy` (and `kestci deploy`) on a `nixos:` deploy, alone or in a
  batch, after the guards:
  1. checks the host's `kest-activate` protocol, and refuses while a
     `kest-switch` unit is already running there;
  2. reads the host's record and refuses one that names another project or
     deploy, or can't be read, unless `--take-over` (one named deploy only),
     which makes the host this deploy's and keeps the previous owner in the
     record; then marks it `attempting` (or `off` with `records: false`)
     before anything changes the host;
  3. runs the deploy's own `deploy_scripts`, with `KEST_HOST` set and no
     `KUBE_CTX` or `KUBECONFIG`;
  4. builds and copies the system as `diff` does; under `--confirm` (or
     `--saved`), it switches to the path the diff built (or saved) instead,
     without building again, and refuses when the deploy's fingerprint
     changed after the scripts;
  5. starts `kest-activate switch` from the new system in the `kest-switch`
     transient unit and prints its log as it runs; when the switch awaits a
     confirm, runs `kest-activate confirm` over a new SSH connection, then
     reads the outcome from `/var/lib/kest/switch.json`. A dropped connection
     is retried for five minutes, while the host confirms or reverts on its
     own;
  6. on `switched`, runs `post_deploy_scripts`, then writes the record `ok`;
     any other outcome, or a failed script, writes `failed` (`rolled back`
     when the host went back to its previous system) and exits non-zero.

  The record's fingerprint covers the deploy's config and scripts and the
  flake's files.
- `kest deploy <name> --boot` makes the new system the one the host boots
  next, with `switch-to-configuration boot`, and leaves the running system as
  it is: the pre-switch target still runs, but there is no health unit,
  revert timer or confirm, since nothing new runs until a reboot. The record
  says `activation: boot`. A host whose built system's `kest-activate` is
  older than `--boot` is refused before the switch.
- `kest deploy <name> --rollback` switches the host to the previous
  generation of its system profile, and `--rollback=<n>` to generation `n`,
  through the same guards, owner check, record, health unit and
  confirm-or-revert. "Previous" is the newest generation before the
  profile's own that holds another system. The profile moves back to that
  generation rather than gaining a new one, and so does an automatic revert,
  so a second `--rollback` goes further back instead of returning to the
  system that failed. A rollback builds nothing and runs no deploy scripts;
  the current system's `kest-activate` runs the switch, since the
  generation's own may be older. It never restores data, and its output says
  so: restore from what `kest-pre-switch.target` took. The record names the
  generation (`flags.rollback`) and no commit or fingerprint, so
  `--changed=applied` selects the deploy until the next deploy from git.
  `--rollback` with `--diff` or `--confirm` is refused, since there is
  nothing to diff; it combines with `--boot` and `--take-over`.
- `kest diff <name> --save` (and `kestci diff <name> --save`) keeps the
  system the diff built for a later `deploy --saved`, the way `plan --save`
  keeps a plan for `apply --saved`. It writes the store path, the commit, the
  deploy's fingerprint and the host's `/etc/machine-id` to
  `.kest/saved/<name>.json` in the project (git-ignore it; `kest doctor`
  warns when it isn't), or to `--save=<file>`, which a CI plan job can upload
  as an artifact. It also roots the path on the host at
  `/nix/var/nix/gcroots/kest/saved`, so `nix.gc` can't collect it before the
  deploy; there is one such root per host, and the next `--save` replaces it.
  A host whose `kest-activate` is older than `--save` is refused before the
  build.
- `kest deploy <name> --saved` (or `--saved=<file>`) switches to the saved
  path without evaluating the flake again. It refuses a file saved for
  another deploy or target, a deploy whose fingerprint no longer matches the
  saved one (the config or flake changed since the save), a host whose
  machine-id differs, and a path the host no longer has ("saved path is gone
  from the host, run diff --save again"), all before the record is marked
  or a deploy script runs. It checks the fingerprint again after the deploy
  scripts, as `--confirm` does, and refuses when a script wrote into the
  inputs. The activator drops the saved root once it has
  switched to that very path, which the system profile then holds; a deploy
  of another path or a `--rollback` leaves it. `--saved` with `--diff`,
  `--confirm` or `--rollback` is refused; it combines with `--boot` and
  `--take-over`.
- Commands that need a cluster (`exec`, `terraform -e`, `profile use` /
  `set` / `export`, a `roots:` binding) refuse a host target by name, and
  `profile use`'s picker leaves host targets out.
- `kest doctor` prints a `Host <target> (<host>)` section per host target,
  checking what a deploy will need, in that order:
  - **SSH**: `ssh <host>` reaches it, non-interactively (`BatchMode=yes`), so
    the key and host key must already be in place. A failure skips the probes
    that need SSH.
  - **Nix trust**: `nix store ping --store ssh-ng://<host>` works and reports
    the SSH user as a Nix trusted user there, which `nix copy` needs. It fails
    when the user is untrusted and warns when the host's Nix doesn't say.
  - **kest-activate**: the host's current system has `kest-activate` (it
    imports `kest.nixosModules.host`) with a protocol version this kest
    speaks.
  - **Record owner**: warns when the host's record, read with
    `sudo kest-activate record --read`, names another project or deploy.
  - **Flake**: fails when the `nixos:` deploy's flake path holds no
    `flake.nix`.

  It also warns when two host targets reach the same machine (the same
  `/etc/machine-id`), and, in the Project section, when `.kest/saved/` (where
  `diff --save` will write) is not git-ignored.

### Target resolution (cluster-agnostic)

A target's `cluster` is looked up in your global `kubernetes.contexts`; if it
isn't mapped, the literal value is used as the context name. So a bare named
context like `my-cluster` "just works" once it's in your kubeconfig (e.g. merged
in by hand or by a `just kubeconfig` helper). The optional `kubeconfig:` points
at an explicit file — handy in CI, or to read a terraform-output kubeconfig
without merging it into `~/.kube/config`. AWS profile resolution is unchanged:
for an EKS target it resolves the account's profile, and it stays empty for
non-AWS clusters.

## Usage

```sh
kest deploy gitea                    # kubectl apply -f k8s-manifests/gitea/
kest deploy homepage                 # helm upgrade --install homepage charts/app …
kest deploy homepage --diff          # read-only preview: helm --dry-run / kubectl diff
kest deploy gitea --confirm          # diff, ask, then apply in one run
kest deploy gitea --wait=false       # apply without waiting for workload rollouts
kest deploy gitea --wait-all         # wait on every workload, not just the ones the apply changed
kest deploy gitea --force-conflicts  # take back fields edited live
kest deploy apps --only web          # apply only web.yaml (or web.yml / web.json) from the manifest dir
kest deploy gitea --snapshot         # snapshot the app's volumes first; abort if that fails
kest deploy gitea --snapshot=false   # skip the snapshot snapshot_on_deploy would take
kest snapshot gitea                  # just the snapshots
kest deploy --all                    # every app
kest deploy 'web-*'                  # every app the glob matches; a batch if that's more than one
kest deploy graf                     # a substring: kest asks before deploying grafana (kestci refuses)
kest deploy --all --target homelab   # every app on a target
kest deploy --changed                # apps whose inputs changed since the merge-base with main
kest deploy --changed=HEAD~1         # ...or since a ref
kest deploy --list --changed=HEAD~1  # print that selection, deploy nothing
kest deploy --changed=applied        # apps whose inputs differ from what was last deployed, by their records
kest deploy list                     # table of every deploy: kind, target, source, version, dirty
kest deploy list --records           # ...plus each one's last deploy, read from the cluster
kest versions --target homelab       # chart versions and manifest images on a target, skew flagged
kest deploy gitea -- --validate=strict  # pass extra args straight to kubectl/helm
kest deploy gitea --force            # bypass guards (CI-only, clean-worktree, branch)
```

Flags that change how a deploy is carried out are checked against each
deploy's kind, like keys. **Tuning flags** (`--wait`, `--wait-timeout`,
`--wait-all`, `--force-conflicts`, `--snapshot*`, `-- <args>`) adjust a deploy
that would run anyway; in a batch each applies to the deploys whose kind takes
it, kest prints a note naming the ones that ignored it, and refuses it only if
none takes it. Manifest deploys take them all. Helm deploys refuse
`--wait-timeout`, `--wait-all` and `--force-conflicts`, which only the kubectl
apply reads: helm waits on its release itself (`--atomic --timeout 5m0s`; pass
`-- --timeout <duration>` to change it), and `--force-conflicts` is for
server-side apply. **Single-deploy
modes** (`--only`) change what the deploy does, so they need one named deploy:
they are refused with `--all`, `--changed`, `--list`, or a glob that matches
more than one deploy, even if `--target` narrows it to one. A glob that
matches one deploy is a single deploy. Selection, output, guard and global
flags are never checked.

### Deploying what changed

`--changed[=<ref>]` selects the deploys with an input that differs between a git ref and the working tree, untracked files included. A file moved from one deploy to another counts for both. A deploy's inputs are:

- its manifest directory: `.yaml`, `.yml` and `.json` files directly in it, which is what `kubectl apply -f` reads. Other files and subdirectories don't count.
- a local chart directory, recursively. A chart with `repo:` or an `oci://` ref isn't in the repo.
- its `values:` files and its deploy scripts, including inherited `helm.deploy_scripts` and its `post_deploy_scripts`.
- its own `.kestconfig` entry and its target's, compared field by field with the config at the ref. This is how a bumped `version:` on a third-party chart is seen. Snapshot settings don't count, since they change no object.

What a deploy script reads isn't tracked, only the script itself.

**Don't use symlinks for deploy inputs.** Paths are compared as written, so a change behind a symlink would be missed. Rather than skip it quietly, `--changed` refuses to run while a manifest directory, a file directly in one, a local chart directory, a values file or a deploy script is a symlink or sits behind one, and names each. Point the deploy at the real path.

Without a ref, the base is the merge-base with `main`/`master`, the same default as `kest swoop --changed`. On the default branch that is `HEAD`, so only uncommitted changes show: pass a ref there. Give the ref with `=`; `--changed HEAD~1` is refused, since the ref would be read as an argument.

Nothing changed is not an error: kest says so and exits 0. A `deploys:` entry removed since the ref is reported and left alone; its objects stay on the cluster until you delete them. The report says where the deploy's [record](#deploy-records) was left, worked out from `.kestconfig` and the manifests as they were at the ref, with no cluster asked:

```
note: deploy "gitea" was removed from .kestconfig since 3f2a9c1e4b5d; nothing deploys it now, and its objects are still on the cluster; its record is ConfigMap kest-record-gitea in namespace gitea, on target dev
```

For a helm deploy that is the release and its namespace. A deploy that had records off, or nowhere to keep one, is reported as such, with a reminder that a record from before may remain. The record is the last thing left that says what the deploy was; delete it with the rest, or have kest do it with a [`removed:` entry](#removing-a-deploy), in which case the note says that instead.

`--list` prints the selection, one name per line, and deploys nothing. It works with `--target` and `--changed`, or alone for every deploy. `--list --json` prints a JSON array.

The list names `removed:` entries too, since deploying one by name carries it out: every entry without `--changed` or with `--changed=applied`, and with a ref the entries added or changed since it.

A `--changed` or `--all` batch deploys in name order and keeps going when a deploy fails, so one app's failure doesn't hold back the rest. Each failure is printed as it happens, and the batch ends with a summary:

```
summary: 2 succeeded, 1 failed, 1 skipped
  succeeded alpha
  failed    beta: deploy script migrate.sh failed: exit status 1
  succeeded gamma
  skipped   remove docs from dev: a deploy in this batch failed
```

The exit code is non-zero if anything failed. A deploy answered no under `--confirm`, or with no changes to apply, counts as skipped, not failed. The batch's [`removed:` entries](#removing-a-deploy) run after the deploys and are skipped if any deploy failed, since a removal leaves alone what a deploy has just taken over, and a failed deploy may not have taken it over. A failed removal doesn't stop the other removals.

#### Since the last deploy: `--changed=applied`

`--changed=applied` asks the cluster and not git: it reads each deploy's [record](#deploy-records) and selects the deploys whose inputs no longer match it. The inputs are the same ones, compared by a fingerprint of their content, so it needs no git history and counts uncommitted edits. It needs cluster credentials, `--list` included.

A deploy is left out only when its record says the last deploy succeeded with exactly these inputs. Everything short of that selects it, and kest prints why:

| Reason | Meaning |
|---|---|
| `inputs changed` | the fingerprint differs from the record's |
| `no record` | never deployed with records on, or the record is gone; `(unplaced)` when there is nowhere to keep one |
| `last deploy failed`, `last deploy didn't finish` | the record is of a failure, or of a deploy that was killed or is still running |
| `last deployed with passthrough arguments` | arguments after `--` changed what was applied, and the fingerprint doesn't cover them |
| `release was upgraded outside kest` | a `helm upgrade` kest didn't run is the release's current revision |
| `chart version isn't pinned` | a remote chart with no `version:` installs whatever is newest |
| `can't read target …`, `not allowed to read it: …` | the cluster or the namespace couldn't be asked |

- A failed deploy is retried on the next run, which `--changed=<ref>` can't do once the ref has moved past it.
- A change made on the cluster by hand isn't seen: the record still matches git. `kest drift` finds those.
- A deploy with `records: false` has nothing to compare. A selection that includes one is refused; narrow it with `--target`, or deploy that one by name.
- A branch called `applied` is `--changed=refs/heads/applied`.

### Listing deploys

`kest deploy list` prints what `.kestconfig` defines, from config and git alone:

```
NAME     KIND      TARGET  NAMESPACE  SOURCE              VERSION  RECORD   DIRTY
gitea    manifest  dev     -          k8s-manifests/gitea -        gitea    *
grafana  helm      prod    monitoring grafana/grafana     8.0.0    release

2 deploy(s)
```

`RECORD` is where the deploy's [record](#deploy-records) is kept: a namespace, `release` for helm, `host` for a nixos deploy, `off`, or `unplaced`.

`DIRTY` marks a deploy with uncommitted changes to one of its [inputs](#deploying-what-changed), staged or not, untracked files included. A `?` there means an input is a symlink, so kest can't tell. `--target` and `--changed[=<ref>]` narrow the table. It says nothing about the cluster; `kest drift` does that. For bare names in a script, use `kest deploy --list`.

`--records` reads each deploy's record from its cluster and adds four columns:

```
NAME     ...  RECORD   DIRTY  LAST DEPLOY           COMMIT         BY            CHANGED
gitea    ...  gitea    *      2026-01-15T10:04:05Z  3f2a9c1e4b5d   kestci 2.0.0  inputs changed
grafana  ...  release         2026-01-12T08:30:00Z  9b1d07c2aa41*  kest 2.0.0    no
```

`CHANGED` is `no`, or the reason [`--changed=applied`](#since-the-last-deploy---changedapplied) would select the deploy. A `*` after the commit means the deploy was made from a tree with uncommitted changes to its inputs. The read is one `kubectl get` per namespace that holds records, plus one or two per helm release. A cluster that can't be reached shows as a reason, not an error.

`kest doctor` warns about a manifest or chart directory that no `deploys:` entry uses, going by the directories `kest config init` would propose. List the ones meant to have none under `coverage.ignore_dirs`.

### Deploy records

Every real apply leaves a record of itself on the cluster: the commit, a fingerprint of the deploy's inputs, when, which binary and version, and whether it succeeded. `--diff`, a declined `--confirm` and a passthrough `--dry-run` write nothing. The design, and what isn't built yet, is in [records.md](records.md).

- **Helm:** labels on the release (`kest/commit`, `kest/fingerprint`, …) and a description starting `kest`. `helm history` shows the description.
- **Manifests:** a ConfigMap `kest-record-<deploy>`, labelled `kest/record=true`, in the one namespace the deploy's manifests name:

  ```sh
  kubectl get configmap -n gitea kest-record-gitea -o jsonpath='{.data.record}'
  ```

A manifest deploy whose objects span namespaces, or name none, needs to be told where: `record_namespace:` on the deploy, on its target, or at the top of `.kestconfig`. Without one it is `unplaced` and has no record. The identity deploying needs `get`, `create` and `patch` on ConfigMaps in that namespace, and `list` to read records back; the built-in `edit` role has them. [records.md](records.md#permissions) has a Role for a namespace of its own.

```yaml
project: platform           # names the project in records; defaults to the origin remote
record_namespace: kest-system
records: false              # off for the project, a target, or one deploy; the narrowest wins
```

Before a manifest deploy changes anything it reads its record and marks it `attempting`. If the record can't be read, or exists and can't be marked, the deploy stops there: going on would leave a record that no longer matches the cluster. A record that can't be written the first time is only a warning. kest refuses to deploy over a record, or a helm release, that another project or another deploy wrote.

#### Inventory

With `inventory: true`, at the top of `.kestconfig` or on one deploy, a manifest deploy's record also lists the objects the deploy applied, under an `objects` key:

```sh
kubectl get configmap -n gitea kest-record-gitea -o jsonpath='{.data.objects}'
```

```json
[{"apiVersion":"apps/v1","kind":"Deployment","namespace":"gitea","name":"gitea","uid":"…"},{"apiVersion":"v1","kind":"Namespace","name":"gitea","uid":"…"}]
```

- The list is replaced only by a whole, successful deploy: one that failed, didn't finish rolling out, or ran with passthrough arguments (which can apply part of the manifests) never takes anything off it. When the apply itself went through and something after it failed, what it applied is added, so the list only ever shrinks on success.
- An object dropped from the manifests drops out of the list at the next successful deploy. On its own the inventory deletes nothing; `prune: true` is what acts on it.
- Turning `inventory` off removes the list at the next deploy. Like the other record settings it isn't one of the deploy's inputs, so changing it doesn't select the deploy under `--changed`; the list appears, or goes, the next time the deploy runs.
- It is off by default, needs records on, and doesn't apply to helm deploys, whose release already lists its objects. An `unplaced` deploy has nowhere to keep one and warns.

#### Pruning

Removing a file from a manifest dir leaves its object running. With `prune: true` a deploy deletes the objects it applied before and no longer does, going by its inventory (which `prune` turns on). The design is in [pruning.md](pruning.md).

```yaml
deploys:
  gitea:
    manifests: k8s-manifests/gitea
    target: dev
    prune: true
    prune_protected: [PersistentVolumeClaim]   # optional, see below
    prune_limit: 25                            # optional, default 10
```

Everything pruning deletes follows from those keys: no flag makes a deploy delete more, and `kest` and `kestci` behave the same. `--diff` and `--confirm` list what the deploy would prune under the diff, and an apply prints what it did:

```
no longer in the manifests:
configmap/old-settings in gitea would be pruned
persistentvolumeclaim/cache in gitea left: a PersistentVolumeClaim is pruned only with prune_protected: [PersistentVolumeClaim] on the deploy
    to keep it: kubectl annotate PersistentVolumeClaim cache --namespace gitea kest/resource-policy=keep --context my-cluster
configmap/shared in gitea left: deploy "gitea-extras" applies it
```

Pruning is for the plain case: an object this deploy applied, that nothing else applies, of a kind that is safe to delete. Anything else is left and reported, with the command that settles it.

- **Only after a whole, successful deploy.** A failed apply, an unfinished rollout, and a deploy with passthrough arguments prune nothing. Pruning goes by whatever inventory there is: a deploy that never kept one only records on its first run with `prune: true`, and what was orphaned before then still needs a manual delete, but one that already ran with `inventory: true` prunes on the first.
- **Namespaces and CustomResourceDefinitions are never pruned.** Deleting a Namespace deletes everything in it, and deleting a CRD deletes every object of its kind, whoever applied those. Both are reported on each deploy with the command to delete them by hand; see [below](#removing-a-namespace-or-a-crd). `prune_protected:` doesn't take them.
- **Protected kinds.** A PersistentVolumeClaim or PersistentVolume is reported and left, unless the deploy lists the kind in `prune_protected:`. It stays in the inventory, so it is reported on every deploy until it is deleted, opted in or handed over.
- **Keep annotation.** An object annotated `kest/resource-policy: keep` or `helm.sh/resource-policy: keep` is left, reported once as `kept`, and dropped from the inventory: the annotation hands it over, and kest doesn't look at it again. It is read from the live object, so `kubectl annotate` works on something whose file is already gone. This is the way out for any object pruning keeps reporting and you mean to keep.
- **Claimed objects.** An object that any manifest deploy on the same target still has in its files is left, so renaming a deploy or moving a file between deploys deletes nothing. The match is by kind, name and namespace.
- **Anything unclear holds the whole run back.** If one object can't be read, or isn't the object this deploy applied (it was deleted and something made another of the same name, which its UID shows), the deploy prunes nothing that run. It prints a warning naming the object, with the command to delete it and the command to keep it, and still succeeds. The same goes when another deploy's manifests can't be read, since what they still apply is then unknown.
- **`prune_limit`.** A deploy that would delete more objects than its `prune_limit` (default 10) deletes none and warns, so a bad merge can't empty a namespace. If the deletions are right, raise `prune_limit:` on the deploy and deploy again.
- **A refused delete fails the deploy.** When the cluster refuses a delete, for want of permission say, the apply stands, the record says `failed`, and the object stays in the inventory, so the next deploy, or `--changed=applied`, tries again. The output says what to grant, or the command to delete it by hand.
- **Held back isn't lost.** What a deploy leaves stays in the inventory, and `kest drift` reports it as no longer in git and still on the cluster.
- **What an object owns goes with it.** Pruning an object has the cluster delete whatever names it in `ownerReferences`, as `kubectl delete` would: a Deployment's ReplicaSets and pods, say. `ownerReferences` aren't read, so a manifest that sets one by hand, to an object in a deploy with `prune: true`, is deleted along with that object even if it is still applied.
- **Overtaken deploys.** Just before deleting, a deploy checks that no other deploy of the same app has touched its record since it started; if one has, it prunes nothing and fails. Two deploys of one app at once are still best avoided: the check narrows the race and doesn't close it.
- **Deletion isn't waited on.** `pruned` means the delete was accepted; a finalizer can keep the object around after the deploy ends. What the object owns is removed by the cluster in the background.
- **The deploy needs to list API resources** (`kubectl api-resources`), to address each delete, and `delete` on the kinds it prunes.
- A helm deploy doesn't take `prune:`: helm already deletes what a chart stops rendering. `prune: true` needs records on and a placed record.

#### Removing a Namespace or a CRD

A deploy that stops applying a Namespace says so every time, and leaves it:

```
namespace/staging left: a Namespace is never pruned, since deleting one deletes everything in it, whoever put it there
    once nothing else needs it: kubectl delete Namespace staging --context my-cluster
    to keep it: kubectl annotate Namespace staging kest/resource-policy=keep --context my-cluster
```

To remove it:

1. Take the Namespace and everything the deploy applied in it out of the manifests, and deploy. The deploy prunes the objects and leaves the Namespace.
2. Look at what is still in it. `kubectl get all` misses most kinds, so ask for each:

   ```sh
   kubectl api-resources --verbs=list --namespaced -o name \
     | xargs -n1 kubectl get -n staging --ignore-not-found --show-kind
   ```

   Anything listed belongs to another deploy, a helm release, a controller or a person. Records of other deploys (`kest-record-*` ConfigMaps) live here too if their `record_namespace` is this one.
3. Delete it with the command the deploy printed. The next deploy finds it gone and stops reporting it.

For a CustomResourceDefinition, drop the objects of its kind first and let a deploy prune them, then check that none are left anywhere before deleting the definition:

```sh
kubectl get gadgets.example.com --all-namespaces
kubectl delete CustomResourceDefinition.apiextensions.k8s.io gadgets.example.com
```

To keep either one, on purpose and for good, annotate it with the second command the deploy printed. It is reported once more as `kept` and then forgotten.

#### Removing a deploy

Taking an entry out of `deploys:` leaves everything it applied running, and no deploy is left to prune it. [`kest drift`](drift.md#objects-and-deploys-that-left-git) reports it as orphaned. To have kest delete what it left, say so in `.kestconfig`:

```yaml
removed:
  - deploy: docs
    target: dev
    prune_protected: [PersistentVolumeClaim]   # optional
    prune_limit: 25                            # optional, default 10
```

A removal runs wherever a deploy to that target would: `kest deploy docs` (the name now finds the `removed:` entry), and after the deploys of any `--all` or `--changed` run, under `kestci` too. `--diff` previews it and `--confirm` asks first.

A pipeline that deploys each name from `deploy --list` gets removals the same way, since the list names them. With `--changed=<ref>` an entry is listed only by the change that adds or edits it, so a removal that needs a second run, after a Namespace is deleted by hand, is run by name. A deploy moved to another target has its name under both `deploys:` and `removed:`; deploying it by name deploys it, then removes it from the old target.

```
info: removing docs from target dev (removed: in .kestconfig)
configmap/settings in docs pruned
service/docs in docs pruned
namespace/docs left: a Namespace is never pruned, since deleting one deletes everything in it, whoever put it there
    once nothing else needs it: kubectl delete Namespace docs --context my-cluster
    to keep it: kubectl annotate Namespace docs kest/resource-policy=keep --context my-cluster
docs: 1 object(s) of it are left on target dev, for the reasons above; its record stays until they are settled
```

- **Same rules as a prune.** It goes by the inventory in the deploy's record and deletes only the plain case. A Namespace or CRD is left, a protected kind needs `prune_protected:` on the entry, anything unclear or over `prune_limit` holds the run back with a warning, and a delete the cluster refuses fails the run. An object a current deploy has in its files is left to that deploy.
- **The record goes last.** Once nothing the record lists is left to settle, its ConfigMap is deleted and the output says the entry can go. Until then the record stays and each run picks up where the last one stopped. An app with a namespace to itself usually ends with you deleting that namespace by hand, which takes the record with it.
- **A helm deploy** is removed with `helm uninstall` of its release, unless an install or upgrade of it is under way.
- **A deploy that kept no inventory** can't be removed this way: kest never knew what it applied. The output gives the command to delete its record once you have deleted its objects.
- **Then delete the entry.** Left in place it costs one lookup per run and prints `nothing of it is left`. A name can't be under both `deploys:` and `removed:` for one target.
- The record is found the way drift finds orphans, so an identity that can't list ConfigMaps across namespaces only sees records in the namespaces current deploys use. The run says so when it finds nothing.

### Versions across deploys

`kest versions` prints, under its table for terraform roots, one row per chart version and per image tag the deploys name, with a deploy count. `--only deploys` leaves the roots out:

```
KIND   NAME                            VERSION     DEPLOYS  WHERE
chart  https://charts.example/grafana  8.1.0       2
chart  https://charts.example/grafana  8.0.0       1        grafana-old
image  ghcr.io/example/web             1.4.0       3
chart  -                               no version  1        loki
```

A chart or image held at more than one version is skew, and the row names the deploys off the most common version (at most five; `--json` has them all). Two apps on different tags of one image is often deliberate, so nothing here fails the command.

- A chart's version is `version:` from `.kestconfig`, or `Chart.yaml` for a chart in this repo. A remote chart with no `version:` installs whatever is newest and gets the `no version` row.
- Images are every `containers`, `initContainers` and `ephemeralContainers` entry in the files `kubectl apply -f` would read from a manifest deploy. The version is the tag, or the digest when there is no tag.
- A helm deploy's images are known only once the chart is rendered, so they aren't listed. A note under the table names those deploys, and `--json` lists them as `unrendered`.

It reads config and files alone: no cluster, no render, and no registry is asked what is newest. A `nixos:` deploy is the exception: one SSH call reads the NixOS release and nixpkgs revision its host runs, and one `nix eval` (no build) reads the ones its flake evaluates to. They print as a table of their own, a `running` and an `evaluated` row per deploy, and a note names deploys whose two differ or a side that couldn't be read. `--target` narrows the deploys, and the roots to those bound to the target under `roots:`. `--json` prints one document with a `roots` and a `deploys` half; the deploys half has `schema` (2), `deploys`, `entries`, `unpinned`, `unrendered` and, with nixos deploys, `nixos`: one object per deploy with `deploy`, `target`, `running` and `evaluated` (each `release`, `version` and `revision`, or `null` when unread) and `errors`. Schema 1 listed nixos deploys by name only. `--check` is about roots only.

`--diff` is the plan analog: `helm upgrade --dry-run` for charts, `kubectl diff`
for manifests (a present diff exits non-zero — kest treats that as "there's a
diff", not a failure). It's read-only and skips the guard stack.

`--confirm` (kest only, not kestci) runs the diff, asks, and applies in the same run. Guards are checked before the diff, so you aren't asked about an apply they'd refuse. A manifest diff with no differences skips the apply; helm's dry-run can't tell, so it always asks. Snapshots and deploy scripts run only after you say yes. Without a terminal it refuses rather than guess. For helm this is "same invocation", not atomic: the release can still change between the dry-run and the upgrade.

`--only <file>` applies part of a manifest deploy: files of its manifest dir, named with or without the extension, repeatable or comma-separated. It is for a dir that bundles several apps, so a bump to one needn't re-apply the rest. Only files `kubectl apply -f <dir>` would read count, so no subdirectories; a name that matches two files (`db.yaml` and `db.json`) must be given in full. The diff, change summary and rollout wait cover the named files only. Snapshots and deploy scripts run as for a whole deploy, but snapshot retention is skipped, since the wait checked only part of what the snapshots cover. It applies to one manifests deploy: not helm, a single-file `manifests:`, `--all`, `--changed`, `--list` or a glob that matches several deploys. A narrowed deploy is partial, like one with passthrough arguments: its record lists the files (`flags.only`) and reads as changed to `--changed=applied`, its inventory is left as it was, nothing is pruned, and a `removed:` entry of the same name waits for a whole deploy.

After a manifest apply, kest waits for the rollout of the Deployments, StatefulSets and DaemonSets the apply created or changed, then prints a summary with every workload's images. It compares each workload with a snapshot taken before the apply and sorts it into one of four cases:

| Workload | Before the apply | What kest does |
|---|---|---|
| created, or spec changed (`metadata.generation` moved) | any | waits; fails the deploy if it isn't ready in time |
| unchanged | ready | nothing (`unchanged` in the summary) |
| unchanged | an earlier rollout never finished | waits; fails the deploy if it isn't ready in time |
| unchanged | on the current spec, but pods unavailable | warns (`NOT READY` in the summary), exit code unaffected |

The third row is what makes retrying a failed deploy fail again instead of passing because the re-apply was a no-op. The fourth keeps a workload that is broken for its own reasons from holding up, or failing, a deploy that didn't touch it.

When every pod is already on the current spec but not all are available, a Deployment's `Progressing` condition tells the two apart: it only reaches `NewReplicaSetAvailable` once a rollout completes, so one that never did still counts as unfinished. A StatefulSet short of its replica count counts as unfinished too. StatefulSets and DaemonSets otherwise keep no such record, so one whose pods all exist on the current revision but never became available looks the same as one that is simply down, and retrying its failed deploy warns instead of failing.

All waited workloads share one deadline, `--wait-timeout` (default `5m`), so the worst case is a single timeout. `--wait-all` waits on every workload in the manifest dir and fails on any that isn't ready, changed or not. `--wait=false` skips the wait. If the pre-apply snapshot fails, kest can't tell what changed and waits on everything.

A change to only a ConfigMap or Secret moves no workload's generation, so there is nothing to wait on. Helm deploys already wait via `--atomic`, so `--wait` is a no-op there. Works the same on `kestci deploy`.

### Server-side apply (default for manifests)

Manifest deploys apply as field manager `kest` (`kubectl apply --server-side`); `server_side: false` on a deploy keeps client-side apply. It also prints its own change summary. kubectl reports every server-side object as `serverside-applied`, so kest compares each object's `resourceVersion` before and after the apply:

```
configmap/cfg unchanged
deployment.apps/web changed

0 created, 1 changed, 1 unchanged
```

What changes compared with client-side apply:

- **Live edits to fields kest manages fail loudly.** If someone ran `kubectl set image` or `kubectl patch` on a field the manifest sets, apply and `--diff` both fail with a conflict naming the field and the other manager. `--force-conflicts` takes the field back and reverts it to the manifest.
- **Fields removed from the manifest are removed from the object**, provided kest was their manager.
- **Fields other managers added and the manifest never mentions are left alone.** For example, a `nodeSelector` patched in by hand survives a re-apply, and `--diff` won't show it. Neither client-side nor server-side apply reconciles these fields; delete them by hand or recreate the object.

For a deploy last applied client-side, the first server-side run is usually a no-op: kubectl hands the client-side `last-applied` ownership to `kest`. The exception is an atomic field whose live value has server defaults filled in, such as a StatefulSet's `volumeClaimTemplates` (the API adds `volumeMode: Filesystem`). Then apply and `--diff` fail with `conflict with "kubectl-client-side-apply"`, and kest says so. Preview with `--diff --force-conflicts` (empty when only ownership moves), then apply once with `--force-conflicts`; later runs need neither.

Don't switch back to client-side afterwards. Client-side apply on a server-side-managed object warns about the missing annotation and re-adds it.

### Deploy scripts

`deploy_scripts` run before an apply, after the pre-deploy snapshot; `post_deploy_scripts` run after it succeeds, and after the rollout wait. `--diff` runs neither, and `--confirm` runs them only after you say yes. Each runs as `bash <script>` from the project root, with paths resolved against it, and stops the deploy at the first failure. A pre-deploy failure stops it before the apply. A post-deploy failure comes after it: the deploy reports `<app> deployed, but post-deploy script … failed`, exits non-zero, counts as failed in a batch, and skips snapshot retention.

Scripts get the deploy's target, not the caller's ambient cluster:

| Variable | Value |
|---|---|
| `KEST_DEPLOY`, `KEST_TARGET` | the deploy and its target |
| `KEST_SCRIPT_PHASE` | `pre` or `post` |
| `KUBE_CTX` | the target's context; empty means the current context |
| `KUBECONFIG` | the target's `kubeconfig:`, when it sets one; otherwise the caller's is left alone |
| `AWS_PROFILE` | the target's profile, as for the apply (kest only; kestci keeps ambient credentials) |

kubectl reads no context from the environment, so a script passes it: `kubectl --context "$KUBE_CTX" …`.

A post-deploy script suits a step the apply can't express. Restarting a workload whose config file changed, when the program only reads it at startup:

```bash
# Restart the exporter only when its ConfigMap changed since the last restart.
set -euo pipefail
k() { kubectl --context "$KUBE_CTX" -n monitoring "$@"; }
want=$(k get configmap exporter -o jsonpath='{.data}' | sha256sum | cut -c1-16)
have=$(k get deploy exporter -o jsonpath='{.spec.template.metadata.annotations.example\.com/config-hash}')
[ "$want" = "$have" ] || k patch deploy exporter -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"example.com/config-hash\":\"$want\"}}}}}"
```

Script files count as deploy inputs for `--changed` and the fingerprint; what a script reads doesn't.

### Volume snapshots (`kest snapshot`, `--snapshot`)

`kest snapshot <app>` takes a CSI `VolumeSnapshot` (`snapshot.storage.k8s.io/v1`) of every bound PVC in the app's namespace. The namespace is the deploy's `namespace:`, or for manifest deploys without one, the namespaces of the manifests' existing objects. Helm deploys need `namespace:` set. kest then waits until each snapshot is `readyToUse` (`--timeout`, default `10m`):

```
snapshot: gitea/data-gitea-0 → data-gitea-0-kest-20261111-142530 (class csi-snapclass)
snapshot: 1 ready
```

`kest deploy --snapshot` (and `kestci deploy --snapshot`) does the same before an apply, ahead of any deploy scripts, and aborts the deploy if a snapshot fails or times out. `--diff` never snapshots.

To snapshot on every apply without passing the flag, set `snapshot.on_deploy: true` at the top level, or `snapshot_on_deploy: true` on a deploy. A deploy's setting overrides the top-level one, and `--snapshot` / `--snapshot=false` override both for one run. kest and kestci read the same config, so a local deploy snapshots exactly when CI would.

```yaml
snapshot:
  on_deploy: true
deploys:
  monitoring:
    snapshot_on_deploy: false   # large, fast-churning volumes
```

- **Requirements:** the cluster needs the CSI snapshot CRDs and snapshot controller ([external-snapshotter](https://github.com/kubernetes-csi/external-snapshotter)) plus a CSI driver that supports snapshots. kest stays storage-agnostic; it doesn't use storage-specific backup CRDs.
- **Class selection:** each PVC uses `snapshot_class:` if set, which must match its storage driver. Otherwise it uses the VolumeSnapshotClass marked default for its driver, or the driver's only class.
- **All or nothing:** if any bound PVC can't be snapshotted (no class for its driver, e.g. a local-path volume, or a static PV with no storage class), kest creates nothing and lists the PVCs it couldn't snapshot. A pre-upgrade backup that silently skips a volume is worse than none. Leave a volume out on purpose in one of two places; kest prints each skipped PVC and why.
  - **Per target, by storage class:** `snapshot.skip_storage_classes` on a target lists storage classes that can't or shouldn't be snapshotted on that cluster, such as an NFS class with no snapshot support. `""` matches PVCs with no storage class, i.e. statically provisioned volumes. This covers every deploy on the target, so a new app with a share mounted doesn't fail its first snapshot.
  - **Per deploy, by PVC:** `snapshot_skip:` lists PVC names (globs, or `namespace/name`) the deploy doesn't need, such as a cache or a metrics store.

  ```yaml
  targets:
    homelab:
      cluster: my-cluster
      snapshot:
        skip_storage_classes: ["", nfs]
  deploys:
    media:
      manifests: k8s/media
      namespace: media
      target: homelab
      snapshot_skip: ["cache-*"]
  ```

  Any other volume that can't be snapshotted still fails the run.
- **Retention:** snapshots are labeled `app.kubernetes.io/managed-by=kest` and `kest/deploy=<app>`. By default kest never deletes them. Set `snapshot_keep: N` on a deploy, or `snapshot.keep: N` at the top level for every deploy, and kest keeps the newest N ready snapshots per PVC and deletes its older ones, printing each. `--keep N` (`--snapshot-keep N` on `deploy`) overrides the config for one run, and `0` turns retention off.

  ```yaml
  snapshot:
    keep: 5            # every deploy
  deploys:
    media:
      snapshot_keep: 2 # this deploy
  ```

  - **When:** `kest snapshot` deletes after the new snapshots are ready. `deploy --snapshot` deletes only after the apply and rollout wait succeed, so retries of a failing deploy accumulate snapshots instead of rotating out the last good ones. A manifest deploy skips retention, and says why, when the rollout wasn't checked (`--wait=false`), when a workload in the manifests is still not ready (including one the deploy didn't wait on because it was already degraded), or when `--dry-run` was passed through. A helm deploy skips it for `--dry-run`, `--atomic=false` or `--wait=false`. A retention failure after a successful deploy is a warning, not a failed deploy.
  - **Backlog:** `kest snapshot <app> --prune-only` applies retention without taking a new snapshot.
  - **Scope:** only snapshots carrying both kest labels, in the namespaces `kest snapshot` covers. Snapshots made by hand or by the storage system's own schedules are never touched.
  - **Never ready:** a snapshot that didn't become `readyToUse` takes none of the N slots, and is deleted once a newer ready snapshot of the same PVC exists.
  - **Deleted PVCs:** snapshots of a PVC that no longer exists are all kept, since they may be the only copy of its data; kest prints how many it left. The same goes for snapshots taken before a PVC was recreated under the same name.
  - **`deletionPolicy: Retain`:** deleting a `VolumeSnapshot` whose class retains leaves the backend snapshot in place. kest warns when that applies, or when it can't list the classes to check.
- **Restore** is a normal CSI restore: create a PVC with `dataSource` pointing at the snapshot.

### Guards

Applies go through the standard guard stack: CI-only, clean worktree, and
prod-only-from-main. `--force` bypasses all three for local applies. `--diff`
is exempt (read-only).

To turn one off on your machine without `--force`, set it in the global config (a `.kestconfig` can't):

```yaml
guards:
  require_ci: false   # local applies from a laptop; worktree and branch guards stay on
```

`kest doctor` warns while any guard is off.

## In CI (`kestci deploy`)

`kestci deploy <app>` is the non-interactive sibling: identical resolution, but
**ambient** credentials (it never sets `AWS_PROFILE`; kubeconfig comes from the
environment) and guards are always enforced — there is no `--force`.

```sh
kestci deploy authentik              # apply, ambient creds, clean-worktree + branch guards
kestci deploy --all --target homelab
kestci deploy gitea --diff           # read-only
```

Supply the kubeconfig the way that fits your runner: a `KUBECONFIG` secret, an
explicit `kubeconfig:` on the target (e.g. a terraform-output file written by an
earlier job step), or — for EKS — a step that writes a kubeconfig for the
cluster before `kestci deploy`. See [ci.md](ci.md) for the blast-radius tiering
that decides
*which* clusters should be driven from CI at all (Tier-2 platform/SSO stacks
usually shouldn't). A `nixos:` deploy needs SSH and Nix on the runner instead
of a kubeconfig; see [In CI (`kestci`)](#in-ci-kestci) under NixOS appliance
hosts.

## NixOS appliance hosts

A `nixos:` deploy ships a host's whole NixOS system, built from a flake, to a
`host:` target over SSH. This section is the guide; the keys, flags and
steps are listed under [NixOS hosts](#nixos-hosts-nixos-and-host) above, and
the design is [nixos-deploys.md](nixos-deploys.md). A worked project is
[examples/nixos-appliance](examples/nixos-appliance/): a `.kestconfig` with a
host target, the `nixos:` deploy and its manifest route, and a flake whose
host imports the module, declares its checks and backs up before each switch.

### Scope: one host, one app

It is for **single-use appliance hosts**: one NixOS VM or machine that runs
one application, such as a media server, a job server or an app VM. The host
exists for the app, so the host's system is the app's deploy: one `nixos:`
deploy per host (kest refuses a second on the same target), the host's checks
are the app's checks, one pre-switch unit backs up the app's state, and one
rollback policy covers both.

It isn't for a NixOS host that runs a hypervisor, since a switch there
restarts every guest with it (the guests can each be an appliance of their
own), or for a box shared by several apps, which would share one switch, one
set of checks and one rollback. kest can't tell what a system runs, so
nothing stops a host growing a second app; when one does, give it a second
appliance.

What kest enforces is ownership: the host's record names the project and
deploy that deploy it, and a deploy from another project, or under another
name, is refused until it passes `--take-over`.

A typical appliance is three pieces, each owned where it fits:

| Piece | Owned by | Run as |
|---|---|---|
| The VM shell, its first disk | a terraform root | `kest plan` / `kest apply` |
| Everything inside the guest | the flake's `nixosConfigurations.<host>` | `kest deploy <app>` (a `nixos:` deploy) |
| The route in from the cluster's ingress | a manifest deploy | `kest deploy <app>-route` |

### Bootstrapping a host onto `kest.nixosModules.host`

kest's flake exports a NixOS module that every host it deploys imports:

```nix
# flake.nix
inputs.kest.url = "github:deepak-science/kestrel";
outputs = { self, nixpkgs, kest }: {
  nixosConfigurations.myapp-vm = nixpkgs.lib.nixosSystem {
    modules = [
      kest.nixosModules.host
      ./configuration.nix
      {
        nixpkgs.hostPlatform = "x86_64-linux";
        system.configurationRevision = self.rev or self.dirtyRev or null;
      }
    ];
  };
};
```

The module creates the deploy user `kest` (`kest.user`; `kest.createUser =
false` uses one the host already declares), gives it passwordless sudo for
`systemd-run` and `kest-activate` only, makes it a Nix trusted user (which
`nix copy` needs), and installs `kest-activate`, the activator that runs the
switch on the host. It adds no SSH key option: set
`users.users.kest.openssh.authorizedKeys.keys` in the host's config.
`system.configurationRevision` is not kest's, but it puts the commit on the
system itself, readable with `nixos-version --configuration-revision`.

kest can deploy a host only once its running system imports the module:

- **A new host** gets it from its first image or install, built from the
  same flake (for a VM, the terraform root creates it from an image the flake
  builds).
- **An existing NixOS host** gets one switch by hand that adds the import, as
  a user that can already `sudo` there:

  ```sh
  nixos-rebuild switch --flake ./nixos#myapp-vm --target-host admin@myapp-vm --sudo
  ```

Then `kest doctor` checks what a deploy needs: SSH reaches the host
non-interactively, the SSH user is Nix-trusted, the running system has a
`kest-activate` this kest speaks, the record's owner, the flake path holds a
`flake.nix`, and `.kest/saved/` is git-ignored. Commit the flake's
`flake.lock`; a build without one writes it. `nixos-rebuild` stays the
break-glass path afterwards: a host kest deployed can be rebuilt by hand, and
`status --records` and `--changed=applied` then read the deploy as changed
until kest deploys it again.

### Checks and the pre-switch unit

kest's whole idea of healthy is `kest-healthy.service`, which the module
generates from the host's config, and its one hook is
`kest-pre-switch.target`:

```nix
kest = {
  checks.units = [ "myapp.service" ];            # Requisite= and After=: must already be active
  checks.http = "http://127.0.0.1:8080/health";  # polled from the host until it answers 2xx
  checks.timeout = "2min";                       # the check's TimeoutStartSec=
  confirmTimeout = "2min";                       # time to confirm once the checks are done
  rollbackOnFailure = false;                     # the default
};
systemd.services.myapp-pre-switch-backup = {
  serviceConfig.Type = "oneshot";
  script = "myapp-admin --backup";
  requiredBy = [ "kest-pre-switch.target" ];
  before = [ "kest-pre-switch.target" ];
};
```

- `checks.units` is only as good as the unit's readiness signal. A
  `Type=notify` unit that signals ready after its migrations, or an
  `ExecStartPost=` probe, makes "active" mean ready. A `Type=simple` unit is
  active as soon as it starts, even if it crashes a second later, so for it
  `checks.http` is the check. `checks.http` runs on the host, so it can reach
  a port the firewall keeps closed.
- The checks ship in the closure they check, so a change to one shows in
  `diff` and `drift` like any other change. `--wait-timeout` and
  `--wait=false` are refused for a named `nixos:` deploy, and ignored for it
  in a batch, with a note: the timeout is the host's.
- Units `requiredBy` `kest-pre-switch.target` run on the current system before
  each switch: the app's backup command, a filesystem snapshot from an
  existing module, or nothing. If one fails, the deploy stops with nothing
  changed. kest takes no snapshots and never restores one.
- `rollbackOnFailure = true` switches back when the switch or the checks fail.
  Leave it off for an app that migrates its data on start: the old system
  against the new schema can pass its checks and be worse than the failed
  deploy.

Whatever `rollbackOnFailure` says, the host reverts a switch kest doesn't
confirm. The activator arms a timer straight after the switch, for
`checks.timeout` plus `confirmTimeout`, and kest confirms over a new SSH
connection once the checks are done. A change that cuts SSH, the network or
the firewall is reverted on its own, with no connection needed; the deploy
records `rolled back`. A reboot inside that window boots the new system and
nothing reverts it.

### Secrets

Nothing secret goes in the flake: the Nix store is world-readable on the host
and in every cache the closure passes through, and `kest doctor` can't check
for it. kest moves no secrets itself. Two ways to get them there:

**In the closure, with sops-nix or agenix.** The ciphertext is part of the
system and the host decrypts it at activation with its own key (by default
its SSH host key, which must be a recipient before the first deploy that needs
it). A rotated secret is a new store path: `diff` shows it, the switch
installs it, and `--rollback` takes the old secret back with the old system.
kest needs nothing more.

```nix
# with sops-nix's module imported
sops.defaultSopsFile = ./secrets.yaml;
sops.secrets.myapp-env.restartUnits = [ "myapp.service" ];
systemd.services.myapp.serviceConfig.EnvironmentFile = config.sops.secrets.myapp-env.path;
```

**Out of band, through `deploy_scripts`.** A deploy script runs before the
switch with the client's credentials, so it can read a parameter store and
write root-only files over SSH:

```yaml
deploys:
  myapp:
    nixos: nixos#myapp-vm
    target: app-vm
    deploy_scripts: [scripts/myapp-secrets.sh]
```

- Scripts get `KEST_HOST` (the target's `host:`), `KEST_DEPLOY`,
  `KEST_TARGET`, `KEST_SCRIPT_PHASE`, and the target's AWS profile under
  kest (kestci keeps ambient credentials). They get no `KUBE_CTX` or
  `KUBECONFIG`; a script that calls `kubectl` anyway acts on the current
  context.
- Before the switch is the only order that works: a version that needs a new
  secret would fail its checks before a post-deploy script could write it.
- It isn't enough on its own: the switch restarts only units whose definition
  changed, so an unchanged unit keeps the old secret. Have the script restart
  the units whose file it changed, or set `restartTriggers` on a rotation
  counter kept in git (never the secret or its hash), so a rotation changes
  the unit and the switch restarts it.
- The script is a deploy input: an edit to it marks the deploy changed. What
  it reads isn't.
- Work that runs on the host and needs no client credentials belongs in a
  unit on `kest-pre-switch.target`, not in a script.

The example's [`myapp-secrets.sh`](examples/nixos-appliance/scripts/myapp-secrets.sh)
writes the file as root through the `systemd-run` the module's sudo rule
allows, and restarts the app only when the content changed.

### Deploying, rolling back, `--boot` and `--take-over`

```sh
kest diff myapp                    # build, copy, dry-activate, closure diff; changes nothing that runs
kest deploy myapp --confirm        # diff, ask, switch to the path the diff built
kest deploy myapp                  # build and switch; checks; record
kest deploy --target app-vm        # the host's one nixos deploy
kest deploy --changed              # nixos deploys among the rest
```

The build runs on the machine running kest, never on the host. `diff`
copies the closure to the host to dry-activate it there; paths that are never
deployed are garbage for the host's `nix.gc`. `diff` reports **no changes**
when the built system is the one the host runs and boots, and
`deploy --confirm` then switches nothing.

- **`--rollback`** switches to the previous generation of the host's system
  profile, `--rollback=<n>` to generation `n`, through the same owner check,
  checks, confirm and record. It builds nothing and runs no deploy scripts.
  It never restores data: after a bad migration, roll the system back, then
  restore from what the pre-switch unit took. The profile moves back rather
  than gaining a generation, so a second `--rollback` goes further back.
  `--changed=applied` and `status --records` show the deploy changed until a
  deploy from git replaces it. Generations `nix.gc` deleted are out of reach.
- **`--boot`** installs the system for the next boot without activating it
  (`switch-to-configuration boot`), for a kernel change or a unit that
  mustn't restart under load. The pre-switch unit runs; there are no checks,
  revert timer or confirm, since nothing new runs. kest doesn't reboot the
  host; until it is rebooted, `drift` reads `CLEAN (reboot pending)`. It
  combines with `--rollback`.
- **`--take-over`** deploys a host whose record names another project or
  deploy, or can't be read, and makes it this deploy's; the record keeps the
  previous owner. Use it once after renaming the deploy or moving the host to
  another project. `diff` only warns about another owner.

`--rollback`, `--boot`, `--take-over`, `diff --save` and `deploy --saved` each
need one named deploy and are refused in a batch.

### Drift, versions and status

```sh
kest drift                         # evaluated system vs the host's running system and boot profile
kest versions myapp                # NixOS release and nixpkgs revision: running vs evaluated
kest status --records              # last deploy, read from the host's record
kest deploy --changed=applied      # deploys whose record doesn't match their inputs
```

- `drift` evaluates the flake's system (no build) and compares its store path
  with the host's: `CLEAN` when the host runs it, `CLEAN (reboot pending)`
  when only the boot profile has it, `DRIFT` otherwise. On drift it says
  whether the record names the running system (git moved on) or not
  (changed outside kest). See [drift.md](drift.md#nixos-deploys).
- `versions` prints the NixOS release, version and nixpkgs revision the host
  runs and the flake evaluates to, and notes a deploy whose two differ.
- `status --records` and `--changed=applied` read the record over SSH: a
  deploy is changed when its record is missing, isn't an `ok` one of this
  deploy, has another fingerprint, or names a store path the system profile
  no longer holds (a hand `nixos-rebuild`).

Evaluating fetches every flake input, so `drift` and `versions` need the same
fetch access a build does.

### In CI (`kestci`)

`kestci diff` and `kestci deploy` run a `nixos:` deploy as they run any other:
guards always on, ambient credentials, no prompts. The runner needs:

- **Nix** with flakes on, and **fetch access to every flake input**,
  including private ones.
- **SSH to the host** as the deploy user: a key from `SSH_AUTH_SOCK` or
  `~/.ssh/config`, and the host key in `known_hosts`. kestci reads no key
  path from config, and SSH never prompts.
- **Network reach to the host.** For a LAN-only VM that means a self-hosted
  runner on that network. It may run on the host it deploys: the switch runs
  in a transient unit on the host, not in kestci's process.

A runner that can switch a host's system is root on that host. Give each host
its own SSH key, and treat who can push to the default branch as the real
gate. Put deploys of one app in one concurrency group, as for any deploy.

**Diff once, deploy that diff.** `kestci diff <app> --save=<file>` builds the
system, copies it to the host, roots it there so `nix.gc` keeps it, and writes
the store path, commit, fingerprint and the host's machine-id to the file.
Upload the file as an artifact; a later job, after an approval, downloads it
and runs `kestci deploy <app> --saved=<file>`, which switches to that path
without evaluating again. It refuses a file saved for another deploy or
target, inputs whose fingerprint changed since the save, another host, or a
path the host no longer has, all before the record is marked or a script runs,
and checks the fingerprint again after the deploy scripts. Both jobs check out
the same commit and run the same kestci. The next `diff --save` replaces the
host's root, so keep a later run from saving while one waits for approval. The
file holds nothing secret. A complete workflow is
[examples/ci/github-nixos-saved-diff.yml](examples/ci/github-nixos-saved-diff.yml).

Without `--save=<file>`, the file is `.kest/saved/<app>.json` in the project,
which should be git-ignored; a path outside the checkout, such as
`$RUNNER_TEMP`, keeps the work tree clean.

## What `deploy` is not

- **Not an image-tag pipeline.** `kest deploy` applies what's in your chart and
  values as-is — no image-tag resolution and no automatic values layering beyond
  the `values:` list you give it. Bake your own tags into values or pass `--set`.
- **Not GitOps.** No reconcile loop: nothing changes on the cluster outside a
  deploy you ran, and pruning is opt-in per deploy. Argo/Flux own continuous
  reconciliation if you want it.
- **Not the platform.** Cluster-tier helm (traefik, cert-manager, longhorn, …)
  belongs in terraform `helm_release` where its state lives. `deploys:` is for
  apps running *on* the platform.
