#!/usr/bin/env bash
#
# Smoke tests for the `kest deploy` / `kestci deploy` manifest+helm spine.
#
# Exercises the path from a real .kestconfig through `kest deploy` to a real
# (stubbed) kubectl/helm invocation: executor selection (chart vs manifests),
# cluster-agnostic context resolution, explicit kubeconfig, --diff, third-party
# chart flags, --all, and the guard posture.
#
# Unit tests (internal/deploy) cover argument construction in isolation. This
# script covers command wiring + config resolution end-to-end with no cluster:
# `kubectl` and `helm` are replaced by stubs on PATH that echo their argv.
#
# Usage:
#   test/deploy/deploy.sh                 # builds kest + kestci via `go build`
#   test/deploy/deploy.sh /path/to/kest   # uses an existing kest binary
#   KEST=./result/bin/kest test/deploy/deploy.sh
#
# Requires only a Go toolchain (or prebuilt binaries) + bash. No cluster.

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

# ── stub kubectl + helm on PATH ─────────────────────────────────────────────
# Each stub echoes a tagged line with its full argv so assertions can match.
# `kubectl diff` exits 1 (diff present) to prove kest treats that as success.
#
# The shebang uses the resolved bash path (not /usr/bin/env) so the stubs are
# exec'able inside the Nix build sandbox, which has no /usr/bin/env.

STUBDIR="$(mktemp -d)"
BASH_BIN="$(command -v bash)"

printf '#!%s\n' "$BASH_BIN" >"$STUBDIR/kubectl"
# With `-o json`, argv goes to stderr and stdout carries JSON: an empty cluster for get, one created object for apply.
cat >>"$STUBDIR/kubectl" <<'EOF'
if [[ " $* " == *" -o json "* ]]; then
  echo "KUBECTL $*" >&2
  case ${1:-} in
  get) echo '{"kind":"List","items":[]}' ;;
  apply) echo '{"kind":"List","items":[{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"gitea","resourceVersion":"7"}}]}' ;;
  esac
  exit 0
fi
echo "KUBECTL $*"
if [[ ${1:-} == diff ]]; then exit 1; fi
exit 0
EOF

printf '#!%s\n' "$BASH_BIN" >"$STUBDIR/helm"
cat >>"$STUBDIR/helm" <<'EOF'
echo "HELM $*"
exit 0
EOF

chmod +x "$STUBDIR/kubectl" "$STUBDIR/helm"
export PATH="$STUBDIR:$PATH"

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

# ── project fixture ─────────────────────────────────────────────────────────
# A .kestconfig with one manifest deploy, two helm deploys (local + 3rd-party),
# and a target whose cluster is a bare named context with no
# kubernetes.contexts entry — so resolution must fall back to the literal name.

mkproject() {
  local dir
  dir="$(mktemp -d)"
  mkdir -p "$dir/k8s-manifests/gitea" "$dir/charts/app" "$dir/deploys"
  echo "{}" >"$dir/k8s-manifests/gitea/00-ns.yaml"
  echo "{}" >"$dir/deploys/homepage.yaml"
  echo "{}" >"$dir/deploys/authentik.yaml"
  cat >"$dir/.kestconfig" <<'EOF'
deploys:
  gitea:
    manifests: k8s-manifests/gitea
    target: homelab
  homepage:
    chart: charts/app
    values: [deploys/homepage.yaml]
    namespace: homepage
    target: homelab
  authentik:
    chart: authentik/authentik
    repo: https://charts.goauthentik.io
    version: "2024.10.1"
    values: [deploys/authentik.yaml]
    target: homelab
targets:
  homelab:
    cluster: my-cluster
EOF
  printf "%s" "$dir"
}

# Isolate global config under a throwaway HOME.
HOME="$(mktemp -d)"
export HOME

echo
echo "▶ manifest deploy → kubectl apply"
proj=$(mkproject)
out=$(cd "$proj" && "$KEST" deploy gitea --force 2>&1 || true)
assert_contains "manifest uses kubectl apply -f" "KUBECTL apply -f k8s-manifests/gitea" "$out"
assert_contains "manifest resolves bare context literally" "--context my-cluster" "$out"
assert_not_contains "manifest does not shell out to helm" "HELM " "$out"

