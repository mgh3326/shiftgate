#!/usr/bin/env bash
# Tests for the self-follow kit: preflight.sh (S1), release-version.sh and
# notify-version-change.sh. A fake shiftgate (per binary: its version, render
# output, status JSON, and an optional render failure) and a fake panewire stand
# in for the real binaries; nothing here touches a host, a container or HAProxy.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
cleanup() { rm -rf -- "$tmp"; }
trap cleanup EXIT
mkdir -p "$tmp/bin" "$tmp/tmpdir"

# fake-shiftgate: reads its fixtures from $FAKE_DIR. A render fails while
# $FAKE_DIR/render.fail holds "always" or a count at least as large as the
# number of render calls so far.
cat > "$tmp/bin/fake-shiftgate" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail

dir=${FAKE_DIR:?}
printf '%s\n' "$*" >> "$dir/argv"
if [[ ${1:-} == --config ]]; then
  shift 2
fi
case "${1:-}" in
  version)
    cat "$dir/version"
    ;;
  status)
    [[ ${2:-} == --json ]] || exit 2
    cat "$dir/status.json"
    ;;
  render)
    [[ ${2:-} == --dry-run ]] || exit 2
    printf 'x' >> "$dir/render.calls"
    calls=$(wc -c < "$dir/render.calls")
    if [[ -f $dir/render.fail ]]; then
      fail=$(cat "$dir/render.fail")
      if [[ $fail == always || $calls -le $fail ]]; then
        printf 'render: host lock held\n' >&2
        exit 75
      fi
    fi
    cat "$dir/render.out"
    ;;
  *)
    exit 2
    ;;
esac
FAKE
chmod +x "$tmp/bin/fake-shiftgate"

# fake-panewire: one line per invocation in $FAKE_PANEWIRE_LOG.
cat > "$tmp/bin/panewire" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail

printf '%s\n' "$*" >> "${FAKE_PANEWIRE_LOG:?}"
exit "${FAKE_PANEWIRE_RC:-0}"
FAKE
chmod +x "$tmp/bin/panewire"

export PATH="$tmp/bin:$PATH"

# make_fixture NAME VERSION RENDER_TEXT STATUS_JSON: a fake binary whose
# fixtures live in $tmp/NAME. Prints the path of the executable to use.
make_fixture() {
  local dir=$tmp/$1
  mkdir -p "$dir"
  printf 'shiftgate %s\n' "$2" > "$dir/version"
  printf '%s' "$3" > "$dir/render.out"
  printf '%s' "$4" > "$dir/status.json"
  printf '#!/usr/bin/env bash\nexec env FAKE_DIR=%q %q "$@"\n' "$dir" "$tmp/bin/fake-shiftgate" > "$dir/shiftgate"
  chmod +x "$dir/shiftgate"
  printf '%s\n' "$dir/shiftgate"
}

# ---------------------------------------------------------------- release-version
rv=$(make_fixture rv-tagged v0.8.0 '' '[]')
out=$(bash "$root/release-version.sh" "$rv")
[[ $out == v0.8.0 ]]
[[ $(printf '%s\n' "$out" | wc -l) -eq 1 ]]

dev=$(make_fixture rv-dev dev '' '[]')
if out=$(bash "$root/release-version.sh" "$dev" 2> "$tmp/rv.err"); then
  printf 'expected release-version to fail without a tag\n' >&2
  exit 1
fi
[[ -z $out ]]
grep -q 'no release tag' "$tmp/rv.err"

printf 'PASS: release-version prints the tag alone and fails without one\n'

# ---------------------------------------------------------------- preflight (S1)
RENDER_OK=$'global\n  daemon\n\nbackend web\n  server a 10.0.0.1:80\n'
STATUS_OK='[{"name":"at-api","state":{"generation":7,"active":{"tag":"v1"}}},{"name":"at-mcp","state":{"generation":3}},{"name":"ft-board","state":{"generation":9,"last_result":"ok"}}]'
# Same state, other generations: generation is not part of the comparison.
STATUS_OTHER_GENERATION='[{"name":"at-api","state":{"generation":70,"active":{"tag":"v1"}}},{"name":"at-mcp","state":{"generation":30}},{"name":"ft-board","state":{"generation":90,"last_result":"ok"}}]'

