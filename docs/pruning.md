# Pruning manifest deploys — design

Status: **implemented.** The inventory is written (`inventory: true`) and a deploy prunes by it (`prune: true`); see [deploy.md](deploy.md#pruning). `kest drift` reports orphaned objects and deploys ([drift.md](drift.md#objects-and-deploys-that-left-git)). `kest deploy --remove` deletes what an orphaned deploy left. Open decisions are listed at the end.

## Problem

Removing a file from a manifest dir leaves its object running; it has to be deleted by hand. The same is true one level up: deleting a `deploys:` entry, or pointing it at another target, leaves the whole app behind. Nothing reports either case, because `kubectl diff` only sees objects that are still in git.

Helm deploys don't have the first problem (helm deletes what a chart stops rendering), but a removed or moved helm deploy is orphaned the same way.

## Shape

kest records what each manifest deploy applied, in the cluster, and uses that record for three things:

- **Prune:** a deploy with `prune: true` deletes objects it applied before and no longer renders.
- **Report:** `kest drift` lists orphaned objects and orphaned deploys on every target.
- **Remove:** an explicit verb deletes a deploy that config no longer has an entry for.

Sweeps report and deploys act. `kest drift` never deletes anything.

## Inventory

One ConfigMap per deploy, written after a successful apply.

The inventory is an `objects` key in the deploy's record ConfigMap ([records.md](records.md)), placed by the record's namespace rules; kest creates no namespace. How the inventory of a deleted deploy is found is under "Deleted deploys" there.

- **Contents:** the applied object keys (apiVersion, kind, namespace, name) and UIDs, as the cluster reported them after the apply. The commit and time are the record's. No manifests, no values, no revision history.
- **Replaced only by a whole deploy:** a failed deploy, one whose rollout didn't finish, and one run with passthrough arguments (`-- -l app=web` applies part of the manifests) take nothing off the list. A shorter list would make everything it left out a prune candidate. When the apply went through and the rollout or the prune after it failed, what was applied is added, so nothing on the cluster goes unlisted.
- **Follows the record:** when the record's placement moves, the list moves with it, and the old record keeps its copy until the new one is written. A deploy left with nowhere to keep a record leaves the list with the old one. If a move was never finished and more than one list is found, they are joined, the one from the record still in use winning for an object in both. The old record is found only in a namespace the deploy's manifests name. Moving `record_namespace:` between two namespaces of their own leaves the old record, list included, where it was, and the new placement starts a list from the next successful deploy.
- **A ConfigMap, not a Secret:** nothing in it is sensitive.

```yaml
# .kestconfig
deploys:
  hello:
    manifests: k8s-manifests/hello
    target: homelab
    inventory: true   # implied by prune: true
    prune: true
```

`inventory:` is opt-in at first, per deploy or project-wide, and becomes the default once it has run across real deploys (the path `server_side` took). `inventory: false` then opts out, and removes the list at the next deploy. Orphan reporting only covers deploys that write one.

A failed inventory write is a warning when `prune` is off and an error when it's on.

## Owned set

Drift and removal work on a deploy's owned set, which has two providers:

- **Manifest deploys:** the kest inventory.
- **Helm deploys:** the release manifest (`helm get manifest`), which drift already reads.

## Pruning on deploy

The prune set is the previous inventory minus the objects the deploy renders now.

1. `--diff` and `--confirm` list each candidate as `pruned`, alongside the normal diff.
2. The apply runs. If it fails, or applies partially, nothing is pruned and the inventory is left as it was.
3. Each candidate is read from the cluster, then deleted unless a guardrail below holds it back.
4. The inventory is rewritten to the applied set.

The first deploy that writes an inventory only records; objects orphaned before that still need a manual delete. A deploy that already has one, from `inventory: true`, prunes by it on its first run with `prune: true`.

### Guardrails

- **Empty render:** if the deploy renders no objects, kest refuses to prune, so a bad path can't delete everything. An apply whose objects couldn't be read back prunes nothing either.
- **Whole deploys only:** a deploy with passthrough arguments prunes nothing, since `-- -l app=web` applies part of the manifests and the rest would look dropped.
- **Claimed objects:** an object in the manifest files of any manifest deploy on that target is never pruned, whichever inventory lists it. This covers a renamed deploy and two deploys that share a Namespace. The match is by kind, name and namespace, with no API group and with a namespace the files don't settle matching any: a wrong match leaves an object running, a missed one deletes something still applied. Helm deploys' charts aren't rendered for this, and two targets that resolve to one cluster don't see each other's files.
- **Protected kinds:** Namespaces, PersistentVolumeClaims, PersistentVolumes, and CustomResourceDefinitions are reported but not deleted unless the deploy opts in per kind with `prune_protected: [Kind, …]`. A protected object stays in the inventory.
- **Keep annotation:** an object annotated `kest/resource-policy: keep` or `helm.sh/resource-policy: keep` is not deleted. The annotation is read from the live object, since its file is already gone from git, so `kubectl annotate` can protect something after the fact. A kept object is printed as `kept` and, as built, stays in the inventory: dropped from it, the object could no longer stop a later deploy from deleting the Namespace it is in.
- **Same object:** the inventory keeps each object's UID. A live object with another UID was made by something else after the applied one was deleted; it is left, and so is an entry with no UID. Like a kept object it stays in the inventory while it exists. The delete is sent with the UID as a precondition (`kubectl delete --raw` with `DeleteOptions`), so the API server refuses it if the object was replaced after the plan read it.
- **Overtaken deploys:** before the first delete the deploy rewrites its record against the resourceVersion it holds. If another deploy of the same app has written the record since, the write fails and nothing is pruned. A deploy that starts while the deletes run isn't caught; kest takes no lock.
- **Preview and deploy start from one list:** `--diff` reads the inventory the way a deploy does, a list left with a retired record included, so a move of the record can't hide a deletion from the preview.
- **Unattended limit:** `kestci` deletes at most 10 objects in one deploy. A plan over that deletes nothing and fails the run, for someone to prune with `kest`.

A delete that fails, or a plan over the limit, fails the deploy after its apply: the record says `failed` and the inventory keeps the objects, so the next deploy plans them again.

## Fleet reporting

`kest drift` / `kestci drift` list inventories and helm releases per target and compare them with config:

| Orphan | Detected as |
|---|---|
| File removed from a manifest dir | inventory minus rendered set |
| Deploy entry deleted | owned set on the cluster with no matching deploy |
| Deploy moved to another target | owned set on a target the deploy no longer names |

Each is a drift detail and counts toward exit code 2. The first is reported for any deploy with an inventory, whether or not `prune` is on.

As built, the last two are found through the deploy's record, not a second list of inventories: a record of this project on the target whose deploy is gone from config, names another target now, or became a chart. A deploy with records and no inventory is found too, without its objects. Orphaned helm releases are found by their kest labels, in the namespaces current helm deploys use.

## Removing a deploy

An orphaned deploy has no entry to run, so it needs its own verb:

```
kest deploy --remove hello --target homelab
```

It lists the owned set, prompts, deletes with the same guardrails as a prune, then deletes the inventory (or uninstalls the release for a helm deploy).

As built ([deploy.md](deploy.md#removing-a-deploy)): `kest` only, always prompting. Protected kinds are opted in with `--prune-protected`. A record with objects still held is kept, listing only those. A deploy that had records and no inventory is refused, since nothing says which objects were its own.

## What this is not

The inventory is the same idea as a helm release record, and that is the only part of helm kest takes on. No revision history, no rollback, no hooks, no stored manifests. A deploy that needs those should be a chart.

It is also not a reconcile loop: nothing is deleted outside a deploy or remove the operator ran.

## Alternatives considered

- **`kubectl apply --prune` with a label selector.** Legacy, and it deletes anything matching the selector that isn't in the current apply, including objects other tools created.
- **ApplySets (`kubectl apply --applyset`).** Still alpha behind `KUBECTL_APPLYSET=true`. `kubectl diff` doesn't show what an ApplySet would prune, so kest would compute the prune set itself anyway, and one ApplySet per deploy can't describe an orphaned or moved deploy.
- **Labels on every object instead of an inventory.** Needs kest to rewrite manifests before applying, and a fleet query has to list every kind on the cluster rather than one ConfigMap list.
- **Local recorded state.** Per-machine, so laptops and CI would disagree about what was applied.
- **Convert to a chart.** A deploy that needs pruning becomes a local chart with raw manifests in `templates/`. No kest code, but objects are applied by helm rather than as field manager `kest`, which the change summary and foreign-field drift rely on. Helm orders by kind rather than the `NN-` filename convention, and existing objects need adopting into the release.
- **Synthesize a chart from the manifest dir.** Same costs as converting, hidden behind kest.

## Open decisions

- **Project identity.** Two repos deploying an app of the same name to one cluster would share an inventory name. Either an explicit `project:` key in `.kestconfig`, or a name derived from something stable.
- **kestci and orphaned deploys.** Built as report only: `kestci drift` lists them and only `kest deploy --remove` deletes. Whether `kestci` should ever be allowed to is still open.
- **kestci and pruning.** Built as: `prune: true` applies unattended, capped at 10 deletions per deploy. Whether the cap is right, and whether it should be configurable, is still open.
- **Protected kinds.** Built as the four kinds above with `prune_protected:` per deploy. Whether the list is right is still open.