echo
echo "▶ manifest deploy --diff → kubectl diff (exit 1 = diff, not failure)"
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_contains "diff uses kubectl diff" "KUBECTL diff -f k8s-manifests/gitea" "$out"

echo
echo "▶ helm deploy (local chart) → helm upgrade --install"
out=$(cd "$proj" && "$KEST" deploy homepage --force 2>&1 || true)
assert_contains "helm upgrade --install with release+chart" "HELM upgrade --install homepage charts/app" "$out"
assert_contains "helm namespace + create-namespace" "--namespace homepage --create-namespace" "$out"
assert_contains "helm kube-context resolved" "--kube-context my-cluster" "$out"
assert_contains "helm values file layered" "--values deploys/homepage.yaml" "$out"
assert_contains "helm apply gets --atomic" "--atomic" "$out"

echo
echo "▶ helm deploy (third-party repo chart) → --repo / --version"
out=$(cd "$proj" && "$KEST" deploy authentik --force 2>&1 || true)
assert_contains "third-party --repo" "--repo https://charts.goauthentik.io" "$out"
assert_contains "third-party --version" "--version 2024.10.1" "$out"

echo
echo "▶ helm deploy --diff → helm --dry-run, no --atomic"
out=$(cd "$proj" && "$KEST" deploy homepage --diff 2>&1 || true)
assert_contains "helm diff is --dry-run" "--dry-run" "$out"
assert_not_contains "helm diff drops --atomic" "--atomic" "$out"

echo
echo "▶ deploy --all → every app"
out=$(cd "$proj" && "$KEST" deploy --all --force 2>&1 || true)
assert_contains "all: manifest app ran" "KUBECTL apply -f k8s-manifests/gitea" "$out"
assert_contains "all: local chart ran" "HELM upgrade --install homepage" "$out"
assert_contains "all: third-party chart ran" "HELM upgrade --install authentik" "$out"

echo
echo "▶ extra args passthrough (after --)"
out=$(cd "$proj" && "$KEST" deploy gitea --force -- --validate=strict 2>&1 || true)
assert_contains "kubectl passthrough" "--validate=strict" "$out"

echo
echo "▶ manifest deploys apply server-side as field manager kest by default"
out=$(cd "$proj" && "$KEST" deploy gitea --force 2>&1 || true)
assert_contains "server-side apply flags" "apply -f k8s-manifests/gitea --context my-cluster --server-side --field-manager=kest -o json" "$out"
assert_contains "pre-apply snapshot" "KUBECTL get -f k8s-manifests/gitea" "$out"
assert_contains "per-object change line" "namespace/gitea created" "$out"
assert_contains "change totals" "1 created, 0 changed, 0 unchanged" "$out"
assert_not_contains "no --force-conflicts by default" "--force-conflicts" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --force --force-conflicts 2>&1 || true)
assert_contains "--force-conflicts passed through" "--field-manager=kest --force-conflicts" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_contains "server-side diff" "KUBECTL diff -f k8s-manifests/gitea --context my-cluster --server-side --field-manager=kest" "$out"
out=$(cd "$proj" && "$KEST" deploy homepage --force 2>&1 || true)
assert_not_contains "helm deploys ignore --server-side" "--server-side" "$out"

echo
echo "▶ server_side: false → client-side apply"
sed -i 's|    manifests: k8s-manifests/gitea|&\n    server_side: false|' "$proj/.kestconfig"
out=$(cd "$proj" && "$KEST" deploy gitea --force 2>&1 || true)
assert_contains "client-side apply" "KUBECTL apply -f k8s-manifests/gitea --context my-cluster" "$out"
assert_not_contains "no --server-side when opted out" "--server-side" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_not_contains "client-side diff when opted out" "--server-side" "$out"
sed -i '/server_side: false/d' "$proj/.kestconfig"

