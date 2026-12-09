# Deploy records — design

Status: **mostly implemented.** Records are written and read back: `deploy list --records` and `deploy --changed=applied` exist (steps 1 to 4 under "Order of work"), and roots keep a local record of their last apply (step 5). A deleted deploy is reported from git with where its record was, and `kest drift` lists orphaned objects and deploys (step 6). The claims under "Spike results" were run against a disposable local cluster (Kubernetes 1.35, kubectl 1.37, helm 3.17.3 and 4.3.1). Open decisions are listed at the end.

## Problem

Nothing says what was last deployed, from which commit, by which binary. Three things wait on that:

- `deploy --changed` on the default branch has no honest base. The previous push's commit skips an app whose deploy failed; the right base is what the cluster last got.
- A status view has no column that isn't derived from git.
- "When was this last deployed, and by CI or a laptop" has no answer.

## Shape

After every `deploy`, kest writes a small record next to the thing it deployed, with the tool that deployed it. It reads records back with `kubectl get`. kest creates no namespaces and no RBAC: where a record needs permissions the deploy doesn't already have, the docs give a manifest for an admin to apply.

| Deploy kind | Record lives in | Written by | Extra permissions |
|---|---|---|---|
| helm | labels on the release, which helm keeps on its own Secret | `--labels` on the `helm upgrade --install` kest already runs | none |
| manifest in one namespace | a ConfigMap in that namespace | `kubectl apply --server-side` after the apply | none for an identity that can already get, list, create and patch ConfigMaps there, as the built-in `edit` role can |
| manifest in several namespaces, or none | a ConfigMap in a `record_namespace`, once one is set | same | a Role in that namespace |

The record is written after the apply, so a namespace the manifests create exists by then.

### Which namespace

For a manifest deploy, the first of these that is set:

1. `record_namespace:` on the deploy.
2. The namespace the deploy's objects land in, read from the manifest file or files, when that is a single one.
3. `record_namespace:` on the deploy's target.
4. `record_namespace:` at the top of `.kestconfig`.

A deploy none of these places has no record. `deploy list` shows it as `unplaced` and `kest doctor` names it, with `record_namespace:` as the fix. There is no built-in fallback namespace: one would be somewhere most pipelines can't read, and a record a deploy can't read is one it can't keep honest (see Failures).

- Rule 2 keeps the common case free of configuration and of new permissions: an app whose manifests all say `namespace: web` records itself in `web`. It is read from files, so `deploy list` knows where to look without a cluster.
- `record_namespace:` is the only setting about records. The deploy's `namespace:` counts under rule 2 only as it does for kubectl: it is where an object that names no namespace lands. Snapshots find a deploy's namespaces the same way.
- Rule 2 doesn't apply when an object names no namespace and the deploy sets none, since that object lands wherever the kube context points. The built-in cluster-scoped kinds (Namespace, ClusterRole, CustomResourceDefinition and the like) are known and skipped. A cluster-scoped custom resource can't be told from a namespaced one without the cluster, so it reads as an object with no namespace. Nor does it apply to a file that wraps its objects in a `List`.
- A deploy that grows a second namespace moves its record to rule 3 onwards. The record it leaves behind would be believed again if the manifests went back to one namespace, so before applying, kest looks for this deploy's record in every namespace its manifests name and marks any outside the current placement `result: off`, under the same rules as any other mark. `record_namespace:` on the deploy pins the placement and avoids the move.
- `deploy list` prints the namespace each record is expected in.

### Opting out

Records are on by default, which changes what every deploy writes to a cluster, so they ship in a major version (2.0). `records: false` turns them off for a project, a target or one deploy, the narrowest setting winning:

```yaml
# .kestconfig
records: false          # whole project
targets:
  prod:
    records: false      # nothing recorded on this cluster
deploys:
  web:
    records: false      # this deploy only
```

