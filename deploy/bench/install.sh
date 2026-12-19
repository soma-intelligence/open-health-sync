#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Installs the runner scripts, the bench-jitconfig binary and the systemd unit
# on the benchmark VM. Run as root; safe to rerun to update. It only enables
# the unit: start it once /etc/bench holds the secrets.
#
# BENCH_SRC     repo root (default: derived from this script's path)
# BENCH_PREFIX  prepended to every target path (default empty)
# BENCH_TEST=1  skip go build (writes a stub), chown and systemctl
set -euo pipefail

src="${BENCH_SRC:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
prefix="${BENCH_PREFIX:-}"
test_mode="${BENCH_TEST:-}"

bin_dir="$prefix/usr/local/bin"
lib_dir="$prefix/usr/local/lib/bench"
unit_dir="$prefix/etc/systemd/system"
mkdir -p "$bin_dir" "$lib_dir" "$unit_dir"

if [ "$test_mode" = 1 ]; then
  printf '#!/bin/sh\necho stub\n' >"$bin_dir/bench-jitconfig"
  chmod 755 "$bin_dir/bench-jitconfig"
else
  export HOME="${HOME:-/root}" GOCACHE="${GOCACHE:-/root/.cache/go-build}"
  (cd "$src" && /usr/local/go/bin/go build -o "$bin_dir/bench-jitconfig" ./deploy/bench/jitconfig)
fi

for s in runner-clean.sh runner-mint.sh runner-start.sh job-started.sh; do
  install -m 0755 "$src/deploy/bench/runner/$s" "$lib_dir/$s"
done
install -m 0644 "$src/deploy/bench/runner/bench-runner.service" "$unit_dir/bench-runner.service"

if [ "$test_mode" != 1 ]; then
  chown root:root "$bin_dir/bench-jitconfig" "$lib_dir"/runner-*.sh "$lib_dir/job-started.sh" "$unit_dir/bench-runner.service"
  systemctl daemon-reload
  systemctl enable bench-runner
fi
