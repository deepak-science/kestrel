# Roadmap / backlog

Ideas captured but not scoped for the next release. Order is rough priority, not commitment.

## Applier ergonomics (field feedback from a multi-app upgrade run)

A ~30-change upgrade pass (app image bumps, helm chart majors, platform TF roots) driven largely by an agent through `kest deploy` and `kest swoop`. kest was a correct applier throughout: no wrong-context or wrong-root applies, substring root matching always hit the intended root. All friction was at the edges — waiting, verifying, and proving that what was reviewed is what ran.

### P0 — small, unblocks non-interactive use

- **SSO fail-fast without a TTY — DONE.** With `auto_sso_login` on and no TTY (agent, pipe, cron), `awslogin.EnsureSession` used to open a browser flow and block forever. It now returns the `aws sso login --profile <p>` command to run and exits non-zero.
- **`kest deploy --wait` — DONE.** Manifest deploys run `rollout status` on every Deployment/StatefulSet/DaemonSet after apply and print each workload's images (`--wait-timeout`, default 5m). On by default; `--wait=false` skips it.

### P1 — reviewed == applied

- **Saved-plan apply for swoop — DONE.** `swoop plan --out` writes `.terraform/kest.tfplan` plus a sidecar recording git HEAD, a hash of the root's `.tf`/`.tfvars`/lock files, and the AWS profile. `swoop apply --plan` refuses if the planfile is missing or any of those changed, prints the summary, then applies without a prompt; the planfile is removed after a successful apply. Terraform itself rejects plans whose state has moved. Same flags on `kestci`. A bare `--auto-approve` stays unsupported. The fingerprint also covers every local module the root calls, followed transitively, so a `--force` apply after a module edit is refused too. **Module discovery from `modules.json` — DONE.** When init has written `.terraform/modules/modules.json`, its local module dirs are used (remote modules and anything installed under `.terraform` are left out); uninitialized roots fall back to the line scan for local `source` values, which can over-match a commented-out line (that only over-selects). Same list for `--changed`.
- **`--summary` for swoop plan — DONE.** Renders `show -json` as one line per changed resource with changed attribute paths, masking sensitive values; implies `--save`. **Fed into `PlanSummary`/state — DONE.** With `--summary`, and for every drifted root in `kest drift`, the recorded plan result is the planfile's tally (imports included) rather than the line parsed from plan output, and the per-resource lines are kept in local state as `plan_resources`. An import- or move-only plan renders no lines, so it keeps terraform's own line.
- **`kest deploy --confirm` — DONE.** Diff, prompt, apply in one invocation (`--diff --confirm` is the same). A manifest diff with no differences skips the apply; helm always asks. For helm this is "same invocation", not atomic. kest only; kestci has no prompt.

### P1 — manifest apply fidelity

- **Server-side apply for manifest deploys.** Client-side `kubectl apply` has two observed problems:
  - No-op objects print `configured` on every apply (e.g. a PersistentVolume with defaulted fields) though `kubectl diff` is empty, which hides real drift.
  - It only prunes fields recorded in `last-applied`, so a field set by a live `kubectl patch` survives a re-apply of the manifest. A "reconcile back to git" deploy silently left a patched `nodeSelector` in place.
  
  **DONE as opt-in `server_side: true`** (plus `--force-conflicts`). Verified on a live cluster, some of the original assumptions were wrong:
  - kubectl prints `serverside-applied` for every object, changed or not. kest instead derives created/changed/unchanged from `resourceVersion` before vs after, since a no-op apply doesn't bump it, and prints "N created, M changed, K unchanged".
  - SSA does **not** fix the patched-`nodeSelector` case. A field set by another manager that the manifest never mentions survives SSA too, and `diff --server-side` doesn't show it. SSA does fail loudly with a conflict when someone live-edits a field kest manages; `--force-conflicts` reverts it.
  - CSA → SSA migration was a clean no-op on objects last applied client-side.

  **Now the default** for manifest deploys (`server_side: false` opts out). A server-side diff across 15 real manifest deploys found one conflict: a StatefulSet's `volumeClaimTemplates`, an atomic field that kubectl doesn't hand from client-side to server-side ownership once defaults are filled in. kest now explains that error and points at a one-time `--force-conflicts`.
  Foreign-manager fields are now reported by `kest drift`, which flags fields owned by hand-run kubectl commands (see the fleet section).
