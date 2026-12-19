#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

repo="example-org/example-repo"
printf 'BENCH_REPO=%s\n' "$repo" >"$tmp/hook.env"
printf '{"pull_request":{"head":{"repo":{"full_name":"%s"}}}}\n' "$repo" >"$tmp/same.json"
printf '{"pull_request":{"head":{"repo":{"full_name":"%s"}}}}\n' "someone/example-repo" >"$tmp/fork.json"

# hook runs job-started.sh with a trusted push context, overridden by the
# NAME=value arguments; $rc holds the exit code and $out stderr.
hook() {
  rc=0
  out="$(env -i PATH="$PATH" \
    GITHUB_REPOSITORY="$repo" \
    GITHUB_WORKFLOW_REF="$repo/.github/workflows/e2e-docker.yml@refs/heads/main" \
    GITHUB_EVENT_NAME=push \
    GITHUB_EVENT_PATH="$tmp/same.json" \
    GITHUB_ACTOR=maintainer \
    GITHUB_TRIGGERING_ACTOR=maintainer \
    "$@" bash "$here/job-started.sh" "$tmp/hook.env" 2>&1 >/dev/null)" || rc=$?
}
accepts() {
  local what="$1"
  shift
  hook "$@"
  [ "$rc" = 0 ] || fail "$what: refused (exit $rc): $out"
}
refuses() {
  local what="$1"
  shift
  hook "$@"
  [ "$rc" != 0 ] || fail "$what: accepted"
  case "$out" in "bench: refused: "*) ;; *) fail "$what: stderr is not 'bench: refused: ...': $out" ;; esac
  [ "$(printf '%s\n' "$out" | wc -l | tr -d ' ')" = 1 ] || fail "$what: want one line on stderr: $out"
}

accepts "push"
accepts "schedule" GITHUB_EVENT_NAME=schedule
accepts "workflow_dispatch" GITHUB_EVENT_NAME=workflow_dispatch
accepts "same-repo pull_request" GITHUB_EVENT_NAME=pull_request \
  GITHUB_WORKFLOW_REF="$repo/.github/workflows/e2e-docker.yml@refs/pull/7/merge"
refuses "fork pull_request" GITHUB_EVENT_NAME=pull_request GITHUB_EVENT_PATH="$tmp/fork.json"
refuses "pull_request_target" GITHUB_EVENT_NAME=pull_request_target
refuses "workflow_run" GITHUB_EVENT_NAME=workflow_run
refuses "another workflow file" GITHUB_WORKFLOW_REF="$repo/.github/workflows/ci.yml@refs/heads/main"
refuses "a workflow file named like e2e-docker" GITHUB_WORKFLOW_REF="$repo/.github/workflows/e2e-docker.yml.evil@refs/heads/main"
refuses "another repository" GITHUB_REPOSITORY=someone/example-repo \
  GITHUB_WORKFLOW_REF="someone/example-repo/.github/workflows/e2e-docker.yml@refs/heads/main"
refuses "dependabot actor" GITHUB_ACTOR='dependabot[bot]'
refuses "dependabot triggering actor" GITHUB_TRIGGERING_ACTOR='dependabot[bot]'
refuses "pull_request without event file" GITHUB_EVENT_NAME=pull_request GITHUB_EVENT_PATH="$tmp/missing.json"
refuses "pull_request with empty event path" GITHUB_EVENT_NAME=pull_request GITHUB_EVENT_PATH=

# BENCH_REPO comes from the root-owned file only, never from the job environment.
: >"$tmp/empty.env"
rc=0
out="$(env -i PATH="$PATH" BENCH_REPO="$repo" GITHUB_REPOSITORY="$repo" \
  GITHUB_WORKFLOW_REF="$repo/.github/workflows/e2e-docker.yml@refs/heads/main" \
  GITHUB_EVENT_NAME=push GITHUB_ACTOR=maintainer GITHUB_TRIGGERING_ACTOR=maintainer \
  bash "$here/job-started.sh" "$tmp/empty.env" 2>&1 >/dev/null)" || rc=$?
[ "$rc" != 0 ] || fail "accepted with BENCH_REPO from the environment only"
case "$out" in "bench: refused: "*) ;; *) fail "no BENCH_REPO: stderr: $out" ;; esac
echo "ok job-started"
