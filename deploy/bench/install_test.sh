#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

export BENCH_TEST=1 BENCH_PREFIX="$tmp/root"
mode() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }

run() { bash "$here/install.sh" >/dev/null; }
run
run || fail "second run failed"

for s in runner-clean.sh runner-mint.sh runner-start.sh job-started.sh; do
  f="$tmp/root/usr/local/lib/bench/$s"
  [ -f "$f" ] || fail "$s not installed"
  [ "$(mode "$f")" = 755 ] || fail "$s mode $(mode "$f")"
done
[ -f "$tmp/root/etc/systemd/system/bench-runner.service" ] || fail "unit not installed"
[ -f "$tmp/root/usr/local/bin/bench-jitconfig" ] || fail "bench-jitconfig stub missing"
echo "ok install"
