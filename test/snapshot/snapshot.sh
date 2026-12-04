#!/usr/bin/env bash
#
# Smoke tests for `kest snapshot` and `deploy --snapshot` retention.
#
# Exercises the path from a real .kestconfig through to the kubectl calls kest
# makes: which snapshots it deletes and which it leaves, retention config
# precedence, --prune-only, and when a deploy is allowed to prune.
#
# Unit tests (internal/deploy) cover the retention plan in isolation. This
# script covers command wiring + config resolution end-to-end with no cluster:
# `kubectl` is replaced by a stub on PATH that serves a canned cluster from
# JSON files and logs its argv.
#
# Usage:
#   test/snapshot/snapshot.sh                 # builds kest + kestci via `go build`
#   test/snapshot/snapshot.sh /path/to/kest   # uses an existing kest binary
#   KEST=./result/bin/kest test/snapshot/snapshot.sh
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

# ── stub kubectl on PATH ────────────────────────────────────────────────────
# `get <kind>` serves $STUB_STATE/<kind>.json; every call is appended to
# $STUB_LOG. STUB_FAIL_APPLY and STUB_FAIL_CLASSES make those calls fail.
#
# The shebang uses the resolved bash path (not /usr/bin/env) so the stub is
# exec'able inside the Nix build sandbox, which has no /usr/bin/env.

STUBDIR="$(mktemp -d)"
STUB_STATE="$(mktemp -d)"
STUB_LOG="$STUBDIR/calls.log"
export STUB_STATE STUB_LOG
BASH_BIN="$(command -v bash)"

printf '#!%s\n' "$BASH_BIN" >"$STUBDIR/kubectl"
cat >>"$STUBDIR/kubectl" <<'EOF'
echo "KUBECTL $*" >>"$STUB_LOG"
empty='{"kind":"List","items":[]}'
case ${1:-} in
get)
  case ${2:-} in
  pvc | storageclass | volumesnapshot)
    while IFS= read -r line; do echo "$line"; done <"$STUB_STATE/$2.json"
    ;;
  volumesnapshotclass)
    if [[ -n ${STUB_FAIL_CLASSES:-} ]]; then
      echo "Error: volumesnapshotclasses is forbidden" >&2
      exit 1
    fi
    while IFS= read -r line; do echo "$line"; done <"$STUB_STATE/$2.json"
    ;;
  *) echo "$empty" ;;
  esac
  ;;
apply)
  if [[ -n ${STUB_FAIL_APPLY:-} ]]; then
    echo "Error: apply failed" >&2
    exit 1
  fi
  echo '{"kind":"List","items":[{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"demo","resourceVersion":"7"}}]}'
  ;;
create) while IFS= read -r _; do :; done ;;
esac
exit 0
EOF
chmod +x "$STUBDIR/kubectl"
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

# assert_order NAME FIRST SECOND: the first logged call containing FIRST comes before the first containing SECOND.
assert_order() {
  local a="" b="" n=0 line
  while IFS= read -r line; do
    n=$((n + 1))
    [[ -z $a && $line == *"$2"* ]] && a=$n
    [[ -z $b && $line == *"$3"* ]] && b=$n
  done <"$STUB_LOG"
  if [[ -n $a && -n $b ]] && ((a < b)); then ok "$1"; else fail "$1" "'$2' before '$3'" "$(<"$STUB_LOG")"; fi
}

# run DIR CMD...: runs with a fresh call log; output lands in $out, calls in $calls.
run() {
  local dir=$1
  shift
  : >"$STUB_LOG"
  out=$(cd "$dir" && "$@" 2>&1 || true)
  calls=$(<"$STUB_LOG")
}

# ── canned cluster ──────────────────────────────────────────────────────────
# Namespace demo. PVCs: data, cache (recreated on the 10th). PVC "gone" was deleted.
#
#   data-kest-deleting  1st  ready, already being deleted
#   data-kest-1         2nd  ready
#   data-kest-2         3rd  ready, class csi-retain
#   data-kest-failed    3rd  never ready
#   data-kest-3         4th  ready
#   data-kest-4         5th  ready
#   data-kest-pending   6th  not ready yet
#   cache-kest-old      3rd  ready, taken before cache was recreated
#   cache-kest-1       11th  ready
#   cache-kest-2       12th  ready
#   gone-kest-1, -2          ready, their PVC no longer exists

