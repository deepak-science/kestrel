# Status: every root and deploy in one table

`kest status` (and `kestci status`) prints one row per terraform root and per
deploy: target, uncommitted changes, the last apply, whether the inputs
changed since, and the last drift result. It is a view: it plans nothing,
applies nothing, and exits 0 unless it can't run.

```
KIND    NAME          TARGET  DIRTY  LAST APPLY                         CHANGED      DRIFT
root    live/dev/vpc  -       *      ok 2d ago · local                  yes · local  drift 3h ago (0 to add, 1 to change, 0 to destroy) · sweep
root    live/prd/rds  prod           ?                                  ?            excluded: the CI role can't read prd state
deploy  web           dev            ok 1d ago (9f2c1e0abcde) · record  no · record  clean 3h ago · sweep

? = unknown, never clean.
Roots: LAST APPLY and CHANGED come from applies run from this checkout on this machine (local); CI's applies aren't known here.
DRIFT is from sweep.json, generated 3h ago at commit 9f2c1e0abcde; ? = not in that sweep.
```

## Where each column comes from

Every cell names its source and, where it has one, its age. Anything nothing
can fill is `?`, explained under the table, and never reads as clean.

| Column | Roots | Deploys |
|---|---|---|
| DIRTY | uncommitted changes under the root (git) | uncommitted changes to any input, `?` behind a symlink (git) |
| LAST APPLY | this machine's last apply of this checkout (`local`) | the deploy record on the cluster (`record`), with `--records` |
| CHANGED | config differs from that apply's fingerprint (`local`) | inputs differ from the record (`record`), with `--records` |
| DRIFT | a sweep: `--from <file>` (`sweep`) or `--live` (`live`) | the same |

- **Offline by default.** Without `--records`, `--from` or `--live` nothing
  leaves the machine: no cluster, no AWS login, no plan.
- **Roots have no shared record.** Their last apply is known only from this
  machine's own applies of this checkout. Applies from CI or another
  checkout aren't seen, so on a CI runner the roots' columns are `?`.
- **Deploy records** are described in [records.md](records.md). A deploy with
  no record reads `?` for its last apply and `yes` for changed, as
  `deploy --changed=applied` treats it. `records: false` leaves both `?`.
- **`--from <file>`** reads a `drift --json` document (schema 1), for example
  the artifact of a scheduled CI sweep, and shows its results with the
  document's age and commit. A root or deploy the sweep didn't check reads `?`.
- **`--live`** runs the drift sweep now, read-only, exactly as `drift` would
  (it takes drift's `--init`, `--parallel` and `--exclude-*` flags), and shows
  its results. It still exits 0: `drift` is what fails a pipeline on drift.
- **Exclusions.** A check that `drift.exclude_roots` / `drift.exclude_deploys`
  skip for this binary says so in the DRIFT column, with its reason.

## Selection

`status [name]` takes the [shared selector](ci.md#the-shared-command-line): a
name narrows to the roots or deploys it matches, `--target` to the roots and
deploys on a target, and `--changed[=<ref>]` to those whose inputs changed.
The earlier `--dir` and `--only terraform|deploys` still work, hidden, and print a deprecation warning.

## JSON

`--json` prints a document with `schema`, `generated_at`, `commit`, a `sweep`
object naming where the drift column came from (`source`, `from`,
`generated_at`, `commit`), and `rows`. Each row has `kind`, `name`, `target`
and the cells `dirty`, `last_apply`, `changed` and `drift`, each with a
`value` (`unknown` when nothing filled it), and where known `detail`, `at`
and `source`; `excluded` holds an exclusion's reason. `schema` moves when a
field is renamed, removed or changes meaning.

## In CI

A scheduled `kestci drift --json > sweep.json` kept as an artifact is the
input `status --from` was made for: download it, then `kest status --from
sweep.json` shows CI's last view of drift next to this machine's applies.
kest never fetches the artifact itself; transport is the consumer's.
