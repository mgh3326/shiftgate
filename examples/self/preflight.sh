#!/usr/bin/env bash
# S1 preflight for a self-follow install (docs/release-binary-follow.md, row S1).
#   usage: preflight.sh <candidate>     (binaries[].hooks.preflight)
# Exit 0 only when the installed binary ($SHIFTGATE_INSTALLED, default
# /usr/local/bin/shiftgate) and the candidate agree: (a) `render --dry-run`
# prints the same bytes; (b) `status --json` has the same [{name, state}], with
# generation removed; (c) no service has a pending operation. Each render is
# retried SHIFTGATE_PREFLIGHT_RETRIES times (default 6) after a failure, waiting
# SHIFTGATE_PREFLIGHT_RETRY_DELAY seconds (default 10): render takes the host
# lock. $SHIFTGATE_CONFIG, when set, is passed to both binaries as --config.
set -euo pipefail

if (($# != 1)); then
  printf 'usage: preflight.sh <candidate>\n' >&2
  exit 2
fi
candidate=$1
installed=${SHIFTGATE_INSTALLED:-/usr/local/bin/shiftgate}
retries=${SHIFTGATE_PREFLIGHT_RETRIES:-6}
retry_delay=${SHIFTGATE_PREFLIGHT_RETRY_DELAY:-10}
config_args=()
if [[ -n ${SHIFTGATE_CONFIG:-} ]]; then
  config_args=(--config "$SHIFTGATE_CONFIG")
fi

tmp=$(mktemp -d)
cleanup() { rm -rf -- "$tmp"; }
trap cleanup EXIT

fail() {
  printf 'preflight: %s\n' "$*" >&2
  exit 1
}

# render BIN OUT LABEL: writes the dry-run render to OUT, retrying on failure.
# Exit 75 (the host lock stayed busy) is a wait for the timer, not a failure.
render() {
  local bin=$1 out=$2 label=$3 try=0 rc code last
  while :; do
    rc=0
    "$bin" ${config_args[@]+"${config_args[@]}"} render --dry-run > "$out" 2> "$tmp/render.err" || rc=$?
    ((rc == 0)) && return 0
    if ((try >= retries)); then
      last=$(tail -n 1 "$tmp/render.err")
      code=1
      ((rc == 75)) && code=75
      printf 'preflight: render of the %s failed after %d attempts: %s\n' "$label" "$((try + 1))" "${last:-no output}" >&2
      exit "$code"
    fi
    try=$((try + 1))
    sleep "$retry_delay"
  done
}

render "$installed" "$tmp/installed.render" installed
render "$candidate" "$tmp/candidate.render" candidate

# (a)
if ! cmp -s "$tmp/installed.render" "$tmp/candidate.render"; then
  fail "render output differs: the candidate renders a different HAProxy config"
fi

for side in installed candidate; do
  bin=$installed
  [[ $side == candidate ]] && bin=$candidate
  if ! "$bin" ${config_args[@]+"${config_args[@]}"} status --json > "$tmp/$side.status" 2> "$tmp/status.err"; then
    fail "status --json failed for the $side binary"
  fi
done

# A binary entry has no .state: its whole status (pending, hold, ...) is compared.
# Other entries compare their state only, since their live fields (servers, uptime) change.
project='[.[] | {name, state: (if .kind == "binary" then del(.name) else (.state | del(.generation)) end)}]'
# (b)
if [[ $(jq -cS "$project" "$tmp/installed.status") != "$(jq -cS "$project" "$tmp/candidate.status")" ]]; then
  fail "state differs between the installed binary and the candidate"
fi

# (c)
pending=$(jq -r '.[] | select((.state.pending // .pending) != null) | .name' \
  "$tmp/installed.status" "$tmp/candidate.status" | sort -u | paste -sd, -)
if [[ -n $pending ]]; then
  fail "an operation is pending on: $pending"
fi
