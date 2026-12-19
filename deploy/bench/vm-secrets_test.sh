#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# shellcheck disable=SC2016 # the remote script's $0 is matched literally
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-secrets-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$tmp/bin"
printf -- '-----BEGIN TEST KEY-----\nfake-key-material-1234\n-----END TEST KEY-----\n' >"$tmp/app.pem"

# Fake az: logs the arguments, keeps the --scripts @file content in AZ_SCRIPT
# and the path of that file in AZ_SCRIPT.path.
cat >"$tmp/bin/az" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$AZ_RAW"
prev=""
for a in "$@"; do
  if [ "$prev" = --scripts ]; then
    case "$a" in
      @*) cp "${a#@}" "$AZ_SCRIPT"; echo "${a#@}" >"$AZ_SCRIPT.path"; stat -c '%a' "${a#@}" >"$AZ_SCRIPT.mode" 2>/dev/null || stat -f '%Lp' "${a#@}" >"$AZ_SCRIPT.mode" ;;
    esac
  fi
  prev="$a"
done
# What the remote script printed (value[0].message), or a failure.
echo "${FAKE_MSG-vm-secrets-ok}"
exit "${FAKE_RC:-0}"
FAKE
chmod 755 "$tmp/bin/az"

export AZ="$tmp/bin/az" AZ_RAW="$tmp/raw" AZ_SCRIPT="$tmp/script" TMPDIR="$tmp"
export APP_KEY_FILE="$tmp/app.pem" BENCH_GH_APP_ID=123456 BENCH_GH_ORG=example-org
unset BENCH_RUNNER_GROUP_ID BENCH_RUNNER_LABELS BENCH_RUNNER_NAME_PREFIX BENCH_RUNNER_WORK

run() {
  : >"$AZ_RAW"
  rm -f "$AZ_SCRIPT" "$AZ_SCRIPT.path" "$AZ_SCRIPT.mode"
  rc=0
  out="$(bash "$here/vm-secrets.sh" "$@" 2>&1)" || rc=$?
}

# missing required env: exit 2, names the variable, no az call
for v in APP_KEY_FILE BENCH_GH_APP_ID BENCH_GH_ORG; do
  : >"$AZ_RAW"
  rc=0
  out="$(env -u "$v" bash "$here/vm-secrets.sh" 2>&1)" || rc=$?
  [ "$rc" = 2 ] || fail "missing $v: exit $rc, want 2"
  case "$out" in *"$v"*) ;; *) fail "missing $v: message does not name it: $out" ;; esac
  [ ! -s "$AZ_RAW" ] || fail "missing $v: az was called"
done

# unreadable key file: exit 2, no call
: >"$AZ_RAW"
rc=0
out="$(APP_KEY_FILE="$tmp/nope.pem" bash "$here/vm-secrets.sh" 2>&1)" || rc=$?
[ "$rc" = 2 ] || fail "missing key file: exit $rc, want 2"
[ ! -s "$AZ_RAW" ] || fail "missing key file: az was called"

# unknown option
run --bogus
[ "$rc" = 2 ] || fail "bad option: exit $rc, want 2"

# default run
run
[ "$rc" = 0 ] || fail "default: exit $rc: $out"
grep -q 'vm run-command invoke' "$AZ_RAW" || fail "no run-command invoke: $(cat "$AZ_RAW")"
for want in '-g rg-build-07' '-n vm-wus-07' '--command-id RunShellScript' '--scripts @'; do
  grep -q -- "$want" "$AZ_RAW" || fail "az call lacks '$want': $(cat "$AZ_RAW")"
done
[ -f "$AZ_SCRIPT" ] || fail "no script captured"
[ "$(cat "$AZ_SCRIPT.mode")" = 600 ] || fail "script file mode $(cat "$AZ_SCRIPT.mode"), want 600"
s="$AZ_SCRIPT"
grep -qx 'set -eu' "$s" || fail "script lacks set -eu"
grep -qx 'umask 077' "$s" || fail "script lacks umask 077"
grep -qx 'install -d -m 711 -o root -g root /etc/bench' "$s" || fail "script lacks the /etc/bench install"
grep -q 'chown root:root /etc/bench/runner.env /etc/bench/app.pem' "$s" || fail "script lacks chown"
grep -q 'chmod 600 /etc/bench/runner.env /etc/bench/app.pem' "$s" || fail "script lacks chmod 600"
! grep -q 'systemctl' "$s" || fail "restart without --start"
grep -qx "trap 'rm -f -- \"\$0\"' EXIT" "$s" || fail "script lacks the EXIT trap that removes itself"
[ "$(sed -n 2p "$s")" = "trap 'rm -f -- \"\$0\"' EXIT" ] || fail "trap is not the second line"
[ "$(tail -n 1 "$s")" = 'echo vm-secrets-ok' ] || fail "last line is not the success marker: $(tail -n 1 "$s")"
grep -qx 'rm -f /etc/bench/runner.env /etc/bench/app.pem' "$s" || fail "old files are not removed before writing"
grep -q -- "--query value\\[0\\].message -o tsv" "$AZ_RAW" || fail "az call lacks --query/-o tsv: $(cat "$AZ_RAW")"
case "$out" in *vm-secrets-ok*|*placed*) ;; *) fail "no success line: $out" ;; esac