pvc() {
  printf '{"metadata":{"name":"%s","namespace":"demo","creationTimestamp":"2026-11-%sT00:00:00Z"},"spec":{"storageClassName":"fast"},"status":{"phase":"Bound"}}' "$1" "$2"
}
snap() { # name pvc day-and-time ready class [deleting]
  local del=""
  [[ -n ${6:-} ]] && del=',"deletionTimestamp":"2026-11-20T00:00:00Z"'
  printf '{"metadata":{"name":"%s","namespace":"demo","creationTimestamp":"2026-11-%sZ"%s},"spec":{"volumeSnapshotClassName":"%s","source":{"persistentVolumeClaimName":"%s"}},"status":{"readyToUse":%s}}' "$1" "$3" "$del" "$5" "$2" "$4"
}
list() {
  local IFS=,
  printf '{"kind":"List","items":[%s]}\n' "$*"
}

list "$(pvc data 01)" "$(pvc cache 10)" >"$STUB_STATE/pvc.json"
list '{"metadata":{"name":"fast"},"provisioner":"csi.example.com"}' >"$STUB_STATE/storageclass.json"
list '{"metadata":{"name":"csi-default","annotations":{"snapshot.storage.kubernetes.io/is-default-class":"true"}},"driver":"csi.example.com","deletionPolicy":"Delete"}' \
  '{"metadata":{"name":"csi-retain"},"driver":"csi.example.com","deletionPolicy":"Retain"}' >"$STUB_STATE/volumesnapshotclass.json"
list \
  "$(snap data-kest-deleting data 01T00:00:00 true csi-default deleting)" \
  "$(snap data-kest-1 data 02T00:00:00 true csi-default)" \
  "$(snap data-kest-2 data 03T00:00:00 true csi-retain)" \
  "$(snap data-kest-failed data 03T12:00:00 false csi-default)" \
  "$(snap data-kest-3 data 04T00:00:00 true csi-default)" \
  "$(snap data-kest-4 data 05T00:00:00 true csi-default)" \
  "$(snap data-kest-pending data 06T00:00:00 false csi-default)" \
  "$(snap cache-kest-old cache 03T00:00:00 true csi-default)" \
  "$(snap cache-kest-1 cache 11T00:00:00 true csi-default)" \
  "$(snap cache-kest-2 cache 12T00:00:00 true csi-default)" \
  "$(snap gone-kest-1 gone 02T00:00:00 true csi-default)" \
  "$(snap gone-kest-2 gone 03T00:00:00 true csi-default)" >"$STUB_STATE/volumesnapshot.json"

# ── project fixture ─────────────────────────────────────────────────────────
# mkproject [TOP-LEVEL-YAML] [DEPLOY-YAML] [TARGET-YAML]: extra lines for the top level, the demo deploy, and the dev target.

mkproject() {
  local dir
  dir="$(mktemp -d)"
  mkdir -p "$dir/k8s/demo"
  echo "{}" >"$dir/k8s/demo/00-ns.yaml"
  {
    [[ -n ${1:-} ]] && printf '%s\n' "$1"
    cat <<'EOF'
deploys:
  demo:
    manifests: k8s/demo
    namespace: demo
    target: dev
EOF
    [[ -n ${2:-} ]] && printf '    %s\n' "$2"
    cat <<'EOF'
targets:
  dev:
    cluster: my-cluster
EOF
    [[ -n ${3:-} ]] && printf '    %s\n' "$3"
  } >"$dir/.kestconfig"
  printf "%s" "$dir"
}

# Isolate global config under a throwaway HOME.
HOME="$(mktemp -d)"
export HOME

plain=$(mkproject)
SELECTOR="--selector app.kubernetes.io/managed-by=kest,kest/deploy=demo"

echo
echo "▶ no retention configured → snapshot only, nothing deleted"
run "$plain" "$KEST" snapshot demo
assert_contains "creates snapshots" "KUBECTL create -f -" "$calls"
assert_contains "snapshots every PVC" "snapshot: 2 ready" "$out"
assert_not_contains "doesn't list old snapshots" "get volumesnapshot " "$calls"
assert_not_contains "deletes nothing" "KUBECTL delete" "$calls"

