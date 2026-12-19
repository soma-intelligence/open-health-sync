#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs as root (ExecStartPre=+) before the JIT config is minted. Removes what
# the previous job left behind: its compose projects (with volumes) and the
# runner work directory. Projects that are not ours are left alone.
set -euo pipefail

work="${BENCH_WORK:-/data/runner/work}"

# Captured first so a dead docker daemon fails the script before anything is wiped.
projects="$(docker compose ls -a -q)"

while IFS= read -r project; do
  case "$project" in
    ohs-e2e* | bench-*)
      docker compose -p "$project" down -v || echo "runner-clean: could not bring down $project" >&2
      ;;
  esac
done <<<"$projects"

if [ -d "$work" ]; then
  find "$work" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
fi