- **Prune deleted manifests.** Removing a file from a manifest dir leaves the object running; it had to be deleted by hand. `kubectl apply --prune` is legacy and dangerous. Opt-in per deploy entry (`prune: true`), always shown in `--diff`, driven by a kest-written inventory in the cluster rather than ApplySets. Design: [pruning.md](pruning.md). **Done** for deploys: `prune: true` ([deploy.md](deploy.md#pruning)). `kest drift` reports what left git and is still on the cluster, and a `removed:` list in config deletes what a deleted deploy left ([deploy.md](deploy.md#removing-a-deploy)).

### P2 — scoping and rituals

- **`kest deploy <app> --only <name>` — DONE.** A manifest dir that bundles several apps is one deploy unit, so bumping one re-applies all. `--only` (kest and kestci) applies, diffs and waits on the named files of the dir, by file name with or without extension. It counts as a partial deploy, like passthrough arguments: the record lists the files and reads as changed to `--changed=applied`, the inventory is kept and nothing is pruned ([deploy.md](deploy.md#usage)). Open: a label filter; `kubectl -l` after `--` already works as a passthrough.
- **`kest snapshot <app>` — DONE.** Uses generic CSI `VolumeSnapshot`, not storage-specific CRDs. It snapshots every bound PVC in the deploy's namespace, picking a class per storage driver (or `snapshot_class:`), waits for `readyToUse`, and surfaces `status.error` on timeout. It's all or nothing: an unsnapshottable bound PVC fails the run. `deploy --snapshot` runs it before deploy scripts and the apply, on kest and kestci. Open:
  - **Retention — DONE.** `snapshot_keep: N` per deploy (or `snapshot.keep`, `--keep`, `--snapshot-keep`) keeps the newest N ready kest snapshots per PVC. `deploy --snapshot` prunes only after a successful apply; `kest snapshot --prune-only` clears a backlog. Snapshots of a deleted or recreated PVC are always kept. Verified on a kind cluster with the hostpath CSI driver, and covered for kest and kestci by `test/snapshot/snapshot.sh` (the `snapshot-smoke` flake check) against a stubbed kubectl.
  - Restore stays manual (PVC `dataSource`).
- **`snapshot_skip:` — DONE.** Per-deploy globs on PVC name or `namespace/name` leave volumes out of snapshots; each skipped PVC is printed, and the all-or-nothing error points at it.
- **Snapshot on deploy from config — DONE.** `snapshot.on_deploy` / per-deploy `snapshot_on_deploy`, with `--snapshot` / `--snapshot=false` as one-run overrides on kest and kestci. A CLI-only switch meant CI was all-apps-or-none and a hand-run risky deploy skipped the snapshot unless someone remembered the flag.
- **Per-target `skip_storage_classes` — DONE.** All or nothing stays the rule, but a cluster fact (this storage class has no snapshot support; `""` for static PVs) is declared once on the target instead of as a PVC glob in every deploy. Best-effort-with-warnings was rejected: in CI a warning nobody reads is a silent skip. Static PVs now get their own error instead of `storage class "" not found`. Open: a static PV can still be CSI (`spec.csi.driver`); reading the driver from the bound PV would let those be snapshotted, at the cost of needing `get` on PersistentVolumes.

## Fleet view: above one root / one app (exploratory)

Applying roots and deploying apps one at a time is almost always the right unit, and kest should keep it that way. The gap is the layer above: knowing the state of everything without running everything by hand. Nothing here is scoped yet; these are the shapes worth evaluating.

- **Drift sweep — DONE.** `kest drift` / `kestci drift` plans every root (`-detailed-exitcode`, no state lock) and checks every deploy, in parallel, then prints one table and exits 0/2/1. Manifest deploys run `kubectl diff`; helm deploys check release status and chart version, then render the chart and run it through the same checks. Guide: [drift.md](drift.md). Open:
  - **Helm drift without a plugin — DONE.** The chart is rendered with a server-side dry-run of `helm upgrade --install` (cluster capabilities and lookups, unlike `helm template`) and the output goes through the same `kubectl diff` and managed-fields check manifest deploys use, so helm deploys get live-edit detection and need no helm-diff plugin. Objects the release has but the chart no longer renders are reported from `helm get manifest`. Verified on a live cluster with helm 3 and 4. A chart that generates values per render (random passwords, certs) is covered by `drift.ignore` below.
  - **One source for manifest drift.** `kubectl diff` and the server-side dry-run apply are two views of the same operation. Deriving both "what differs" and "who owns it" from the dry-run alone would let a conflicting live edit name the manager that made it, which the forced diff hides, and saves a kubectl call per deploy.
  - Results aren't kept anywhere CI can read across runs, so there's no "drifted since" or "new since last sweep". `--json` is the hook for that; `status --from` reads one such document back.
  - **Exclusions in project config — DONE.** `drift.exclude_roots` / `drift.exclude_deploys` in `.kestconfig` hold the checks a sweep skips, each with a required `reason` and an optional `only: kest|kestci` for an exclusion that applies to one posture. Excluded checks, configured or by flag, stay in the table and `--json` as skipped with the reason, and don't affect the exit code. Flags add to the configured list. **Helm drift ignore in config — DONE.** `drift.ignore` leaves objects a helm deploy renders, or fields of them, out of its check: matched by deploy, kind, name glob and namespace, with field paths in the form drift reports them, each with a `reason` and an optional `only:`. An ignored field takes its live value before the diff, so neither `kubectl diff` nor the live-edit check sees it; an object missing from the cluster is still reported. The row lists what was left out and any rule that matched nothing ([drift.md](drift.md#ignoring-part-of-a-helm-deploy)). Open: manifest deploys take no rules, since their source is in git; ignores for third-party controllers' fields are the foreign-field item below.
  - **Shared selection — DONE.** The sweep selects with the shared `cli.Selector` (the one behind every shared command, which took over from `swoop.Select`): a name or glob, `--target`, and `--changed[=<ref>]` for roots and deploys, with the hidden `--dir` / `--only` aliases. One no-match rule: a name, `--dir` or `--target` matching nothing is an error, with or without `--changed`; an empty `--changed` selection exits 0. Exclusions apply on top and still show as skipped ([drift.md](drift.md#narrowing-a-sweep)).
- **Foreign-field drift — DONE**, as part of the sweep. Fields owned by a `kubectl` / `kubectl-*` field manager are reported per object and path when git doesn't set them (per a server-side dry-run apply as `kest`; an old patch co-owning a git-set field with the same value is harmless), except client-side apply (kest's own manager when `server_side: false`) and `kubectl-rollout`. Open: fields owned by third-party controllers and operators aren't flagged, since telling legitimate controllers from drift needs an allowlist.
Guardrail: the fleet layer reads and reports by default. Any fleet-wide apply stays an explicit batch with a summary, never an implicit side effect of a sweep.

### The gap: a sweep, but no view

`kest drift` answers "does live match git" by re-running every check. Nothing answers "what is the state of everything" without running anything.

| | roots | deploys |
|---|---|---|
| list with pins, dirty, last activity | `swoop list` | nothing |
| recorded last plan / apply | local state file, one machine | a record on the cluster |
| selection (`--changed`, globs, one no-match rule) | `cli.Selector` | `cli.Selector` |
| drift | `kest drift` | `kest drift` |

Field evidence, from one consumer's CI and scripts built around kest:

- A deploy workflow reimplements `--changed` for deploys in shell: `git diff` on the manifest dirs, filtered through a hand-kept list of app names. The list had already fallen behind `deploys:`, so one app's changes never deployed from CI.
- A drift workflow parses the table with awk and re-plans every drifted root to get the full plan into the job summary. The sweep had already run that plan and kept one line of it.
- A separate script scrapes image tags, chart versions and platform versions out of git for an "outdated" report. That is the version inventory below, living outside kest.
- `swoop list` showed roots split across two tofu patch versions. Nothing reported the skew; `kest swoop versions` now does.
- CI runs most applies and every scheduled sweep, so the laptop's recorded state describes only what the laptop did.
- A runbook for adding one app lists four units in order: a namespaces root, the app's own root, a CI-permissions root, then the deploy.
- Several roots are excluded from the CI sweep with `only: kestci`. They are checked only when someone sweeps locally, and nothing says how long ago that was.

### Candidates

Rough build order. Each lists the shape first, then where it gets hard.

#### 1. Selection for deploys (`deploy --changed`)

One selection for roots and deploys, on `kest` and `kestci`: a deploy is selected when any of its inputs changed.

**DONE for an explicit base:** `deploy --changed[=<ref>]` and `deploy --list [--json]` on both binaries ([deploy.md](deploy.md#deploying-what-changed)). Inputs are the manifest dir (non-recursive, kubectl's extensions), a local chart dir, values files, deploy scripts, and the deploy's and its target's `.kestconfig` entries compared with the config at the ref. A removed deploy is reported and not acted on; an empty selection exits 0. The last-applied base is `--changed=applied`, which reads the records in (2). **Keep-going batch — DONE.** A `--changed` or `--all` batch runs every selected deploy past a failure, prints a summary of what succeeded, failed and was skipped, and exits non-zero if any failed; `removed:` entries are skipped when a deploy failed ([deploy.md](deploy.md#deploying-what-changed)). Roots, deploys and drift share one selector, `cli.Selector`.

- **Inputs are wider than the manifest dir.** Values files, a local chart directory, deploy scripts (including inherited `helm.deploy_scripts`), the deploy's own `.kestconfig` entry and its target's entry. A remote chart's `version:` bump exists only in `.kestconfig`, so the old config has to be read from the base ref (`git show <ref>:.kestconfig`) and compared entry by entry.
- **"Changed since what" has no good answer on the default branch.** `ChangedRoots` defaults to the merge-base with main, which on main is `HEAD`, so nothing is ever changed. CI's own "previous push" SHA works until a deploy fails: the next push diffs from the failed commit forward and the failed app is never retried. The correct base is what was last applied to the cluster, which is the record in (2): `deploy --changed=applied` uses it for deploys. Roots still have only `--changed=<ref>`.
- **Removed things.** A deleted manifest dir or `deploys:` entry is a change with nothing left to deploy. It belongs to pruning ([pruning.md](pruning.md)); `--changed` should name it and not act.
- **Empty selection.** `--dir` and `--target` matching nothing are errors so a typo can't shrink a sweep. `--changed` matching nothing is the normal case in CI and has to exit 0.
- **Batch shape.** `deploy --all` stops at the first failure. CI consumers run a matrix so one app's failure doesn't block the rest, with a concurrency group per app. `--changed` needs either keep-going with a summary and a non-zero exit, or a `--list` / `--json` mode that only prints the selection for a matrix to consume. Probably both. **Both DONE.**
- **Manifest dirs aren't recursive.** `kubectl apply -f dir` ignores subdirectories, so a change under one must not select the deploy.
- **Deploy scripts read whatever they like.** A script's own inputs are invisible; only the script file can count.

#### 2. Records

What ran, where, from which commit. Roots have a local file with timestamps; deploys have nothing.

**Proposed for deploys:** [records.md](records.md), with the permissions a record needs and what a spike on helm 3 and 4 showed.

Deploys can write to the cluster, and [pruning.md](pruning.md) already proposes a ConfigMap per deploy holding commit and timestamp. Add an input fingerprint, kest version, binary (`kest` / `kestci`) and whether the worktree was dirty.

- **Record and inventory want different defaults.** The inventory (object keys) is opt-in per deploy because pruning acts on it. A view needs the record for every deploy or it has holes. Either split them, or make the ConfigMap always-on with the object list optional.
- **RBAC.** The record lives in a dedicated namespace because a deploy's own namespace may not exist yet or may span several. A CI ServiceAccount scoped to app namespaces can't write there, and can't create the namespace. An always-on record turns that into a failed deploy or a warning nobody reads. Namespaced deploys could keep the record in their own namespace; that doesn't cover deploys that create their namespace or span several.
- **A commit is a weak key.** A local deploy can be from a dirty tree or an unmerged branch, and the commit may be missing from a shallow clone or gone after a rebase. A fingerprint of the inputs (what `rootFingerprint` does for saved plans) compares without git history: "changed since apply" is a hash mismatch. Keep the commit for display.
- **The fingerprint has blind spots.** Unpinned chart versions, `-- extra args`, `--force-conflicts`, anything a deploy script reads. Record the flags; treat an unpinned remote chart as always unknown.
- **Partial applies.** The record is written after success. A manifest apply that fails halfway leaves the cluster ahead of the record, and helm's `--atomic` rollback does not. A failed apply should mark the record `failed at <commit>` instead of leaving the last good one looking current.
- **Helm deploys have a release record but no commit.** Release labels or `--description` could carry commit and fingerprint (to verify across helm 3 and 4), which keeps helm deploys out of the ConfigMap entirely.
- **Project identity.** Already open in pruning.md: two repos with a same-named deploy on one cluster collide.

Roots have no shared place to write.

- **Local state is per checkout.** The file is keyed by a hash of the absolute project path, so a second worktree or a CI checkout is a different project. It is also unlocked: two kest processes race.
- **It is this machine's alone.** An apply records its commit, the saved-plan fingerprint and whether it succeeded, which gives `swoop list` a `SINCE APPLY` column. That says nothing of applies made from CI or another checkout.
- **Reading the backend is tempting and wrong.** State has a serial and a modified time, but refresh, import and `state mv` all write it, it holds no commit, and `state pull` across every root needs init, credentials and seconds per root.
- **Writing beside the state is backend-specific.** A sibling object works for S3 and means nothing for other backends.
- **A CI artifact couples kest to a CI vendor** if kest fetches it. If kest only reads a file (`kest status --from sweep.json`), the consumer owns transport and kest stays ignorant. This is the cheap first step.

#### 3. `kest status`

**DONE** on both binaries ([status.md](status.md)). One table, roots then deploys, with a KIND column: the cells status needs (target, dirty, last apply, changed since, drift) are common to both kinds, unlike `list`'s. Decisions: offline by default; `--records` reads deploy records from the clusters (with kest's SSO login), `--from <drift.json>` imports a sweep with its age and commit (the consumer owns transport), `--live` runs the read-only sweep. Every cell carries its source (`local`, `record`, `sweep`, `live`, git) and age; unknown is `?` with a legend and never collapses into clean; an exclusion that applies to the running binary shows in the DRIFT column with its reason. status exits 0 even with `--live`: it reports, `drift` gates. Roots' last apply is still this machine's local state only, so on a CI runner those columns are `?`; that is the root-records item in (2). Still open: pins and a per-row last-drift history (needs finding keys, (4)).

The original sketch: one table of every root and deploy, offline by default: target, pins, dirty, changed since last apply, last apply, last drift result and its age, excluded or not. `--live` runs the sweep. `swoop list` is this table for roots, and `kest deploy list` is its start for deploys: kind, target, namespace, source, chart version and dirty, from config and git, and with `--records` each deploy's last deploy read from its cluster.

- **Offline and complete pull apart.** Deploy records are in the cluster, so reading them needs credentials and one list call per target. Either status reads clusters by default (an SSO prompt for a "status" command), or it shows a cached copy with its age.
- **Every cell has a source and an age.** Local state, a cluster record and an imported sweep can disagree. The table has to say which it is showing, or a stale "clean" reads as current.
- **Unknown is the common value at first.** No record yet, an excluded check, an unreachable target. It needs its own rendering and must never collapse into clean.
- **Width.** Roots and deploys share few columns. One table with blanks, or two tables under one command.

#### 4. Drift report and history

Enough detail in the sweep's own output that nobody re-runs checks, plus memory across sweeps.

**DONE for root detail:** a drifted root's table rows and `--json` `details` list each changed resource and attribute, rendered by the `--summary` code with sensitive values masked. The sweep plans to a planfile in a private temp dir, deleted when the check ends, so a saved `kest.tfplan` is untouched. History, finding keys and the schema version below are still open.

- **The root check keeps one line.** `DriftPlan` captures stdout and stores the summary line. A resource-level summary comes from `show -json` on a planfile, and the sweep writes none.
- **A sweep planfile can't use the saved-plan path.** `.terraform/kest.tfplan` may be a reviewed plan waiting for `apply --saved`. Sweep plans go to a temp path and are deleted. They hold secrets in plaintext, on a CI runner.
- **Raw plan text in a job summary leaks** anything not marked sensitive. Consumers do this today. The `--summary` renderer masks; a `--report` should use it and never raw output.
- **Findings have no identity.** `Item.Details` is free text. "New since last sweep" needs a stable key per finding (kind, name, object, field path), or a wording change in a release reads as all-new drift. **DONE for the envelope:** `--json` is a document with `schema`, `generated_at`, `commit` and `items`, and each item carries its `target` ([drift.md](drift.md#json-output)). Finding keys are still open, and `details` wording is explicitly outside the schema.
- **Flapping.** Charts that render a random value drift every sweep, and one network error would reset a "drifted since" clock. An errored check has to carry the previous finding forward, not clear it.
- **The baseline needs a home,** the same problem as root records. Same answer: `--baseline <file>` in, updated file out, transport is the consumer's.
- **Metrics.** A Prometheus text rendering of the result is cheap. kest pushing anywhere is not its job.

#### 5. Version inventory

What is pinned where, from git alone, with skew flagged. Whether something newer exists upstream stays out: querying registries is a different tool.

- **kest sees the easy half.** Version pins, `.terraform.lock.hcl` provider versions, a helm deploy's `version:` and images in manifest dirs (the object parsing in `wait.go` already reads them) are all plain reads.
- **The other half is inside HCL.** `helm_release` chart versions and image strings in terraform are where a platform's versions live, and kest has no HCL parser: `inspect.go` and module discovery are line scans. A scan finds literals and misses anything behind a variable or local. A report that silently omits half the versions is worse than a script that knows its own limits.
- **Helm deploy images need a render,** which needs a network pull for remote charts and a cluster for a faithful one.
- **Some versions aren't kest's at all** (cluster and node OS versions).
- So: emit what is known exactly, as JSON, and mark coverage per unit. A consumer's script merges the rest. Skew detection across roots (pins, providers) is complete with the easy half alone and is the part worth shipping first. **DONE for skew:** `kest swoop versions` reports pins and locked providers per version with the roots on each, roots missing a pin or a lock file get their own rows, `--check` fails on skew or on whatever `terraform.version_checks` names (`skew`, `pin`, `lock`), `--json` is versioned. **Now one command:** `kest versions` prints roots, then deploys; `kest swoop versions` is a hidden alias for the roots half. **DONE for deploys:** it reports chart versions (`version:`, or `Chart.yaml` for a local chart) and manifest images per version with the deploys on each, flags skew, gives remote charts with no `version:` their own row, and names the helm deploys whose images it can't see ([deploy.md](deploy.md#versions-across-deploys)). It has no `--check`: image skew across apps is often deliberate, so a failing check needs a way to say which entries count. Versions inside HCL are still out.

#### 6. Coverage

What nobody is checking. Mostly rows in `status`, plus `doctor` warnings.

- Excluded units with the age of their last check by the other binary. This needs records from both sides, so it inherits (2).
- **Manifest or chart directories with no `deploys:` entry — DONE.** `kest doctor` warns about each directory `config init` would propose a deploy for that no entry uses; `coverage.ignore_dirs` holds template and scratch directories. It sees only what `config init` discovers: the first manifest root and the first chart directory among its candidates.
- **`roots:` keys matching no root — DONE.** `kest doctor` warns and names the keys.
- Cluster-side orphans, in pruning.md.

#### 7. Groups and order

One app is several units applied in order. A group gives `status <app>` and an ordered batch.

- **Inference finds nothing in practice.** The earlier idea was reading `terraform_remote_state`. The consumer above has none: roots couple through parameter-store and provider data sources, and through the cluster itself (one root creates the namespace a deploy applies into). Matching a data source in one root to a resource in another needs HCL evaluation. Order has to be declared.
- **Shared roots sit in every group.** A namespaces root or a CI-permissions root is touched for each new app and belongs to none. Groups can't be a partition; a unit needs `after:` edges, with groups as labels on top.
- **Edges cross kinds.** Root before deploy, and sometimes deploy before root (an operator's CRDs before a root that creates its custom resources).
- **An ordered batch stretches the guardrail.** A group apply spans root applies with prompts and deploys with rollout waits. It needs one summary up front, stop on first failure and a resumable position, and it still must not make fleet-wide apply the easy path.
- **`--changed` with downstream.** Pulling dependents into a changed set is correct for roots that read each other's outputs and noise for ordering-only edges. The edge needs a type, or downstream selection stays off.

#### 8. App × target

The original use case, one app on several clusters across accounts, wants a grid of version and drift per target. A deploy entry binds exactly one `target:`, so today that is N entries related only by naming convention. A grid needs `targets: [...]` on a deploy or a declared app key. Unvalidated: the consumer above has one target.

### Open decisions

- **Record vs inventory:** one always-on ConfigMap, or a record everywhere plus an opt-in inventory.
- **Record namespace and RBAC** for CI identities scoped to app namespaces.
- **Root records:** file in, file out (consumer owns transport), or a backend-specific sibling object.
- **`status` default — decided:** offline; clusters only with `--records`, a cached sweep with its age via `--from`, a fresh one with `--live`.
- **Finding keys and a versioned `--json` schema** before anything stores drift results.
- **Multi-target deploys** before any grid.

## Deploy timestamps in `kest list`

`kest list` shows roots' `LAST ACTIVITY` offline ("plan (no changes) 2h ago", from local state), but a plain list gives deploys no time at all. `LAST DEPLOY` appears only with `--records`, which reads every deploy's cluster (or host), and prints the record's raw RFC 3339 `at`.

- **Offline by default.** A local record of this machine's deploys, like roots' state, would give a time with no cluster call; it says nothing of CI's deploys, so the cell needs its source (`local` vs `record`), as `status` does.
- **Same rendering as roots.** An age ("3d ago"), with the absolute time in `--json`.
- **Failed and partial deploys.** A record that is `failed`, `attempting` or `--only` should say so beside the time, not read as a clean last deploy.

## Small fixes shipped alongside

- **Version-pin warnings name a fix.** A root's pin is rewritten with `kest swoop pin [target] [--version V]`, which defaults to the active binary's version and to every root when no target is given. The mismatch warning suggests `swoop pin` when the active binary is newer than the pin, or installing the pinned version otherwise, instead of "install manually". kestci checks the pin too (see the parity section).
- **Runtime errors no longer print usage.** Usage text is kept for argument errors only.

## Kube context for terraform roots

**Prototype.** `roots:` in `.kestconfig` binds a root path (prefix match, longest wins) to a target. Swoop, kestci and the drift sweep then set `KUBE_CTX` and a matching `KUBE_CONFIG_PATH(S)` and `KUBECONFIG` for the root's terraform runs, and the bound target's `aws_account` replaces `-e` as the AWS fallback. Choices:
- Only a binding sets the kube context, never `-e`, so a batch or `--changed` run can't put every root on one cluster.
- A caller-exported `KUBE_CTX` / `KUBE_CONFIG_PATH(S)` / `KUBECONFIG` that differs is an error, not overridden.
- Set under kestci too, matching `--kube-context` on `kestci deploy`; an unmapped cluster name is used as the context, so CI needs no global config.
- The saved-plan sidecar records the `KUBE_*` env terraform actually ran with (kest's or the caller's), so `apply --saved` refuses if any of it changed.
- A target's AWS account resolves without a `kubernetes.contexts` entry, as deploys do, both for a bound root and for the `-e` fallback (`resolve.AccountForTarget`). `exec` and `profile` still use `config.ResolveTarget`, which errors on an unmapped cluster since they switch to that context.

Open:
- `kest config init` could scaffold `roots:` for `live/<env>` layouts, where the env dir already names a target.
- **`swoop list` column for the bound target — DONE.** `TARGET`, after `DIR`; `-` when unbound.
- **TUI column for the bound target — DONE.** After the dir tag; `-` (dim) when unbound.
- **`kest doctor` warning for a `roots:` key that matches no discovered root — DONE.**
- **`KUBECONFIG` for a bound root — DONE.** Set to the same path(s) as `KUBE_CONFIG_PATH(S)`, with the same rules: only from a binding, a differing caller value is an error, and the saved-plan sidecar records it. `kubectl` doesn't read `KUBE_CTX`, so a `local-exec` still needs `--context "$KUBE_CTX"` unless the kubeconfig's current-context is the target's.
- `roots:` is the natural home for declared dependency order (see the fleet section).

## Apply scripts for terraform roots

Scripts around `terraform apply` on a root, as `deploy_scripts` run before a deploy. No concrete use case yet; captured so the shape is settled before one arrives.

- **Before and after.** Deploy scripts are pre-only. A root wants both: a pre-apply step, and a post-apply step for things like writing a kubeconfig from outputs or publishing outputs. So two lists (`pre_apply_scripts`, `post_apply_scripts`) or one list of entries with a `when:`, not a single `apply_scripts`.
- **Config.** A default under `terraform:`, overridden per root on the existing `roots:` entries, with the deploy rule: unset inherits, `[]` skips.
- **Apply only.** Never on init or plan, and never on the drift sweep.
- **A plain apply has no point between approval and apply.** Terraform plans and prompts inside one run, so a pre-apply script has already run when the prompt is declined. Only `apply --saved` has an approval that comes first. Run on every apply and document that a pre-apply script must be safe on a declined apply; running only with `--saved` would skip the hook silently on the common path.
- **Environment.** A script gets what terraform gets for that root (`AWS_PROFILE`, `KUBE_CTX`, `KUBE_CONFIG_PATH(S)`, `KUBECONFIG`) and runs in the root directory.
- **One call site.** In `swoop.Execute`, so kest, kestci and the TUI apply all run them.
- **Failure.** A failing pre-apply script stops before terraform runs and the apply is recorded as failed. A failing post-apply script fails the command, but terraform has applied: the apply record has to say so rather than read as a failed apply.
- **Fingerprint.** Script contents join the root fingerprint, so a script edit makes a saved plan stale and counts for `--changed` and since-apply. As with deploy scripts, what a script reads isn't tracked.
- **Post-apply and a saved plan.** A post-apply script runs after the planfile is removed; whether it should also see the plan summary or outputs is open.

### Deploy scripts: same treatment

**DONE** ([deploy.md](deploy.md#deploy-scripts)): scripts run from the project root with the target's kube context, kubeconfig and AWS profile in the environment, one run loop serves kest and kestci, and `post_deploy_scripts` run after a successful apply and its rollout wait. Open:

- **`helm.deploy_scripts` covers manifest deploys too.** The key's place under `helm:` is historical, and could move.
- **Post-deploy scripts aren't inherited.** No global list yet; add one if a shared post step appears.

## One command line for `kest` and `kestci`

**Partly built.** `kestci` is `kest` without the workstation commands. The commands they share have the same names, arguments and flags; they differ in posture only. Breaking changes are acceptable: the old spellings become hidden aliases and are dropped later.

### Built so far

- **Aliases — DONE.** `kest init|plan|apply` beside `kest swoop init|plan|apply` (the same flags and variables), and `diff <app>` on both binaries for `deploy --diff`, with deploy's selection (`--all`, `--target`, `--changed`) and `--force-conflicts`.
- **Shared commands built once — DONE** for `drift`, `versions`, `snapshot`, `list` and `status`: each is built in `internal/cli` from a `Posture` (binary, credentials, CI preflight, discovery) and registered on both binaries. `snapshot` is now in kestci (the open item below). `init`/`plan`/`apply`/`deploy`/`diff` are still built per binary, kept identical by the test.
- **A test holds the line — DONE.** `cmd/kestci`'s `TestSharedSurface` compares every command in `cli.Shared` across the two roots (usage, then each flag's type, shorthand and defaults), allows only the flags `cli.PostureFlags` names (`deploy --confirm` and `apply`/`deploy --force`, kest-only), and fails on any kestci command `cli.Shared` doesn't list.
- **Views moved — DONE.** `list` is the roots table then the deploys table; `swoop list`, `deploy list` and `swoop versions` still work, hidden, and share its code. `config show` prints the merged YAML, then each target's resolved context/profile and the account mappings (sorted by id) as YAML comments; `config targets` (`envs`) and `config accounts` still work, hidden, and share its code.
- **One selector — DONE.** `cli.Selector` is the selection on every shared command: a positional name, `--changed[=<ref>]`, `--target` and `--all`, registered by `Posture.SelectorFlags`. The posture decides matching: kest takes exact, glob, then substring and (roots) fuzzy, asking before it acts on a fuzzy root or a substring deploy; kestci takes exact or glob and names what a looser match would have reached. `--target` is a `targets:` entry on both kinds (a root's comes from `roots:`). On `drift`, `status`, `list` and `versions` a name selects whichever kind it matches more closely; `drift` keeps its exclusions on top. `snapshot` takes batches, and `deploy`/`diff`/`snapshot` take a glob that matches more than one deploy as a batch. `--dir` and `--only` are hidden aliases where a command had them.
- **Old spellings warn — DONE.** `swoop init|plan|apply`, `swoop list`, `swoop versions`, `deploy list`, `deploy --diff`, `config targets|accounts` and the views' and root commands' `--dir`/`--only` still work, hidden, and print a one-line deprecation warning to stderr naming the new spelling; behaviour and exit codes are unchanged. `deploy --list` doesn't warn yet: nothing else prints bare names for a CI matrix.
- **`plan --save` / `apply --saved` — DONE** on both binaries, registered once by `cli.SavedPlanFlags`; `--out` and `--plan` are hidden aliases that warn.
- **`config init --overwrite` — DONE.** It no longer shadows the global `--force`; `config init --force` is a hidden alias that warns.
- **`--force` on `apply` and `deploy` — DONE**, kest only (`cli.PostureFlags`). It is a local flag on `apply` (and `swoop apply`), `deploy` and the bare `swoop` picker, the commands that run the guards. The global spelling (`kest --force …`, `kest list --force`) still parses everywhere, hidden, warns on stderr, and still skips the guards.
- **`use [context]` — DONE**, kest only. `kest use --list` lists; `context use` and `context list` are hidden aliases that warn.
- **`profile` and `exec` warn — DONE.** `kest profile …` (every subcommand) and `kest exec` still work, hidden, with unchanged behaviour and exit codes, and print a one-line deprecation warning to stderr: `exec` points at `kest use [context]` then the command itself, `profile` at `kest use` or `--target`. `exec` now prints its errors (no target, a host target, a failed SSO login, a missing command) instead of only exiting non-zero.

Not yet: removing the old spellings, and a replacement for `deploy --list [--json]` before it can warn. Removing `profile`, `exec` and the active-profile state is still to do, as is `-e`, which neither warns nor is removed yet.

### What was wrong

- **Three grammars.** Roots are verb-first under a namespace (`kest swoop plan <root>`), deploys are a noun used as a verb with modes as flags (`kest deploy <app> --diff`, `--list`, `--confirm`, `--all`), and `drift` and `snapshot` are bare verbs. `kestci` drops `swoop` (`kestci plan <root>`), so the two binaries don't share a command line.
- **`deploy <app>` shares a position with `deploy <subcommand>`.** A `deploys:` entry called `list` or `versions` can't be deployed by name, a typo'd subcommand fails as "deploy not found", and `deploy --list` and `deploy list` both exist.
- **"target" means three things:** a `targets:` entry (`deploy --target`, `profile set <target>`), a root matcher (the positional of `swoop plan [target]`), and `-e/--environment`, which is also a target name.
- **Selection differs per command.** Roots match by exact path, glob, substring and fuzzy segments, and narrow with `--dir` and `--changed`. Deploys match by exact name only and batch with `--all`, `--target` and `--changed`. Drift has its own `--only`, `--dir`, `--target` and `--exclude-*`.
- **`--force` is global,** so it shows on read-only commands, and `config init --force` shadows it with another meaning.
- **Read-only views are scattered:** `swoop list`, `swoop versions`, `deploy list`, `deploy versions`, `deploy --list`, `config targets`, some with `--json`.
- **`profile` selects a target,** not an AWS profile, and `profile use` and `profile set` differ only in interactivity.

### Shape

The verb comes first and picks the kind, so a root and a deploy with the same name never compete and a name never sits where a subcommand does.

| Command | Acts on | `kest` | `kestci` |
|---|---|---|---|
| `init`, `plan`, `apply` | terraform roots | yes | yes |
| `diff`, `deploy` | deploys | yes | yes |
| `snapshot` | deploys | yes | yes |
| `drift`, `list`, `versions` | roots and deploys, read-only | yes | yes |
| `swoop` | the browser, over roots and deploys | yes | no |
| `cd`, `edit`, `pin` | a root in the checkout | yes | no |
| `use [context]` | the kubectl context | yes | no |
| `doctor` | workstation | yes | no |
| `config init`, `autoconfigure`, `show`, `paths` | config files | yes | no |

- **Flat: one namespace is left.** `swoop` is a single command, the browser, with no subcommands. `config targets` and `config accounts` fold into `list` and `config show`.
- **`use` is the context switch.** `context use <substring>` is among the most-typed commands because it is short and matches a substring of the context's display or short name, so it gets the shortest spelling: `use [context]`, a picker with no argument or several matches, `use --list` for the list.
- **Profiles go.** The active profile only supplies a default for `-e`, which roots read as an AWS fallback and `exec` needs. In practice neither `profile`, `exec` nor `-e` is used: deploys take their cluster from `target:`, and roots resolve through `directories:`, the backend block or a `roots:` binding. Remove `profile`, `exec` and the active-profile state; keep an explicit `--target` on the root commands for a root nothing else maps.
- **`config` stays a namespace** because its `init` would collide with terraform's, and its commands are run once per machine or project, not daily.
- **One selector** for every shared command: a positional name, `--changed[=<ref>]`, `--target`, and an explicit `--all` for a batch. `drift` uses the same one plus its exclusions.
- **Posture is the only difference** on a shared command:

| | `kest` | `kestci` |
|---|---|---|
| name matching | exact, glob, then substring and fuzzy, asking before it acts on a fuzzy match | exact or glob |
| credentials | resolved profile, SSO login | ambient |
| guards | per-guard config, `--force` | always on |
| prompts (`deploy --confirm`, apply approval) | yes | never |

- **`kestci` matches exact or glob only.** A substring that matches one root can match two after a root is added, which a pipeline shouldn't depend on.
- **"target" means a `targets:` entry.** The root positional is `[root]` in help, and `-e` becomes `--target`.
- **`--force` moves onto `apply` and `deploy`.** `config init --force` becomes `--overwrite`.
- **`plan --out` and `apply --plan`** read like they take a value; `plan --save` and `apply --saved` don't.

### Open

- **Fuzzy matching for deploys — decided:** substring, with the same ask-first rule; segment matching buys little on short, flat names.
- **A kind on its own.** With `--only` hidden, a view has no visible way to show only deploys (or only roots) short of a name or `--target`. A `--kind` flag, or keeping `--only`, is still to decide before the aliases go.
- **`snapshot` in `kestci` — decided: yes,** built, under kestci's CI check and ambient credentials, no guards (as in kest).
- **`kest list` with two kinds — decided:** two tables under one command, since an inventory's columns barely overlap. `status` is one table, since its columns do.
- **A mixed batch** (a root, then a deploy) has no verb. That is the groups item in the fleet section.
- **Order of work.** Aliases first (`kest plan` beside `kest swoop plan`), then the shared selector, then moving the views, then removing the old spellings. Aliases, views and the selector are done, and the old spellings warn; removing them is next.

## Per-guard config flags (replace blanket `--force`)

**DONE.** `guards.require_ci` / `require_clean_worktree` / `require_main_for_prod` in the global config turn single guards off for `kest deploy` and `kest swoop apply`; each defaults to on and `--force` still skips all three. A `.kestconfig` that sets `guards:` fails to load, so a repo can't ship disabled guards. `kest doctor` warns while any guard is off. kestci ignores the setting and always enforces its guards.

## Remove the runnable container image

**DONE.** The ghcr image (kest, kestci and the tools they shell out to) is gone: the `docker` flake output, the `publish-image` job, `scripts/deploy-image.sh`, the `just docker*` recipes and docker.md are removed. It was the slowest part of a release and duplicated the release binaries, `install.sh`, the Homebrew tap and the flake. `0.7.0` is the last published image; its tags stay pullable. The example workflows install `kestci` with `install.sh` on a stock runner.

Not planned: a slim `kestci`-only job image. Revisit if a CI system needs one.

## Dependabot Go bumps don't reach the nix build

Dependabot's gomod updates touch `go.mod` / `go.sum` but not `gomod2nix.toml`, so a merged bump doesn't take until someone runs `just chores`. CI used to stay green on the stale toml (the x/term bump in #66 passed).

- **Staleness check in CI — DONE.** The `gomod2nix` job regenerates the toml and fails on a diff. It needs no secrets, so it runs on Dependabot-triggered pushes; the PR goes red and the fix is still manual.
- **Fix-up workflow.** On Dependabot gomod PRs, run `just chores` and push the result to the PR branch with the release App token, so CI re-runs on the fixed commit. Dependabot-triggered runs only see Dependabot secrets, so the App credentials would need to be added there too.
- Not `buildGoModule` with `vendorHash`: it has the same problem with a single hash in place of the toml.

## `swoop list` AWS column should reflect what apply actually uses

**DONE.** `swoop list`, the TUI, `kest swoop` and `kestci` all resolve through `swoop.EffectiveProfiles` (provider profile plus the S3-backend `assume_role` fallback). Backend-only resolution shows as `<profile> (state)` (e.g. `dev-admin (state)`) in `swoop list` and the TUI, since it's the state profile, not necessarily a provider one; `--json` and the injected `AWS_PROFILE` are unchanged.

## Project-config bootstrap (`kest config init`)

**DONE.** `kest config init` scaffolds `.kestconfig`: `terraform.iac_dir` and `command`, `directories`, `targets` for the `…/live/<env>/` layout, and `deploys` from chart, values and manifest directories. It merges into an existing file, previews, and writes only on confirm. A repo with no terraform roots works as long as it has charts or manifests. `kest swoop setup` is a hidden, deprecated alias.

Open:
- **Tofu detection needs a file signal.** `command: tofu` is set from an `.opentofu-version` pin (in a root or above it), a `registry.opentofu.org` provider lock, or `.tofu` files. A repo with none of these committed still gets nothing.
- **Target stubs outside the `live/<env>` layout.** A centralized repo gets `directories:` but no `targets:`; binding cluster, account and region still needs a human.

## Shared resolve/execute spine for local and CI (parity)

**DONE.** Both binaries call `swoop.Select` (target, `--changed`, `--dir`, one ambiguity rule) and `swoop.Runner` (single root or batch with summary, then `swoop.Execute` and state recording). They differ only where they should:

| | `kest swoop` | `kestci` |
|---|---|---|
| fuzzy match | asks | refuses |
| credentials | injects the resolved `AWS_PROFILE`, SSO login up front | ambient, profile echoed only |
| version pin | writes a missing pin (`write_version`), offers to install | checks only: `init`/`plan` warn, `apply` refuses |
| guards | `--force` bypasses | always on |

Found along the way:
- kestci ran every root a substring matched, where kest called it ambiguous. It's ambiguous in both now.
- `--changed` matched nothing when the discovery base sat below the repo root, because `git diff` paths are repo-relative.
- `--changed` fell back to `HEAD` with no `main`/`master`, so a shallow CI checkout reported nothing changed. It now also tries `origin/main` / `origin/master`, then errors.
- `--changed` only looked at `.tf` files; it now also covers `.tf.json`, `.tfvars`, the lock file and version pins.

- `--changed` didn't follow local modules. It now selects a root when any module it calls changed, including modules outside the discovery base (the diff is repo-wide, not `--relative`).

Two binaries stays deliberate: a constrained `kestci` surface (no fuzzy, no prompts, ambient creds) says what it is in a workflow file.

## kestci CI design (AWS-centric, the original intent)

The homelab is the atypical consumer of kest (non-AWS providers, LAN-only, non-EKS). The original and primary problem space is AWS-centric CI — work repos deploying to multiple EKS clusters across accounts. That's where `kestci` should be strongest, and it's the case that most needs design now that the spine work (above) makes parity achievable.

**Decided — authority lives in OIDC/IAM, not in kest:**
- **Role assumption:** `kestci` does *not* own "environment → account → assume role." The OIDC action assumes the role before `kestci` runs; `kestci` only *resolves and echoes* the account/role it expects, so a credential mismatch fails legibly instead of cryptically. Credentials stay ambient.
- **Branch/environment gating:** not built into kest. The OIDC trust policy guards it — it validates GitHub claims (environment, ref) and simply won't mint prod credentials outside the right context. A job in an Environment gets an environment `sub` with no ref in it, so pair that with the Environment's deployment-branch rule, as `github-saved-plan.yml` does. Making the wrong assume-role *impossible* beats a bypassable `guard.CheckBranch`, so the CLI doesn't duplicate (or weaken) that boundary. The existing clean-worktree guard stays; branch gating does not move into kest.

**Still open:**
- **Plan surfacing — DONE:** `kestci plan --summary` emits a compact summary to stdout, each root under a header in a batch, and `--save` leaves a planfile to carry as an artifact. `github-plan-changed.yml` writes the summary into the job summary. [`github-saved-plan.yml`](examples/ci/github-saved-plan.yml) carries a `--save` planfile and its sidecar from a plan job to an approval-gated `apply --saved` job.
- **Self-hosted runners** are on the table (homelab LAN, or work-specific networks). A first step can be `kestci` commands wrapped in a `justfile` before any GitHub Actions wiring — the binary should be pleasant to drive that way too.
- **`--changed` on kestci — DONE** (with `--dir`), via the shared selection above. **Example workflow — DONE:** [`github-plan-changed.yml`](examples/ci/github-plan-changed.yml) plans the changed roots in one job instead of a matrix.
- **Terraform-flag passthrough — DONE.** `kestci` and `kest swoop` `init|plan|apply` forward flags after `--` as `-name=value`. Positional args, `-out`, `-auto-approve` and `-chdir` are refused, so the saved-plan checks can't be skipped. `plan -- -detailed-exitcode` exits 2 on changes, across a batch too, and the drift example uses it instead of parsing for "No changes".

## Deploy routines (helm + manifests) — DONE

Shipped as `kest deploy` / `kestci deploy`: a cluster-agnostic app-deploy spine
(`internal/deploy`) with a pluggable executor (helm chart or raw manifests,
chosen per `deploys:` entry), shared target resolution, guard stack, and
ambient-vs-profile policy. Supports local in-repo charts, third-party/OCI charts,
and `kubectl apply -f` manifest dirs; `--diff` is the plan analog. Targets gained
an optional explicit `kubeconfig`, and cluster names resolve to named contexts
(a bare named context like `my-cluster`) without an EKS ARN. Design + rationale:
[deploy-routines.md](deploy-routines.md); user guide: [deploy.md](deploy.md);
example: [examples/deploy/](examples/deploy/).

Deliberately left for later:
- **`kestci deploy` for EKS manifests** would want a step that writes a
  kubeconfig for the cluster before deploy (today: supply `KUBECONFIG` or a
  target `kubeconfig:`).
- **`kustomize` executor** (`kubectl apply -k`) if a repo ever needs it.
- **NixOS host executor — DONE** (`nixos:` deploys to a `host:` target), for single-use appliance hosts: built, in [nixos-deploys.md](nixos-deploys.md), with its user guide under [NixOS appliance hosts](deploy.md#nixos-appliance-hosts). Slices 1–14 are done: accept-lists per kind, then `nixos:` and `host:` as new entries, read and checked but refused as "not implemented yet", then `kest.nixosModules.host` (deploy user, sudo rule, Nix trust, state and GC-root directories, `kest-activate version`) with a NixOS VM test, then `kest-activate switch` with the pre-switch target, `kest.checks.*` as `kest-healthy.service` and `rollbackOnFailure`, VM-tested for each outcome, then confirm-or-revert: the revert timer, its re-arm on `awaiting-confirm`, `kest-activate confirm` and `kest.confirmTimeout`, VM-tested with a switch that shuts SSH out and is reverted, then `kest-activate record`, a format-blind compare-and-swap of `/var/lib/kest/record.json`, VM-tested with a lost race, then `kest doctor` for a host (SSH, Nix trust for the copy, the activator's protocol, the record's owner, a duplicate machine-id, the flake's `flake.nix`, and `.kest/saved/` git-ignored), then `kest diff` (activator probe and owner warning, local build, no changes when it is the current system, otherwise `nix copy`, `nix store diff-closures` and `dry-activate` through `sudo systemd-run`), VM-tested from a client over SSH, then `kest deploy` (owner check and `--take-over`, the record marked `attempting` through `kest-activate record`, the deploy's own scripts, build and copy or the path and fingerprint `--confirm` took from its diff, the switch in the `kest-switch` unit with its log streamed, a confirm over a new SSH connection, and the final record `ok`, `failed` or `rolled back`), VM-tested from a client over SSH, then the fingerprint over what Nix copies for the flake, in git the whole work tree's tracked files (shared with `--changed=<ref>`) and the host's record read back for `status --records` and `--changed=applied`, which also counts a system profile the record doesn't name as changed, then `drift` (the flake's system evaluated without a build against the host's running system and boot profile: `CLEAN`, `CLEAN (reboot pending)` or `DRIFT`, saying whether the record names the running system) and `versions` (the NixOS release and nixpkgs revision running and evaluated), VM-tested after a deploy, then `kest deploy --boot`, which installs the system for the next boot with no health unit, revert timer or confirm and records `activation: boot`, and `--rollback[=<n>]`, which switches to an earlier generation of the system profile through the same guards, checks, confirm and record, moving the profile back rather than adding a generation (as every revert now does), and never restores data, both VM-tested, then `diff --save`, which writes the built path, commit, fingerprint and machine-id to `.kest/saved/<deploy>.json` and roots the path on the host through `kest-activate save`, and `deploy --saved`, which switches to that path without evaluating again once the host and its store and the fingerprint still match, the activator dropping the root once it switched to it, VM-tested, then the user guide (scope, bootstrapping a host onto `kest.nixosModules.host`, secrets, rollback, drift and CI with `diff --save` and `deploy --saved`) and an example appliance under [examples/nixos-appliance](examples/nixos-appliance/), whose `.kestconfig` a Go test validates and whose system a flake check evaluates. The cluster kinds' accept-lists now refuse what they used to ignore: the helm keys on a manifest deploy, and `--wait-timeout`, `--wait-all` and `--force-conflicts` on a helm deploy.

