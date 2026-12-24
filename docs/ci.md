# Running kestci in CI

`kestci` is the non-interactive sibling of `kest swoop`: same discovery and the
same resolution spine (`internal/swoop`), but a deliberately constrained
surface meant to read clearly in a workflow file. This guide covers where it
fits, how it authenticates, and a few ready-to-adapt workflows under
[`examples/ci/`](examples/ci/).

## Match CI to the blast radius

The most important decision is *not* which CI provider — it's **which stacks
belong in CI at all.** The rule: the thing that manages a system must sit
outside that system's blast radius. Tier your roots and place the management
plane accordingly.

| Tier | Example stacks | A bad apply takes down… | Manage from |
| --- | --- | --- | --- |
| 0 — foundation | `cluster-base` | everything | **workstation only** (`kest swoop`) |
| 1 — cluster | `cluster`, `cluster-config` | the cluster, incl. any in-cluster runner | **workstation only** |
| 2 — platform | `k8s-platform`, `authentik` | maybe your CI/SSO themselves | workstation; in-cluster CI only with eyes open |
| 3 — app / edge | `cloudflare`, `ses-smtp` | nothing you depend on to recover | hosted CI is safe |

Consequences:

- **Tier 0/1 should not run in CI at all.** A runner that lives in the cluster
  it deploys is a circular dependency: break the cluster and you've lost the
  tool that fixes it, with no out-of-band path back. Keep these on
  `kest swoop apply` from a workstation that depends on none of it.
- **Tier 3 is the sweet spot for hosted CI** (GitHub/Gitea cloud): public-API
  providers, no LAN access, no circular dependency, no LAN trust surface.
- Because `kest` and `kestci` share a resolution spine, **CI is never a hard
  dependency.** Whatever you automate, `kest swoop apply` from your laptop
  reproduces it byte-for-byte — your break-glass path, as long as you keep it
  exercised.

LAN-bound stacks (Tier 1/2) that you *do* want automated need the runner on the
network — a self-hosted runner, or a hosted runner joined to the LAN via
Tailscale (subnet router) / Cloudflare Tunnel. That's an orthogonal networking
layer; `kestci` itself doesn't care how packets reach `192.168.x.x`.

## Credentials

`kestci` runs under an **ambient** credential policy: it never sets
`AWS_PROFILE`. Credentials come from the environment, and `kestci` only
*resolves and echoes* the account/profile it expects, so a mismatch fails
legibly. Supply them per layer:

- **AWS (state backend):** prefer GitHub OIDC →
  `aws-actions/configure-aws-credentials` assuming a role whose trust policy is
  scoped to the repo and branch. That trust policy — not `kestci` — is the
  authority boundary; `kestci` deliberately does not gate branches. The roots'
  own `backend "s3"` `assume_role` then chains from those ambient creds.
  (Gitea has no turnkey OIDC→AWS federation; there you'll typically hand the
  runner a scoped static IAM key instead — see the Gitea note below.)
- **Providers (Cloudflare, Authentik, …):** repo/environment secrets exported
  as the env vars the provider blocks read (`CLOUDFLARE_API_TOKEN`, etc.).
- **`CI=true`** is set automatically by GitHub/Gitea Actions, satisfying
  `kestci`'s CI-only guard.

## Command surface (what CI can rely on)

