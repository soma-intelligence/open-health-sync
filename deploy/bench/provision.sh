#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Provisions the benchmark VM: resource group, network security group, a NAT
# gateway (outbound only) on its own VNet and subnet, the VM itself (no public
# IP, no inbound rule) and a monthly budget alert. Safe to rerun: each resource,
# the budget included, is looked up first and created only when missing. It
# only creates: nothing is updated, removed or stopped.
#
# Usage: provision.sh [--dry-run]
#
# No env is required. Optional env (pinned defaults below):
#   TS_AUTHKEY    Tailscale key (single use, pre-authorized, 1 h expiry); empty
#                 skips Tailscale, admin then goes through az vm run-command
#   BUDGET_EMAIL  extra address for the budget alerts; they always go to the
#                 subscription Owner role
#   RUNNER_VERSION RUNNER_SHA256 GO_VERSION GO_SHA256
#   REPO_REF      ref the VM builds root-run scripts from (default main)
#   REPO_URL      repository the VM clones (default: the origin remote, as
#                 https://github.com/<owner>/<repo>); <owner>/<repo> becomes
#                 BENCH_REPO, the only repository the job-started hook accepts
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
nat_ip="pip-nat-07"
nat="nat-07"
vnet="vnet-07"
subnet="snet-07"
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

TS_AUTHKEY="${TS_AUTHKEY:-}"
BUDGET_EMAIL="${BUDGET_EMAIL:-}"
[ -f "$ssh_pubkey" ] || die "SSH public key not found at $ssh_pubkey (set SSH_PUBKEY)"

# Repository URL, normalised to https://github.com/<owner>/<repo>.
repo_url="${REPO_URL:-$(git -C "$here" remote get-url origin 2>/dev/null || true)}"
repo_slug="$(printf '%s' "$repo_url" | sed -E 's#^(https://|ssh://git@|git@)github\.com[:/]##; s#\.git$##; s#/$##')"
printf '%s' "$repo_slug" | grep -Eq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$' ||
  die "REPO_URL '$repo_url' is not a github.com repository URL"
case "$repo_url" in
  https://github.com/* | ssh://git@github.com/* | git@github.com:*) ;;
  *) die "REPO_URL '$repo_url' is not a github.com repository URL" ;;
esac
REPO_SLUG="$repo_slug"
REPO_URL="https://github.com/$repo_slug"

# Values go through sed into the custom data: keep them to a safe alphabet.
for v in RUNNER_VERSION RUNNER_SHA256 GO_VERSION GO_SHA256 REPO_REF REPO_SLUG; do
  printf '%s' "${!v}" | grep -Eq '^[A-Za-z0-9._/-]+$' || die "$v has characters outside A-Za-z0-9._/-"
done

# The Tailscale key is optional: empty is fine, anything else is checked.
if [ -n "$TS_AUTHKEY" ]; then
  printf '%s' "$TS_AUTHKEY" | grep -Eq '^[A-Za-z0-9._/-]+$' || die "TS_AUTHKEY has characters outside A-Za-z0-9._/-"
fi
if [ -n "$BUDGET_EMAIL" ]; then
  printf '%s' "$BUDGET_EMAIL" | grep -Eq '^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+$' || die "BUDGET_EMAIL is not an email address"
fi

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
  -e "s|@@REPO_URL@@|$REPO_URL|g" \
  -e "s|@@REPO_SLUG@@|$REPO_SLUG|g" \
  "$here/cloud-init.yaml" >"$custom_data"
if grep -q '@@' "$custom_data"; then
  die "cloud-init.yaml has a placeholder this script does not fill"
fi

# Read-only, before any change (also in dry run): the budget URL needs it.
sub="$("$az_bin" account show --query id -o tsv 2>/dev/null)" || sub=""
if [ -z "$sub" ]; then
  echo "provision: no Azure subscription selected (az login, then az account set)" >&2
  exit 1
fi

if [ "$("$az_bin" group exists -n "$rg")" = false ]; then
  mutate group create -n "$rg" -l "$location"
fi

if ! "$az_bin" network nsg show -g "$rg" -n "$nsg" >/dev/null 2>&1; then
  mutate network nsg create -g "$rg" -n "$nsg"
fi

# Outbound access: a new VNet has no default outbound access, and the VM has no
# public IP. A NAT gateway on the subnet gives it one way out; its public IP
# accepts no inbound connection.
if ! "$az_bin" network public-ip show -g "$rg" -n "$nat_ip" >/dev/null 2>&1; then
  mutate network public-ip create -g "$rg" -n "$nat_ip" -l "$location" --sku Standard --allocation-method Static
fi

if ! "$az_bin" network nat gateway show -g "$rg" -n "$nat" >/dev/null 2>&1; then
  mutate network nat gateway create -g "$rg" -n "$nat" -l "$location" --public-ip-addresses "$nat_ip"
fi

if ! "$az_bin" network vnet show -g "$rg" -n "$vnet" >/dev/null 2>&1; then
  mutate network vnet create -g "$rg" -n "$vnet" -l "$location" --address-prefixes 10.70.0.0/16
fi

if ! "$az_bin" network vnet subnet show -g "$rg" --vnet-name "$vnet" -n "$subnet" >/dev/null 2>&1; then
  mutate network vnet subnet create -g "$rg" --vnet-name "$vnet" -n "$subnet" \
    --address-prefixes 10.70.1.0/24 --network-security-group "$nsg" --nat-gateway "$nat"
fi

if ! "$az_bin" vm show -g "$rg" -n "$vm" >/dev/null 2>&1; then
  mutate vm create -g "$rg" -n "$vm" \
    --size Standard_D8as_v6 \
    --image Ubuntu2404 \
    --admin-username buildadmin \
    --ssh-key-values "$ssh_pubkey" \
    --vnet-name "$vnet" \
    --subnet "$subnet" \
    --public-ip-address "" \
    --nsg "$nsg" \
    --disk-controller-type NVMe \
    --data-disk-sizes-gb 256 \
    --storage-sku Premium_LRS \
    --custom-data "$custom_data"
fi

# Budget: 300 per month, alert at 100 percent actual and forecasted spend, to
# the subscription Owner role, plus BUDGET_EMAIL when set.
start="$(date -u +%Y-%m-01)"
end="$(date -u -d '+5 years' +%Y-%m-01 2>/dev/null || date -u -v+5y +%Y-%m-01)"
notification() {
  local emails=""
  if [ -n "$BUDGET_EMAIL" ]; then emails="$(printf ',"contactEmails":["%s"]' "$BUDGET_EMAIL")"; fi
  printf '{"enabled":true,"operator":"GreaterThanOrEqualTo","threshold":100,"thresholdType":"%s","contactRoles":["Owner"]%s}' "$1" "$emails"
}
body="$(printf '{"properties":{"category":"Cost","amount":300,"timeGrain":"Monthly","timePeriod":{"startDate":"%sT00:00:00Z","endDate":"%sT00:00:00Z"},"notifications":{"actual100":%s,"forecasted100":%s}}}' \
  "$start" "$end" "$(notification Actual)" "$(notification Forecasted)")"
url="https://management.azure.com/subscriptions/${sub}/resourceGroups/${rg}/providers/Microsoft.Consumption/budgets/${budget}?api-version=2023-05-01"
# Created once: a PUT on an existing budget would move its start date.
if ! "$az_bin" rest --method get --url "$url" >/dev/null 2>&1; then
  mutate rest --method put --url "$url" --body "$body"
fi