echo
echo "▶ --wait is on by default for manifest applies"
out=$(cd "$proj" && "$KEST" deploy gitea --force 2>&1 || true)
assert_contains "looks for workloads to wait on" "no Deployments/StatefulSets/DaemonSets to wait on" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --force --wait=false 2>&1 || true)
assert_not_contains "--wait=false skips the wait" "to wait on" "$out"
sed -i 's|    manifests: k8s-manifests/gitea|&\n    server_side: false|' "$proj/.kestconfig"
out=$(cd "$proj" && "$KEST" deploy gitea --force --wait-all 2>&1 || true)
assert_contains "client-side applies snapshot first for the wait" "KUBECTL get -f k8s-manifests/gitea -o json --context my-cluster --ignore-not-found" "$out"
sed -i '/server_side: false/d' "$proj/.kestconfig"

echo
echo "▶ --confirm without a terminal refuses before diffing"
out=$(cd "$proj" && "$KEST" deploy gitea --force --confirm </dev/null 2>&1 || true)
assert_contains "--confirm needs a terminal" "--confirm needs a terminal" "$out"
assert_not_contains "--confirm did not diff or apply" "KUBECTL" "$out"

echo
echo "▶ deploy --only narrows a manifest deploy to the named files"
echo "{}" >"$proj/k8s-manifests/gitea/10-app.yaml"
out=$(cd "$proj" && "$KEST" deploy gitea --force --only 10-app 2>&1 || true)
assert_contains "--only applies the named file" "KUBECTL apply -f k8s-manifests/gitea/10-app.yaml --context my-cluster" "$out"
assert_contains "--only narrows the pre-apply snapshot" "KUBECTL get -f k8s-manifests/gitea/10-app.yaml" "$out"
assert_not_contains "--only leaves the other files out" "00-ns.yaml" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --force --only 00-ns.yaml --only 10-app 2>&1 || true)
assert_contains "--only takes several files" "KUBECTL apply -f k8s-manifests/gitea/00-ns.yaml,k8s-manifests/gitea/10-app.yaml" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --diff --only 10-app 2>&1 || true)
assert_contains "--only narrows --diff" "KUBECTL diff -f k8s-manifests/gitea/10-app.yaml" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --force --only nope 2>&1 || true)
assert_contains "--only with an unknown file fails" "--only nope: no such manifest in k8s-manifests/gitea" "$out"
assert_not_contains "--only with an unknown file runs nothing" "KUBECTL" "$out"
out=$(cd "$proj" && "$KEST" deploy homepage --force --only app 2>&1 || true)
assert_contains "--only refuses a helm deploy" "homepage: --only does not apply to a helm deploy" "$out"
assert_not_contains "--only on helm runs nothing" "HELM" "$out"
out=$(cd "$proj" && "$KEST" deploy --all --force --only 10-app 2>&1 || true)
assert_contains "--only refuses --all" "name the app instead" "$out"
# Refused before selection runs: the fixture is not a git repo, so a --changed selection would fail first.
out=$(cd "$proj" && "$KEST" deploy --changed=no-such-ref --diff --only 10-app 2>&1 || true)
assert_contains "--only refuses --changed before selecting" "name the app instead" "$out"
out=$(cd "$proj" && "$KEST" deploy "*" --force --only 10-app 2>&1 || true)
assert_contains "--only refuses a glob over several deploys" "name the app instead" "$out"
assert_not_contains "--only on a glob over several runs nothing" "KUBECTL" "$out"
out=$(cd "$proj" && "$KEST" deploy "git*" --diff --only 10-app 2>&1 || true)
assert_contains "a glob matching one deploy takes --only" "KUBECTL diff -f k8s-manifests/gitea/10-app.yaml" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --force --only "" 2>&1 || true)
assert_contains "an empty --only is refused" "--only needs a manifest name" "$out"
assert_not_contains "an empty --only applies nothing" "KUBECTL" "$out"
# A prune deploy's diff previews what it would prune; a narrowed one prunes nothing, so it doesn't.
sed -i 's|    manifests: k8s-manifests/gitea|&\n    prune: true\n    record_namespace: gitea|' "$proj/.kestconfig"
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_contains "whole prune deploy diff plans pruning" "working out what would be pruned" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --diff --only 10-app 2>&1 || true)
assert_not_contains "--only diff plans no pruning" "what would be pruned" "$out"
sed -i '/prune: true/d; /record_namespace: gitea/d' "$proj/.kestconfig"