`kestci init|plan|apply [root]` selects roots with the
[shared selector](#the-shared-command-line), less the guessing. The root is its
exact path as `kest list` shows it, or a glob (`authentik/*`). `kest` also
takes a substring or a fuzzy match; kestci refuses both and names the paths the
name reached, since a substring that matches one root today can match two once
a root is added. `--all` selects every root and `--changed[=<ref>]` the changed
ones; `--target` narrows either to the roots bound to a target under `roots:`.
A glob, `--all` or `--changed` that matches several roots runs them in
sequence and ends with a per-root summary. `apply` always enforces a clean
worktree; there is no `--force` in CI.

`--changed` picks roots whose `.tf`, `.tf.json`, `.tfvars`, lock file or
version pin changed since the merge-base with `main`/`master` (or
`origin/main`/`origin/master`), or since the ref you pass. It needs that
history, so check out with `fetch-depth: 0`, or pass a ref the checkout has.
If nothing changed, kestci prints so and exits 0. A root is also selected when
a local module it calls (`source = "../..."`, followed transitively) changed,
even one outside `iac_dir`.

Version pins are checked, never written or installed. If the active
`terraform`/`tofu` doesn't match a root's `.opentofu-version` /
`.terraform-version`, `init` and `plan` warn and `apply` refuses, since applying
with another version restamps state. Install the pinned version in the
workflow, or move the pin with `kest swoop pin`.

Flags after `--` go to terraform, e.g.
`kestci plan live/dev -- -detailed-exitcode -lock-timeout=5m`. Pass them as
`-name=value`; a bare positional arg is refused, since `apply <planfile>` would
skip the saved-plan checks. `-out`, `-auto-approve` and `-chdir` are refused
too: use `--save`, or `plan --save` then `apply --saved`. With
`-detailed-exitcode`, plan exits 2 when any selected root has changes and none
failed, as terraform does; a failure still exits 1. `kest swoop` takes the
same `--` flags.

Discovery honors `.kestconfig` (`terraform.command`, `terraform.iac_dir`), so
commit it at the repo root.

`kestci plan <target> --save` saves the plan to `.terraform/kest.tfplan` (plus a
`.json` sidecar) and `kestci apply <target> --saved` applies exactly that file.
The earlier `--out` and `--plan` still work, hidden, and print a deprecation warning.
To apply in a later job, carry both files across as an artifact. The apply job
must check out the same commit, or kest refuses the plan as stale.
`--summary` prints one line per changed resource, which fits in a PR comment.
It masks sensitive values, so put its output in a job summary, never the raw
plan text. When the selection is a glob, `--all` or `--changed`, each root's
summary is headed `━━━ <root> ━━━` on stdout; the rest of the output goes to stderr.

## Patterns

- **PR plan → apply on merge** — [`examples/ci/github-plan-apply.yml`](examples/ci/github-plan-apply.yml).
  Plan every PR (read-only), apply on push to `master` behind an optional
  protected Environment.
- **Plan the changed roots in one job** — [`examples/ci/github-plan-changed.yml`](examples/ci/github-plan-changed.yml).
  The same flow without a matrix: `kestci plan --changed --summary` on the PR,
  with the summary written into `$GITHUB_STEP_SUMMARY`, and `plan --save` then
  `apply --saved` over the whole glob on push. Apply doesn't use `--changed="${{ github.event.before }}"`:
  `before` is all zeros on a branch's first push, and a root whose apply was
  cancelled, rejected or failed wouldn't be retried until it changed again.
- **Approve the saved plan, then apply it** — [`examples/ci/github-saved-plan.yml`](examples/ci/github-saved-plan.yml).
  On push, `kestci plan --save --summary` for one root and upload
  `.terraform/kest.tfplan` and its `.json` sidecar as an artifact; a second job
  behind a protected Environment checks out the same commit, inits, downloads
  them back into `.terraform/` and runs `kestci apply --saved`.
- **Approve a NixOS host's diff, then deploy it** — [`examples/ci/github-nixos-saved-diff.yml`](examples/ci/github-nixos-saved-diff.yml).
  The same shape for a `nixos:` deploy, on a self-hosted runner that reaches
  the host: `kestci diff <app> --save=<file>`, the file as an artifact, then
  `kestci deploy <app> --saved=<file>` behind a protected Environment. See
  [deploy.md](deploy.md#in-ci-kestci).
- **Scheduled drift detection** — [`examples/ci/github-drift-detection.yml`](examples/ci/github-drift-detection.yml).
  Cron `kestci plan -- -detailed-exitcode` and alert on exit 2.
- **Drift sweep** — `kestci drift --init` checks every root and deploy in one
  step and exits 2 on drift. See [drift.md](drift.md).

The plan → apply and drift-detection examples fan out one job per root via a
matrix, which keeps each root's logs and status separate. `kestci plan
--changed` in a single job, as in the changed-roots example, is the simpler
alternative for PR plans and needs no root list. Keep the matrix list, or the
glob the changed-roots example selects with, scoped to Tier-3 stacks.

### Deploying changed apps on push

`kestci deploy --changed=<ref>` deploys the apps whose inputs changed since a ref ([what counts as an input](deploy.md#deploying-what-changed)). On a push to the default branch the merge-base default is `HEAD`, so pass the push's previous commit. It needs history: `fetch-depth: 0`, or deep enough to reach the ref.

```yaml
- name: Deploy changed apps
  run: kestci deploy --changed="${{ github.event.before }}"
```

That one job keeps going past a failed app, ends with a summary of what succeeded, failed and was skipped, and fails if any app did ([batch behaviour](deploy.md#deploying-what-changed)). To give each app its own job, log and concurrency group, list the selection and feed it to a matrix:

```yaml
jobs:
  changes:
    runs-on: ubuntu-latest
    outputs:
      apps: ${{ steps.list.outputs.apps }}
    steps:
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd # v6.0.2
        with:
          fetch-depth: 0
      # install kestci as in the examples
      - id: list
        # Assigned first: inside the echo, a failed kestci would still leave the step green.
        run: |
          apps=$(kestci deploy --list --json --changed="${{ github.event.before }}")
          echo "apps=$apps" >>"$GITHUB_OUTPUT"
  deploy:
    needs: changes
    if: needs.changes.outputs.apps != '[]'
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix:
        app: ${{ fromJSON(needs.changes.outputs.apps) }}
    concurrency: deploy-${{ matrix.app }}
    steps:
      # checkout, install, kubeconfig
      - run: kestci deploy "${{ matrix.app }}"
```

A [`removed:` entry](deploy.md#removing-a-deploy) is listed by the push that adds it, so the same matrix carries the removal out.

`github.event.before` is all zeros on a branch's first push; fall back to `HEAD~1` or deploy everything. A push that follows a failed deploy only diffs from that push, so the failed app isn't retried unless it changed again: re-run the failed job.

`kestci deploy --changed=applied` avoids both: it compares each app with the [record](deploy.md#deploy-records) its last deploy left on the cluster, so it needs no ref and no history, and an app whose last deploy failed is selected again ([what selects a deploy](deploy.md#since-the-last-deploy---changedapplied)). The job needs cluster credentials before it runs, `--list` included.

```yaml
- name: Deploy what differs from the cluster
  run: kestci deploy --changed=applied
```

### Pruning in CI

A deploy with [`prune: true`](deploy.md#pruning) prunes under `kestci` exactly as it does under `kest`: what is deleted follows from `.kestconfig` alone.

- A deploy that would delete more than its `prune_limit` (default 10) deletes nothing and warns, so a bad merge can't empty a namespace unattended. Raise `prune_limit:` on the deploy to carry out a larger one.
- Anything pruning isn't sure of holds that run back with a warning; the job still passes. A scheduled [`kestci drift`](drift.md) is what keeps those from going unseen, since it reports every object that is out of git and still on the cluster.
- A delete the cluster refuses fails the job. The identity deploying needs `delete` on the kinds it prunes.

## The shared command line

`kestci` is `kest` without the workstation commands: `init`, `plan`,
`apply`, `diff`, `deploy`, `snapshot`, `drift`, `status`, `list` and
`versions` take the same arguments and flags on both, and a test keeps them
so. The read-only views work in a job like anywhere else, e.g.
`kestci versions --check` to fail on version skew, or `kestci status --records`
for a summary of what each deploy's cluster last saw ([status.md](status.md)).

Every one of them selects the same way:

- **A name** (the positional): a root's path or a deploy's name. `kestci`
  takes an exact name or a glob, and a glob is a batch when it matches more
  than one deploy. `kest`
  also takes a substring, and for roots a fuzzy segment match (`dev/gha` for
  `dev/services/gha-runners`); it asks before acting on a fuzzy root or a
  substring deploy, and a command that acts refuses a substring that matches
  several. On `drift`,
  `status`, `list` and `versions` a name can match either kind, and selects
  the kind with the closer match.
- **`--changed[=<ref>]`**: roots whose terraform inputs, and deploys whose
  inputs or `.kestconfig` entry, changed since the merge-base with
  `main`/`master` or since `<ref>`. `--changed=applied` compares each deploy
  with its record instead, so it selects deploys only.
- **`--target <name>`**: a `targets:` entry. It selects the deploys on that
  target and the roots bound to it under `roots:`; a kind with nothing on the
  target is left out.
- **`--all`**: every root or deploy. `init`, `plan`, `apply`, `deploy`, `diff`
  and `snapshot` need a name, `--all` or `--changed`, so a batch is never an
  accident; the views select everything by default.

`drift` and `status --live` add `--exclude-root` and `--exclude-deploy` on top.
The earlier `--dir <top-level dir>` and `--only terraform|deploys` still work,
hidden, where a command had them, and print a deprecation warning.

## Current limitations (CI ergonomics)

These are known gaps where `kestci` lags `kest swoop`; they shape the examples
above and are tracked in [roadmap.md](roadmap.md):

- **State is local-only.** `kestci` records plan/apply timestamps to swoop
  state, which is ephemeral on a runner — don't rely on it across jobs. For PR
  feedback, post `kestci plan --summary` output as a comment.

## A note on self-hosted / Gitea

Self-hosting the runner (e.g. Gitea Actions, GitHub-Actions-compatible) removes
the LAN problem for Tier-2 stacks and keeps everything on your own
infrastructure — but it reintroduces the blast-radius trap above for any Tier
0/1 stack, and makes the runner a credential- and network-bearing surface you
now have to secure and keep patched. Use it for app-tier convenience if you
like; never for the foundation. The workstation + shared spine remains the
fallback either way.
