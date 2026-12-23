# Drift detection

`kest drift` checks every terraform root and every deploy against what's live,
without changing anything, and prints one table:

```
KIND    NAME     STATUS  DETAIL
root    dev/vpc  CLEAN   no changes
root    prd/rds  DRIFT   0 to add, 1 to change, 0 to destroy
                         ~   aws_db_instance.main
                               allocated_storage: 100 → 200
deploy  grafana  DRIFT   chart 7.3.0 deployed, 8.0.0 configured
deploy  web      DRIFT   kubectl-patch on deployment.apps/web: spec.template.spec.nodeSelector.disktype

4 checked: 1 clean, 3 drifted, 0 errored
```

It exits 0 when everything is clean, 2 when anything drifted, and 1 when a
check failed, the same contract as `plan -detailed-exitcode`.

## What each check does

| | check | drift when |
|---|---|---|
| terraform root | `plan -detailed-exitcode -lock=false -input=false` | the plan has changes |
| manifest deploy | `kubectl diff` (server-side for `server_side` deploys) | live objects differ from git |
| | `kubectl get --show-managed-fields` and a server-side `apply --dry-run=server` | a hand-run kubectl command owns a field git doesn't set |
| helm deploy | `helm status` | the release is missing, not `deployed`, or on a different chart `version:` |
| | `helm upgrade --install --dry-run=server`, then the two manifest checks on its output | live objects differ from the rendered chart, or a hand-run kubectl command owns a field the chart doesn't set |
| | `helm get manifest` | the release has an object the chart no longer renders |
| manifest deploy with an inventory | the deploy's record, and a `kubectl get` per object it no longer holds | an object it applied is gone from git and still on the cluster |
| nixos deploy | `nix eval` of the system's out path, and `readlink` of `/run/current-system` and the system profile over SSH | the host neither runs nor boots the evaluated system |
| each target | `kubectl get configmaps -A -l kest/record=true`, and helm release labels in the namespaces helm deploys use | a record has no deploy in `.kestconfig` behind it |

Plans skip the state lock, so a sweep never blocks a real apply. Their output
is captured, not printed. A drifted root lists each changed resource with its
changed attributes, the same rendering as `kest swoop plan --summary`, with
sensitive values masked; `--json` carries those lines in `details`. Run
`kest swoop plan <root>` for the full plan. Each plan is recorded to swoop
state, so `kest swoop list` shows when roots were last checked.

The sweep's planfile is written to a private temporary directory and deleted
when the check ends. A plan saved with `kest plan --save` is left alone.

### Live kubectl edits

Neither `kubectl diff` nor a server-side apply catches a field that someone
set with `kubectl patch` when your manifest never mentions that field: the diff
is empty and a re-apply leaves it in place. The managed-fields check catches it.
Any field manager named `kubectl` or `kubectl-*` (edit, patch, scale, set,
label, annotate, ...) counts as a live edit, but only for fields git doesn't
set. A server-side dry-run apply shows which fields those are. A field git does
set may still be co-owned by an old patch with the same value, which is
harmless, and `kubectl diff` reports it if the values differ. Two managers are exempt:
`kubectl-client-side-apply`, which is kest's own manager for `server_side:
false` deploys, and `kubectl-rollout`, which only stamps `restartedAt`.

To fold a live edit back into git, add the field to the manifest. To revert it,
remove the field from the object (`kubectl edit`), since a re-apply won't.

### Helm deploys

A helm deploy is rendered the way the next `kest deploy` would render it: a
server-side dry-run of `helm upgrade --install` with the deploy's chart,
version, values and `set:` entries. That needs helm 3.13 or newer and no
plugins. The rendered objects then go through the same `kubectl diff` and
managed-fields checks as a manifest deploy, so a changed value, an edit made
outside helm, and a `kubectl patch` of a field the chart never sets all show
up. Objects the chart places outside the release namespace are checked too.

Hooks aren't part of the rendered manifest and aren't compared. A chart that
generates a value on every render (a random password, a self-signed
certificate) reports drift on every sweep unless `drift.ignore` leaves that
value out ([below](#ignoring-part-of-a-helm-deploy)). A release that is
mid-operation (`pending-*`) reports only its status.

### Objects and deploys that left git

`kubectl diff` only sees what is still in git, so two more checks go by what
kest recorded on the cluster ([deploy records](deploy.md#deploy-records)):

```
deploy  web   DRIFT   no longer in git, still on the cluster: configmap/old-settings in web
deploy  docs  DRIFT   orphaned: it is no longer in .kestconfig; its record is ConfigMap kest-record-docs in namespace docs, last deployed 2026-01-15T10:04:05Z at commit 3f2a9c1e5b7d by kestci
                      it applied 3 object(s): deployment.apps/docs in docs, service/docs in docs, namespace/docs
