# kest

Kestrel (`kest`) is a CLI that wraps Helm and Terraform so you don't have to remember which AWS profile goes with which cluster, or what directory your terraform roots live in.
You set up a `.kestconfig` in your project and a global config on your machine, and kest figures out the rest.

It's particularly useful if you're deploying the same app to multiple EKS clusters across different AWS accounts, or managing a centralized IaC repo with dozens of terraform roots.

## What it does

- **App deploys** — roll out helm charts or raw manifests to any resolved cluster, with explicit values file layering and deploy scripts
- **Terraform orchestration** ("swoop") — discovers terraform roots in your repo, lets you pick them interactively or target them with globs, and tracks init/plan/apply state
- **Drift detection** — `kest drift` plans every root and diffs every deploy read-only, including live `kubectl` edits a re-apply wouldn't revert ([docs/drift.md](docs/drift.md))
- **Status** — `kest status` shows every root and deploy in one offline table: last apply, changed since, last drift result, each with its source and age ([docs/status.md](docs/status.md))
- **One command line for local and CI** — `kestci` is `kest` without the workstation commands: `plan`, `apply`, `diff`, `deploy`, `drift`, `status`, `list`, `versions` and `snapshot` take the same arguments and flags on both
- **Safety guards** — CI-only enforcement, clean worktree checks, prod-only-from-main restrictions

## Install

Quick install (linux-amd64, linux-arm64, darwin-arm64):

```sh
curl -fsSL https://github.com/deepak-science/kestrel/releases/latest/download/install.sh | bash
```

See [`scripts/install.sh`](scripts/install.sh) or run it with `--help` for options.

### Homebrew (Apple silicon)

```sh
brew install deepak-science/tap/kest
```

Installs `kest` and `kestci` with shell completions. The release workflow updates the formula.

### Container image (removed)

The `ghcr.io/deepak-science/kestrel` image is no longer built or published. `0.7.0` was the last release with one; its tags stay pullable but `latest` no longer moves. Install the binaries instead, and in CI fetch `kestci` with the install script (see [docs/examples/ci](docs/examples/ci)).

### Building from source

Kest is built with Nix:

```sh
nix build    # produces ./result/bin/kest
```

Or if you just want to hack on it:

```sh
nix develop  # drops you into a shell with Go, terraform, helm, etc.
go build -o kest .
```

## Setup

Kest uses two config files: a global one on your machine and a project one (`.kestconfig`) committed to your repo. Every field has a default; the blocks below show every field with its default value. A repo or machine with no config file is treated as if it had exactly the defaults below.

### Global config (`~/.config/kest/config.yaml`)

```yaml
# --- AWS ---
aws:
  # Map AWS account IDs to profile names from ~/.aws/config. Example:
  #   accounts:
  #     "111122223333":
  #       aws_profile: dev-sso
  #     "444455556666":
  #       aws_profile: prd-sso
  accounts: {}
  # Automatically run `aws sso login` when a session is expired.
  # Skipped in CI. Without a TTY, kest exits with the login command to run instead.
  auto_sso_login: false

# --- Apply guards (kest only; kestci always enforces its guards) ---
# Global config only: kest refuses to load a .kestconfig that sets guards.
# --force still skips all of them; `kest doctor` warns while any is off.
guards:
  # Refuse kest deploy / kest swoop apply outside CI.
  require_ci: true
  # Refuse applies from a dirty git worktree.
  require_clean_worktree: true
  # Refuse kest deploy to the prod target unless on main/master.
  require_main_for_prod: true

# --- Kubernetes ---
kubernetes:
  # Map short cluster names to full kube context strings (typically EKS ARNs).
  # Example:
  #   contexts:
  #     eks-dev: arn:aws:eks:us-east-1:111122223333:cluster/eks-dev
  #     kind-local: kind-local
  contexts: {}

# --- Terraform execution ---
terraform:
  # Terraform-compatible CLI to invoke. Set to "tofu" to use OpenTofu.
  # Overridden at runtime by $KEST_TERRAFORM_COMMAND.
  command: "terraform"
  # Version-manager CLI kest uses for version-pin handling.
  # "tfenv", "tofuenv", or "off". Empty auto-detects: "tofuenv" when the
  # resolved command is "tofu", else "tfenv". Overridden by
  # $KEST_TERRAFORM_VERSION_MANAGER. See "Terraform vs OpenTofu" below.
  version_manager: ""
  # Automatically install the pinned terraform version (from the
  # version-pin file) via the configured version_manager on mismatch,
  # without prompting. No-op when version_manager is "off". Skipped in CI.
  auto_install_pinned: false
  # Write a version-pin file (.opentofu-version when version_manager is
  # tofuenv, else .terraform-version) into roots that lack one before
  # running init/plan/apply.
  write_version: false
  # Version to write when write_version is enabled. Empty means detect the
  # currently active terraform version at write time.
  default_version: ""

# --- Swoop (interactive terraform root browser) ---
swoop:
  # Shell command emitted by `swoop cd`: "cd" or "pushd".
  cd_mode: cd
  # Editor for `swoop edit`. Empty means use $EDITOR.
  editor: ""
  # Root ordering in the TUI: "git" (dirty-first + recency), "recent",
  # or "alpha".
  sort_order: git
```

