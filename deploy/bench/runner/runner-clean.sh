#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs as root (ExecStartPre=+) before the JIT config is minted. Removes what
# the previous job left behind: its compose projects (with volumes), volumes of
# those projects that outlived their containers, buildx builder containers, and
# the runner work directory. Projects that are not ours are left alone.
#
# The work directory is BENCH_RUNNER_WORK from $BENCH_ETC/runner.env (default
# /data/runner/work), the same value bench-jitconfig gives the runner.
set -euo pipefail

etc="${BENCH_ETC:-/etc/bench}"
env_file="$etc/runner.env"

work="/data/runner/work"
if [ -f "$env_file" ] && grep -q '^BENCH_RUNNER_WORK=' "$env_file"; then
  work="$(sed -n 's/^BENCH_RUNNER_WORK=//p' "$env_file" | tail -n 1)"
  work="${work%\"}"
  work="${work#\"}"
fi
case "$work" in
  /?*) ;;
  *)
    echo "runner-clean: BENCH_RUNNER_WORK '$work' must be an absolute path below /" >&2
    exit 1
    ;;
esac

ours() {
  case "$1" in
    ohs-e2e* | bench-*) return 0 ;;
    *) return 1 ;;
  esac
}

# Captured first so a dead docker daemon fails the script before anything is wiped.
projects="$(docker compose ls -a -q)"
volumes="$(docker volume ls --filter label=com.docker.compose.project --format '{{.Name}} {{.Label "com.docker.compose.project"}}')"
containers="$(docker ps -a --format '{{.Names}}')"

while IFS= read -r project; do
  if ours "$project"; then
    docker compose -p "$project" down -v || echo "runner-clean: could not bring down $project" >&2
  fi
done <<<"$projects"

# Volumes of projects with no container left: compose ls no longer lists them,
# so the loop above did not reach them.
while read -r volume project; do
  if [ -n "$volume" ] && ours "${project:-}" && ! grep -qxF -- "$project" <<<"$projects"; then
    docker volume rm "$volume" >/dev/null || echo "runner-clean: could not remove volume $volume" >&2
  fi
done <<<"$volumes"

while IFS= read -r name; do
  case "$name" in
    buildx_buildkit_*)
      docker rm -f "$name" >/dev/null || echo "runner-clean: could not remove container $name" >&2
      ;;
  esac
done <<<"$containers"

if [ -d "$work" ]; then
  find "$work" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
fi