echo
echo "▶ guard posture: local apply without --force is refused outside CI"
out=$(cd "$proj" && "$KEST" deploy gitea 2>&1 || true)
assert_contains "apply blocked without CI/--force" "not in CI" "$out"
assert_not_contains "blocked apply did not invoke kubectl" "KUBECTL apply" "$out"

# --diff must NOT be gated by the guard (read-only).
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_contains "diff is allowed without --force" "KUBECTL diff" "$out"

echo
echo "▶ explicit kubeconfig path on target (CI) → --kubeconfig"
proj2=$(mktemp -d)
mkdir -p "$proj2/k8s-manifests/app" "$proj2/iac-live/cluster/"
echo "{}" >"$proj2/k8s-manifests/app/00-ns.yaml"
echo "fake-kubeconfig" >"$proj2/iac-live/cluster/kubeconfig"
cat >"$proj2/.kestconfig" <<'EOF'
deploys:
  app:
    manifests: k8s-manifests/app
    target: homelab
targets:
  homelab:
    cluster: my-cluster
    kubeconfig: iac-live/cluster/kubeconfig
EOF
out=$(cd "$proj2" && "$KEST" deploy app --force 2>&1 || true)
assert_contains "explicit kubeconfig passed to kubectl" "--kubeconfig $proj2/iac-live/cluster/kubeconfig" "$out"

# ── kestci surface (optional — only if a kestci binary is available) ─────────
if [[ -n $KESTCI && -x $KESTCI ]]; then
  echo
  echo "▶ kestci deploy (ambient policy, CI guard)"
  # Outside CI it must refuse.
  out=$(cd "$proj" && "$KESTCI" deploy gitea 2>&1 || true)
  assert_contains "kestci refuses outside CI" "designed for CI" "$out"
  # With CI=true + a clean-ish check: the fixture is not a git repo, so the
  # clean-worktree guard errors. Use --diff to exercise resolution past guards.
  out=$(cd "$proj" && CI=true "$KESTCI" deploy gitea --diff 2>&1 || true)
  assert_contains "kestci diff resolves + runs kubectl diff" "KUBECTL diff -f k8s-manifests/gitea" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy gitea --diff --only 10-app 2>&1 || true)
  assert_contains "kestci --only narrows the diff" "KUBECTL diff -f k8s-manifests/gitea/10-app.yaml" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy homepage --diff --only app 2>&1 || true)
  assert_contains "kestci --only refuses a helm deploy" "homepage: --only does not apply to a helm deploy" "$out"
  assert_not_contains "kestci --only on helm runs nothing" "HELM" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy "*" --diff --only 10-app 2>&1 || true)
  assert_contains "kestci --only refuses a glob over several deploys" "name the app instead" "$out"
  assert_not_contains "kestci --only on a glob over several runs nothing" "KUBECTL" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy --all --diff --only 10-app 2>&1 || true)
  assert_contains "kestci --only refuses --all" "name the app instead" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy --changed=no-such-ref --diff --only 10-app 2>&1 || true)
  assert_contains "kestci --only refuses --changed before selecting" "name the app instead" "$out"
fi

echo
echo "▶ deploy scripts run around the apply, from the project root, with the target's context"
proj=$(mkproject)
mkdir -p "$proj/scripts" "$proj/sub"
for phase in pre post; do
  # shellcheck disable=SC2016 # expanded when the script runs, not here
  printf 'echo "SCRIPT %s $KEST_SCRIPT_PHASE $KEST_DEPLOY ctx=$KUBE_CTX pwd=$PWD"\n' "$phase" >"$proj/scripts/$phase.sh"
done
cat >>"$proj/.kestconfig" <<'EOF'
helm:
  deploy_scripts: [scripts/pre.sh]