You can generate the accounts/contexts automatically with `kest config autoconfigure`, which scans your `~/.aws/config` and `~/.kube/config` and walks you through a TUI to pick what you want.

### Project config (`.kestconfig`)

Goes in your project root (committed to git). Kest walks up from your current directory to find it, so it works from anywhere in your project tree.

`kest config init` scaffolds it: it finds the terraform roots, charts and manifest directories in the repo, proposes `iac_dir`, `command`, `targets` and `deploys`, and writes nothing until you confirm the preview. Run it again later to merge in newly added roots or apps.

The two setup commands split by file: `kest config init` writes this project's `.kestconfig`, and `kest config autoconfigure` writes the global config for your machine.

```yaml
# --- Helm (shared deploy settings) ---
helm:
  # Scripts to run before each deploy (paths relative to project root).
  # Deploys inherit these; override per deploy (set deploy_scripts: [] to skip).
  # Example:
  #   deploy_scripts:
  #     - misc/chart/deploy-scripts/migrate.sh
  deploy_scripts: []

# --- Deploys (apps: helm charts or raw manifests, cluster-agnostic) ---
# The app-deploy map driving `kest deploy` / `kestci deploy`. Each entry sets
# exactly one source — chart: (helm), manifests: (kubectl) or nixos: (a NixOS
# host, on a host: target); kest picks the executor. Targets can be EKS or any
# named context. See docs/deploy.md and docs/nixos-deploys.md.
# Example:
#   deploys:
#     homepage:                       # local in-repo chart
#       chart: charts/app
#       values: [deploys/homepage.yaml]
#       namespace: homepage
#       target: homelab
#     authentik:                      # third-party chart from a repo
#       chart: authentik/authentik
#       repo: https://charts.goauthentik.io
#       version: "2024.10.1"
#       values: [deploys/authentik.yaml]
#       target: homelab
#     gitea:                          # raw manifests (kubectl apply -f dir/)
#       manifests: k8s-manifests/gitea
#       target: homelab
# Optional per-deploy fields, shown with their defaults:
#       release_name: ""              # helm release name; empty = the deploy's key
#       set: {}                       # helm --set key=value overrides
#       server_side: true             # manifests: server-side apply as field manager kest
#       deploy_scripts: null          # null inherits helm.deploy_scripts; [] skips them
#       post_deploy_scripts: []       # run after a successful apply and its rollout wait
#       snapshot_on_deploy: null      # null inherits snapshot.on_deploy
#       snapshot_class: ""            # empty = each driver's default (or only) class
#       snapshot_skip: []             # PVC globs, or namespace/name, to leave out
#       snapshot_keep: null           # null inherits snapshot.keep
deploys: {}

# --- Snapshots (`kest snapshot`, `deploy --snapshot`) ---
# CSI VolumeSnapshots of every bound PVC in a deploy's namespace, all or
# nothing. See docs/deploy.md.
snapshot:
  # Snapshot before every apply, as if --snapshot were passed. A deploy's
  # snapshot_on_deploy overrides it; --snapshot / --snapshot=false override both.
  on_deploy: false
  # Keep the newest N ready kest snapshots per PVC and delete older ones.
  # 0 keeps them all. A deploy's snapshot_keep overrides it.
  keep: 0

# --- Drift (`kest drift` / `kestci drift`) ---
# Checks a sweep skips. Each entry needs a reason; `only: kest|kestci`
# limits it to one binary. Skipped checks still show in the report. Example:
#   drift:
#     exclude_roots:
#       - path: cluster/secrets
#         reason: the CI role can't read these secrets
#         only: kestci
#     exclude_deploys:
#       - name: homepage
#         reason: chart renders a random password on every run
# ignore leaves part of a helm deploy out of its check: objects matched by
# kind (case-insensitive) and name (a glob), and optionally fields of them as
# drift reports paths. No fields leaves out the whole object. Needs a reason;
# takes only: too. See docs/drift.md. Example:
#     ignore:
#       - deploy: grafana
#         kind: Secret
#         name: grafana
#         fields: [data.admin-password]
#         reason: chart generates the admin password per render
drift:
  exclude_roots: []
  exclude_deploys: []
  ignore: []

# --- Coverage (`kest doctor`) ---
# doctor warns about a manifest or chart directory no deploys: entry uses.
# List the ones meant to have none (templates, scratch), or a directory
# above them. Example:
#   coverage:
#     ignore_dirs: [k8s-manifests/_template]
coverage:
  ignore_dirs: []

# --- Terraform ---
terraform:
  # Path to IaC directory (swoop discovery base for centralised IaC repos).
  # Empty means the project root. Example: misc/iac
  iac_dir: ""
  # command can also be set here to pin the CLI per-project (e.g. "tofu").
  # Project overrides global. $KEST_TERRAFORM_COMMAND overrides both.
  command: ""
  # version_manager can also be set here to pin the manager per-project.
  # Project overrides global. $KEST_TERRAFORM_VERSION_MANAGER overrides both.
  version_manager: ""
  # default_version can also be set here to pin a project-wide terraform
  # version for write_version.
  default_version: ""
  # What `kest versions --check` fails on: skew, pin, lock.
  # Empty means unset: the global list if there is one, else skew alone.
  # A non-empty list here replaces the global one.
  version_checks: []

# --- Targets ---
# Named deployment targets binding a cluster + AWS account + region. Deploys
# reference these by key; swoop also resolves through them. Example:
#   targets:
#     dev:
#       cluster: eks-dev             # must resolve via kubernetes.contexts
#       aws_account: "111122223333"  # must resolve via aws.accounts
#       region: us-east-1
#     local:
#       cluster: kind-local          # cluster-only targets are valid (no AWS)
#     homelab:
#       cluster: my-cluster          # a named context (kind/k3s/…), used as-is
#       kubeconfig: iac-live/cluster/kubeconfig  # optional explicit kubeconfig
#                                    # (project-relative) for `kest deploy`
#       snapshot:
#         # Storage classes no deploy on this target snapshots, e.g. one
#         # without snapshot support; "" matches PVCs with no storage class.
#         skip_storage_classes: ["", nfs]
targets: {}

# --- Directories (swoop only) ---
# For centralised-IaC repos: map a top-level directory name to an AWS
# account ID, so swoop can resolve credentials by path even when a root
# has no provider/account in its .tf files. Example:
#   directories:
#     prd: "444455556666"
#     dev: "111122223333"
directories: {}

# --- Roots (swoop only) ---
# Bind a root, or a directory of roots, to a target (the longest match
# wins). Swoop then sets KUBE_CTX, KUBE_CONFIG_PATH and KUBECONFIG for terraform from
# the target's cluster and kubeconfig, and uses its aws_account in place
# of `-e`. Example:
#   roots:
#     cluster/apps:
#       target: dev
# `kest doctor` warns about a key that matches no root.
roots: {}
```

