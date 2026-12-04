# Roadmap / backlog

Ideas captured but not scoped for the next release. Order is rough priority, not commitment.

## Applier ergonomics (field feedback from a multi-app upgrade run)

A ~30-change upgrade pass (app image bumps, helm chart majors, platform TF roots) driven largely by an agent through `kest deploy` and `kest swoop`. kest was a correct applier throughout: no wrong-context or wrong-root applies, substring root matching always hit the intended root. All friction was at the edges — waiting, verifying, and proving that what was reviewed is what ran.

### P0 — small, unblocks non-interactive use

- **SSO fail-fast without a TTY — DONE.** With `auto_sso_login` on and no TTY (agent, pipe, cron), `awslogin.EnsureSession` used to open a browser flow and block forever. It now returns the `aws sso login --profile <p>` command to run and exits non-zero.
- **`kest deploy --wait` — DONE.** Manifest deploys run `rollout status` on every Deployment/StatefulSet/DaemonSet after apply and print each workload's images (`--wait-timeout`, default 5m). On by default; `--wait=false` skips it.

### P1 — reviewed == applied

- **Saved-plan apply for swoop — DONE.** `swoop plan --out` writes `.terraform/kest.tfplan` plus a sidecar recording git HEAD, a hash of the root's `.tf`/`.tfvars`/lock files, and the AWS profile. `swoop apply --plan` refuses if the planfile is missing or any of those changed, prints the summary, then applies without a prompt; the planfile is removed after a successful apply. Terraform itself rejects plans whose state has moved. Same flags on `kestci`. A bare `--auto-approve` stays unsupported. The fingerprint also covers every local module the root calls, followed transitively, so a `--force` apply after a module edit is refused too. Open: module discovery is a line scan for local `source` values, which over-matches (e.g. a commented-out line; that only over-selects). Terraform's own `.terraform/modules/modules.json`, written at init, lists every module and its dir: read it when present and keep the scan as the fallback for uninitialized roots. A full HCL parse is the alternative, at the cost of a dependency.
- **`--summary` for swoop plan — DONE.** Renders `show -json` as one line per changed resource with changed attribute paths, masking sensitive values; implies `--out`. Open: feed it into `PlanSummary`/state instead of the parsed plan line.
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
- **Prune deleted manifests.** Removing a file from a manifest dir leaves the object running; it had to be deleted by hand. `kubectl apply --prune` is legacy and dangerous. Opt-in per deploy entry (`prune: true`), always shown in `--diff`, driven by a kest-written inventory in the cluster rather than ApplySets. Design: [pruning.md](pruning.md).

### P2 — scoping and rituals

- **`kest deploy <app> --only <name>`.** A manifest dir that bundles several apps is one deploy unit, so bumping one re-applies all. File/label filter to shrink blast radius. Lower value once SSA makes no-ops truly no-op.
- **`kest snapshot <app>` — DONE.** Uses generic CSI `VolumeSnapshot`, not storage-specific CRDs. It snapshots every bound PVC in the deploy's namespace, picking a class per storage driver (or `snapshot_class:`), waits for `readyToUse`, and surfaces `status.error` on timeout. It's all or nothing: an unsnapshottable bound PVC fails the run. `deploy --snapshot` runs it before deploy scripts and the apply, on kest and kestci. Open:
  - **Retention — DONE.** `snapshot_keep: N` per deploy (or `snapshot.keep`, `--keep`, `--snapshot-keep`) keeps the newest N ready kest snapshots per PVC. `deploy --snapshot` prunes only after a successful apply; `kest snapshot --prune-only` clears a backlog. Snapshots of a deleted or recreated PVC are always kept. Verified on a kind cluster with the hostpath CSI driver, and covered for kest and kestci by `test/snapshot/snapshot.sh` (the `snapshot-smoke` flake check) against a stubbed kubectl.
  - Restore stays manual (PVC `dataSource`).