- With records off kest passes no `--labels` or `--description` to helm and writes no new record.
- A record left from before would be stale the moment an unrecorded deploy runs, and believed again if records were turned back on. So a manifest deploy with records off that finds a record marks it `result: off` before applying, which reads as unknown from then on. If the record is found and can't be marked, the deploy stops before applying, as it does with records on. If the lookup itself fails, kest can't tell whether a record exists; it warns and goes on, which leaves the gap listed under open decisions.
- Helm needs no mark: an upgrade with no kest description already reads as unknown.
- An opted-out deploy shows as `off` in `deploy list --records`, not as its last recorded state.
- `deploy --changed=applied` refuses a selection that includes an opted-out deploy and names it, since it can't say whether that deploy changed. `--changed=<ref>` works as before.
- There is no per-run flag: a single unrecorded deploy would leave the previous record describing a cluster it no longer matches.
- `records: false` with `inventory: true` or `prune: true` on the same deploy is a config error, since the inventory lives in the record's ConfigMap. A project-wide `inventory: true` skips a deploy with records off.

### Contents

```json
{
  "schema": 1,
  "project": "github.com/example/platform",
  "repo": "github.com/example/platform",
  "path": "apps",
  "deploy": "web",
  "target": "dev",
  "result": "ok",
  "commit": "3f2a9c1e…",
  "dirty": false,
  "fingerprint": "v1-9b1d…",
  "at": "2026-01-15T10:04:05Z",
  "by": "kestci",
  "version": "1.6.0",
  "flags": {"force_conflicts": false, "extra_args": false},
  "last_ok": null
}
```

- A ConfigMap named `kest-record-<deploy>` holds this as one `record` key, labelled `app.kubernetes.io/managed-by=kest` and `kest/record=true`, applied with field manager `kest-record`.
- Deploy keys aren't restricted to what an object name allows. A key that is a DNS label of at most 51 characters is used as written; any other is lowercased, stripped to `[a-z0-9-]`, cut to 42 characters and suffixed with `-` and 8 hex characters of its hash. The record's `deploy` field holds the real key, and kest refuses to read or overwrite a record whose `deploy` isn't the key it is working on: `Foo` and a deploy literally called `foo-1a2b3c4d` can produce one name.
- A helm release carries the fields as labels, each value kept inside what a label allows (63 bytes of `[A-Za-z0-9_.-]`): `kest/commit`, `kest/fingerprint` (truncated), `kest/at` (Unix seconds), `kest/by`, `kest/version`, `kest/dirty`, `kest/deploy` (the key in the name-safe form above), `kest/deploy-id` (a hash of the key as written, since two keys can share a name-safe form) and `kest/project` (a hash of the project, for comparing).
- Two deploys can name one helm release through `release_name:`. That is a config error when they share a target and namespace. Two targets can also resolve to one cluster, which config can't see, so the check repeats at deploy time: kest won't upgrade a release whose `kest/deploy-id` is another deploy's, and a release whose `kest/deploy-id` isn't that of the deploy being read is not that deploy's record.
- `repo` is the origin remote as `host/owner/repo`, with no scheme and no credentials, and `path` is the project's directory within it. Both are absent without an origin. `project` defaults to the same remote but can be set to anything, and a record that should lead back to its source can't depend on that.
- The release description is `kest <short commit> <project>`, which is free text and carries the project in full. The repo and path follow when they differ from the project.
- `extra_args` is a boolean, carried on helm releases as `kest/extra-args`. The arguments themselves can hold secrets (`--set password=…`) and are never stored.
- A record with `extra_args: true` describes a deploy the fingerprint doesn't cover (`-- --set image.tag=…` changes what is applied and no input), so `--changed=applied` reads it as unknown and selects the deploy.
- `only` lists the manifest files a `deploy --only` applied, and is left out for a whole deploy. Such a record also describes part of the deploy, so `--changed=applied` selects it ("last deployed with --only"). It sets `extra_args: true` as well, so a kest that predates `only` reads it as partial too.
- The object list pruning needs ([pruning.md](pruning.md)) is a second key, `objects`, in the same ConfigMap, written only when `inventory: true`. The record is on by default; the inventory stays opt-in. pruning.md had one dedicated namespace that kest created; how an orphaned deploy is found without it is under Deleted deploys.

### Fingerprint

A hash of what the deploy applies, so "changed since last deploy" is a comparison that needs no git history and works from a dirty tree.

