#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs as root (ExecStartPre=+) before each runner start. Mints a single-use
# JIT config with bench-jitconfig and hands it to the runner user in a 0600
# file. The GitHub App key stays root-only: the runner never reads it.
set -euo pipefail

etc="${BENCH_ETC:-/etc/bench}"
run="${BENCH_RUN:-/run/bench-runner}"
owner_uid="${BENCH_OWNER_UID:-0}"

# Prints "<uid> <mode>" of a file; GNU stat first, BSD stat as a fallback.
owner_mode() {
  stat -c '%u %a' "$1" 2>/dev/null || stat -f '%u %Lp' "$1"
}

# Refuses a file that is not owned by the expected uid with mode 600.
require_private() {
  local f="$1" got
  if [ ! -f "$f" ]; then
    echo "runner-mint: $f is missing" >&2
    exit 1
  fi
  got="$(owner_mode "$f")"
  if [ "$got" != "$owner_uid 600" ]; then
    echo "runner-mint: $f must be owned by root with mode 600 (found uid/mode: $got)" >&2
    exit 1
  fi
}

env_file="$etc/runner.env"
require_private "$env_file"

set -a
# shellcheck disable=SC1090
. "$env_file"
set +a

require_private "${BENCH_GH_APP_KEY:?runner-mint: BENCH_GH_APP_KEY is not set in $env_file}"

jit="$(bench-jitconfig)"

# $run stays root-owned: the runner user cannot create or replace anything in
# it. The file is built here, then moved into a fresh runner-owned handoff dir.
umask 077
mkdir -p "$run"
chmod 755 "$run"
tmp="$run/jit.tmp"
final="$run/jit"
handoff="$run/handoff"

rm -f "$tmp" "$final"
if [ -L "$tmp" ] || [ -L "$final" ]; then
  echo "runner-mint: $tmp or $final is a symlink, refusing" >&2
  exit 1
fi

( set -C; printf '%s\n' "$jit" >"$tmp" )
chmod 600 "$tmp"

rm -rf "$handoff"
mkdir -m 0700 "$handoff"
# Not mv -T: BSD mv has no -T. The target name is new inside a fresh root-owned
# directory, so nothing can sit there.
mv -f "$tmp" "$handoff/jit"
if [ "${BENCH_TEST:-}" != 1 ]; then
  chown -h runner:runner "$handoff/jit" "$handoff"
fi
