#!/usr/bin/env bash
# Refuse AI attribution lines in a PR's commits or description.
#
#   check-attribution.sh commits <base> <head>   check each commit in base..head
#   check-attribution.sh body [file]             check a PR description (file, or stdin)
#   check-attribution.sh self-test               run the patterns over sample messages
#
# Matched, case-insensitively, per line:
#   - a Co-Authored-By: trailer naming Claude or Anthropic
#   - a Claude-Session: trailer
#   - "Generated with Claude Code" (also as a markdown link, "Generated with [Claude Code](...)")
#   - a claude.ai/code link (session links)
# Ordinary mentions of Claude are not matched.
#
# Exits 1 when anything matched, naming each commit SHA and line.
# Used by .github/workflows/attribution.yml; copy both files to use it in another repo.

set -euo pipefail

PATTERN='^[[:space:]]*co-authored-by:.*(claude|anthropic)|^[[:space:]]*claude-session:|generated with \[?claude code|claude\.ai/code'

# Prints the matching lines of stdin as "  line N: text"; returns 1 when none match.
matches() {
  grep -inE -- "$PATTERN" | sed -E 's/^([0-9]+):/  line \1: /'
}

fix_commits() {
  cat <<'EOF'

To fix: reword the commits to drop those lines, e.g.
  git rebase -i <base>   # mark each commit "reword" and delete the lines
or, for the newest commit only, git commit --amend. Then
  git push --force-with-lease
EOF
}

fix_body() {
  cat <<'EOF'

To fix: edit the PR description and delete those lines
(gh pr edit <number> --body-file <file>, or on GitHub). The check reruns on edit.
EOF
}

# error <message>: a GitHub annotation in Actions, plain text elsewhere.
error() {
  if [[ -n ${GITHUB_ACTIONS:-} ]]; then
    echo "::error::$1"
  else
    echo "error: $1"
  fi
}

check_commits() {
  local base=$1 head=$2 sha found=0 out
  while read -r sha; do
    if out=$(git log -1 --format=%B "$sha" | matches); then
      error "commit $sha carries attribution lines"
      echo "$out"
      found=1
    fi
  done < <(git rev-list "$base..$head")
  if ((found)); then
    fix_commits
    return 1
  fi
  echo "No attribution lines in the commits of $base..$head."
}

check_body() {
  local out
  if out=$(cat "${1:--}" | matches); then
    error "the PR description carries attribution lines"
    echo "$out"
    fix_body
    return 1
  fi
  echo "No attribution lines in the PR description."
}

self_test() {
  local failures=0 msg
  local -a bad=(
    "Fix thing

Co-Authored-By: Claude Opus 4.5 <noreply@anthropic.com>"
    "Fix thing

co-authored-by: Someone <noreply@anthropic.com>"
    "Fix thing

Claude-Session: https://example.invalid/abc"
    "Summary

🤖 Generated with [Claude Code](https://claude.com/claude-code)"
    "Summary

Generated with Claude Code"
    "Fix thing

https://claude.ai/code/session_01ABCdef"
  )
  local -a good=(
    "Add the claude_code tool for node jobs"
    "docs: Claude Code jobs run on nodes

Co-Authored-By: Alice Example <alice@example.com>"
    "Mention Anthropic's API and claude.ai in the provider docs"
    "Explain how a job is generated with care by Claude"
    ""
  )
  for msg in "${bad[@]}"; do
    if ! matches <<<"$msg" >/dev/null; then
      echo "FAIL: not matched: $msg"
      failures=$((failures + 1))
    fi
  done
  for msg in "${good[@]}"; do
    if matches <<<"$msg" >/dev/null; then
      echo "FAIL: matched: $msg"
      failures=$((failures + 1))
    fi
  done

  # End to end: a throwaway repo with one clean and one attributed commit.
  local dir base clean
  dir=$(mktemp -d)
  trap 'rm -rf "$dir"' RETURN
  git -C "$dir" init -q
  git -C "$dir" -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m base
  base=$(git -C "$dir" rev-parse HEAD)
  git -C "$dir" -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m "Add claude_code docs"
  clean=$(git -C "$dir" rev-parse HEAD)
  git -C "$dir" -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m "${bad[0]}"
  if ! (cd "$dir" && check_commits "$base" "$clean" >/dev/null); then
    echo "FAIL: clean commits refused"
    failures=$((failures + 1))
  fi
  local out
  if out=$(cd "$dir" && check_commits "$base" HEAD); then
    echo "FAIL: attributed commit passed"
    failures=$((failures + 1))
  elif ! grep -q "$(git -C "$dir" rev-parse HEAD)" <<<"$out" || grep -q "$clean" <<<"$out"; then
    echo "FAIL: report does not name just the attributed commit: $out"
    failures=$((failures + 1))
  fi
  if check_body <<<"${bad[3]}" >/dev/null; then
    echo "FAIL: attributed description passed"
    failures=$((failures + 1))
  fi
  if ! check_body <<<"${good[0]}" >/dev/null; then
    echo "FAIL: clean description refused"
    failures=$((failures + 1))
  fi

  if ((failures)); then
    echo "$failures self-test failure(s)"
    return 1
  fi
  echo "Self-test passed."
}

case ${1:-} in
commits)
  [[ $# -eq 3 ]] || {
    echo "usage: $0 commits <base> <head>" >&2
    exit 2
  }
  check_commits "$2" "$3"
  ;;
body) check_body "${2:-}" ;;
self-test) self_test ;;
*)
  sed -n '2,6p' "$0" | sed 's/^# //' >&2
  exit 2
  ;;
esac