payload() {
  sed -n "s#^printf '%s' '\\([^']*\\)' | base64 -d >$1\$#\\1#p" "$s"
}
payload /etc/bench/app.pem | base64 -d >"$tmp/key.out"
cmp "$tmp/key.out" "$tmp/app.pem" || fail "key payload does not decode to the key"
payload /etc/bench/runner.env | base64 -d >"$tmp/env.out"
want="$(printf '%s\n' \
  'BENCH_GH_APP_KEY=/etc/bench/app.pem' \
  'BENCH_GH_APP_ID=123456' \
  'BENCH_GH_ORG=example-org' \
  'BENCH_RUNNER_GROUP_ID=1' \
  'BENCH_RUNNER_LABELS=self-hosted,linux,x64,bench' \
  'BENCH_RUNNER_NAME_PREFIX=linux-x64-07' \
  'BENCH_RUNNER_WORK=/data/runner/work')"
[ "$(cat "$tmp/env.out")" = "$want" ] || fail "runner.env is: $(cat "$tmp/env.out")"

# nothing secret on stdout or stderr, nor in the az arguments
case "$out" in *fake-key-material*) fail "key in output" ;; esac
case "$out" in *"$(payload /etc/bench/app.pem)"*) fail "payload in output" ;; esac
! grep -q 'fake-key-material' "$AZ_RAW" || fail "key in az arguments"
! grep -q "$(payload /etc/bench/app.pem)" "$AZ_RAW" || fail "payload in az arguments"

# temp file removed
path="$(cat "$AZ_SCRIPT.path")"
[ ! -e "$path" ] || fail "script temp file left behind: $path"

# overrides
BENCH_RUNNER_GROUP_ID=7 BENCH_RUNNER_LABELS=self-hosted,x64 BENCH_RUNNER_NAME_PREFIX=pfx BENCH_RUNNER_WORK=/w run
payload /etc/bench/runner.env | base64 -d >"$tmp/env.out"
for l in BENCH_RUNNER_GROUP_ID=7 BENCH_RUNNER_LABELS=self-hosted,x64 BENCH_RUNNER_NAME_PREFIX=pfx BENCH_RUNNER_WORK=/w; do
  grep -qx -- "$l" "$tmp/env.out" || fail "override $l missing"
done

# --start restarts the service before the self-delete
run --start
[ "$rc" = 0 ] || fail "--start: exit $rc: $out"
grep -qx 'systemctl restart bench-runner' "$AZ_SCRIPT" || fail "--start: no restart"
[ "$(tail -n 1 "$AZ_SCRIPT")" = 'echo vm-secrets-ok' ] || fail "--start: last line is not the success marker"
a="$(grep -n 'systemctl restart' "$AZ_SCRIPT" | cut -d: -f1)"
b="$(grep -n 'base64 -d >/etc/bench/app.pem' "$AZ_SCRIPT" | cut -d: -f1)"
[ "$a" -gt "$b" ] || fail "--start: restart before the key is placed"

# remote failure: non-zero exit, the remote message shown, no payload
FAKE_MSG="install: cannot create directory: boom" run
[ "$rc" != 0 ] || fail "remote failure: exit 0: $out"
case "$out" in *"cannot create directory: boom"*) ;; *) fail "remote failure: message not shown: $out" ;; esac
case "$out" in *vm-secrets-ok*) fail "remote failure: reported success" ;; esac
case "$out" in *"$(payload /etc/bench/app.pem)"*) fail "remote failure: payload in output" ;; esac
FAKE_MSG="" run
[ "$rc" != 0 ] || fail "empty remote message: exit 0"
FAKE_RC=1 FAKE_MSG="" run
[ "$rc" != 0 ] || fail "az failure: exit 0"

# dry run: no call, redacted
run --dry-run --start
[ "$rc" = 0 ] || fail "dry run: exit $rc: $out"
[ ! -s "$AZ_RAW" ] || fail "dry run called az"
case "$out" in *"would run: az vm run-command invoke"*"--scripts <redacted>"*) ;; *) fail "dry run output: $out" ;; esac
case "$out" in *fake-key-material*) fail "key in dry-run output" ;; esac
for f in "$tmp"/bench-secrets-*; do
  [ ! -e "$f" ] || fail "dry run left a temp file: $f"
done

echo "ok vm-secrets"