echo
echo "▶ --keep 2 → newest two ready snapshots per PVC survive"
run "$plain" "$KEST" snapshot demo --keep 2
assert_contains "lists only kest's snapshots for this deploy" "get volumesnapshot --namespace demo $SELECTOR" "$calls"
assert_order "prunes after the new snapshots exist" "KUBECTL create" "KUBECTL delete"
assert_contains "deletes without waiting on the backend" "KUBECTL delete --wait=false --namespace demo" "$calls"
assert_contains "third-newest ready is deleted" "snapshot: delete demo/data-kest-2" "$out"
assert_contains "oldest ready is deleted" "snapshot: delete demo/data-kest-1" "$out"
assert_not_contains "newest ready is kept" "delete demo/data-kest-4" "$out"
assert_not_contains "second-newest ready is kept" "delete demo/data-kest-3" "$out"
assert_contains "superseded never-ready snapshot is deleted" "snapshot: delete demo/data-kest-failed (never ready)" "$out"
assert_not_contains "newest not-ready snapshot is left alone" "data-kest-pending" "$out"
assert_not_contains "snapshot already being deleted is ignored" "data-kest-deleting" "$calls"
assert_contains "summary line" "snapshot: keep 2 per volume, 3 deleted" "$out"

echo
echo "▶ volumes that are gone keep every snapshot"
assert_contains "deleted PVC" "snapshot: keeping all 2 of demo/gone (PVC no longer exists)" "$out"
assert_not_contains "deleted PVC's snapshots untouched" "volumesnapshot/gone-kest" "$calls"
assert_contains "recreated PVC" "snapshot: keeping all 1 of demo/cache taken before the PVC was recreated" "$out"
assert_not_contains "pre-recreation snapshot untouched" "cache-kest-old" "$calls"
run "$plain" "$KEST" snapshot demo --keep 1
assert_contains "recreated PVC still rotates its own snapshots" "snapshot: delete demo/cache-kest-1" "$out"
assert_not_contains "pre-recreation snapshot takes no slot" "cache-kest-old" "$calls"

echo
echo "▶ deletionPolicy: Retain"
run "$plain" "$KEST" snapshot demo --keep 2
assert_contains "warns when a deleted snapshot's class retains" "warning: VolumeSnapshotClass csi-retain has deletionPolicy Retain" "$out"
run "$plain" "$KEST" snapshot demo --keep 3
assert_not_contains "no warning when only Delete-class snapshots go" "deletionPolicy Retain" "$out"
STUB_FAIL_CLASSES=1 run "$plain" "$KEST" snapshot demo --prune-only --keep 2
assert_contains "warns when classes can't be listed" "warning: couldn't list VolumeSnapshotClasses" "$out"
assert_contains "still deletes" "KUBECTL delete" "$calls"

echo
echo "▶ --prune-only"
run "$plain" "$KEST" snapshot demo --prune-only --keep 2
assert_not_contains "takes no snapshot" "KUBECTL create" "$calls"
assert_contains "applies retention" "snapshot: keep 2 per volume, 3 deleted" "$out"
run "$plain" "$KEST" snapshot demo --prune-only --keep 9
assert_contains "under the limit, only the never-ready one goes" "snapshot: keep 9 per volume, 1 deleted" "$out"
assert_not_contains "no ready snapshot deleted" "volumesnapshot/data-kest-1" "$calls"
run "$plain" "$KEST" snapshot demo --prune-only
assert_contains "needs a retention count" "--prune-only needs a retention count" "$out"
assert_not_contains "refused before touching the cluster" "KUBECTL" "$calls"

echo
echo "▶ retention config precedence"
proj=$(mkproject $'snapshot:\n  keep: 2')
run "$proj" "$KEST" snapshot demo
assert_contains "top-level snapshot.keep applies" "snapshot: keep 2 per volume, 3 deleted" "$out"
run "$proj" "$KEST" snapshot demo --keep 0
assert_not_contains "--keep 0 turns it off for one run" "KUBECTL delete" "$calls"
run "$proj" "$KEST" snapshot demo --keep 1
assert_contains "--keep overrides config" "snapshot: keep 1 per volume" "$out"
proj=$(mkproject $'snapshot:\n  keep: 2' "snapshot_keep: 0")
run "$proj" "$KEST" snapshot demo
assert_not_contains "deploy snapshot_keep: 0 overrides snapshot.keep" "KUBECTL delete" "$calls"
proj=$(mkproject $'snapshot:\n  keep: 9' "snapshot_keep: 2")
run "$proj" "$KEST" snapshot demo
assert_contains "deploy snapshot_keep overrides snapshot.keep" "snapshot: keep 2 per volume" "$out"