```

- **A dropped object.** A manifest deploy with an [inventory](deploy.md#inventory) reports the objects it applied, no longer has in its files, and that are still on the cluster. With `prune: true` the next deploy deletes the plain ones and leaves the rest: a Namespace or CustomResourceDefinition, a protected kind that isn't opted in, an object that isn't the one the deploy applied. Those stay reported here until someone [settles them](deploy.md#pruning), which makes this row the place a prune that was held back shows up. Without `prune` they are all yours to delete. An object annotated to be kept, or one another deploy on the target applies, isn't reported.
- **An orphaned deploy.** After the per-deploy checks, each target the checked deploys name is searched for this project's records that no deploy in `.kestconfig` accounts for: the entry was removed, moved to another target, or turned into a chart. It gets a row of its own, under the name the record carries. A [`removed:` entry](deploy.md#removing-a-deploy) in `.kestconfig` has the next deploy run delete what it left; the row stays until that is done.

How far the orphan search reaches depends on what the identity may read:

- Record ConfigMaps are listed across namespaces (`kubectl get configmaps -A -l kest/record=true`) where that is allowed. Where it isn't, they are listed in the namespaces current deploys keep records in, and the sweep says so on stderr. A removed deploy that had a namespace to itself isn't found that way; `deploy --changed=<ref>` reports it [from git](deploy.md#deploying-what-changed) as the entry goes.
- Helm releases are looked at only in the namespaces current helm deploys use, the kube context's included when a deploy sets none. kest never lists Secrets across namespaces, and a namespace it may not list is named on stderr. A release is accounted for when a helm deploy on the same cluster has its name, namespace and deploy; one left by a changed `release_name:`, or by a failed or interrupted upgrade, is reported. Only a finished uninstall is passed over.
- A dropped object that can't be read fails the deploy's check; it isn't taken for gone.
- A target that no deploy names any more isn't searched.

Both checks only report. Nothing in a sweep deletes anything.

### NixOS deploys

A [`nixos:` deploy](nixos-deploys.md) is checked against its host, not a
cluster. kest evaluates the system's store path from the flake without
building it (`nix eval --raw <flake>#nixosConfigurations.<name>.config.system.build.toplevel.outPath`),
then reads `/run/current-system` and the system profile over SSH:

```
deploy  appliance  CLEAN (reboot pending)  the system profile boots it; the host runs /nix/store/…-nixos-system-app-vm
deploy  kiosk      DRIFT                   evaluated /nix/store/…-nixos-system-kiosk
                                           running   /nix/store/…-nixos-system-kiosk
                                           the running system is the one the record names (3f2a9c1 at 2026-01-15T10:04:05Z): git moved on
```

- **`CLEAN`**: the host runs the evaluated system. If the profile boots
  another one, the detail says so.
- **`CLEAN (reboot pending)`**: the profile boots the evaluated system but the
  host still runs another, as after `nixos-rebuild boot`. It counts as clean.
- **`DRIFT`**: neither. The detail gives the paths, and says whether the
  running system is the one the host's record names (git moved on since the
  last deploy) or not (someone rebuilt the host by hand).

The evaluation fetches every flake input, so a sweep needs the same access to
them that a build does. A host's record is its own deploy's, so a host target
isn't searched for orphans.

## Narrowing a sweep