### Terraform vs OpenTofu

By default kest invokes `terraform`. To use OpenTofu instead, set
`terraform.command: tofu` (in either the global config or `.kestconfig`)
or run with `KEST_TERRAFORM_COMMAND=tofu` for a one-off swap. Precedence
is `$KEST_TERRAFORM_COMMAND` → project `.kestconfig` → global config →
`"terraform"`.

The `version_manager` knob picks which companion CLI kest probes for
pinning workflows. Pick whichever your repo uses; kest itself stays binary-
agnostic:

- `tfenv` (default when command is `terraform`) — reads `.terraform-version`
- `tofuenv` (auto-default when command is `tofu`) — reads `.opentofu-version`
- `off` — disable kest's version-manager integration entirely: no PATH
  probe, no install offers

When `write_version: true`, kest writes the file the resolved manager
reads — `.opentofu-version` for tofuenv, `.terraform-version` otherwise.
Discovery reads either file (`.opentofu-version` wins when both exist), so
a repo migrating between the two still recognises its pin during the
transition.

When the active binary doesn't match a root's pin, kest warns and names the
fix. If the active version is newer, that's `kest swoop pin <root>`, which
rewrites the pin to the active version (`--version` picks another; no target
pins every root). Otherwise it's installing the pinned version, which kest
offers to do when the version manager is on PATH. `write_version` only
writes a pin where none exists, so bump `default_version` too when you repin.