- **`snapshot_skip:` — DONE.** Per-deploy globs on PVC name or `namespace/name` leave volumes out of snapshots; each skipped PVC is printed, and the all-or-nothing error points at it.
- **Snapshot on deploy from config — DONE.** `snapshot.on_deploy` / per-deploy `snapshot_on_deploy`, with `--snapshot` / `--snapshot=false` as one-run overrides on kest and kestci. A CLI-only switch meant CI was all-apps-or-none and a hand-run risky deploy skipped the snapshot unless someone remembered the flag.
- **Per-target `skip_storage_classes` — DONE.** All or nothing stays the rule, but a cluster fact (this storage class has no snapshot support; `""` for static PVs) is declared once on the target instead of as a PVC glob in every deploy. Best-effort-with-warnings was rejected: in CI a warning nobody reads is a silent skip. Static PVs now get their own error instead of `storage class "" not found`. Open: a static PV can still be CSI (`spec.csi.driver`); reading the driver from the bound PV would let those be snapshotted, at the cost of needing `get` on PersistentVolumes.

## Fleet view: above one root / one app (exploratory)

Applying roots and deploying apps one at a time is almost always the right unit, and kest should keep it that way. The gap is the layer above: knowing the state of everything without running everything by hand. Nothing here is scoped yet; these are the shapes worth evaluating.

- **Drift sweep — DONE.** `kest drift` / `kestci drift` plans every root (`-detailed-exitcode`, no state lock) and checks every deploy, in parallel, then prints one table and exits 0/2/1. Manifest deploys run `kubectl diff`; helm deploys check release status and chart version, then render the chart and run it through the same checks. Guide: [drift.md](drift.md). Open:
  - **Helm drift without a plugin — DONE.** The chart is rendered with a server-side dry-run of `helm upgrade --install` (cluster capabilities and lookups, unlike `helm template`) and the output goes through the same `kubectl diff` and managed-fields check manifest deploys use, so helm deploys get live-edit detection and need no helm-diff plugin. Objects the release has but the chart no longer renders are reported from `helm get manifest`. Verified on a live cluster with helm 3 and 4. Open: a chart that generates values per render (random passwords, certs) always reports drift; an ignore list per deploy would cover it.
  - **One source for manifest drift.** `kubectl diff` and the server-side dry-run apply are two views of the same operation. Deriving both "what differs" and "who owns it" from the dry-run alone would let a conflicting live edit name the manager that made it, which the forced diff hides, and saves a kubectl call per deploy.
  - Results aren't kept anywhere CI can read across runs, so there's no "drifted since" or "new since last sweep". `--json` is the hook for that.
  - **Exclusions in project config — DONE.** `drift.exclude_roots` / `drift.exclude_deploys` in `.kestconfig` hold the checks a sweep skips, each with a required `reason` and an optional `only: kest|kestci` for an exclusion that applies to one posture. Excluded checks, configured or by flag, stay in the table and `--json` as skipped with the reason, and don't affect the exit code. Flags add to the configured list. Open: an ignore list finer than a whole deploy (see the helm item above).
  - **Shared selection.** Drift's `--dir` / `--target` / `--only` filters are a separate, smaller implementation than `swoop.Select`. Sharing it would bring target globs, `--changed`, and one no-match rule to the sweep.
- **Foreign-field drift — DONE**, as part of the sweep. Fields owned by a `kubectl` / `kubectl-*` field manager are reported per object and path when git doesn't set them (per a server-side dry-run apply as `kest`; an old patch co-owning a git-set field with the same value is harmless), except client-side apply (kest's own manager when `server_side: false`) and `kubectl-rollout`. Open: fields owned by third-party controllers and operators aren't flagged, since telling legitimate controllers from drift needs an allowlist.
- **Dependency order.** Roots read each other through `terraform_remote_state` and data sources, and apps depend on platform roots. A declared or inferred graph would let a batch apply in order and let `--changed` pull in downstream roots. Inferring from `terraform_remote_state` backend keys is plausible; declaring it in `.kestconfig` is the fallback.
- **Version inventory.** One report of what's pinned where: tf/tofu pins, provider lock versions, chart versions, image tags. This turns an upgrade cycle into a checklist, and `swoop list` already has half the columns.
- **Recorded state.** kest already records last plan/apply per root. Extending that to deploys, and to drift results, gives "last known good" and "stale for N days" without re-running anything.