`drift [name]` takes the [shared selector](ci.md#the-shared-command-line):

- a name checks the roots or deploys it matches (an exact name or a glob in
  kestci; kest also takes a substring)
- `--target <target>` checks the deploys on a target and the roots bound to it
  under `roots:`
- `--changed[=<ref>]` checks only what changed since the merge-base or `<ref>`;
  when nothing did, drift says so and exits 0
- the earlier `--only terraform|deploys` and `--dir <top-level dir>` still
  work, hidden, and print a deprecation warning

On top of that:

- `--exclude-root <path>` skips a root, or every root under a directory; `--exclude-deploy <name>` skips a deploy.
  Both repeat, and add to the [exclusions in `.kestconfig`](#exclusions).
- `--parallel N` sets how many checks run at once (default 4)
- `--init` runs `init` on each root first, one at a time, since terraform's
  plugin cache isn't safe for concurrent init. Without it, an uninitialized
  root is reported as an error.
- `--json` prints the results as a [JSON document](#json-output) instead of the table

A name, `--dir` or `--target` that matches nothing is an error, so a typo can't
shrink the sweep to whatever is left and report it clean. That holds with
`--changed` too: the name and filters are checked against everything first,
and only then narrowed to what changed. An empty `--changed` selection is the
normal case in CI and exits 0. An exclusion that matches nothing is an error too.

`--changed` combines with a name or `--target`, so CI can sweep just the
changed roots of one cluster:

```sh
kestci drift --init --changed=origin/main --target eks-dev
kestci drift --init --changed 'live/*'
```

### Exclusions

Checks a sweep should always skip belong in the project's `.kestconfig`, next
to the roots and deploys they describe, each with a reason:

```yaml
drift:
  exclude_roots:
    - path: prd              # a root, or every root under a directory
      reason: the CI role can't read prd state
      only: kestci
    - path: dev/dns
      reason: provider needs the VPN
  exclude_deploys:
    - name: grafana
      reason: chart generates a password on every render
```

`reason` is required. `only: kestci` or `only: kest` limits an entry to that
binary, for a check one posture can't run but the other can; without it the
entry applies to both. The global config can't set exclusions.

An excluded check stays in the table as `SKIPPED` with its reason, and in
`--json` with `"status": "skipped"`, so a sweep never reads as covering more
than it did. Skipped checks don't affect the exit code:

```
KIND    NAME     STATUS   DETAIL
root    dev/vpc  CLEAN    no changes
deploy  web      CLEAN
root    prd/rds  SKIPPED  the CI role can't read prd state

2 checked: 2 clean, 0 drifted, 0 errored; 1 skipped
```

A check excluded by flag is listed the same way, with the flag as its detail.
Only checks the selection reaches are listed: with `'dev/*'`, an excluded
`prd` root isn't. Every entry must still match a root or name a deploy, whichever
binary it applies to, so a renamed root can't leave a stale exclusion behind.

### Ignoring part of a helm deploy

`exclude_deploys` skips a whole deploy. `drift.ignore` leaves out only the
objects or fields a chart renders differently every time, and checks the rest:

```yaml
drift:
  ignore:
    - deploy: grafana                # a helm deploy
      kind: Secret                   # case-insensitive; empty matches any kind
      name: grafana                  # a glob; empty matches any name
      fields:                        # leave these out; empty leaves out the whole object
        - data.admin-password
      reason: chart generates the admin password on every render
    - deploy: grafana
      kind: Deployment
      fields:
        - spec.template.metadata.annotations["checksum/secret"]
      reason: checksum of the generated secret
    - deploy: grafana
      kind: Secret
      name: "*-tls"
      namespace: monitoring          # optional; the release namespace for objects that set none
      reason: self-signed cert, regenerated per render
      only: kestci
```

- `deploy`, `reason`, and `kind` or `name` are required. `only` works as it
  does for exclusions. Each rule must name a configured helm deploy: a manifest
  deploy's objects are in git, where a changing value can be fixed instead.
- A rule with no `fields` drops the matching objects from the check: no
  `kubectl diff`, no live-edit check, and no "no longer in chart" report.
- A field path is written the way drift reports one: dotted keys,
  `[name=web]` for a list item by key, `[0]` by position, and `["…"]` for a
  key with dots or brackets in it, such as `metadata.labels["app.kubernetes.io/name"]`.
  A path covers everything under it.
- For each matching object that is on the cluster, an ignored field is set to
  its live value before the diff, or removed when the live object doesn't set
  it, so neither `kubectl diff` nor the dry-run apply sees a difference there.
  A live `kubectl` edit to an ignored field isn't reported either. An object
  that isn't on the cluster is still reported whole.
- The deploy's row lists what its rules left out, and any rule that matched no
  rendered object, so a stale rule is visible:

```
KIND    NAME     STATUS  DETAIL
deploy  grafana  CLEAN   ignored (drift.ignore): Secret/grafana: data.admin-password; Secret/grafana-tls
```

`--json` carries the same list as `ignored` on the item. Ignored parts never
make an item drift.

`kest drift` refreshes each AWS SSO session once up front. `kestci drift` uses
ambient credentials like the rest of kestci; a fresh checkout needs `--init`.

## JSON output

`--json` prints one document:

```json
{
  "schema": 1,
  "generated_at": "2026-01-02T03:04:05Z",
  "commit": "9f2c1e0…",
  "items": [
    {"kind": "root", "name": "dev/vpc", "status": "clean", "summary": "no changes"},
    {"kind": "root", "name": "prd/rds", "target": "prod", "status": "drift",
     "summary": "0 to add, 1 to change, 0 to destroy",
     "details": ["~   aws_db_instance.main", "      allocated_storage: 100 → 200"]},
    {"kind": "deploy", "name": "web", "target": "dev", "status": "error", "error": "kubectl diff: …"},
    {"kind": "root", "name": "prd/dns", "status": "skipped", "summary": "the CI role can't read prd state"}
  ]
}
```

- `schema` moves when a field is renamed, removed or changes meaning. New fields don't move it, so ignore keys you don't know.
- `generated_at` is UTC. `commit` is the checked-out `HEAD`, absent outside a git repo; it says nothing about uncommitted changes.
- `target` is a deploy's target, or the target a root is bound to under `roots:`; absent for an unbound root.
- `status` is `clean`, `drift`, `error` or `skipped`. `details` lines are for people: their wording isn't covered by `schema`.
- `reboot_pending` is `true` on a clean nixos deploy whose host boots the evaluated system but doesn't run it yet.
- `ignored` lists what `drift.ignore` left out of a helm deploy's check; like `details`, its wording is for people.

Before 1.5 `--json` printed the `items` array alone.

`kest status --from <file>` reads this document back and shows each result with its age next to the roots' and deploys' last applies ([status.md](status.md)).

## In CI

```yaml
- name: Drift sweep
  run: kestci drift --init
```

The step fails on exit 1 or 2, which is the alert. For finer handling, branch
on the exit code as in
[`examples/ci/github-drift-detection.yml`](examples/ci/github-drift-detection.yml),
or parse `--json`. If the runner only has credentials for some roots, list the
rest under `drift.exclude_roots` with `only: kestci`, narrow with a glob or
`--target`, or keep a per-root matrix of `kestci plan -- -detailed-exitcode` as
that example does.