echo
echo "▶ negative counts are rejected"
run "$plain" "$KEST" snapshot demo --keep -1
assert_contains "--keep" "--keep can't be negative" "$out"
run "$(mkproject $'snapshot:\n  keep: -1')" "$KEST" snapshot demo
assert_contains "snapshot.keep" "snapshot.keep can't be negative" "$out"
run "$(mkproject "" "snapshot_keep: -1")" "$KEST" snapshot demo
assert_contains "snapshot_keep" "snapshot_keep can't be negative" "$out"
assert_not_contains "refused before touching the cluster" "KUBECTL" "$calls"

echo
echo "▶ deploy --snapshot prunes only after a successful apply"
proj=$(mkproject "" "snapshot_keep: 2")
run "$proj" "$KEST" deploy demo --force --snapshot
assert_order "snapshot before apply" "KUBECTL create" "KUBECTL apply"
assert_order "prune after apply" "KUBECTL apply" "KUBECTL delete"
assert_contains "applies retention" "snapshot: keep 2 per volume, 3 deleted" "$out"
STUB_FAIL_APPLY=1 run "$proj" "$KEST" deploy demo --force --snapshot
assert_contains "failed deploy still snapshotted first" "KUBECTL create" "$calls"
assert_not_contains "failed deploy prunes nothing" "KUBECTL delete" "$calls"
run "$proj" "$KEST" deploy demo --force --snapshot --wait=false
assert_contains "--wait=false skips retention" "snapshot: retention skipped" "$out"
assert_not_contains "--wait=false prunes nothing" "KUBECTL delete" "$calls"
run "$proj" "$KEST" deploy demo --force --snapshot --wait-timeout=-1s
assert_contains "non-positive --wait-timeout skips retention" "snapshot: retention skipped" "$out"
assert_not_contains "non-positive --wait-timeout prunes nothing" "KUBECTL delete" "$calls"
run "$proj" "$KEST" deploy demo --force --snapshot -- --dry-run=server
assert_contains "dry-run passthrough skips retention" "snapshot: retention skipped, the apply was a dry run" "$out"
assert_not_contains "dry-run passthrough prunes nothing" "KUBECTL delete" "$calls"
run "$proj" "$KEST" deploy demo --force --snapshot --snapshot-keep 1
assert_contains "--snapshot-keep overrides config" "snapshot: keep 1 per volume" "$out"
run "$proj" "$KEST" deploy demo --force
assert_not_contains "no --snapshot, no snapshot" "KUBECTL create" "$calls"
assert_not_contains "no --snapshot, no prune" "KUBECTL delete" "$calls"
run "$proj" "$KEST" deploy demo --diff --snapshot
assert_not_contains "--diff never snapshots" "KUBECTL create" "$calls"
assert_not_contains "--diff never prunes" "KUBECTL delete" "$calls"

echo
echo "▶ snapshot.on_deploy makes --snapshot the default"
sproj=$(mkproject $'snapshot:\n  on_deploy: true')
run "$sproj" "$KEST" deploy demo --force
assert_order "on_deploy: snapshot before apply" "KUBECTL create" "KUBECTL apply"
run "$sproj" "$KEST" deploy demo --force --snapshot=false
assert_not_contains "--snapshot=false overrides on_deploy" "KUBECTL create" "$calls"
assert_contains "--snapshot=false still applies" "KUBECTL apply" "$calls"
run "$sproj" "$KEST" deploy demo --diff
assert_not_contains "on_deploy: --diff never snapshots" "KUBECTL create" "$calls"
run "$(mkproject $'snapshot:\n  on_deploy: true' "snapshot_on_deploy: false")" "$KEST" deploy demo --force
assert_not_contains "deploy snapshot_on_deploy: false opts out" "KUBECTL create" "$calls"
run "$(mkproject "" "snapshot_on_deploy: true")" "$KEST" deploy demo --force
assert_contains "deploy snapshot_on_deploy: true opts in" "KUBECTL create" "$calls"
sproj=$(mkproject $'snapshot:\n  on_deploy: true\n  keep: 2')
run "$sproj" "$KEST" deploy demo --force
assert_order "on_deploy: prune after apply" "KUBECTL apply" "KUBECTL delete"

