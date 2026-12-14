#!/usr/bin/env bash
#
# Smoke tests for the kube context swoop hands terraform for roots bound under `roots:`.
#
# Covers the path from a real .kestconfig and global config through `kest swoop`, `kestci` and `kest drift` to the terraform process environment.
# terraform is a stub (via $KEST_TERRAFORM_COMMAND) that logs its argv and the KUBE_*/AWS_PROFILE/KUBECONFIG env it received, so no cluster or provider download is needed.
#
# Usage:
#   test/swoop/kube.sh                 # builds kest + kestci via `go build`
#   test/swoop/kube.sh /path/to/kest   # uses an existing kest binary (set KESTCI for kestci)

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

KEST="${1:-${KEST:-}}"
KESTCI="${KESTCI:-}"
if [[ -z $KEST ]]; then
  echo "building kest + kestci via go build..."
  BIN="$(mktemp -d)"
  (cd "$REPO_ROOT" && go build -o "$BIN/kest" . && go build -o "$BIN/kestci" ./cmd/kestci)
  KEST="$BIN/kest"
  KESTCI="$BIN/kestci"
fi
[[ -x $KEST ]] || {
  echo "kest binary not found or not executable: $KEST" >&2
  exit 2
}
# Every run cds into a fixture, so relative binary paths are made absolute first.
[[ $KEST == /* ]] || KEST="$PWD/$KEST"
[[ -z $KESTCI || $KESTCI == /* ]] || KESTCI="$PWD/$KESTCI"

# ── stub terraform ──────────────────────────────────────────────────────────
# Appends one line per invocation to $TF_LOG_FILE; `plan -out=X` writes X so saved-plan checks have a planfile.
# The shebang is the resolved bash path: the Nix build sandbox has no /usr/bin/env.

STUBDIR="$(mktemp -d)"
TF_LOG_FILE="$STUBDIR/tf.log"
export TF_LOG_FILE
printf '#!%s\n' "$(command -v bash)" >"$STUBDIR/terraform"
cat >>"$STUBDIR/terraform" <<'EOF'
echo "TF $* | KUBE_CTX=${KUBE_CTX-<unset>} KUBE_CONFIG_PATH=${KUBE_CONFIG_PATH-<unset>} KUBE_CONFIG_PATHS=${KUBE_CONFIG_PATHS-<unset>} AWS_PROFILE=${AWS_PROFILE-<unset>} KUBECONFIG=${KUBECONFIG-<unset>}" >>"$TF_LOG_FILE"
for a in "$@"; do
  case $a in -out=*) echo plan >"${a#-out=}" ;; esac
done
if [[ ${1:-} == show ]]; then echo '{}'; fi
exit 0
EOF
chmod +x "$STUBDIR/terraform"
export KEST_TERRAFORM_COMMAND="$STUBDIR/terraform"
export KEST_TERRAFORM_VERSION_MANAGER=off

# ── tiny assertion framework ────────────────────────────────────────────────

pass=0
fail=0
fail_names=()
ok() {
  printf "  ok   %s\n" "$1"
  pass=$((pass + 1))
}
fail() {
  printf "  FAIL %s\n        want: %s\n        got:  %s\n" "$1" "$2" "$3"
  fail=$((fail + 1))
  fail_names+=("$1")
}
assert_contains() { if [[ $3 == *"$2"* ]]; then ok "$1"; else fail "$1" "*$2*" "$3"; fi; }
assert_not_contains() { if [[ $3 != *"$2"* ]]; then ok "$1"; else fail "$1" "NOT *$2*" "$3"; fi; }

# ── fixtures ────────────────────────────────────────────────────────────────
# Roots k8s/apps and k8s/platform sit under a `k8s` binding, with a longer `k8s/platform` key overriding it; network is unbound.
# The global config maps cluster my-cluster to a longer context name and the dev account to a profile, so both lookups are visible.

HOME="$(mktemp -d)"
export HOME
export XDG_CONFIG_HOME="$HOME/.config"
unset KUBECONFIG KUBE_CTX KUBE_CONFIG_PATH KUBE_CONFIG_PATHS AWS_PROFILE

mkdir -p "$XDG_CONFIG_HOME/kest"
cat >"$XDG_CONFIG_HOME/kest/config.yaml" <<'EOF'
kubernetes:
  contexts:
    my-cluster: admin@my-cluster
aws:
  accounts:
    "111122223333":
      aws_profile: dev-admin
    "444455556666":
      aws_profile: prod-admin
EOF

mkproject() {
  local dir
  dir="$(mktemp -d)"
  for r in k8s/apps k8s/platform network; do
    mkdir -p "$dir/$r/.terraform"
    printf 'terraform {\n  backend "local" {}\n}\n' >"$dir/$r/main.tf"
  done
  cat >"$dir/.kestconfig" <<'EOF'
targets:
  dev:
    cluster: my-cluster
    aws_account: "111122223333"
    kubeconfig: iac-live/cluster/kubeconfig
  platform:
    cluster: eks-dev
    aws_account: "444455556666"
  prod:
    cluster: eks-prod
    aws_account: "444455556666"
roots:
  k8s:
    target: dev
  k8s/platform/:
    target: platform
EOF
  printf "%s" "$dir"
}

# run <cmd...>: runs in $proj with a fresh stub log; prints kest's output then the stub log.
run() {
  : >"$TF_LOG_FILE"
  (cd "$proj" && "$@" 2>&1) || true
  echo "--- tf log"
  cat "$TF_LOG_FILE"
}

proj=$(mkproject)

echo
echo "▶ kest swoop: bound roots"

out=$(run "$KEST" swoop plan k8s/apps)
assert_contains "bound root gets the mapped context" "KUBE_CTX=admin@my-cluster " "$out"
assert_contains "bound root gets the target's kubeconfig, project-relative" "KUBE_CONFIG_PATH=$proj/iac-live/cluster/kubeconfig " "$out"
assert_contains "explicit kubeconfig leaves KUBE_CONFIG_PATHS unset" "KUBE_CONFIG_PATHS=<unset>" "$out"
assert_contains "bound root's KUBECONFIG is the target's kubeconfig" "KUBECONFIG=$proj/iac-live/cluster/kubeconfig" "$out"
assert_contains "bound target's account sets AWS_PROFILE" "AWS_PROFILE=dev-admin" "$out"
assert_contains "context block shows the kube context and target" "kube:    admin@my-cluster (target dev)" "$out"

out=$(run "$KEST" -e prod swoop plan k8s/apps)
assert_contains "binding beats -e for kube" "KUBE_CTX=admin@my-cluster " "$out"
assert_contains "binding beats -e for AWS" "AWS_PROFILE=dev-admin" "$out"

out=$(run "$KEST" swoop plan k8s/platform)
assert_contains "longest roots key wins; unmapped cluster is the context" "KUBE_CTX=eks-dev " "$out"
assert_contains "no target kubeconfig falls back to ~/.kube/config" "KUBE_CONFIG_PATH=$HOME/.kube/config " "$out"
assert_contains "unmapped cluster still resolves the target's AWS account" "AWS_PROFILE=prod-admin" "$out"

out=$(KUBECONFIG=/k/a run "$KEST" swoop plan k8s/platform)
assert_contains "single-file KUBECONFIG goes to KUBE_CONFIG_PATH" "KUBE_CONFIG_PATH=/k/a " "$out"
out=$(KUBECONFIG=/k/a:/k/b run "$KEST" swoop plan k8s/platform)
assert_contains "multi-file KUBECONFIG goes to KUBE_CONFIG_PATHS" "KUBE_CONFIG_PATH=<unset> KUBE_CONFIG_PATHS=/k/a:/k/b " "$out"
assert_contains "multi-file KUBECONFIG is passed on" "KUBECONFIG=/k/a:/k/b" "$out"
out=$(KUBECONFIG=kubeconfig run "$KEST" swoop plan k8s/platform)
assert_contains "relative KUBECONFIG is resolved from where kest runs" "KUBE_CONFIG_PATH=$proj/kubeconfig " "$out"
assert_contains "relative KUBECONFIG is made absolute for terraform" "KUBECONFIG=$proj/kubeconfig" "$out"
out=$(KUBE_CONFIG_PATH=/mine run "$KEST" swoop plan k8s/platform)
assert_contains "caller's KUBE_CONFIG_PATH is kept without a target kubeconfig" "KUBE_CONFIG_PATH=/mine " "$out"

echo
echo "▶ kest swoop: unbound roots"

out=$(run "$KEST" -e prod swoop plan network)
assert_contains "-e never sets a kube context" "KUBE_CTX=<unset> KUBE_CONFIG_PATH=<unset> KUBE_CONFIG_PATHS=<unset>" "$out"
assert_contains "-e never sets KUBECONFIG" "KUBECONFIG=<unset>" "$out"
assert_contains "unbound root uses -e for AWS, though its cluster is unmapped" "AWS_PROFILE=prod-admin" "$out"
assert_not_contains "no kube line in the context block" "kube:" "$out"
out=$(KUBE_CTX=eks-prod run "$KEST" swoop plan network)
assert_contains "caller's KUBE_CTX passes through on an unbound root" "KUBE_CTX=eks-prod " "$out"

echo
echo "▶ kest swoop: conflicts with the caller's env"

out=$(KUBE_CTX=eks-prod run "$KEST" swoop plan k8s/apps)
assert_contains "differing KUBE_CTX is refused" 'KUBE_CTX=eks-prod is set, but this root is bound to target "dev"' "$out"
assert_not_contains "terraform doesn't run on a conflict" "TF " "$out"
out=$(KUBE_CTX=admin@my-cluster run "$KEST" swoop plan k8s/apps)
assert_contains "matching KUBE_CTX is accepted" "TF plan" "$out"
out=$(KUBE_CONFIG_PATH=/other run "$KEST" swoop plan k8s/apps)
assert_contains "differing KUBE_CONFIG_PATH is refused" "KUBE_CONFIG_PATH=/other is set" "$out"
out=$(KUBE_CONFIG_PATHS=/other run "$KEST" swoop plan k8s/apps)
assert_contains "KUBE_CONFIG_PATHS beside a target kubeconfig is refused" "KUBE_CONFIG_PATHS=/other is set" "$out"
out=$(KUBECONFIG=/other run "$KEST" swoop plan k8s/apps)
assert_contains "differing KUBECONFIG is refused" "KUBECONFIG=/other is set" "$out"
out=$(KUBECONFIG="$proj/iac-live/cluster/kubeconfig" run "$KEST" swoop plan k8s/apps)
assert_contains "matching KUBECONFIG is accepted" "TF plan" "$out"

out=$(run "$KEST" swoop plan 'k8s/*')
assert_contains "batch: each root gets its own context (apps)" "KUBE_CTX=admin@my-cluster " "$out"
assert_contains "batch: each root gets its own context (platform)" "KUBE_CTX=eks-dev " "$out"

echo
echo "▶ saved plans record the kube context"

(cd "$proj" && "$KEST" swoop plan k8s/apps --out >/dev/null 2>&1)
assert_contains "plan metadata records the context" '"KUBE_CTX": "admin@my-cluster"' "$(cat "$proj/k8s/apps/.terraform/kest.tfplan.json")"
out=$(run "$KEST" swoop apply k8s/apps --plan --force)
assert_contains "unchanged context applies the saved plan" "TF apply" "$out"

(cd "$proj" && "$KEST" swoop plan k8s/apps --out >/dev/null 2>&1)
sed -i 's/admin@my-cluster/other@my-cluster/' "$XDG_CONFIG_HOME/kest/config.yaml"
out=$(run "$KEST" swoop apply k8s/apps --plan --force)
assert_contains "changed context makes the plan stale" 'planned with KUBE_CTX="admin@my-cluster", now "other@my-cluster"' "$out"
assert_not_contains "stale plan isn't applied" "TF apply" "$out"
sed -i 's/other@my-cluster/admin@my-cluster/' "$XDG_CONFIG_HOME/kest/config.yaml"

(cd "$proj" && KUBECONFIG=/k/a "$KEST" swoop plan k8s/platform --out >/dev/null 2>&1)
out=$(KUBECONFIG=/k/b run "$KEST" swoop apply k8s/platform --plan --force)
assert_contains "changed ambient kubeconfig makes the plan stale" 'planned with KUBE_CONFIG_PATH="/k/a", now "/k/b"' "$out"

(cd "$proj" && KUBE_CTX=eks-prod "$KEST" swoop plan network --out >/dev/null 2>&1)
out=$(KUBE_CTX=eks-dev run "$KEST" swoop apply network --plan --force)
assert_contains "unbound root: changed caller KUBE_CTX makes the plan stale" 'planned with KUBE_CTX="eks-prod", now "eks-dev"' "$out"

(cd "$proj" && KUBECONFIG=/k/a "$KEST" swoop plan network --out >/dev/null 2>&1)
out=$(KUBECONFIG=/k/b run "$KEST" swoop apply network --plan --force)
assert_contains "changed caller KUBECONFIG makes the plan stale" 'planned with KUBECONFIG="/k/a", now "/k/b"' "$out"

echo
echo "▶ kest drift"

out=$(run "$KEST" drift)
assert_contains "drift plans read-only, to a planfile outside the root" "TF plan -detailed-exitcode -lock=false -input=false -no-color -out=${TMPDIR:-/tmp}/kest-drift-" "$out"
assert_contains "drift plans the bound root with its context" "plan.tfplan | KUBE_CTX=admin@my-cluster " "$out"
assert_contains "drift sets the bound root's KUBECONFIG" "KUBECONFIG=$proj/iac-live/cluster/kubeconfig" "$out"
assert_contains "drift plans the unbound root without one" "| KUBE_CTX=<unset> KUBE_CONFIG_PATH=<unset>" "$out"

out=$(run "$KEST" drift 'k8s/*')
assert_contains "drift glob plans the roots it matches" "plan.tfplan | KUBE_CTX=admin@my-cluster " "$out"
assert_not_contains "drift glob leaves the other roots out" "| KUBE_CTX=<unset> KUBE_CONFIG_PATH=<unset>" "$out"

out=$(run "$KEST" drift --target nowhere)
assert_contains "drift --target typo is an error" '--target "nowhere" matched no' "$out"
out=$(run "$KEST" drift 'nope/*')
assert_contains "drift name typo is an error" '"nope/*" matched no' "$out"

if command -v git >/dev/null; then
  gproj=$(mkproject)
  export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
  (cd "$gproj" && git init -q -b main && git add . && git commit -q -m init)
  : >"$TF_LOG_FILE"
  out=$(cd "$gproj" && "$KEST" drift --changed=HEAD 2>&1 && echo "exit=0" || echo "exit=$?")
  assert_contains "drift --changed with nothing changed says so" "nothing changed; nothing to check" "$out"
  assert_contains "drift --changed with nothing changed exits 0" "exit=0" "$out"
  assert_not_contains "drift --changed with nothing changed plans nothing" "TF plan" "$(cat "$TF_LOG_FILE")"

  echo '# edit' >>"$gproj/network/main.tf"
  out=$(proj=$gproj run "$KEST" drift --changed=HEAD)
  assert_contains "drift --changed plans the changed root" "| KUBE_CTX=<unset> KUBE_CONFIG_PATH=<unset>" "$out"
  assert_not_contains "drift --changed leaves unchanged roots out" "KUBE_CTX=admin@my-cluster" "$out"
fi

echo
echo "▶ config validation"

bad=$(mkproject)
sed -i 's/target: platform/target: missing/' "$bad/.kestconfig"
out=$(cd "$bad" && "$KEST" swoop list 2>&1 || true)
assert_contains "a binding to an undefined target fails at load" 'roots.k8s/platform/: target "missing" is not defined under targets' "$out"

dup=$(mkproject)
printf '  k8s/:\n    target: prod\n' >>"$dup/.kestconfig"
out=$(cd "$dup" && "$KEST" swoop list 2>&1 || true)
assert_contains "two keys naming the same path fail at load" '"k8s" and "k8s/" name the same path' "$out"

if [[ -n $KESTCI && -x $KESTCI ]]; then
  echo
  echo "▶ kestci"

  # No global config, as on a CI runner: the cluster name is the context.
  mv "$XDG_CONFIG_HOME/kest/config.yaml" "$XDG_CONFIG_HOME/kest/config.yaml.off"
  out=$(CI=true run "$KESTCI" plan k8s/apps)
  assert_contains "kestci sets the context from the bare cluster name" "KUBE_CTX=my-cluster " "$out"
  assert_contains "kestci sets the target's kubeconfig" "KUBE_CONFIG_PATH=$proj/iac-live/cluster/kubeconfig " "$out"
  assert_contains "kestci sets KUBECONFIG" "KUBECONFIG=$proj/iac-live/cluster/kubeconfig" "$out"
  assert_contains "kestci leaves AWS_PROFILE ambient" "AWS_PROFILE=<unset>" "$out"
  out=$(CI=true KUBE_CTX=eks-prod run "$KESTCI" plan k8s/apps)
  assert_contains "kestci refuses a differing KUBE_CTX" "KUBE_CTX=eks-prod is set" "$out"
  mv "$XDG_CONFIG_HOME/kest/config.yaml.off" "$XDG_CONFIG_HOME/kest/config.yaml"
fi

# ── summary ─────────────────────────────────────────────────────────────────

echo
printf "%d passed, %d failed\n" "$pass" "$fail"
if ((fail > 0)); then
  printf "failed: %s\n" "${fail_names[*]}"
  exit 1
fi
