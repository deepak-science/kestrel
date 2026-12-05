# Deploy records — design

Status: **proposed, not implemented.** The claims under "Spike results" were run against a disposable local cluster (Kubernetes 1.35, kubectl 1.37, helm 3.17.3 and 4.3.1). Open decisions are listed at the end.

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
| manifest with `namespace:` | a ConfigMap in that namespace | `kubectl apply --server-side` after the apply | none for an identity that can already apply ConfigMaps there |
| manifest with no `namespace:` | a ConfigMap in the target's `record_namespace` | same | a Role in that namespace |

The record is written after the apply, so a namespace the manifests create exists by then.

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

- With records off kest passes no `--labels` or `--description` to helm, writes no ConfigMap, and makes no record reads.
- Turning records off leaves existing records in place. They are stale from then on, so reads ignore them: an opted-out deploy shows as `off` in `deploy list --records`, not as its last recorded state.
- `deploy --changed=applied` refuses a selection that includes an opted-out deploy and names it, since it can't say whether that deploy changed. `--changed=<ref>` works as before.
- `--no-record` on `deploy` skips the write for one run.

### Contents

```json
{
  "schema": 1,
  "project": "github.com/example/platform",
  "deploy": "web",
  "target": "dev",
  "result": "ok",
  "commit": "3f2a9c1e…",
  "dirty": false,
  "fingerprint": "v1:9b1d…",
  "at": "2026-01-15T10:04:05Z",
  "by": "kestci",
  "version": "1.6.0",
  "flags": {"force_conflicts": false, "extra_args": false},
  "last_ok": null
}
```

- A ConfigMap named `kest-record-<deploy>` holds this as one `record` key, labelled `app.kubernetes.io/managed-by=kest` and `kest/record=<deploy>`, applied with field manager `kest-record`.
- A helm release carries the same fields as labels (`kest/commit`, `kest/fingerprint`, `kest/at`, `kest/by`, `kest/version`, `kest/dirty`, `kest/project`) and `--description "kest <short commit>"`.
- `extra_args` is a boolean. The arguments themselves can hold secrets (`--set password=…`) and are never stored.
- The object list pruning needs ([pruning.md](pruning.md)) becomes a second key, `objects`, in the same ConfigMap, written only when `inventory: true`. The record is always on; the inventory stays opt-in.

### Fingerprint

A hash of what the deploy applies, so "changed since last deploy" is a comparison that needs no git history and works from a dirty tree.

- Inputs are the ones `--changed` already counts: manifest files directly in the dir with kubectl's extensions, a local chart dir recursively, values files, deploy scripts, and the deploy's and its target's entries in the project `.kestconfig` less snapshot settings.
- One enumerator feeds both `--changed=<ref>` (is a changed path an input) and the fingerprint (hash every input), so the two can't select differently. Today `isInput` is a predicate over paths with no enumerator behind it.
- Relative path and content only: no modes, no mtimes, no absolute paths.
- The hash is prefixed with a scheme version (`v1:`) and doesn't include the kest version, so upgrading kest doesn't mark every deploy changed.
- A remote chart with no `version:` has no fingerprint. Its record says `unpinned`, and it always reads as unknown.

### Reading

- `deploy list --records` adds last deploy, commit, by, and changed-since columns. It makes one `kubectl get` per namespace that holds records, so it needs cluster credentials; without the flag the command stays offline.
- `deploy --changed=applied` selects deploys whose fingerprint differs from their record, plus those with no record, an unreadable one, a failed one, or an unpinned chart. `--list` prints the reason per deploy.
- No record, an unreadable record and an unreachable target all render as unknown, never as unchanged.

### Failures

- **A record that can't be written is a warning, not a failed deploy.** The warning names the verb and namespace kubectl was refused and points at the manifest below. The cost of a missing record is that `--changed=applied` selects the deploy every time, which is safe.
- **A failed manifest apply** writes `result: failed` with the attempted commit and keeps the previous good record under `last_ok`. That takes a read before the write.
- **A process killed mid-apply** leaves the old record. Its fingerprint no longer matches git, so the deploy is selected again. No "attempting" record is written before the apply.
- **A failed helm upgrade** needs nothing from kest: helm marks the revision failed with the attempt's labels, and a rollback revision carries the labels of the revision it restored.
- **A `helm upgrade` run outside kest** carries kest's labels forward unchanged, so the labels alone would lie. The record is trusted only when the deployed revision's description is kest's, or is helm's `Rollback to N` and revision N's is.

### Project identity

