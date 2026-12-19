#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Job-started hook of the bench runner (ACTIONS_RUNNER_HOOK_JOB_STARTED, set by
# runner-start.sh). The runs-on expression in the workflow only routes jobs: a
# pull request runs the workflow file of its own merge commit, so a fork can
# ask for the bench labels. This hook is the check the VM enforces. A non-zero
# exit fails the job at "Set up job", before any step of it runs.
#
# Accepted: repository BENCH_REPO, workflow file e2e-docker.yml, events push,
# schedule, workflow_dispatch, and pull_request from a branch of BENCH_REPO;
# never for dependabot[bot].
#
# BENCH_REPO is read from the root-owned /etc/bench/hook.env (written by
# cloud-init), never from the job environment. $1 overrides that path for
# tests; the runner calls the hook without arguments.
set -euo pipefail

hook_env="${1:-/etc/bench/hook.env}"

refuse() {
  echo "bench: refused: $*" >&2
  exit 1
}

repo=""
if [ -r "$hook_env" ]; then
  repo="$(sed -n 's/^BENCH_REPO=//p' "$hook_env" | tail -n 1)"
fi
printf '%s' "$repo" | grep -Eq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$' ||
  refuse "no valid BENCH_REPO in $hook_env"

[ "${GITHUB_REPOSITORY:-}" = "$repo" ] ||
  refuse "repository ${GITHUB_REPOSITORY:-<unset>} is not $repo"

case "${GITHUB_WORKFLOW_REF:-}" in
  "$repo/.github/workflows/e2e-docker.yml@"*) ;;
  *) refuse "workflow ${GITHUB_WORKFLOW_REF:-<unset>} is not $repo/.github/workflows/e2e-docker.yml" ;;
esac

event="${GITHUB_EVENT_NAME:-}"
case "$event" in
  push | schedule | workflow_dispatch) ;;
  pull_request)
    if [ -z "${GITHUB_EVENT_PATH:-}" ] || [ ! -r "$GITHUB_EVENT_PATH" ]; then
      refuse "pull_request without a readable event file"
    fi
    head="$(jq -r '.pull_request.head.repo.full_name // ""' "$GITHUB_EVENT_PATH" 2>/dev/null)" ||
      refuse "pull_request event file is not valid JSON"
    [ "$head" = "$repo" ] || refuse "pull_request head ${head:-<none>} is not $repo"
    ;;
  *) refuse "event ${event:-<unset>} is not allowed" ;;
esac

for actor in "${GITHUB_ACTOR:-}" "${GITHUB_TRIGGERING_ACTOR:-}"; do
  [ "$actor" != "dependabot[bot]" ] || refuse "actor dependabot[bot] is not allowed"
done

echo "bench: accepted $event on $repo"
