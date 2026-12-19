#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Provisions the benchmark VM: resource group, network security group, the VM
# itself (no public IP, no inbound rule) and a monthly budget alert. Safe to
# rerun: each resource is created only when missing, and the budget PUT is
# idempotent. It only creates and updates: nothing is removed or stopped.
#
# Usage: provision.sh [--dry-run]
#
# Required env:
#   TS_AUTHKEY    Tailscale key: single use, pre-authorized, 1 h expiry
#   BUDGET_EMAIL  address that receives the budget alerts
# Optional env (pinned defaults below):
#   RUNNER_VERSION RUNNER_SHA256 GO_VERSION GO_SHA256
#   REPO_REF      ref the VM builds root-run scripts from (default main)
#   SSH_PUBKEY    admin public key (default ~/.ssh/vm07_ed25519.pub)
#   AZ            az executable (default az; tests inject a fake)
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# actions/runner v2.339.1, linux-x64; sha256 from the release notes.
RUNNER_VERSION="${RUNNER_VERSION:-2.339.1}"
RUNNER_SHA256="${RUNNER_SHA256:-54f810059f43463d2caf9d57fec2fc04fab8f57fd207c6d77be57ff7f07ba11f}"
# Go 1.26.12, linux-amd64; sha256 from https://go.dev/dl/?mode=json.
GO_VERSION="${GO_VERSION:-1.26.12}"
GO_SHA256="${GO_SHA256:-625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f}"
REPO_REF="${REPO_REF:-main}"

rg="rg-build-07"
location="westus"
nsg="nsg-wus-07"
vm="vm-wus-07"
budget="budget-07"
az_bin="${AZ:-az}"
ssh_pubkey="${SSH_PUBKEY:-$HOME/.ssh/vm07_ed25519.pub}"

dry_run=0
case "${1:-}" in
  "") ;;
  --dry-run) dry_run=1 ;;
  *)
    echo "usage: provision.sh [--dry-run]" >&2
    exit 2
    ;;
esac

die() {
  echo "provision: $*" >&2
  exit 2
}

[ -n "${TS_AUTHKEY:-}" ] || die "TS_AUTHKEY is required"
[ -n "${BUDGET_EMAIL:-}" ] || die "BUDGET_EMAIL is required"
[ -f "$ssh_pubkey" ] || die "SSH public key not found at $ssh_pubkey (set SSH_PUBKEY)"

# Values go through sed into the custom data: keep them to a safe alphabet.
for v in TS_AUTHKEY RUNNER_VERSION RUNNER_SHA256 GO_VERSION GO_SHA256 REPO_REF; do
  printf '%s' "${!v}" | grep -Eq '^[A-Za-z0-9._/-]+$' || die "$v has characters outside A-Za-z0-9._/-"
done

# Prints and runs a mutating command; with --dry-run only prints it. The
# custom data path is never shown.
mutate() {
  local shown=() prev=""
  local a
  for a in "$@"; do
    if [ "$prev" = --custom-data ]; then shown+=("<redacted>"); else shown+=("$a"); fi
    prev="$a"
  done
  if [ "$dry_run" = 1 ]; then
    echo "would run: az ${shown[*]}"
  else
    echo "run: az ${shown[*]}"
    "$az_bin" "$@"
  fi
}

custom_data="$(mktemp "${TMPDIR:-/tmp}/bench-custom-data.XXXXXX")"
trap 'rm -f "$custom_data"' EXIT
chmod 600 "$custom_data"
sed \
  -e "s|@@TS_AUTHKEY@@|$TS_AUTHKEY|g" \
  -e "s|@@RUNNER_VERSION@@|$RUNNER_VERSION|g" \
  -e "s|@@RUNNER_SHA256@@|$RUNNER_SHA256|g" \
  -e "s|@@GO_VERSION@@|$GO_VERSION|g" \
  -e "s|@@GO_SHA256@@|$GO_SHA256|g" \
  -e "s|@@REPO_REF@@|$REPO_REF|g" \
  "$here/cloud-init.yaml" >"$custom_data"
if grep -q '@@' "$custom_data"; then
  die "cloud-init.yaml has a placeholder this script does not fill"
fi

if [ "$("$az_bin" group exists -n "$rg")" = false ]; then
  mutate group create -n "$rg" -l "$location"
fi

if ! "$az_bin" network nsg show -g "$rg" -n "$nsg" >/dev/null 2>&1; then
  mutate network nsg create -g "$rg" -n "$nsg"
fi

if ! "$az_bin" vm show -g "$rg" -n "$vm" >/dev/null 2>&1; then
  mutate vm create -g "$rg" -n "$vm" \
    --size Standard_D8as_v6 \
    --image Ubuntu2404 \
    --admin-username buildadmin \
    --ssh-key-values "$ssh_pubkey" \
    --public-ip-address "" \
    --nsg "$nsg" \
    --data-disk-sizes-gb 256 \
    --storage-sku Premium_LRS \
    --custom-data "$custom_data"
fi

# Budget: 300 per month, alert at 100 percent actual and forecasted spend.
sub="$("$az_bin" account show --query id -o tsv 2>/dev/null || true)"
start="$(date -u +%Y-%m-01)"
end="$(date -u -d '+5 years' +%Y-%m-01 2>/dev/null || date -u -v+5y +%Y-%m-01)"
notification() {
  printf '{"enabled":true,"operator":"GreaterThanOrEqualTo","threshold":100,"thresholdType":"%s","contactEmails":["%s"]}' "$1" "$BUDGET_EMAIL"
}
body="$(printf '{"properties":{"category":"Cost","amount":300,"timeGrain":"Monthly","timePeriod":{"startDate":"%sT00:00:00Z","endDate":"%sT00:00:00Z"},"notifications":{"actual100":%s,"forecasted100":%s}}}' \
  "$start" "$end" "$(notification Actual)" "$(notification Forecasted)")"
url="https://management.azure.com/subscriptions/${sub}/resourceGroups/${rg}/providers/Microsoft.Consumption/budgets/${budget}?api-version=2023-05-01"
mutate rest --method put --url "$url" --body "$body"
