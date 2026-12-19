#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$tmp/bin" "$tmp/etc" "$tmp/work/job1/sub"
touch "$tmp/work/file" "$tmp/work/.hidden" "$tmp/work/job1/sub/x"
printf 'BENCH_GH_ORG=example\nBENCH_RUNNER_WORK=%s\n' "$tmp/work" >"$tmp/etc/runner.env"
cat >"$tmp/bin/docker" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$DOCKER_LOG"
[ -z "${DOCKER_FAIL:-}" ] || exit 1
case "$1 $2" in
  "compose ls") printf 'ohs-e2e-ui\nbench-123\nother\n' ;;
  "volume ls") printf 'ohs-e2e-old_pgdata ohs-e2e-old\nbench-9_data bench-9\nbench-123_data bench-123\nother_data other\n' ;;
  "ps -a") printf 'buildx_buildkit_builder0\nkeepme\nmy_buildx_buildkit_x\n' ;;
esac
FAKE
chmod 755 "$tmp/bin/docker"

export PATH="$tmp/bin:$PATH" DOCKER_LOG="$tmp/log" BENCH_ETC="$tmp/etc"
: >"$DOCKER_LOG"
bash "$here/runner-clean.sh"

grep -qx 'compose -p ohs-e2e-ui down -v' "$DOCKER_LOG" || fail "ohs-e2e-ui not brought down: $(cat "$DOCKER_LOG")"
grep -qx 'compose -p bench-123 down -v' "$DOCKER_LOG" || fail "bench-123 not brought down"
grep -qx 'volume rm ohs-e2e-old_pgdata' "$DOCKER_LOG" || fail "orphan ohs-e2e volume kept: $(cat "$DOCKER_LOG")"
grep -qx 'volume rm bench-9_data' "$DOCKER_LOG" || fail "orphan bench volume kept"
! grep -q 'volume rm bench-123_data' "$DOCKER_LOG" || fail "removed a volume of a project compose down -v already handles"
grep -qx 'rm -f buildx_buildkit_builder0' "$DOCKER_LOG" || fail "buildkit container kept: $(cat "$DOCKER_LOG")"
! grep -q other "$DOCKER_LOG" || fail "touched other"
! grep -q keepme "$DOCKER_LOG" || fail "touched keepme"
! grep -q 'rm -f my_buildx' "$DOCKER_LOG" || fail "removed a container not named buildx_buildkit_*"
[ -z "$(ls -A "$tmp/work")" ] || fail "work dir not empty: $(ls -A "$tmp/work")"
[ -d "$tmp/work" ] || fail "work dir itself removed"

# the work dir comes from BENCH_RUNNER_WORK in runner.env
mkdir -p "$tmp/custom/job" "$tmp/work/untouched"
printf 'BENCH_RUNNER_WORK=%s\n' "$tmp/custom" >"$tmp/etc/runner.env"
bash "$here/runner-clean.sh"
[ -z "$(ls -A "$tmp/custom")" ] || fail "custom work dir not emptied"
[ -e "$tmp/work/untouched" ] || fail "emptied a dir that is not BENCH_RUNNER_WORK"

# refuses a work dir that is not an absolute path below /
for bad in / relative/dir ""; do
  printf 'BENCH_RUNNER_WORK=%s\n' "$bad" >"$tmp/etc/runner.env"
  rc=0
  bash "$here/runner-clean.sh" >/dev/null 2>&1 || rc=$?
  [ "$rc" != 0 ] || fail "accepted BENCH_RUNNER_WORK='$bad'"
done
[ -e "$tmp/work/untouched" ] || fail "a refused value removed something"

# fails loudly when docker fails, and keeps the work dir
printf 'BENCH_RUNNER_WORK=%s\n' "$tmp/work" >"$tmp/etc/runner.env"
touch "$tmp/work/keep"
rc=0
DOCKER_FAIL=1 bash "$here/runner-clean.sh" >/dev/null 2>&1 || rc=$?
[ "$rc" != 0 ] || fail "docker failure did not fail the script"
[ -e "$tmp/work/keep" ] || fail "work dir wiped although docker failed"
echo "ok clean"