- Inputs are the ones `--changed` already counts: the manifest file when `manifests:` names one, or the files directly in the dir with kubectl's extensions, a local chart dir recursively, values files, deploy scripts, and the deploy's and its target's entries in the project `.kestconfig` less snapshot settings.
- One enumerator feeds both `--changed=<ref>` (is a changed path an input) and the fingerprint (hash every input), so the two can't select differently. Today `isInput` is a predicate over paths with no enumerator behind it.
- Content, and each file's place in the deploy (its path under the manifest or chart dir, its position among the values files or scripts): no modes, no mtimes, no absolute paths. The paths config names are hashed with the entry.
- Deploy scripts inherited from a machine's global config count by content alone, since their paths differ between a laptop and CI.
- The hash is prefixed with a scheme version (`v1-`, with no character a label value can't hold) and doesn't include the kest version, so upgrading kest doesn't mark every deploy changed.
- A remote chart with no `version:` has no fingerprint. Its record says `unpinned`, and it always reads as unknown.

### Reading

- `deploy list --records` adds last deploy, commit, by, and changed-since columns. It makes one `kubectl get` per namespace that holds records, so it needs cluster credentials; without the flag the command stays offline.
- `deploy --changed=applied` selects deploys whose fingerprint differs from their record, plus those with no record, an unreadable one, a failed one, or an unpinned chart. `--list` prints the reason per deploy.
- No record, an unreadable record and an unreachable target all render as unknown, never as unchanged. A namespace that refuses the list is unknown for its deploys alone; any other failure is taken for the cluster, and the target's remaining deploys aren't asked.
- `applied` is not a git ref here. A branch of that name is `--changed=refs/heads/applied`.

### Deleted deploys

Once a `deploys:` entry and its manifests are gone, config no longer says which namespace its record was in. A record with no deploy behind it is how `kest drift` finds an orphaned deploy ([pruning.md](pruning.md)), so it is looked for three ways, none of which needs a permission the deploy didn't.

- **Across namespaces, when allowed.** `kest drift` runs `kubectl get configmaps -A -l kest/record=true` and reports each record of this project that no current deploy accounts for. Nothing asks for this grant: cluster-wide `list` on ConfigMaps reads every ConfigMap, and it is used only where the identity already has it.
- **Otherwise the namespaces config knows.** When that list is forbidden, drift lists in each namespace a current deploy records in, and says the report covers only those. A deleted app that had a namespace to itself is not seen this way.
- **From git, as the entry goes.** A run given a ref (`deploy --changed=<ref>`, on either binary) compares the config at that ref with the tree's. An entry present then and absent now is reported with where its record was, placed by the rules above from the old config and the old manifests. This is the one that catches an app in its own namespace, at the moment the deletion merges.
- Helm records are release Secrets, and kest never lists Secrets across namespaces. A deleted helm deploy is found in the namespaces current helm deploys use, or from git.
- All three only report. Removing what a deleted deploy left is pruning.md's verb, run by an operator.
- Built so far: the report from git. It reads the old manifests with `git show` and asks no cluster, so it says where the record was kept, not whether it is still there. Manifests outside the project, or never committed, leave it unable to say. Also built: the two lists in `kest drift` ([drift.md](drift.md#objects-and-deploys-that-left-git)). A record counts as this project's when its `project` matches, or either side has none; a helm release only when the project is named. A record whose `target` isn't the one being searched is passed over, so two target names for one cluster don't report each other's deploys.

### Failures

- **Only a real apply writes.** `--diff`, a declined `--confirm` and a passthrough `--dry-run` change nothing on the cluster and write nothing, by the same test that keeps snapshot retention from running on them.
- **A passthrough flag can't move a recorded deploy.** `--context`, `--kubeconfig`, `--namespace` and their kin after `--` send the apply somewhere config doesn't say, where the record and the ownership checks wouldn't follow, so a deploy with records on refuses them. `--dry-run=none` is a real apply and is recorded as one.
- **Helm's own environment is followed.** The release is looked up in `HELM_NAMESPACE` when the deploy sets no `namespace:`, and in ConfigMaps under `HELM_DRIVER=configmap`. Any other driver keeps releases where kest can't check whose they are, and the deploy stops unless records are off.
- **The lookup comes first, and only "not found" means no record.** A manifest deploy reads its record, and marks it, before anything that changes the cluster: ahead of deploy scripts and the pre-deploy snapshot, not just ahead of the apply. Forbidden, or any other error, stops the deploy there: a record may exist that this identity can't keep current, and someone who can read it would later see a stale one.
- **A deploy with no record that can't write one gets a warning, not a failure.** The warning names the verb and namespace kubectl was refused and points at the manifest below. With no record, `--changed=applied` selects the deploy every time, which is safe.
- **The record's name is reserved.** A manifest that itself defines a ConfigMap named like the deploy's record in that namespace is a config error, and kest never writes over a ConfigMap that lacks the `kest/record` label.
- **A stale record is the unsafe case.** If the record says A, B is applied and the record isn't updated, then a later return to A reads as unchanged and is skipped while the cluster runs B. So a manifest deploy that finds a record marks it `result: attempting` before it applies, and replaces that after. `attempting` reads as unknown.
- **If an existing record can't be marked, the deploy stops before applying.** The identity could write it before and can't now, and going on would leave the stale record above. `records: false` is the way past.
- **A failed manifest deploy** writes `result: failed` with the attempted commit and keeps the previous good record under `last_ok`, as the `attempting` mark does. That takes a read before the write.
- **Failed means the command failed,** not only the apply: a rollout that times out or leaves a workload unready after a clean apply is recorded as failed too, so `--changed=applied` retries it. `ok` is written once `deploy` is about to exit 0.
- **A process killed mid-apply** leaves the record at `attempting`, so the deploy is selected again.
- **Helm needs no marking.** The labels are written with the release, so a record can't lag it. An upgrade by kest with records off passes no description and reads like one made outside kest, below.
- **Two deploys of one app at once are the caller's to prevent,** with a CI concurrency group per app. kest doesn't serialise deploys today and two interleaved applies have no defined result, with or without records. Records don't add a lock. Where a record already exists, the final write carries the `resourceVersion` the `attempting` mark returned, so an overtaken deploy loses the write, warns, and leaves the newer record; a first deploy has nothing to carry and gets no such check.
- **A failed helm upgrade** needs nothing from kest: helm marks the revision failed with the attempt's labels, and a rollback revision carries the labels of the revision it restored.
- **A `helm upgrade` run outside kest** carries kest's labels forward unchanged, so the labels alone would lie. The record is trusted only when the deployed revision's description is kest's, or is helm's `Rollback to N` and revision N's is.

### What a record is not

A record answers "has git changed since kest last deployed this". It does not answer "does the cluster match git"; that is `kest drift`.

- **The working assumption is that kest is the only thing deploying.** A cluster where a pipeline runs kest and people also `kubectl apply` by hand gets records that are accurate about kest and silent about the rest.
- **`--changed=applied` does not revert manual changes, by design.** A hand-applied patch or edit leaves the record matching git, so the deploy is not selected and the change stays until the deploy's inputs change or someone deploys it by name. `--changed=<ref>` behaves the same way today.
- **`kest drift` is what finds them.** It diffs live objects against git and reports fields a `kubectl` field manager owns. A scheduled sweep beside the deploy pipeline covers what records can't see.
- **Helm is the exception.** An upgrade made outside kest is visible in the release itself, so its record reads as unknown and the deploy is selected.
- **A missing record costs one deploy.** It reads as unknown, the deploy is selected, and the apply is idempotent. The exception is the pruning inventory: without it kest doesn't know what it applied before, so objects since removed from git are left running, never deleted.
- **A record is bookkeeping, not a security boundary.** Anyone who can write the ConfigMap can make it say anything, and kest believes it.

### Project identity

The record holds a `project`: the `project:` key in `.kestconfig`, defaulting to the origin remote as `host/owner/repo`. kest refuses to overwrite a record whose project differs and says so. For helm that is a check before the upgrade, since `helm upgrade --install` would take over another project's release and replace its labels without complaint. Two projects that deploy a same-named app into one shared `record_namespace` separate by setting different ones; namespaced deploys in different namespaces never collide. The name stays `kest-record-<deploy>` with no project in it.

`repo`, `path` and `commit` are there for a reader that isn't in the project's checkout. With them, the records on a cluster say which repo and commit each deploy came from, across every project that deploys there, with no list of projects kept anywhere. Nothing in this proposal reads them that way yet; see open decisions.

## Permissions

What kest runs, and what each needs on `configmaps` in the record's namespace:

| Operation | Command | Verbs |
|---|---|---|
| first write | `kubectl apply --server-side --field-manager=kest-record` | `create`, `patch` |
| later writes | same | `patch` |
| keep `last_ok`, check project | `kubectl get configmap kest-record-<deploy>` | `get` |
| `deploy list --records`, `--changed=applied` | `kubectl get configmaps -l kest/record=true` | `list` |
| records of deleted deploys | `kubectl get configmaps -A -l kest/record=true` | `list` in every namespace; optional, see Deleted deploys |

Helm deploys read their record with `kubectl get secrets -l owner=helm,name=<release>`, which is access helm itself already requires. That returns every revision; the record is the one with the highest `version` label. If its `status` is `deployed` its labels are the record, subject to the description rule under Failures. The description is in the release itself, so that rule costs one `kubectl get` of the newest revision's Secret, and one more for the revision a rollback names; a rollback to a revision helm's history no longer holds reads as unknown. Any other status (`failed`, `pending-upgrade`) reads as a failed or interrupted attempt, which is unknown.

`kest doctor` checks each target with `kubectl auth can-i` and prints which records it couldn't write.

### Deploys in one namespace: nothing to do

An identity bound to the built-in `edit` ClusterRole in the app's namespace, the usual grant for a deploy pipeline, already has every verb above there.

### Deploys in several namespaces, or none: one Role

For a `record_namespace: kest-system` (the name is yours to choose). Applied once by a cluster admin. It can live in the same repo as a manifest deploy that an admin runs, or as a terraform root; kest doesn't apply it for you.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: kest-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kest-records
  namespace: kest-system
rules:
  - apiGroups: [""]
    resources: [configmaps]
    verbs: [get, list, create, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: kest-records
  namespace: kest-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: kest-records
subjects:
  - kind: ServiceAccount
    name: ci-deployer
    namespace: ci
  # Or, for a pipeline that authenticates as a member of a group:
  # - kind: Group
  #   name: kest-ci
  #   apiGroup: rbac.authorization.k8s.io
```

To grant less, give `get`, `create` and `patch` a `resourceNames:` list of the records themselves (`kest-record-<deploy>` for each deploy that records here) and keep `list` in a rule of its own. Server-side apply creates with a request that carries the name, so the restriction holds for creation too: under such a Role an apply of a listed name succeeds, an apply of any other name is refused, and `kubectl create` is refused for every name. The list then has to follow `deploys:`.

How a pipeline comes to be one of those subjects:

- **ServiceAccount:** a runner inside the cluster uses its pod's account; one outside uses a kubeconfig holding a short-lived token from `kubectl create token`.
- **EKS:** an access entry for the pipeline's IAM role with `kest-ci` among its Kubernetes groups. Prefer the group and this Role to widening an EKS access policy's namespace scope to `kest-system`, which grants far more than records.
- **OIDC-authenticated clusters:** a group claim mapped to `kest-ci`.

## CI

Deploying what the cluster doesn't have yet replaces passing the previous push's commit, and needs no git history:

```yaml
- name: Deploy what changed since the last deploy
  run: kestci deploy --changed=applied
```

With a matrix, the listing job needs cluster credentials as well, since the selection is read from the cluster:

```yaml
- id: list
  run: |
    apps=$(kestci deploy --list --json --changed=applied)
    echo "apps=$apps" >>"$GITHUB_OUTPUT"
```

A pipeline that sees `warning: no record written for <deploy>` on every run is missing the Role above. Until it has it, those deploys are selected on every push.

## Spike results

- **Server-side apply needs `create` and `patch` for a new object and `patch` alone for an existing one.** `get` and `list` are separate.
- **`resourceNames` restricts creation under server-side apply,** because the name is in the request path. With `get`, `create` and `patch` limited to one name, applying that name created it, applying another name was refused, and `kubectl create` was refused for both.
- **Server-side apply enforces a `resourceVersion` in the applied object.** A stale one fails with "the object has been modified"; the current one applies.
- **Helm 4 still accepts `--atomic`,** which kest passes today, and prints that it is deprecated for `--rollback-on-failure`. Records don't depend on which is used.
- **An `edit` binding in one namespace** can write a record there, cannot write one in `kest-system`, cannot create a namespace, and cannot list ConfigMaps cluster-wide.
- **`kubectl auth can-i create configmap/<name> -n <ns>`** answers correctly for a name-restricted Role, so `doctor` can check before a deploy does.
- **`helm upgrade --install --labels`** works on 3.17.3 and 4.3.1 and puts the labels on the release Secret. Helm 4's `helm list -l` selects on them, including on a release helm 3 wrote. `helm get metadata` prints them on 4 only, so reads go through `kubectl get secrets`.
- **Release labels persist** onto later revisions that pass none. `--description` does not: the next plain upgrade says `Upgrade complete`.
- **A failed upgrade with rollback** (`--atomic` on 3, `--rollback-on-failure` on 4) leaves the failed revision holding the attempt's labels and the new deployed revision holding the restored revision's.
- **Label values stop at 63 bytes.** A full SHA-256 in hex is 64 and helm rejects the upgrade, so the fingerprint label is truncated; the ConfigMap holds the full one.

Not verified: the oldest helm 3 with `--labels`, and the EKS access-entry path end to end.

## Roots

Out of scope here beyond the cheap half: the local state file gains the commit, the saved-plan fingerprint and the result at apply, which gives "config changed since last apply" on one machine. A record shared between a laptop and CI has no backend-neutral home and stays an open item in the roadmap.

- `kest swoop list` shows it as `SINCE APPLY`: `no`, `changed`, `apply failed`, or `-` when this machine has no apply of the root to go by. The TUI's detail pane has the same, with the commit.
- The fingerprint is the one a saved plan is checked against: the root's `.tf`, `.tfvars` and lock files, and those of every local module it calls.
- An apply that fails, or is declined at terraform's prompt, is only noted. The commit and fingerprint of the last good apply stay, and the root reads `apply failed` until an apply succeeds.
- Nothing selects on it. An apply from CI or another checkout isn't seen, so a `--changed=applied` for roots built on this would skip roots it knows nothing about.

## Order of work

1. One input enumerator behind `--changed=<ref>` and the fingerprint.
2. Write records: helm labels, then the ConfigMap. Warning on failure, `doctor` check.
3. `deploy list --records`.
4. `deploy --changed=applied`, on both binaries.
5. Local root records.
6. Deleted deploys: the report from git, then the lists in `kest drift`.

## Open decisions

- **A deploy no rule places.** No record, as above, visible in `deploy list` and `doctor`. The alternative is a built-in fallback namespace, which every pipeline without the Role would then fail its lookup in.
- **Inferring the namespace from the manifests** (rule 2). It makes the usual app need nothing, at the cost of a record that moves when the manifests grow a second namespace. The alternative is asking for `record_namespace:` on every deploy.
- **Line endings.** A checkout with `core.autocrlf` hashes differently from one without. They aren't normalised today. Normalise, or document it.
- **Foreign helm upgrades.** The description rule above costs one `helm status` per helm deploy on a read. A cheaper signal would be better.
- **`--changed=applied` with opted-out deploys.** Refuse, as above, or select them every time as it does for a missing record.
- **More than one repo.** Everything here compares one checkout with one cluster. The other side of a fleet may be many repos, an org's worth. From the cluster that view needs only the `repo` field. From git it needs a list of projects, which would be a file naming repos or a call to the forge, and is left until records exist to show what the cluster side already answers. A record's repo would also let an orphan be checked against that repo's default branch from any checkout.
- **Removing a deploy explicitly.** Built as a [`removed:` list](deploy.md#removing-a-deploy): an entry naming the deploy and its target, kept until kest has removed what it left. The record still has to be discovered, so an identity that can't list ConfigMaps across namespaces may not find it. Keeping every inventory in one `record_namespace` would settle that, and brings the Role back for everyone who prunes.
- **Records off, and a lookup that fails.** A stale record the deploy can't see survives, and would be believed if records were turned back on. Stopping the deploy there is safe and would fail pipelines that opted out for want of access; the other way is a rule that a re-enabled deploy starts as unknown, which needs somewhere to remember that.
- **Strict mode.** Whether a pipeline can ask for a failed final record write to fail the deploy.
- **The record under drift and pruning.** A ConfigMap in the app's namespace that git doesn't contain has to be exempt, by label, from orphan reporting.
- **User-supplied `--description` or `--labels`** after `--`: theirs win, and the record is then partial or absent.
