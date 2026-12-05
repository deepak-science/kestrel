# `kest deploy` — app deploys (helm charts + raw manifests)

`kest deploy` applies an **app** to a resolved cluster, picking its executor
automatically: a helm chart (`helm upgrade --install`) or a directory of raw
manifests (`kubectl apply -f`). It's the cluster-agnostic, multi-app path —
kind, k3s, bare named contexts, EKS — with the same target resolution, guard
stack, and ambient-vs-profile policy that `kest swoop` uses for terraform.

It's built for "a bunch of apps, each its own chart or manifest set, on whatever
cluster" — each `deploys:` entry names one app and one source. For the design
rationale see [deploy-routines.md](deploy-routines.md).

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
| `snapshot_class` | both | VolumeSnapshotClass for `kest snapshot` / `--snapshot` (default: per-driver default class) |
| `snapshot_skip` | both | PVCs to leave out of snapshots: globs on the PVC name, or `namespace/name` |
| `snapshot_keep` | both | keep the newest N ready kest snapshots per PVC and delete older ones (default: top-level `snapshot.keep`; unset or `0` keeps all) |
| `snapshot_on_deploy` | both | snapshot before every apply, as if `--snapshot` were passed (default: top-level `snapshot.on_deploy`, else `false`) |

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
kest deploy gitea --snapshot         # snapshot the app's volumes first; abort if that fails
kest deploy gitea --snapshot=false   # skip the snapshot snapshot_on_deploy would take
kest snapshot gitea                  # just the snapshots
kest deploy --all                    # every app
kest deploy --all --target homelab   # every app on a target
kest deploy --changed                # apps whose inputs changed since the merge-base with main
kest deploy --changed=HEAD~1         # ...or since a ref
kest deploy --list --changed=HEAD~1  # print that selection, deploy nothing
kest deploy --changed=applied        # apps whose inputs differ from what was last deployed, by their records
kest deploy list                     # table of every deploy: kind, target, source, version, dirty
kest deploy list --records           # ...plus each one's last deploy, read from the cluster
kest versions --only deploys         # chart versions and manifest images across deploys, skew flagged
kest deploy gitea -- --validate=strict  # pass extra args straight to kubectl/helm
kest deploy gitea --force            # bypass guards (CI-only, clean-worktree, branch)
```

### Deploying what changed

`--changed[=<ref>]` selects the deploys with an input that differs between a git ref and the working tree, untracked files included. A file moved from one deploy to another counts for both. A deploy's inputs are:

- its manifest directory: `.yaml`, `.yml` and `.json` files directly in it, which is what `kubectl apply -f` reads. Other files and subdirectories don't count.
- a local chart directory, recursively. A chart with `repo:` or an `oci://` ref isn't in the repo.
- its `values:` files and its deploy scripts, including inherited `helm.deploy_scripts`.
- its own `.kestconfig` entry and its target's, compared field by field with the config at the ref. This is how a bumped `version:` on a third-party chart is seen. Snapshot settings don't count, since they change no object.

What a deploy script reads isn't tracked, only the script itself.

**Don't use symlinks for deploy inputs.** Paths are compared as written, so a change behind a symlink would be missed. Rather than skip it quietly, `--changed` refuses to run while a manifest directory, a file directly in one, a local chart directory, a values file or a deploy script is a symlink or sits behind one, and names each. Point the deploy at the real path.

Without a ref, the base is the merge-base with `main`/`master`, the same default as `kest swoop --changed`. On the default branch that is `HEAD`, so only uncommitted changes show: pass a ref there. Give the ref with `=`; `--changed HEAD~1` is refused, since the ref would be read as an argument.

Nothing changed is not an error: kest says so and exits 0. A `deploys:` entry removed since the ref is reported and left alone; its objects stay on the cluster until you delete them. The report says where the deploy's [record](#deploy-records) was left, worked out from `.kestconfig` and the manifests as they were at the ref, with no cluster asked:

