#!/usr/bin/env bash
# Version-change notice for the self-follow unit
# (examples/systemd/shiftgate-follow-self.service).
#
#   usage: notify-version-change.sh pre|post <lane> <before-file> [service...]
#
# pre  (ExecStartPre): writes the installed version to <before-file>.
# post (ExecStartPost): when the installed version differs from <before-file>,
#      emits one info event on <lane> with "old -> new" and each service's
#      state from `status --json`. Services are the arguments, or all of them.
#
# A notify error is logged to stderr and never fails the unit: the script
# exits 0 in every case except a usage error.
#
# The installed binary is $SHIFTGATE_INSTALLED (default /usr/local/bin/shiftgate);
# $SHIFTGATE_CONFIG, when set, is passed as --config, as in preflight.sh.
set -uo pipefail

if (($# < 3)) || [[ $1 != pre && $1 != post ]]; then
  printf 'usage: notify-version-change.sh pre|post <lane> <before-file> [service...]\n' >&2
  exit 2
fi
mode=$1
lane=$2
before=$3
shift 3

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
installed=${SHIFTGATE_INSTALLED:-/usr/local/bin/shiftgate}
config_args=()
if [[ -n ${SHIFTGATE_CONFIG:-} ]]; then
  config_args=(--config "$SHIFTGATE_CONFIG")
fi

log() {
  printf 'notify-version-change: %s\n' "$*" >&2
}

installed_version() {
  "$here/release-version.sh" "$installed" 2> /dev/null || printf 'unknown\n'
}

if [[ $mode == pre ]]; then
  if ! installed_version > "$before"; then
    log "cannot write $before"
  fi
  exit 0
fi

if ! prev=$(head -n 1 "$before" 2> /dev/null); then
  log "no version recorded in $before; nothing to compare"
  exit 0
fi
prev=${prev:-unknown}
current=$(installed_version)
if [[ $prev == "$current" ]]; then
  exit 0
fi

names='[]'
if (($#)); then
  names=$(printf '%s\n' "$@" | jq -R . | jq -sc .)
fi
summary=$(
  "$installed" ${config_args[@]+"${config_args[@]}"} status --json 2> /dev/null |
    jq -r --argjson names "$names" '
      [ .[]
        | . as $svc
        | select(($names | length) == 0 or ($names | any(. == $svc.name)))
        | "\(.name):" + (
            if .state.pending != null then "pending"
            elif (.state.hold != null or .state.manual_hold != null) then "held"
            else "ok" end)
      ] | if length == 0 then "no services" else join(", ") end
    ' 2> /dev/null
) || summary=
[[ -n $summary ]] || summary="status unavailable"

host=$(uname -n)
host=${host%%.*}
text="shiftgate $prev -> $current; $summary"
if ! err=$(panewire emit --kind lane.event --lane "$lane" --type info \
  --event-id "shiftgate-self-$current-$host" --text "$text" 2>&1); then
  log "panewire emit failed: ${err//$'\n'/ }"
fi
exit 0