The record holds a `project`: the `project:` key in `.kestconfig`, defaulting to the origin remote as `host/owner/repo`. kest refuses to overwrite a record whose project differs and says so. Two projects that deploy a same-named app into one shared `record_namespace` separate by setting different ones; namespaced deploys in different namespaces never collide. The name stays `kest-record-<deploy>` with no project in it.

## Permissions

What kest runs, and what each needs on `configmaps` in the record's namespace:

| Operation | Command | Verbs |
|---|---|---|
| first write | `kubectl apply --server-side --field-manager=kest-record` | `create`, `patch` |
| later writes | same | `patch` |
| keep `last_ok`, check project | `kubectl get configmap kest-record-<deploy>` | `get` |
| `deploy list --records`, `--changed=applied` | `kubectl get configmaps -l kest/record` | `list` |

Helm deploys read their record with `kubectl get secrets -l owner=helm,name=<release>`, which is access helm itself already requires.

`kest doctor` checks each target with `kubectl auth can-i` and prints which records it couldn't write.

### Namespaced deploys: nothing to do

An identity bound to the built-in `edit` ClusterRole in the app's namespace, the usual grant for a deploy pipeline, already has every verb above there.

### Deploys without a namespace: one Role

Applied once by a cluster admin. It can live in the same repo as a manifest deploy that an admin runs, or as a terraform root; kest doesn't apply it for you.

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
    verbs: [get, create, patch]
    # Optional. Server-side apply creates by name, so the grant can stop at the records themselves.
    resourceNames: [kest-record-crds, kest-record-ingress]
  - apiGroups: [""]
    resources: [configmaps]
    verbs: [list]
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
  # One of these, matching how the pipeline authenticates.
  - kind: ServiceAccount
    name: ci-deployer
    namespace: ci
  - kind: Group
    name: kest-ci
    apiGroup: rbac.authorization.k8s.io
```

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
- **`resourceNames` restricts creation under server-side apply,** because the name is in the request path. It would not under `kubectl create`.
- **An `edit` binding in one namespace** can write a record there, cannot write one in `kest-system`, cannot create a namespace, and cannot list ConfigMaps cluster-wide.
- **`kubectl auth can-i create configmap/<name> -n <ns>`** answers correctly for a name-restricted Role, so `doctor` can check before a deploy does.
- **`helm upgrade --install --labels`** works on 3.17.3 and 4.3.1 and puts the labels on the release Secret. Helm 4's `helm list -l` selects on them, including on a release helm 3 wrote. `helm get metadata` prints them on 4 only, so reads go through `kubectl get secrets`.
- **Release labels persist** onto later revisions that pass none. `--description` does not: the next plain upgrade says `Upgrade complete`.
- **A failed upgrade with rollback** (`--atomic` on 3, `--rollback-on-failure` on 4) leaves the failed revision holding the attempt's labels and the new deployed revision holding the restored revision's.
- **Label values stop at 63 bytes.** A full SHA-256 in hex is 64 and helm rejects the upgrade, so the fingerprint label is truncated; the ConfigMap holds the full one.

Not verified: the oldest helm 3 with `--labels`, and the EKS access-entry path end to end.

## Roots

Out of scope here beyond the cheap half: the local state file gains the commit, the saved-plan fingerprint and the result at apply, which gives "config changed since last apply" on one machine. A record shared between a laptop and CI has no backend-neutral home and stays an open item in the roadmap.

## Order of work

1. One input enumerator behind `--changed=<ref>` and the fingerprint.
2. Write records: helm labels, then the ConfigMap. Warning on failure, `doctor` check.
3. `deploy list --records`.
4. `deploy --changed=applied`, on both binaries.
5. Local root records.

## Open decisions

- **Default for a manifest deploy with no `namespace:`.** `kest-system` as above, or no record until `record_namespace` is set. The first warns on every deploy until an admin acts; the second is silent and leaves holes.
- **Global deploy scripts.** A project that inherits `helm.deploy_scripts` from a machine's global config would fingerprint differently on a laptop and in CI. Either only project-declared scripts count, or the inherited ones are hashed by content alone.
- **Line endings.** A checkout with `core.autocrlf` hashes differently from one without. Normalise, or document it.
- **Foreign helm upgrades.** The description rule above costs one `helm status` per helm deploy on a read. A cheaper signal would be better.
- **`--changed=applied` with opted-out deploys.** Refuse, as above, or select them every time as it does for a missing record.
- **Strict mode.** Whether a pipeline can ask for a failed record write to fail the deploy.
- **The record under drift and pruning.** A ConfigMap in the app's namespace that git doesn't contain has to be exempt, by label, from orphan reporting.
- **User-supplied `--description` or `--labels`** after `--`: theirs win, and the record is then partial or absent.