Guardrail: the fleet layer reads and reports by default. Any fleet-wide apply stays an explicit batch with a summary, never an implicit side effect of a sweep.

## Small fixes shipped alongside

- **Version-pin warnings name a fix.** A root's pin is rewritten with `kest swoop pin [target] [--version V]`, which defaults to the active binary's version and to every root when no target is given. The mismatch warning suggests `swoop pin` when the active binary is newer than the pin, or installing the pinned version otherwise, instead of "install manually". kestci checks the pin too (see the parity section).
- **Runtime errors no longer print usage.** Usage text is kept for argument errors only.

## Kube context for terraform roots

**Prototype.** `roots:` in `.kestconfig` binds a root path (prefix match, longest wins) to a target. Swoop, kestci and the drift sweep then set `KUBE_CTX` and a matching `KUBE_CONFIG_PATH(S)` for the root's terraform runs, and the bound target's `aws_account` replaces `-e` as the AWS fallback. Choices:
- Only a binding sets the kube context, never `-e`, so a batch or `--changed` run can't put every root on one cluster.
- A caller-exported `KUBE_CTX` / `KUBE_CONFIG_PATH(S)` that differs is an error, not overridden.
- Set under kestci too, matching `--kube-context` on `kestci deploy`; an unmapped cluster name is used as the context, so CI needs no global config.
- The saved-plan sidecar records the `KUBE_*` env terraform actually ran with (kest's or the caller's), so `apply --plan` refuses if any of it changed.
- A target's AWS account resolves without a `kubernetes.contexts` entry, as deploys do, both for a bound root and for the `-e` fallback (`resolve.AccountForTarget`). `exec` and `profile` still use `config.ResolveTarget`, which errors on an unmapped cluster since they switch to that context.

Open:
- `kest config init` could scaffold `roots:` for `live/<env>` layouts, where the env dir already names a target.
- `swoop list` / TUI column for the bound target.
- `kest doctor` warning for a `roots:` key that matches no discovered root.
- `KUBECONFIG` isn't set, so a `local-exec` running `kubectl` still uses the current-context.
- `roots:` is the natural home for declared dependency order (see the fleet section).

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

**DONE.** `swoop list`, the TUI, `kest swoop` and `kestci` all resolve through `swoop.EffectiveProfiles` (provider profile plus the S3-backend `assume_role` fallback). Open: mark backend-only resolution distinctly (e.g. `homelab (state)`), since it's the state profile, not necessarily a provider one.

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
- **Branch/environment gating:** not built into kest. The OIDC trust policy guards it — it validates GitHub claims (environment, ref) and simply won't mint prod credentials outside the right context. Making the wrong assume-role *impossible* beats a bypassable `guard.CheckBranch`, so the CLI doesn't duplicate (or weaken) that boundary. The existing clean-worktree guard stays; branch gating does not move into kest.

**Still open:**
- **Plan surfacing:** partly addressed — `kestci plan --summary` emits a compact summary to stdout and `--out` leaves a planfile to carry as an artifact. The example workflows don't use them yet.
- **Self-hosted runners** are on the table (homelab LAN, or work-specific networks). A first step can be `kestci` commands wrapped in a `justfile` before any GitHub Actions wiring — the binary should be pleasant to drive that way too.
- **`--changed` on kestci — DONE** (with `--dir`), via the shared selection above. Open: an example workflow using `kestci plan --changed` instead of a matrix.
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
example: [examples/deploy/](../examples/deploy/).

Deliberately left for later:
- **`kestci deploy` for EKS manifests** would want a step that writes a
  kubeconfig for the cluster before deploy (today: supply `KUBECONFIG` or a
  target `kubeconfig:`).
- **`kustomize` executor** (`kubectl apply -k`) if a repo ever needs it.