# pf INSTALLED CANDIDATE: runs preflight with no retry delay and TMPDIR inside
# $tmp/tmpdir, so the test can see whether it removes its temp files.
pf() {
  set +e
  SHIFTGATE_INSTALLED=$1 SHIFTGATE_PREFLIGHT_RETRY_DELAY=0 TMPDIR=$tmp/tmpdir \
    bash "$root/preflight.sh" "$2" > "$tmp/pf.out" 2> "$tmp/pf.err"
  rc=$?
  set -e
}

inst=$(make_fixture pf-inst v0.7.0 "$RENDER_OK" "$STATUS_OK")

same=$(make_fixture pf-same v0.8.0 "$RENDER_OK" "$STATUS_OTHER_GENERATION")
pf "$inst" "$same"
[[ $rc == 0 ]] || { cat "$tmp/pf.err" >&2; printf 'preflight failed on identical output\n' >&2; exit 1; }
[[ ! -s $tmp/pf.err ]]
[[ -z $(find "$tmp/tmpdir" -mindepth 1) ]] || { printf 'preflight left temp files\n' >&2; exit 1; }

diff_render=$(make_fixture pf-render v0.8.0 "${RENDER_OK}  timeout client 5s"$'\n' "$STATUS_OK")
pf "$inst" "$diff_render"
[[ $rc != 0 ]]
grep -q 'render output differs' "$tmp/pf.err"

diff_state=$(make_fixture pf-state v0.8.0 "$RENDER_OK" \
  '[{"name":"at-api","state":{"generation":7,"active":{"tag":"v2"}}},{"name":"at-mcp","state":{"generation":3}},{"name":"ft-board","state":{"generation":9,"last_result":"ok"}}]')
pf "$inst" "$diff_state"
[[ $rc != 0 ]]
grep -q 'state differs' "$tmp/pf.err"

pending_state='[{"name":"at-api","state":{"generation":7,"active":{"tag":"v1"}}},{"name":"at-mcp","state":{"generation":3,"pending":{"op":"deploy"}}},{"name":"ft-board","state":{"generation":9,"last_result":"ok"}}]'
# The pending op is part of the shared state, so both binaries see it.
pending_inst=$(make_fixture pf-pending-inst v0.7.0 "$RENDER_OK" "$pending_state")
pending=$(make_fixture pf-pending v0.8.0 "$RENDER_OK" "$pending_state")
pf "$pending_inst" "$pending"
[[ $rc != 0 ]]
grep -q 'operation is pending on: at-mcp' "$tmp/pf.err"

never=$(make_fixture pf-never v0.8.0 "$RENDER_OK" "$STATUS_OK")
: > "$tmp/pf-never/render.calls"
printf 'always' > "$tmp/pf-never/render.fail"
pf "$inst" "$never"
[[ $rc != 0 ]]
grep -q 'render of the candidate failed after 7 attempts' "$tmp/pf.err"
[[ $(wc -c < "$tmp/pf-never/render.calls") -eq 7 ]]

flaky=$(make_fixture pf-flaky v0.8.0 "$RENDER_OK" "$STATUS_OK")
printf '2' > "$tmp/pf-flaky/render.fail"
pf "$inst" "$flaky"
[[ $rc == 0 ]] || { cat "$tmp/pf.err" >&2; printf 'preflight did not recover after two failed renders\n' >&2; exit 1; }
[[ $(wc -c < "$tmp/pf-flaky/render.calls") -eq 3 ]]

export SHIFTGATE_CONFIG=/etc/test/services.yaml
pf "$inst" "$same"
unset SHIFTGATE_CONFIG
[[ $rc == 0 ]]
grep -qF -- '--config /etc/test/services.yaml render --dry-run' "$tmp/pf-inst/argv"

