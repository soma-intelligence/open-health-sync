#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Places /etc/bench/runner.env and the GitHub App private key on the benchmark
# VM through `az vm run-command invoke`: no inbound network, no SSH. The
# secrets travel base64-encoded inside the run-command script, which is built in
# a 0600 temp file, removed on exit, and never printed. On the VM the script
# deletes its own copy as its last step.
#
# Usage: vm-secrets.sh [--dry-run] [--start]
#   --dry-run  print the az call (script redacted), make none
#   --start    restart bench-runner after placing the files
#
# Required env:
#   APP_KEY_FILE      local path of the GitHub App private key (PEM)
#   BENCH_GH_APP_ID   GitHub App id
#   BENCH_GH_ORG      organization the runners register in
# Optional env:
#   BENCH_RUNNER_GROUP_ID     (default 1, the Default group)
#   BENCH_RUNNER_LABELS       (default self-hosted,linux,x64,bench)
#   BENCH_RUNNER_NAME_PREFIX  (default linux-x64-07)
#   BENCH_RUNNER_WORK         (default /data/runner/work)
#   AZ                        az executable (default az; tests inject a fake)
set -euo pipefail

rg="rg-build-07"
vm="vm-wus-07"
az_bin="${AZ:-az}"

die() {
  echo "vm-secrets: $*" >&2
  exit 2
}

dry_run=0
start=0
for a in "$@"; do
  case "$a" in
    --dry-run) dry_run=1 ;;
    --start) start=1 ;;
    *) die "usage: vm-secrets.sh [--dry-run] [--start]" ;;
  esac
done

for v in APP_KEY_FILE BENCH_GH_APP_ID BENCH_GH_ORG; do
  [ -n "${!v:-}" ] || die "$v is required"
done
[ -r "$APP_KEY_FILE" ] || die "APP_KEY_FILE $APP_KEY_FILE is not a readable file"

group_id="${BENCH_RUNNER_GROUP_ID:-1}"
labels="${BENCH_RUNNER_LABELS:-self-hosted,linux,x64,bench}"
prefix="${BENCH_RUNNER_NAME_PREFIX:-linux-x64-07}"
work="${BENCH_RUNNER_WORK:-/data/runner/work}"

# The values end up in a file the mint script sources: keep a safe alphabet.
for v in BENCH_GH_APP_ID BENCH_GH_ORG group_id labels prefix work; do
  printf '%s' "${!v}" | grep -Eq '^[A-Za-z0-9._,/-]+$' || die "$v has characters outside A-Za-z0-9._,/-"
done

b64() { base64 <"$1" | tr -d '\n'; }

env_file="$(mktemp "${TMPDIR:-/tmp}/bench-secrets-env.XXXXXX")"
script="$(mktemp "${TMPDIR:-/tmp}/bench-secrets-script.XXXXXX")"
trap 'rm -f "$env_file" "$script"' EXIT
chmod 600 "$env_file" "$script"

cat >"$env_file" <<ENV
BENCH_GH_APP_KEY=/etc/bench/app.pem
BENCH_GH_APP_ID=$BENCH_GH_APP_ID
BENCH_GH_ORG=$BENCH_GH_ORG
BENCH_RUNNER_GROUP_ID=$group_id
BENCH_RUNNER_LABELS=$labels
BENCH_RUNNER_NAME_PREFIX=$prefix
BENCH_RUNNER_WORK=$work
ENV

{
  echo 'set -eu'
  # run-command keeps a copy of the script on the VM: remove it however we end.
  # shellcheck disable=SC2016 # $0 expands on the VM
  echo "trap 'rm -f -- \"\$0\"' EXIT"
  echo 'umask 077'
  echo 'install -d -m 711 -o root -g root /etc/bench'
  # No window with an old file mode: remove, then write under umask 077.
  echo 'rm -f /etc/bench/runner.env /etc/bench/app.pem'
  echo "printf '%s' '$(b64 "$env_file")' | base64 -d >/etc/bench/runner.env"
  echo "printf '%s' '$(b64 "$APP_KEY_FILE")' | base64 -d >/etc/bench/app.pem"
  echo 'chown root:root /etc/bench/runner.env /etc/bench/app.pem'
  echo 'chmod 600 /etc/bench/runner.env /etc/bench/app.pem'
  if [ "$start" = 1 ]; then echo 'systemctl restart bench-runner'; fi
  echo 'echo vm-secrets-ok'
} >"$script"

if [ "$dry_run" = 1 ]; then
  echo "would run: az vm run-command invoke -g $rg -n $vm --command-id RunShellScript --scripts <redacted>"
  exit 0
fi

echo "run: az vm run-command invoke -g $rg -n $vm --command-id RunShellScript --scripts <redacted>"
# run-command exits 0 even when the script fails: the script ends with a marker
# and only its output (never the payload) is shown.
rc=0
msg="$("$az_bin" vm run-command invoke -g "$rg" -n "$vm" --command-id RunShellScript \
  --query 'value[0].message' -o tsv --scripts "@$script")" || rc=$?
if [ "$rc" = 0 ]; then
  case "$msg" in
    *vm-secrets-ok*)
      echo "vm-secrets: runner.env and app.pem placed on $vm"
      exit 0
      ;;
  esac
fi
echo "vm-secrets: the VM did not confirm the placement (az exit $rc). Remote output:" >&2
printf '%s\n' "$msg" >&2
exit 1
