#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$tmp/etc" "$tmp/run" "$tmp/bin"
cat >"$tmp/bin/bench-jitconfig" <<'FAKE'
#!/usr/bin/env bash
echo "ENCODED-JIT-CONFIG"
FAKE
chmod 755 "$tmp/bin/bench-jitconfig"

printf 'BENCH_GH_APP_KEY=%s\n' "$tmp/etc/app.pem" >"$tmp/etc/runner.env"
echo "fake pem" >"$tmp/etc/app.pem"
chmod 600 "$tmp/etc/runner.env" "$tmp/etc/app.pem"

export PATH="$tmp/bin:$PATH" BENCH_ETC="$tmp/etc" BENCH_RUN="$tmp/run" BENCH_TEST=1
BENCH_OWNER_UID="$(id -u)"
owner_mode() { stat -c '%u %a' "$1" 2>/dev/null || stat -f '%u %Lp' "$1"; }
export BENCH_OWNER_UID

# refuses an env file readable by others
chmod 644 "$tmp/etc/runner.env"
rc=0
out="$(bash "$here/runner-mint.sh" 2>&1)" || rc=$?
[ "$rc" = 1 ] || fail "env 644: exit $rc, want 1"
case "$out" in *runner.env*) ;; *) fail "message does not name runner.env: $out" ;; esac
[ ! -e "$tmp/run/handoff/jit" ] || fail "env 644: jit written"
chmod 600 "$tmp/etc/runner.env"

# refuses a key readable by others
chmod 644 "$tmp/etc/app.pem"
rc=0
out="$(bash "$here/runner-mint.sh" 2>&1)" || rc=$?
[ "$rc" = 1 ] || fail "key 644: exit $rc, want 1"
case "$out" in *app.pem*) ;; *) fail "message does not name the key: $out" ;; esac
[ ! -e "$tmp/run/handoff/jit" ] || fail "key 644: jit written"
chmod 600 "$tmp/etc/app.pem"

# refuses a foreign owner
rc=0
BENCH_OWNER_UID=$(($(id -u) + 1)) bash "$here/runner-mint.sh" >/dev/null 2>&1 || rc=$?
[ "$rc" = 1 ] || fail "foreign owner: exit $rc, want 1"

# does not follow a planted symlink
echo "decoy" >"$tmp/decoy"
chmod 640 "$tmp/decoy"
before="$(cat "$tmp/decoy"; owner_mode "$tmp/decoy")"
ln -s "$tmp/decoy" "$tmp/run/jit.tmp"
ln -s "$tmp/decoy" "$tmp/run/jit"
bash "$here/runner-mint.sh" >/dev/null
after="$(cat "$tmp/decoy"; owner_mode "$tmp/decoy")"
[ "$before" = "$after" ] || fail "decoy changed: $before -> $after"
[ ! -L "$tmp/run/handoff/jit" ] || fail "handoff/jit is a symlink"

# writes the jit file 0600 in a fresh handoff dir
mkdir -p "$tmp/run/handoff"
echo stale >"$tmp/run/handoff/stale"
bash "$here/runner-mint.sh" >/dev/null
[ ! -e "$tmp/run/handoff/stale" ] || fail "handoff dir not recreated"
[ "$(cat "$tmp/run/handoff/jit")" = "ENCODED-JIT-CONFIG" ] || fail "jit content: $(cat "$tmp/run/handoff/jit")"
[ "$(owner_mode "$tmp/run/handoff/jit" | cut -d' ' -f2)" = 600 ] || fail "jit mode"
[ "$(owner_mode "$tmp/run/handoff" | cut -d' ' -f2)" = 700 ] || fail "handoff mode"
echo "ok mint"