if bash "$root/preflight.sh" > /dev/null 2>&1; then
  printf 'preflight accepted no candidate\n' >&2
  exit 1
fi

printf 'PASS: preflight passes on identical output and fails on render, state, pending, and exhausted retries\n'

# ------------------------------------------------------- version-change notifier
notify=$root/notify-version-change.sh
export FAKE_PANEWIRE_LOG=$tmp/panewire.log
STATUS_NOTIFY='[{"name":"at-api","state":{"generation":7}},{"name":"at-mcp","state":{"generation":3,"hold":{"digest":"sha256:x"}}},{"name":"ft-board","state":{"generation":9}}]'
old=$(make_fixture nt-old v0.7.0 '' "$STATUS_NOTIFY")
new=$(make_fixture nt-new v0.8.0 '' "$STATUS_NOTIFY")
same=$(make_fixture nt-same v0.8.0 '' "$STATUS_NOTIFY")
broken=$(make_fixture nt-broken v0.8.0 '' '{not json')
before=$tmp/nt-before

reset_log() { : > "$FAKE_PANEWIRE_LOG"; unset FAKE_PANEWIRE_RC; }
emits() { grep -c '^emit ' "$FAKE_PANEWIRE_LOG" || true; }

# A change emits exactly one event, with old -> new and the service states.
reset_log
SHIFTGATE_INSTALLED=$old bash "$notify" pre auto_trader-design "$before"
[[ $(cat "$before") == v0.7.0 ]]
[[ $(emits) -eq 0 ]]
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" at-api at-mcp ft-board
[[ $(emits) -eq 1 ]]
grep -qF -- '--lane auto_trader-design --type info --event-id shiftgate-self-v0.8.0-' "$FAKE_PANEWIRE_LOG"
grep -qF -- '--text shiftgate v0.7.0 -> v0.8.0; at-api:ok, at-mcp:held, ft-board:ok' "$FAKE_PANEWIRE_LOG"

# Named services are the only ones summarised.
reset_log
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" at-api
[[ $(emits) -eq 1 ]]
grep -qF -- '--text shiftgate v0.7.0 -> v0.8.0; at-api:ok' "$FAKE_PANEWIRE_LOG"
! grep -q 'at-mcp' "$FAKE_PANEWIRE_LOG"

# No change: no event.
reset_log
printf 'v0.8.0\n' > "$before"
SHIFTGATE_INSTALLED=$same bash "$notify" post auto_trader-design "$before" at-api
[[ $(emits) -eq 0 ]]

# A failing panewire never fails the unit.
reset_log
printf 'v0.7.0\n' > "$before"
export FAKE_PANEWIRE_RC=1
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" > "$tmp/nt.out" 2> "$tmp/nt.err"
unset FAKE_PANEWIRE_RC
[[ $(emits) -eq 1 ]]
grep -q 'panewire emit failed' "$tmp/nt.err"

# A missing before-file is logged, not guessed at.
reset_log
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$tmp/no-such-before" > /dev/null 2> "$tmp/nt.err"
[[ $(emits) -eq 0 ]]
grep -q 'no version recorded' "$tmp/nt.err"

# An unreadable status still announces the change, with status unavailable.
reset_log
printf 'v0.7.0\n' > "$before"
SHIFTGATE_INSTALLED=$broken bash "$notify" post auto_trader-design "$before" at-api
[[ $(emits) -eq 1 ]]
grep -qF -- 'shiftgate v0.7.0 -> v0.8.0; status unavailable' "$FAKE_PANEWIRE_LOG"

if bash "$notify" pre auto_trader-design > /dev/null 2>&1; then
  printf 'notifier accepted a missing before-file argument\n' >&2
  exit 1
fi

printf 'PASS: notifier emits once on a change, nothing without one, and exits 0 when panewire fails\n'