`kest versions` shows where the roots stand: one row per version of the
pinned tool and of each provider in `.terraform.lock.hcl`, with a root count.
A tool or provider held at more than one version is skew, and the row names
the roots off the most common version:

```
KIND      NAME           VERSION  ROOTS  WHERE
tool      tofu           1.10.2   2      dev/eks, dev/vpc
tool      tofu           1.9.0    7
provider  hashicorp/aws  6.10.0   8
provider  -              no lock  1      dev/scratch
```

It reads files only, so it works without credentials or an init, and it says
nothing about what is newest upstream. Roots with no pin file or no lock file
get a row each (`no pin`, `no lock`). A row names at most five roots. `--json`
prints the full report as a document with a `schema` version.

A second table does the same for deploys: chart versions and manifest images
(see [deploy.md](docs/deploy.md#versions-across-deploys)). It takes the
[shared selector](docs/ci.md#the-shared-command-line): a name narrows to the
roots or deploys it matches, `--target` to the roots and deploys on a target,
and `--changed` to those that changed. `kest swoop versions` is the earlier
spelling of the roots half and still works.

For CI, `--check` exits 1 on skew. `terraform.version_checks` in `.kestconfig`
picks what it fails on, so a repo that expects every root pinned and locked
says so once:

```yaml
terraform:
  version_checks: [skew, pin, lock]
```

`pin` fails on a root with no pin file and `lock` on a root with no lock file. A name or `--target` narrows the
roots it checks.

## Usage

### Profiles (deprecated)

`kest profile` still works, hidden, and prints a deprecation warning. Use
`kest use [context]` to switch the kube context, or `--target` on the command.
The old usage, which set a default for `-e`:

```sh
kest profile use          # interactive picker
kest profile set dev      # non-interactive
kest profile current      # show what's active

# export to your shell
eval "$(kest profile export)"
```

### Kube context

`kest use` switches the kubectl context, from kest's `kubernetes.contexts`
and your kubeconfig (`$KUBECONFIG`, else `~/.kube/config`) together:

```sh
kest use                  # interactive picker
kest use dev              # substring match; a single match switches, several open the picker
kest use --list           # list contexts, * marks the current one
```

`kest context use` and `kest context list` still work and warn.

### Shared commands

`kest` and `kestci` share these commands, with the same names, arguments and
flags; they differ in posture only (kest resolves profiles and prompts,
kestci takes ambient credentials and never prompts):

```sh
kest plan dev/vpc        # terraform roots: init, plan, apply (also kest swoop plan …)
kest diff gitea          # deploys: diff is deploy --diff; deploy applies
kest snapshot gitea      # CSI snapshots of an app's PVCs
kest drift               # read-only sweep of every root and deploy
kest status              # one offline table: last apply, changed since, last drift
kest list                # the roots table, then the deploys table
kest versions            # pins, providers, charts and images, skew flagged
```

`kest swoop` (with `swoop cd`, `edit` and `pin`), `context`, `profile`
and `exec` (both deprecated), `doctor` and `config` are kest-only. A test keeps the two binaries'
shared commands identical.

### Deploy (apps: helm charts + raw manifests)

`kest deploy` applies an app defined under `deploys:`, picking its executor
automatically — a helm chart (`helm upgrade --install`) or a directory of raw
manifests (`kubectl apply -f`):

```sh
kest deploy gitea                    # server-side kubectl apply, then wait for rollouts
kest deploy homepage                 # helm upgrade --install (local or third-party chart)
kest deploy homepage --diff          # read-only preview (helm --dry-run / kubectl diff)
kest diff homepage                   # the same preview, as its own verb
kest deploy gitea --confirm          # diff, ask, then apply in one run
kest deploy --all --target homelab   # all apps on a target
kest deploy --changed=HEAD~1         # only apps whose manifests, chart, values or config changed since a ref
kest deploy --list --changed=HEAD~1  # print that selection, deploy nothing
kest deploy list                     # table of every deploy: kind, target, source, version, dirty
kest versions --only deploys         # chart versions and manifest images across deploys, skew flagged
kest deploy gitea --snapshot         # CSI-snapshot the app's PVCs first, abort if that fails (or set snapshot.on_deploy)
kest snapshot gitea                  # just the snapshots
kest deploy gitea -- --validate=strict  # pass extra args to kubectl/helm
```

It shares target resolution and the guard stack with everything else, and is
cluster-agnostic: a target's `cluster` is a named kube context (resolved via
`kubernetes.contexts` or used literally — an EKS ARN or any other context),
with an optional explicit `kubeconfig`. Helm deploys layer their values files in
order and run any configured deploy scripts. In CI use `kestci deploy` (ambient
credentials, guards always on). Full guide: [docs/deploy.md](docs/deploy.md);
worked example combining terraform + helm + manifests:
[docs/examples/deploy/](docs/examples/deploy/).

### Terraform

For simple project-embedded terraform:

```sh
kest -e dev terraform plan
kest -e dev terraform apply
```

### Swoop (terraform root discovery)

For repos with lots of terraform roots, swoop discovers them automatically by walking for `.tf` files with backend blocks:

```sh
kest swoop                      # interactive TUI picker
kest swoop list                 # list all roots (kest list shows roots and deploys)
kest swoop list --dir prd       # filter by top-level directory
kest swoop plan "live/dev/*"    # glob targeting
kest swoop plan infra           # substring match
kest swoop plan --changed       # only roots with git changes
kest swoop plan dev/vpc --save    # save the plan to .terraform/kest.tfplan
kest swoop plan dev/vpc --summary # one line per changed resource (also saves)
kest swoop apply dev/vpc --saved  # apply exactly the saved plan, no prompt
kest plan dev/vpc               # init, plan and apply are also top-level, as in kestci
kest swoop plan dev/vpc -- -detailed-exitcode  # forward flags to terraform (exit 2 on changes)
kest swoop pin dev/vpc          # pin the root to the active terraform/tofu version
kest versions                   # pinned tool and locked provider versions across roots, then chart and image versions across deploys, skew flagged
kest swoop edit dev/vpc         # open $EDITOR in root directory
eval "$(kest swoop cd dev/vpc)" # cd into root directory
```

`swoop list` has a `SINCE APPLY` column: whether a root's config (the same files a saved plan is checked against) has changed since this machine last applied it. It reads `no`, `changed`, `apply failed`, or `-` when there is no apply from this checkout to go by; applies made from CI or elsewhere aren't seen.

`apply --saved` applies the reviewed plan instead of re-planning. The earlier `plan --out` and `apply --plan` still work, hidden, and print a deprecation warning. Terraform rejects it if state has moved since, and kest also refuses if HEAD, the root's `.tf`/`.tfvars`/lock files, or the AWS profile changed. The planfile is removed once applied. Planfiles hold sensitive values in plaintext, so keep `.terraform/` gitignored. `--summary` masks sensitive values:

```
-/+ terraform_data.pinned
      triggers_replace[0]: "41.4.0" → "42.3.1" (forces replacement)
~   helm_release.traefik
      version: "41.4.0" → "42.3.1"

Plan: 1 to add, 1 to change, 1 to destroy.
```

A root bound to a target under `roots:` runs with that target's kube context in `KUBE_CTX`, plus the kubeconfig it lives in: the target's `kubeconfig:` in `KUBE_CONFIG_PATH`, else your `$KUBECONFIG` or `~/.kube/config` (in `KUBE_CONFIG_PATHS` when `$KUBECONFIG` lists several files). The `kubernetes`, `helm` and common `kubectl` providers read these, so provider blocks don't need to name a context. `KUBECONFIG` is set to the same file(s), so `kubectl` in a `local-exec` reads that kubeconfig; it doesn't read `KUBE_CTX`, so pass `--context "$KUBE_CTX"` unless the file's current-context is already the target's. Only a binding sets them; `-e` never does. If you've already exported a different `KUBE_CTX`, kubeconfig path or `KUBECONFIG`, kest refuses to run instead of picking one. A saved plan is also refused if the `KUBE_CTX`, kubeconfig path or `KUBECONFIG` terraform gets has changed since the plan, whether kest set it or you did. `swoop list` shows each root's bound target in its `TARGET` column, `-` when unbound.

Swoop tracks the last time you ran init/plan/apply on each root, so you can see at a glance what's stale. The TUI also supports `e` to edit and `c` to cd directly from the root picker.

### Running arbitrary commands (deprecated)

`kest exec` still works, hidden, and prints a deprecation warning. Run
`kest use [context]`, then the command itself:

```sh
kest -e dev exec -- kubectl get pods
kest -e prod exec -- aws sts get-caller-identity
```

This sets up the right AWS_PROFILE and kube context before running your command.

### Config inspection

```sh
kest config paths       # where config files are (and if they loaded)
kest config show        # merged config as YAML, then each target's resolved context/profile and the account ID mappings
```

The summaries after the YAML are `#` comments, so the output still parses as YAML.

## How resolution works

When you run `kest deploy myapp`, here's what happens:

1. Kest finds your `.kestconfig` and looks up the `myapp` deploy → gets target `dev`
2. Looks up the `dev` target → gets cluster name `eks-dev`, account `111122223333`
3. Looks up `eks-dev` in your global config's contexts → gets the full EKS ARN
4. Looks up that account ID in your global config's accounts → gets `aws_profile: dev-sso`
5. Runs helm/kubectl with the deploy's values files, the right kube context, and AWS_PROFILE set

For swoop, resolution works through directory→account ID mappings instead, but the account→profile lookup is the same.

## Development

```sh
just build    # nix build
just test     # run all tests
just check    # nix flake check
just fmt      # format nix files
just chores   # go mod tidy + regenerate gomod2nix.toml
```

Run a specific test:

```sh
go test ./internal/config/ -run TestName
```

After changing `go.mod`, always run `just chores` to keep `gomod2nix.toml` in sync.

## Project structure

```
cmd/           CLI layer (Cobra commands); cmd/kestci is the CI binary
internal/
  cli/         Commands kest and kestci share, built once per posture
  drift/       The read-only drift sweep
  status/      The status table
  fieldpath/   Field paths as drift reports them, for drift.ignore
  config/      Two-layer config loading and target resolution
  profile/     Active profile persistence
  deploy/      App deploy spine (helm chart / kubectl manifest executors)
  terraform/   Terraform command proxying
  guard/       Deploy safety checks
  runner/      External command execution
  swoop/       Terraform root discovery, resolution, execution, state tracking
  logging/     Structured JSON logging
  awsconfig/   AWS config file parsing
  kubeconfig/  Kube config file parsing
```