EOF
sed -i 's|^    manifests: k8s-manifests/gitea$|&\n    post_deploy_scripts: [scripts/post.sh]|' "$proj/.kestconfig"
out=$(cd "$proj/sub" && "$KEST" deploy gitea --force 2>&1 || true)
assert_contains "pre-deploy script runs with the target context" "SCRIPT pre pre gitea ctx=my-cluster pwd=$proj" "$out"
assert_contains "post-deploy script runs with the target context" "SCRIPT post post gitea ctx=my-cluster pwd=$proj" "$out"
order=$(grep -o -E 'SCRIPT pre|KUBECTL apply -f k8s-manifests/gitea|SCRIPT post' <<<"$out" | head -3 | tr '\n' ',')
assert_contains "pre, apply, post in order" "SCRIPT pre,KUBECTL apply -f k8s-manifests/gitea,SCRIPT post," "$order"
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_not_contains "--diff runs no scripts" "SCRIPT" "$out"
echo 'exit 4' >"$proj/scripts/post.sh"
out=$(cd "$proj" && "$KEST" deploy gitea --force 2>&1) && rc=0 || rc=$?
assert_contains "a failed post-deploy script fails the deploy" "gitea deployed, but post-deploy script scripts/post.sh failed" "$out"
assert_contains "and exits non-zero" "rc=1" "rc=$rc"

echo
echo "▶ flags and keys a deploy kind would ignore are refused"
proj=$(mkproject)
for flag in --wait-timeout=10m --wait-all --force-conflicts; do
  out=$(cd "$proj" && "$KEST" deploy homepage --force "$flag" 2>&1 || true)
  assert_contains "$flag refuses a helm deploy" "homepage: ${flag%%=*} does not apply to a helm deploy" "$out"
  assert_not_contains "$flag on helm runs nothing" "HELM" "$out"
done
out=$(cd "$proj" && "$KEST" deploy "*" --diff --wait-all 2>&1 || true)
assert_contains "a mixed batch notes the helm deploys that ignore --wait-all" "note: --wait-all ignored by authentik (helm), homepage (helm)" "$out"
assert_contains "and still diffs the manifest deploy" "KUBECTL diff -f k8s-manifests/gitea" "$out"
sed -i 's|^    manifests: k8s-manifests/gitea$|&\n    release_name: gitea|' "$proj/.kestconfig"
out=$(cd "$proj" && "$KEST" deploy gitea --diff 2>&1 || true)
assert_contains "a helm key on a manifest deploy is refused" 'deploy "gitea": release_name does not apply to a manifest deploy' "$out"
assert_not_contains "and nothing runs" "KUBECTL" "$out"

echo
echo "▶ a nixos deploy on a host target: listed, deployed over SSH, and never sent to kubectl"
proj=$(mkproject)
cat >>"$proj/.kestconfig" <<'EOF'
  app-vm:
    host: myapp-vm