echo
echo "▶ target skip_storage_classes"
cp "$STUB_STATE/pvc.json" "$STUB_STATE/pvc.json.orig"
pvc_class() { # name class
  printf '{"metadata":{"name":"%s","namespace":"demo","creationTimestamp":"2026-11-01T00:00:00Z"},"spec":{"storageClassName":"%s"},"status":{"phase":"Bound"}}' "$1" "$2"
}
list "$(pvc data 01)" "$(pvc_class share nfs)" "$(pvc_class static "")" >"$STUB_STATE/pvc.json"
list '{"metadata":{"name":"fast"},"provisioner":"csi.example.com"}' '{"metadata":{"name":"nfs"},"provisioner":"nfs.example.com"}' >"$STUB_STATE/storageclass.json"
run "$plain" "$KEST" snapshot demo
assert_contains "static PV problem names it" "demo/static: no storage class" "$out"
assert_contains "unsupported driver still fails" "demo/share: no VolumeSnapshotClass for driver nfs.example.com" "$out"
assert_contains "error points at skip_storage_classes" "targets.dev.snapshot.skip_storage_classes" "$out"
assert_not_contains "nothing created" "KUBECTL create" "$calls"
sproj=$(mkproject "" "" $'snapshot:\n      skip_storage_classes: ["", nfs]')
run "$sproj" "$KEST" snapshot demo
assert_contains "skips the listed class" "snapshot: skip demo/share (storage class nfs, target dev skip_storage_classes)" "$out"
assert_contains "empty class skips PVCs with none" "snapshot: skip demo/static (no storage class, target dev skip_storage_classes)" "$out"
assert_contains "snapshots the rest" "snapshot: 1 ready" "$out"
sproj=$(mkproject "" "" $'snapshot:\n      skip_storage_classes: [nfs]')
run "$sproj" "$KEST" snapshot demo
assert_contains "an unlisted unsnapshottable class still fails" "demo/static: no storage class" "$out"
assert_not_contains "still all or nothing" "KUBECTL create" "$calls"
mv "$STUB_STATE/pvc.json.orig" "$STUB_STATE/pvc.json"
list '{"metadata":{"name":"fast"},"provisioner":"csi.example.com"}' >"$STUB_STATE/storageclass.json"

# ── kestci surface (optional — needs a kestci binary and git for its guards) ─
if [[ -n $KESTCI && -x $KESTCI ]] && command -v git >/dev/null; then
  echo
  echo "▶ kestci deploy --snapshot (unattended retention)"
  (
    cd "$proj"
    git init -q .
    git add -A
    git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false commit -q -m fixture
  )
  CI=true run "$proj" "$KESTCI" deploy demo --snapshot
  assert_order "kestci: snapshot before apply" "KUBECTL create" "KUBECTL apply"
  assert_order "kestci: prune after apply" "KUBECTL apply" "KUBECTL delete"
  assert_contains "kestci: applies retention" "snapshot: keep 2 per volume, 3 deleted" "$out"
  CI=true STUB_FAIL_APPLY=1 run "$proj" "$KESTCI" deploy demo --snapshot
  assert_not_contains "kestci: failed deploy prunes nothing" "KUBECTL delete" "$calls"
  CI=true run "$proj" "$KESTCI" deploy demo --snapshot --wait=false
  assert_contains "kestci: --wait=false skips retention" "snapshot: retention skipped" "$out"

  echo
  echo "▶ kestci deploy with snapshot.on_deploy"
  proj=$(mkproject $'snapshot:\n  on_deploy: true')
  (
    cd "$proj"
    git init -q .
    git add -A
    git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false commit -q -m fixture
  )
  CI=true run "$proj" "$KESTCI" deploy demo
  assert_order "kestci on_deploy: snapshot before apply" "KUBECTL create" "KUBECTL apply"
  CI=true run "$proj" "$KESTCI" deploy demo --snapshot=false
  assert_not_contains "kestci: --snapshot=false overrides on_deploy" "KUBECTL create" "$calls"
fi

# ── summary ──────────────────────────────────────────────────────────────────
echo
printf "%d passed, %d failed\n" "$pass" "$fail"
if ((fail > 0)); then
  printf "failed: %s\n" "${fail_names[*]}"
  exit 1
fi
