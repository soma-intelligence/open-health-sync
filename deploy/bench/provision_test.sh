#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$tmp/bin"
echo "ssh-ed25519 AAAAfake test" >"$tmp/key.pub"

# Fake az: logs its arguments, answers the read calls from FAKE_GROUP,
# FAKE_VM and FAKE_NSG (yes|no), and keeps a copy of the custom data file.
cat >"$tmp/bin/az" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$AZ_LOG"
case "$1 $2" in
  "group exists")
    if [ "${FAKE_GROUP:-no}" = yes ]; then echo true; else echo false; fi
    ;;
  "vm show") [ "${FAKE_VM:-no}" = yes ] || exit 3 ;;
  "network nsg")
    if [ "$3" = show ]; then [ "${FAKE_NSG:-no}" = yes ] || exit 3; fi
    ;;
  "vm create")
    while [ $# -gt 0 ]; do
      if [ "$1" = --custom-data ]; then cp "$2" "$AZ_CAPTURE"; echo "$2" >"$AZ_CAPTURE.path"; fi
      shift
    done
    ;;
esac
FAKE
chmod 755 "$tmp/bin/az"

export AZ="$tmp/bin/az" AZ_LOG="$tmp/log" AZ_CAPTURE="$tmp/captured"
export SSH_PUBKEY="$tmp/key.pub" TMPDIR="$tmp"
export TS_AUTHKEY=tskey-test-secret BUDGET_EMAIL=ops@example.invalid

# prov runs provision.sh, capturing stdout+stderr in $out and the exit code in $rc.
prov() {
  : >"$AZ_LOG"
  rc=0
  out="$(bash "$here/provision.sh" "$@" 2>&1)" || rc=$?
}
logged() { grep -q -- "$1" "$AZ_LOG"; }

# missing required env
for v in TS_AUTHKEY BUDGET_EMAIL; do
  rc=0
  out="$(env -u "$v" bash "$here/provision.sh" 2>&1)" || rc=$?
  [ "$rc" = 2 ] || fail "missing $v: exit $rc, want 2"
  case "$out" in *"$v"*) ;; *) fail "missing $v: message does not name it: $out" ;; esac
  [ ! -s "$AZ_LOG" ] || fail "missing $v: az was called"
done

# missing public key, before any az call
: >"$AZ_LOG"
rc=0
out="$(SSH_PUBKEY="$tmp/nope.pub" bash "$here/provision.sh" 2>&1)" || rc=$?
[ "$rc" = 2 ] || fail "missing pubkey: exit $rc, want 2"
[ ! -s "$AZ_LOG" ] || fail "missing pubkey: az was called"

# dry run creates nothing
FAKE_GROUP=no FAKE_VM=no FAKE_NSG=no prov --dry-run
[ "$rc" = 0 ] || fail "dry run: exit $rc: $out"
! grep -Eq 'group create|nsg create|vm create|rest' "$AZ_LOG" || fail "dry run mutated: $(cat "$AZ_LOG")"
case "$out" in *"would run: az group create"* | *"would run:"*"group create"*) ;; *) fail "dry run: no would-run for group: $out" ;; esac
case "$out" in *"--custom-data <redacted>"*) ;; *) fail "dry run: custom data not redacted: $out" ;; esac

# fresh subscription creates group, nsg, vm, budget
FAKE_GROUP=no FAKE_VM=no FAKE_NSG=no prov
[ "$rc" = 0 ] || fail "fresh: exit $rc: $out"
logged 'group create -n rg-build-07 -l westus' || fail "fresh: no group create"
logged 'network nsg create -g rg-build-07 -n nsg-wus-07' || fail "fresh: no nsg create"
logged 'vm create' || fail "fresh: no vm create"
logged 'rest --method put' || fail "fresh: no budget put"
logged 'Microsoft.Consumption/budgets/budget-07?api-version=2023-05-01' || fail "fresh: wrong budget url"
logged '"amount":300' || fail "fresh: budget amount"
logged '"timeGrain":"Monthly"' || fail "fresh: budget time grain"
logged 'ops@example.invalid' || fail "fresh: budget contact"
[ "$(grep -o '"threshold":100' "$AZ_LOG" | wc -l | tr -d ' ')" = 2 ] || fail "fresh: want two 100 percent notifications"
logged '"thresholdType":"Forecasted"' || fail "fresh: no forecasted notification"
logged '"operator":"GreaterThanOrEqualTo"' || fail "fresh: operator"

