#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/bench-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$tmp/bin"
echo "ssh-ed25519 AAAAfake test" >"$tmp/key.pub"

# Fake az. AZ_LOG gets each call's arguments quoted with printf %q, so an empty
# argument shows as ''; AZ_RAW gets them joined with spaces. FAKE_EXISTING
# lists what already exists (group nsg pip nat vnet subnet vm budget); a show
# of anything else fails. FAKE_SUB is the subscription id ("empty" prints
# nothing, "fail" exits non-zero). The custom data file is kept in AZ_CAPTURE.
cat >"$tmp/bin/az" <<'FAKE'
#!/usr/bin/env bash
printf '%q ' "$@" >>"$AZ_LOG"
echo >>"$AZ_LOG"
echo "$*" >>"$AZ_RAW"
has() { case " ${FAKE_EXISTING:-} " in *" $1 "*) return 0 ;; esac; return 1; }
show() { has "$1" || exit 3; }
case "$*" in
  "account show --query id -o tsv")
    case "${FAKE_SUB:-00000000-0000-0000-0000-000000000000}" in
      empty) ;;
      fail) exit 1 ;;
      *) echo "${FAKE_SUB:-00000000-0000-0000-0000-000000000000}" ;;
    esac
    ;;
  "group exists"*) if has group; then echo true; else echo false; fi ;;
  "network nsg show"*) show nsg ;;
  "network public-ip show"*) show pip ;;
  "network nat gateway show"*) show nat ;;
  "network vnet show"*) show vnet ;;
  "network vnet subnet show"*) show subnet ;;
  "vm show"*) show vm ;;
  "rest --method get"*) show budget ;;
  "vm create"*)
    while [ $# -gt 0 ]; do
      if [ "$1" = --custom-data ]; then cp "$2" "$AZ_CAPTURE"; echo "$2" >"$AZ_CAPTURE.path"; fi
      shift
    done
    ;;
esac
FAKE
chmod 755 "$tmp/bin/az"

all="group nsg pip nat vnet subnet vm budget"
export AZ="$tmp/bin/az" AZ_LOG="$tmp/log" AZ_RAW="$tmp/raw" AZ_CAPTURE="$tmp/captured"
export SSH_PUBKEY="$tmp/key.pub" TMPDIR="$tmp"
export TS_AUTHKEY=tskey-test-secret BUDGET_EMAIL=ops@example.invalid
export REPO_URL=https://github.com/example-org/example-repo.git

# prov runs provision.sh, capturing stdout+stderr in $out and the exit code in $rc.
prov() {
  : >"$AZ_LOG"
  : >"$AZ_RAW"
  rc=0
  out="$(bash "$here/provision.sh" "$@" 2>&1)" || rc=$?
}
logged() { grep -qF -- "$1" "$AZ_RAW"; }
mutating='group create|nsg create|public-ip create|nat gateway create|vnet create|subnet create|subnet update|vm create|rest --method put'

# no env is required: neither TS_AUTHKEY nor BUDGET_EMAIL
: >"$AZ_RAW"
rc=0
out="$(env -u TS_AUTHKEY -u BUDGET_EMAIL FAKE_EXISTING="" bash "$here/provision.sh" --dry-run 2>&1)" || rc=$?
[ "$rc" = 0 ] || fail "no optional env: exit $rc: $out"

# missing public key, before any az call
: >"$AZ_RAW"
rc=0
out="$(SSH_PUBKEY="$tmp/nope.pub" bash "$here/provision.sh" 2>&1)" || rc=$?
[ "$rc" = 2 ] || fail "missing pubkey: exit $rc, want 2"
[ ! -s "$AZ_RAW" ] || fail "missing pubkey: az was called"

# no subscription: exit 1 before any mutating call, also in dry run
for sub in empty fail; do
  for mode in "" --dry-run; do
    FAKE_SUB=$sub prov $mode
    [ "$rc" = 1 ] || fail "subscription $sub $mode: exit $rc, want 1: $out"
    ! grep -Eq "$mutating" "$AZ_RAW" || fail "subscription $sub $mode: mutated: $(cat "$AZ_RAW")"
    case "$out" in *"would run"*) fail "subscription $sub $mode: planned changes anyway: $out" ;; esac
    case "$out" in *subscription*) ;; *) fail "subscription $sub $mode: message does not say why: $out" ;; esac
  done
done

# dry run creates nothing
FAKE_EXISTING="" prov --dry-run
[ "$rc" = 0 ] || fail "dry run: exit $rc: $out"
! grep -Eq "$mutating" "$AZ_RAW" || fail "dry run mutated: $(cat "$AZ_RAW")"
case "$out" in *"would run: az group create"*) ;; *) fail "dry run: no would-run for group: $out" ;; esac
case "$out" in *"would run: az network nat gateway create"*) ;; *) fail "dry run: no would-run for nat: $out" ;; esac
case "$out" in *"--custom-data <redacted>"*) ;; *) fail "dry run: custom data not redacted: $out" ;; esac