EOF
sed -i 's|^deploys:$|&\n  myapp:\n    nixos: nixos#myapp-vm\n    target: app-vm|' "$proj/.kestconfig"
out=$(cd "$proj" && "$KEST" list 2>&1 || true)
assert_contains "list shows KIND nixos, the host target and the flake ref" "myapp" "$(grep -E 'myapp +nixos +app-vm +- +nixos#myapp-vm' <<<"$out")"
out=$(cd "$proj" && "$KEST" deploy myapp --force 2>&1) && rc=0 || rc=$?
# No ssh in the sandbox, so a deploy stops at its first step, the activator probe, before any record is marked.
assert_contains "deploy probes the host first" "host app-vm: ssh could not reach the host" "$out"
assert_contains "and exits non-zero" "rc=1" "rc=$rc"
out=$(cd "$proj" && "$KEST" deploy myapp --confirm --force </dev/null 2>&1 || true)
assert_contains "--confirm asks, so it needs a terminal" "--confirm needs a terminal to ask" "$out"
out=$(cd "$proj" && "$KEST" deploy myapp --force --take-over 2>&1 || true)
assert_contains "--take-over is a nixos deploy's" "host app-vm: ssh could not reach the host" "$out"
out=$(cd "$proj" && "$KEST" deploy --all --force --take-over 2>&1 || true)
assert_contains "--take-over needs one named deploy" "--take-over needs one named deploy" "$out"
out=$(cd "$proj" && "$KEST" deploy gitea --force --take-over 2>&1 || true)
assert_contains "--take-over refuses a manifest deploy" "gitea: --take-over does not apply to a manifest deploy" "$out"
# No ssh in the sandbox, so the diff stops at its first step, the activator probe.
out=$(cd "$proj" && "$KEST" diff --all --target app-vm 2>&1) && rc=0 || rc=$?
assert_contains "--target selects the host's nixos deploy, and diff probes the host" "error: myapp: host app-vm: ssh could not reach the host" "$out"
assert_contains "and the batch fails" "rc=1" "rc=$rc"
assert_not_contains "nothing reaches kubectl" "KUBECTL" "$out"
out=$(cd "$proj" && "$KEST" deploy myapp --wait-timeout=5m 2>&1 || true)
assert_contains "a tuning flag the kind refuses names it" "myapp: --wait-timeout does not apply to a nixos deploy" "$out"
out=$(cd "$proj" && "$KEST" deploy '*' --diff --wait-timeout=5m 2>&1 || true)
assert_contains "a batch applies a tuning flag where it can and names the deploys that ignore it" "note: --wait-timeout ignored by authentik (helm), homepage (helm), myapp (nixos)" "$out"
out=$(cd "$proj" && "$KEST" snapshot myapp 2>&1 || true)
assert_contains "snapshot refuses a nixos deploy" "kest snapshot does not apply to a nixos deploy" "$out"
out=$(cd "$proj" && "$KEST" snapshot --all --target app-vm 2>&1) && rc=0 || rc=$?
assert_contains "a snapshot batch skips a nixos deploy" "skipped   myapp: kest snapshot does not apply to a nixos deploy" "$out"
assert_contains "and exits 0" "rc=0" "rc=$rc"
out=$(cd "$proj" && "$KEST" deploy --all --force 2>&1) && rc=0 || rc=$?
assert_contains "a deploy batch takes the nixos deploy" "error: myapp: host app-vm: ssh could not reach the host" "$out"
assert_contains "and deploys the rest" "summary: 3 succeeded, 1 failed, 0 skipped" "$out"
assert_contains "and exits non-zero" "rc=1" "rc=$rc"
if [[ -n $KESTCI && -x $KESTCI ]]; then
  out=$(cd "$proj" && CI=true "$KESTCI" deploy myapp 2>&1 || true)
  # The fixture is not a git repo, so the clean-worktree guard CI always runs stops it.
  assert_contains "kestci deploys a nixos deploy under its guards" "checking git status" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy myapp --diff 2>&1 || true)
  assert_contains "kestci diffs a nixos deploy" "host app-vm: ssh could not reach the host" "$out"
  out=$(cd "$proj" && CI=true "$KESTCI" deploy --all --diff 2>&1) && rc=0 || rc=$?
  assert_contains "a kestci diff batch takes the nixos deploy" "error: myapp: host app-vm: ssh could not reach the host" "$out"
  assert_contains "and diffs the rest" "summary: 3 succeeded, 1 failed, 0 skipped" "$out"
fi
out=$(cd "$proj" && "$KEST" profile set app-vm 2>&1 || true)
assert_contains "a cluster command refuses a host target by name" "target app-vm is a host: target, and this needs a cluster" "$out"
assert_contains "profile warns it is deprecated" 'Command "set" is deprecated' "$out"
err=$(cd "$proj" && "$KEST" -e app-vm exec -- true 2>&1 >/dev/null) && rc=0 || rc=$?
assert_contains "exec prints the host-target refusal on stderr" "target app-vm is a host: target, and this needs a cluster" "$err"
assert_contains "exec warns it is deprecated" 'Command "exec" is deprecated' "$err"
assert_contains "and exits non-zero" "rc=1" "rc=$rc"
sed -i 's|^    target: app-vm$|    target: homelab|' "$proj/.kestconfig"
out=$(cd "$proj" && "$KEST" list 2>&1 || true)
assert_contains "a nixos deploy on a cluster target is refused at load" 'deploy "myapp": a nixos deploy needs a host: target, and homelab is a cluster target' "$out"

# ── summary ──────────────────────────────────────────────────────────────────
echo
printf "%d passed, %d failed\n" "$pass" "$fail"
if ((fail > 0)); then
  printf "failed: %s\n" "${fail_names[*]}"
  exit 1
fi
