#!/usr/bin/env bash
# S1 preflight for a self-follow install (docs/release-binary-follow.md, row S1).
#
#   usage: preflight.sh <candidate>
#
# Runs as the binaries[].hooks.preflight command, before the candidate is
# staged. The installed binary is $SHIFTGATE_INSTALLED (default
# /usr/local/bin/shiftgate); when $SHIFTGATE_CONFIG is set, both binaries read
# that services.yaml, otherwise their default. Exit 0 only when:
#   (a) `render --dry-run` prints the same bytes for the installed binary and the
#       candidate;
#   (b) `status --json` has the same [{name, state}] for both, with generation
#       removed from each state;
#   (c) no service in either status has a pending operation.
# A `render --dry-run` that fails takes the host lock, so each render is retried:
# SHIFTGATE_PREFLIGHT_RETRIES more times after the first attempt (default 6),
# SHIFTGATE_PREFLIGHT_RETRY_DELAY seconds apart (default 10).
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
render() {
  local bin=$1 out=$2 label=$3 try=0 last
  until "$bin" ${config_args[@]+"${config_args[@]}"} render --dry-run > "$out" 2> "$tmp/render.err"; do
    if ((try >= retries)); then
      last=$(tail -n 1 "$tmp/render.err")
      fail "render of the $label failed after $((try + 1)) attempts: ${last:-no output}"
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

project='[.[] | {name, state: (.state | del(.generation))}]'
# (b)
if [[ $(jq -cS "$project" "$tmp/installed.status") != "$(jq -cS "$project" "$tmp/candidate.status")" ]]; then
  fail "state differs between the installed binary and the candidate"
fi

# (c)
pending=$(jq -r '.[] | select(.state.pending != null) | .name' \
  "$tmp/installed.status" "$tmp/candidate.status" | sort -u | paste -sd, -)
if [[ -n $pending ]]; then
  fail "an operation is pending on: $pending"
fi