# fresh subscription creates group, nsg, nat ip, nat gateway, vnet, subnet, vm, budget
FAKE_EXISTING="" prov
[ "$rc" = 0 ] || fail "fresh: exit $rc: $out"
logged 'group create -n rg-build-07 -l westus' || fail "fresh: no group create"
logged 'network nsg create -g rg-build-07 -n nsg-wus-07' || fail "fresh: no nsg create"
logged 'network public-ip create -g rg-build-07 -n pip-nat-07 -l westus --sku Standard --allocation-method Static' ||
  fail "fresh: no standard static nat ip: $(cat "$AZ_RAW")"
logged 'network nat gateway create -g rg-build-07 -n nat-07 -l westus --public-ip-addresses pip-nat-07' ||
  fail "fresh: no nat gateway on pip-nat-07"
logged 'network vnet create -g rg-build-07 -n vnet-07 -l westus --address-prefixes 10.70.0.0/16' || fail "fresh: no vnet"
logged 'network vnet subnet create -g rg-build-07 --vnet-name vnet-07 -n snet-07 --address-prefixes 10.70.1.0/24 --network-security-group nsg-wus-07 --nat-gateway nat-07' ||
  fail "fresh: subnet lacks nsg or nat: $(cat "$AZ_RAW")"
logged 'vm create' || fail "fresh: no vm create"
logged 'rest --method get' || fail "fresh: budget not looked up first"
logged 'rest --method put' || fail "fresh: no budget put"
# order: the network exists before the vm, the nat before the subnet
order() { grep -n -- "$1" "$AZ_RAW" | head -n 1 | cut -d: -f1; }
[ "$(order 'nat gateway create')" -lt "$(order 'subnet create')" ] || fail "fresh: subnet before nat gateway"
[ "$(order 'subnet create')" -lt "$(order 'vm create')" ] || fail "fresh: vm before subnet"
[ "$(order 'account show')" -lt "$(order 'group create')" ] || fail "fresh: subscription checked after a mutation"
logged 'Microsoft.Consumption/budgets/budget-07?api-version=2023-05-01' || fail "fresh: wrong budget url"
logged '/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg-build-07/' || fail "fresh: budget url lacks the subscription"
logged '"amount":300' || fail "fresh: budget amount"
logged '"timeGrain":"Monthly"' || fail "fresh: budget time grain"
logged 'ops@example.invalid' || fail "fresh: budget contact"
[ "$(grep -o '"threshold":100' "$AZ_RAW" | wc -l | tr -d ' ')" = 2 ] || fail "fresh: want two 100 percent notifications"
logged '"thresholdType":"Forecasted"' || fail "fresh: no forecasted notification"
logged '"operator":"GreaterThanOrEqualTo"' || fail "fresh: operator"

# budget with an email: Owner role and the address
logged '"contactRoles":["Owner"]' || fail "budget lacks contactRoles Owner"
logged '"contactEmails":["ops@example.invalid"]' || fail "budget lacks the contact email"

# runs without TS_AUTHKEY: VM created, guard in custom data with an empty value
rm -f "$AZ_CAPTURE"
env -u TS_AUTHKEY FAKE_EXISTING="" bash "$here/provision.sh" >"$tmp/out-nots" 2>&1 || fail "without TS_AUTHKEY: provision failed: $(cat "$tmp/out-nots")"
[ -f "$AZ_CAPTURE" ] || fail "without TS_AUTHKEY: no vm create"
grep -q 'if \[ -n "" \]' "$AZ_CAPTURE" || fail "without TS_AUTHKEY: guard lacks an empty value: $(grep -n tailscale "$AZ_CAPTURE")"
! grep -q '@@' "$AZ_CAPTURE" || fail "without TS_AUTHKEY: placeholder left"
rm -f "$AZ_CAPTURE"
FAKE_EXISTING="" prov
grep -q 'if \[ -n "tskey-test-secret" \]' "$AZ_CAPTURE" || fail "with TS_AUTHKEY: guard lacks the key"

# without BUDGET_EMAIL: Owner role, no email key
: >"$AZ_RAW"
env -u BUDGET_EMAIL FAKE_EXISTING="group nsg pip nat vnet subnet vm" bash "$here/provision.sh" >/dev/null 2>&1 || fail "without BUDGET_EMAIL: provision failed"
logged '"contactRoles":["Owner"]' || fail "no email: budget lacks contactRoles Owner"
! logged 'contactEmails' || fail "no email: budget has contactEmails"

# second run creates nothing and keeps the budget (and its start date)
FAKE_EXISTING="$all" prov
[ "$rc" = 0 ] || fail "second: exit $rc: $out"
! grep -Eq "$mutating" "$AZ_RAW" || fail "second run mutated: $(cat "$AZ_RAW")"
logged 'rest --method get' || fail "second: budget not looked up"

