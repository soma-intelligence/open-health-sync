#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$tmp/bin" "$tmp/work/job1/sub"
touch "$tmp/work/file" "$tmp/work/.hidden" "$tmp/work/job1/sub/x"
cat >"$tmp/bin/docker" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$DOCKER_LOG"
if [ "$1 $2 $3 $4" = "compose ls -a -q" ]; then
  [ -z "${DOCKER_FAIL:-}" ] || exit 1
  printf 'ohs-e2e-ui\nbench-123\nother\n'
fi
FAKE
chmod 755 "$tmp/bin/docker"

export PATH="$tmp/bin:$PATH" DOCKER_LOG="$tmp/log" BENCH_WORK="$tmp/work"
: >"$DOCKER_LOG"
bash "$here/runner-clean.sh"

grep -qx 'compose -p ohs-e2e-ui down -v' "$DOCKER_LOG" || fail "ohs-e2e-ui not brought down: $(cat "$DOCKER_LOG")"
grep -qx 'compose -p bench-123 down -v' "$DOCKER_LOG" || fail "bench-123 not brought down"
! grep -q other "$DOCKER_LOG" || fail "touched other"
[ -z "$(ls -A "$tmp/work")" ] || fail "work dir not empty: $(ls -A "$tmp/work")"
[ -d "$tmp/work" ] || fail "work dir itself removed"

# fails loudly when docker fails, and keeps the work dir
touch "$tmp/work/keep"
rc=0
DOCKER_FAIL=1 bash "$here/runner-clean.sh" >/dev/null 2>&1 || rc=$?
[ "$rc" != 0 ] || fail "docker failure did not fail the script"
[ -e "$tmp/work/keep" ] || fail "work dir wiped although docker failed"
echo "ok clean"