```
note: deploy "gitea" was removed from .kestconfig since 3f2a9c1e4b5d; nothing deploys it now, and its objects are still on the cluster; its record is ConfigMap kest-record-gitea in namespace gitea, on target dev
```

For a helm deploy that is the release and its namespace. A deploy that had records off, or nowhere to keep one, is reported as such, with a reminder that a record from before may remain. The record is the last thing left that says what the deploy was; delete it with the rest, or let [`deploy --remove`](#removing-a-deploy) do both.

`--list` prints the selection, one name per line, and deploys nothing. It works with `--target` and `--changed`, or alone for every deploy. `--list --json` prints a JSON array.

A `--changed` batch deploys in name order and stops at the first failure, like `--all`.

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

`RECORD` is where the deploy's [record](#deploy-records) is kept: a namespace, `release` for helm, `off`, or `unplaced`.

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
```

`--diff` and `--confirm` list what the deploy would prune under the diff, and an apply prints what it did:

```
no longer in the manifests:
configmap/old-settings in gitea would be pruned
persistentvolumeclaim/cache in gitea protected: a PersistentVolumeClaim is deleted only with prune_protected: [PersistentVolumeClaim]
configmap/shared in gitea left: deploy "gitea-extras" applies it
```

- **Only after a whole, successful deploy.** A failed apply, an unfinished rollout, and a deploy with passthrough arguments prune nothing. Pruning goes by whatever inventory there is: a deploy that never kept one only records on its first run with `prune: true`, and what was orphaned before then still needs a manual delete, but one that already ran with `inventory: true` prunes on the first.
- **Protected kinds.** A Namespace, PersistentVolumeClaim, PersistentVolume or CustomResourceDefinition is reported and left, unless the deploy lists the kind in `prune_protected:`. It stays in the inventory, so it is reported on every deploy until it is deleted or opted in.
- **A Namespace with something left in it.** Deleting a namespace deletes everything inside, so even an opted-in Namespace is left while it holds the deploy's own record, an object this prune is leaving (kept, protected, not its own, or failed to delete), or an object another deploy on the target applies. A manifest that names no namespace counts against every Namespace, since where it lands depends on the kube context. What blocks a Namespace stays in the inventory with it, so it goes on blocking.
- **A CustomResourceDefinition with objects left.** Deleting one deletes every object of its kind, so an opted-in CRD is left while a deploy on the target still applies an object of that kind, or one this prune is leaving exists.
- **Keep annotation.** An object annotated `kest/resource-policy: keep` or `helm.sh/resource-policy: keep` is left. It stays in the inventory and is reported as `kept` on each deploy, so that it goes on protecting the Namespace it is in; take the annotation off to let the next deploy prune it. The annotation is read from the live object, so `kubectl annotate` can protect something whose file is already gone.
- **An owner of something that is staying.** Deleting an object has the cluster delete what it owns. An object that owns something staying (by `ownerReferences`: an object this prune is leaving, one another deploy applies, or one this deploy just applied) is left too, and so on up a chain. Dependents go before their owners, and an owner stays if a dependent fails to delete. If one of the objects can't be read, nothing is pruned that run. Only objects a deploy listed are looked at: what a controller made from an owner goes with it.
- **Claimed objects.** An object that any manifest deploy on the same target still has in its files is left, so renaming a deploy or moving a file between deploys deletes nothing. The match is by kind, name and namespace.
- **Not the same object.** An object deleted and made again by something else has another UID than the one the deploy applied, and is left. It stays listed while it exists, so that it goes on protecting the Namespace it is in. The delete itself carries that UID for the API server to check, so one replaced at the last moment is left too.
- **Overtaken deploys.** Just before deleting, a deploy checks that no other deploy of the same app has touched its record since it started; if one has, it prunes nothing and fails. Two deploys of one app at once are still best avoided: the check narrows the race and doesn't close it.
- **Deletion isn't waited on.** `pruned` means the delete was accepted; a finalizer can keep the object around after the deploy ends. What the object owns is removed by the cluster in the background.
- **The deploy needs to list API resources** (`kubectl api-resources`), to address each delete, and `delete` on the kinds it prunes.
- **A prune that fails fails the deploy.** The apply stands, the record says `failed`, and the objects stay in the inventory, so the next deploy, or `--changed=applied`, tries again.
- **`kestci` prunes at most 10 objects per deploy.** A plan over that deletes nothing and fails the run; `kest deploy <app>` from a terminal has no limit.
- A helm deploy doesn't take `prune:`: helm already deletes what a chart stops rendering. `prune: true` needs records on and a placed record.

#### Removing a deploy

Deleting a `deploys:` entry, or pointing it at another target, leaves the app running where it was, with no entry left to deploy or prune. `kest drift` reports it as [orphaned](drift.md#objects-and-deploys-that-left-git); `--remove` deletes it:

```sh
kest deploy --remove docs --target dev
```

```
docs on target dev:
  orphaned: it is no longer in .kestconfig; its record is ConfigMap kest-record-docs in namespace docs, last deployed 2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kestci
  it applied 3 object(s): deployment.apps/docs in docs, service/docs in docs, namespace/docs

deployment.apps/docs in docs would be pruned
service/docs in docs would be pruned
namespace/docs protected: a Namespace is deleted only with --prune-protected Namespace

Delete 2 object(s) of docs from dev? [y/N]
```

- It goes by the inventory in the deploy's record, with the guardrails of a prune: protected kinds need `--prune-protected Kind,…`, the keep annotation and the UID are honoured, and what a deploy still in `.kestconfig` applies is left.
- The record is deleted once nothing it lists is left. If something was held back, the record stays, listing only that, and the command exits non-zero. A Namespace is among what is held back while anything inside it is.
- The plan can sit at the prompt, so before deleting anything the removal checks the record is still the one it read; if the app has been deployed again meanwhile, nothing is removed. The record itself is deleted only at the version the removal last wrote.
- It takes no other deploy flags: `--snapshot` and the rest are refused, not ignored.
- A record that says a deploy is under way is refused: wait for it, or if it was interrupted, deploy once more from a checkout that still has the entry.
- The namespace holding the record goes only when the record has nothing left to list. A helm release is checked again after the prompt, and left alone if its revision changed.
- A helm deploy's orphan is its release, which is uninstalled with `helm uninstall`.
- A deploy that kept no inventory can't be removed this way: kest doesn't know which objects were its own. The error gives the command that deletes its record once you have deleted the rest.
- Ownership is followed among the objects the removed deploy listed. An object some other deploy applies, which Kubernetes records as owned by one being removed, is deleted with its owner by the cluster: kest doesn't read every live object of every deploy to look for that.
- It finds the record the way `kest drift` does, with the same limits on how far it can see.
- It always asks, so it needs a terminal, and it is not in `kestci`: a deleted config line doesn't delete an app unattended. A deploy still in `.kestconfig` for that target is refused.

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

It reads config and files alone: no cluster, no render, and no registry is asked what is newest. `--target` narrows the deploys and leaves the roots out. `--json` prints one document with a `roots` and a `deploys` half; the deploys half has `schema`, `deploys`, `entries`, `unpinned` and `unrendered`. `--check` is about roots only.

`--diff` is the plan analog: `helm upgrade --dry-run` for charts, `kubectl diff`
for manifests (a present diff exits non-zero — kest treats that as "there's a
diff", not a failure). It's read-only and skips the guard stack.

`--confirm` (kest only, not kestci) runs the diff, asks, and applies in the same run. Guards are checked before the diff, so you aren't asked about an apply they'd refuse. A manifest diff with no differences skips the apply; helm's dry-run can't tell, so it always asks. Snapshots and deploy scripts run only after you say yes. Without a terminal it refuses rather than guess. For helm this is "same invocation", not atomic: the release can still change between the dry-run and the upgrade.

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
usually shouldn't).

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