# vm create shape
FAKE_EXISTING="" prov
vm="$(grep '^vm create' "$AZ_LOG")"
for want in '--size Standard_D8as_v6' '--image Ubuntu2404' '--admin-username buildadmin' "--ssh-key-values $tmp/key.pub" \
  '--nsg nsg-wus-07' '--data-disk-sizes-gb 256' '--storage-sku Premium_LRS' '-g rg-build-07' '-n vm-wus-07' \
  '--vnet-name vnet-07' '--subnet snet-07' '--disk-controller-type NVMe'; do
  case "$vm" in *" $want "*) ;; *) fail "vm create lacks '$want': $vm" ;; esac
done
# exactly an empty argument after --public-ip-address: no public IP
case "$vm" in *" --public-ip-address '' "*) ;; *) fail "vm create: --public-ip-address is not followed by an empty argument: $vm" ;; esac
case "$vm" in *--nsg-rule*) fail "vm create has --nsg-rule" ;; esac
! grep -q 'nsg rule' "$AZ_RAW" || fail "nsg rule created"
# the only public IP is the NAT gateway's
[ "$(grep -c 'public-ip create' "$AZ_RAW")" = 1 ] || fail "more than one public ip created"

# never destructive
! grep -Eq 'vm delete|group delete|deallocate|auto-shutdown' "$AZ_RAW" || fail "destructive az call"
! grep -Eq 'vm delete|group delete|deallocate|auto-shutdown' "$here/provision.sh" || fail "provision.sh mentions a destructive call"

# every placeholder replaced
[ -f "$AZ_CAPTURE" ] || fail "no custom data captured"
! grep -q '@@' "$AZ_CAPTURE" || fail "placeholder left: $(grep '@@' "$AZ_CAPTURE")"
grep -q 'tskey-test-secret' "$AZ_CAPTURE" || fail "auth key not in custom data"
grep -q -- '--branch main ' "$AZ_CAPTURE" || fail "REPO_REF default is not main"
grep -q -- ' https://github.com/example-org/example-repo /opt/bench-src' "$AZ_CAPTURE" || fail "REPO_URL not used for the clone"
grep -qx -- ' *BENCH_REPO=example-org/example-repo' "$AZ_CAPTURE" || fail "BENCH_REPO not derived from REPO_URL"
rm -f "$AZ_CAPTURE"
REPO_REF=release/1.2 FAKE_EXISTING="group nsg pip nat vnet subnet budget" prov
grep -q -- '--branch release/1.2 ' "$AZ_CAPTURE" || fail "REPO_REF override ignored"

# REPO_URL in ssh form is normalised to https
rm -f "$AZ_CAPTURE"
REPO_URL=git@github.com:example-org/other-repo.git FAKE_EXISTING="" prov
[ "$rc" = 0 ] || fail "ssh url: exit $rc: $out"
grep -q -- ' https://github.com/example-org/other-repo /opt/bench-src' "$AZ_CAPTURE" || fail "ssh url not normalised"
grep -qx -- ' *BENCH_REPO=example-org/other-repo' "$AZ_CAPTURE" || fail "slug from ssh url"

# REPO_URL defaults to the origin remote
want_slug="$(git -C "$here" remote get-url origin | sed -E 's#^(https://|ssh://git@|git@)github\.com[:/]##; s#\.git$##')"
rm -f "$AZ_CAPTURE"
env -u REPO_URL FAKE_EXISTING="" bash "$here/provision.sh" >/dev/null 2>&1 || fail "default REPO_URL: provision failed"
grep -qx -- " *BENCH_REPO=$want_slug" "$AZ_CAPTURE" || fail "default REPO_URL: BENCH_REPO is not $want_slug"

# a repository URL outside github.com is refused before any az call
: >"$AZ_RAW"
rc=0
out="$(REPO_URL=https://example.invalid/a/b bash "$here/provision.sh" 2>&1)" || rc=$?
[ "$rc" = 2 ] || fail "foreign REPO_URL: exit $rc, want 2"
[ ! -s "$AZ_RAW" ] || fail "foreign REPO_URL: az was called"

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
FAKE_EXISTING="" prov
case "$out" in *tskey-test-secret*) fail "secret in output" ;; esac
! grep -q 'tskey-test-secret' "$AZ_RAW" || fail "secret in az arguments"
FAKE_EXISTING="" prov --dry-run
case "$out" in *tskey-test-secret*) fail "secret in dry-run output" ;; esac

# temp file removed
FAKE_EXISTING="" prov
path="$(cat "$AZ_CAPTURE.path")"
[ ! -e "$path" ] || fail "custom data temp file left behind: $path"
echo "ok provision"
