#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs as the runner user. Reads the single-use JIT config, deletes the file so
# nothing else can reuse it, and replaces itself with the runner.
set -euo pipefail

file="${BENCH_JIT_FILE:-/run/bench-runner/handoff/jit}"
jit="$(cat "$file")"
rm -f "$file"
# The VM-side trust check: every job runs this hook first and fails at
# "Set up job" when it refuses (see job-started.sh).
export ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/lib/bench/job-started.sh
# Passed by environment: argv is readable by every user through /proc.
ACTIONS_RUNNER_INPUT_JITCONFIG="$jit" exec /data/runner/run.sh
