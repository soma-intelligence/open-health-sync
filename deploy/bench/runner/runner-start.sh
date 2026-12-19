#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs as the runner user. Reads the single-use JIT config, deletes the file so
# nothing else can reuse it, and replaces itself with the runner.
set -euo pipefail

file="${BENCH_JIT_FILE:-/run/bench-runner/handoff/jit}"
jit="$(cat "$file")"
rm -f "$file"
# Passed by environment: argv is readable by every user through /proc.
ACTIONS_RUNNER_INPUT_JITCONFIG="$jit" exec /data/runner/run.sh