# second run only puts the budget
FAKE_GROUP=yes FAKE_VM=yes FAKE_NSG=yes prov
[ "$rc" = 0 ] || fail "second: exit $rc: $out"
! grep -Eq 'group create|nsg create|vm create' "$AZ_LOG" || fail "second run created something: $(cat "$AZ_LOG")"
logged 'rest --method put' || fail "second: no budget put"

# vm create shape
FAKE_GROUP=no FAKE_VM=no FAKE_NSG=no prov
vm="$(grep '^vm create' "$AZ_LOG")"
for want in '--size Standard_D8as_v6' '--image Ubuntu2404' '--admin-username buildadmin' "--ssh-key-values $tmp/key.pub" '--nsg nsg-wus-07' '--data-disk-sizes-gb 256' '--storage-sku Premium_LRS' '-g rg-build-07' '-n vm-wus-07'; do
  case "$vm" in *"$want"*) ;; *) fail "vm create lacks '$want': $vm" ;; esac
done
case "$vm" in *'--public-ip-address ""'* | *'--public-ip-address  '* | *'--public-ip-address'*) ;; *) fail "vm create lacks --public-ip-address" ;; esac
case "$vm" in *'--public-ip-address "'*) fail "public ip arg is a literal quote: $vm" ;; esac
case "$vm" in *--nsg-rule*) fail "vm create has --nsg-rule" ;; esac
! grep -q 'nsg rule' "$AZ_LOG" || fail "nsg rule created"

# never destructive
! grep -Eq 'vm delete|group delete|deallocate|auto-shutdown' "$AZ_LOG" || fail "destructive az call"
! grep -Eq 'vm delete|group delete|deallocate|auto-shutdown' "$here/provision.sh" || fail "provision.sh mentions a destructive call"

# every placeholder replaced
[ -f "$AZ_CAPTURE" ] || fail "no custom data captured"
! grep -q '@@' "$AZ_CAPTURE" || fail "placeholder left: $(grep '@@' "$AZ_CAPTURE")"
grep -q 'tskey-test-secret' "$AZ_CAPTURE" || fail "auth key not in custom data"
grep -q -- '--branch main ' "$AZ_CAPTURE" || fail "REPO_REF default is not main"
rm -f "$AZ_CAPTURE"
REPO_REF=release/1.2 FAKE_GROUP=yes FAKE_VM=no FAKE_NSG=yes prov
grep -q -- '--branch release/1.2 ' "$AZ_CAPTURE" || fail "REPO_REF override ignored"

# pins are 64 hex chars
for v in RUNNER_SHA256 GO_SHA256; do
  val="$(sed -n "s/^$v=\"\${$v:-\([^}]*\)}\"\$/\1/p" "$here/provision.sh")"
  printf '%s' "$val" | grep -Eq '^[0-9a-f]{64}$' || fail "$v pin is not 64 hex chars: '$val'"
done
for v in RUNNER_VERSION GO_VERSION; do
  val="$(sed -n "s/^$v=\"\${$v:-\([^}]*\)}\"\$/\1/p" "$here/provision.sh")"
  printf '%s' "$val" | grep -Eq '^[0-9]+(\.[0-9]+)+$' || fail "$v pin is not a version: '$val'"
done

# secret never on stdout or stderr, nor in the az arguments
FAKE_GROUP=no FAKE_VM=no FAKE_NSG=no prov
case "$out" in *tskey-test-secret*) fail "secret in output" ;; esac
! grep -q 'tskey-test-secret' "$AZ_LOG" || fail "secret in az arguments"
FAKE_GROUP=no FAKE_VM=no FAKE_NSG=no prov --dry-run
case "$out" in *tskey-test-secret*) fail "secret in dry-run output" ;; esac

# temp file removed
FAKE_GROUP=no FAKE_VM=no FAKE_NSG=no prov
path="$(cat "$AZ_CAPTURE.path")"
[ ! -e "$path" ] || fail "custom data temp file left behind: $path"
echo "ok provision"
