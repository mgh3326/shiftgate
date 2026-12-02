#!/usr/bin/env bash
# Tests for the self-follow kit (examples/self): preflight.sh (S1),
# release-version.sh and notify-version-change.sh. A fake shiftgate per binary
# (version, render output, status JSON, optional render failure) and a fake
# panewire stand in for the real ones; nothing here touches a host or HAProxy.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/tmpdir"

# fake-shiftgate reads its fixtures from $FAKE_DIR. A render fails while
# $FAKE_DIR/render.fail is "always" or a count >= the render calls so far.
cat > "$tmp/bin/fake-shiftgate" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
dir=${FAKE_DIR:?}
printf '%s\n' "$*" >> "$dir/argv"
if [[ ${1:-} == --config ]]; then shift 2; fi
case "${1:-}" in
  version) cat "$dir/version" ;;
  status) cat "$dir/status.json" ;;
  render)
    printf 'x' >> "$dir/render.calls"
    calls=$(wc -c < "$dir/render.calls")
    fail=$(cat "$dir/render.fail" 2> /dev/null || true)
    if [[ $fail == always || (-n $fail && $calls -le $fail) ]]; then
      printf 'render: host lock held\n' >&2
      exit "$(cat "$dir/render.rc" 2> /dev/null || echo 75)"
    fi
    cat "$dir/render.out"
    ;;
  *) exit 2 ;;
esac
FAKE
# fake-panewire logs one line per call to $FAKE_PANEWIRE_LOG.
cat > "$tmp/bin/panewire" <<'FAKE'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$FAKE_PANEWIRE_LOG"
exit "${FAKE_PANEWIRE_RC:-0}"
FAKE
chmod +x "$tmp/bin"/*
export PATH="$tmp/bin:$PATH"

# make_fixture NAME VERSION RENDER STATUS: a fake binary with its fixtures in
# $tmp/NAME. Prints the path of its executable.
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
rv=$(make_fixture rv v0.8.0 '' '[]')
out=$(bash "$root/release-version.sh" "$rv")
[[ $out == v0.8.0 ]]
dev=$(make_fixture rv-dev dev '' '[]')
if bash "$root/release-version.sh" "$dev" > "$tmp/rv.out" 2> "$tmp/rv.err"; then
  printf 'release-version accepted a build with no tag\n' >&2
  exit 1
fi
[[ ! -s $tmp/rv.out ]]
grep -q 'no release tag' "$tmp/rv.err"
printf 'PASS: release-version prints the tag alone and fails without one\n'

# ---------------------------------------------------------------- preflight (S1)
RENDER_OK=$'global\n  daemon\n'
STATUS_OK='[{"name":"at-api","state":{"generation":7,"active":{"tag":"v1"}}},{"name":"at-mcp","state":{"generation":3}},{"name":"ft-board","state":{"generation":9,"last_result":"ok"}}]'
# Same state with other generations: generation is not compared.
STATUS_GEN='[{"name":"at-api","state":{"generation":70,"active":{"tag":"v1"}}},{"name":"at-mcp","state":{"generation":30}},{"name":"ft-board","state":{"generation":90,"last_result":"ok"}}]'
PENDING='[{"name":"at-api","state":{"generation":7,"active":{"tag":"v1"}}},{"name":"at-mcp","state":{"generation":3,"pending":{"op":"deploy"}}},{"name":"ft-board","state":{"generation":9,"last_result":"ok"}}]'

# pf INSTALLED CANDIDATE: runs preflight with no retry delay; its temp files go
# to $tmp/tmpdir so the test can check they are removed.
pf() {
  set +e
  SHIFTGATE_INSTALLED=$1 SHIFTGATE_PREFLIGHT_RETRY_DELAY=0 TMPDIR=$tmp/tmpdir \
    bash "$root/preflight.sh" "$2" > /dev/null 2> "$tmp/pf.err"
  rc=$?
  set -e
}
# expect_fail PATTERN: the last pf run failed, naming PATTERN on stderr.
expect_fail() {
  [[ $rc != 0 ]]
  grep -q -- "$1" "$tmp/pf.err"
}

inst=$(make_fixture pf-inst v0.7.0 "$RENDER_OK" "$STATUS_OK")
same=$(make_fixture pf-same v0.8.0 "$RENDER_OK" "$STATUS_GEN")
pf "$inst" "$same"
[[ $rc == 0 ]] || { cat "$tmp/pf.err" >&2; printf 'preflight failed on identical output\n' >&2; exit 1; }
[[ -z $(find "$tmp/tmpdir" -mindepth 1) ]] || { printf 'preflight left temp files\n' >&2; exit 1; }

pf "$inst" "$(make_fixture pf-render v0.8.0 "$RENDER_OK  timeout 5s"$'\n' "$STATUS_OK")"
expect_fail 'render output differs'

pf "$inst" "$(make_fixture pf-state v0.8.0 "$RENDER_OK" '[{"name":"at-api","state":{"generation":7,"active":{"tag":"v2"}}},{"name":"at-mcp","state":{"generation":3}},{"name":"ft-board","state":{"generation":9,"last_result":"ok"}}]')"
expect_fail 'state differs'

# A pending op is part of the shared state, so both binaries report it.
pinst=$(make_fixture pf-pending-inst v0.7.0 "$RENDER_OK" "$PENDING")
pf "$pinst" "$(make_fixture pf-pending v0.8.0 "$RENDER_OK" "$PENDING")"
expect_fail 'operation is pending on: at-mcp'

# A stateless service's live fields (servers, uptime) are not part of the state comparison.
pf "$(make_fixture pf-live-inst v0.7.0 "$RENDER_OK" '[{"name":"web","servers":{"a":"UP"}}]')" "$(make_fixture pf-live v0.8.0 "$RENDER_OK" '[{"name":"web","servers":{"a":"DOWN"}}]')"
[[ $rc == 0 ]]
# A binary entry has no .state: its top-level pending counts, and its whole status is compared.
BIN='[{"name":"shiftgate","kind":"binary","installed_tag":"v0.7.0"}]'
pf "$(make_fixture pf-bin-pending-inst v0.7.0 "$RENDER_OK" '[{"name":"shiftgate","kind":"binary","pending":{"op":"forward"}}]')" "$(make_fixture pf-bin-pending v0.8.0 "$RENDER_OK" '[{"name":"shiftgate","kind":"binary","pending":{"op":"forward"}}]')"
expect_fail 'operation is pending on: shiftgate'
pf "$(make_fixture pf-bin-inst v0.7.0 "$RENDER_OK" "$BIN")" "$(make_fixture pf-bin v0.8.0 "$RENDER_OK" '[{"name":"shiftgate","kind":"binary","installed_tag":"v0.7.0","hold":{"reason":"x"}}]')"
expect_fail 'state differs'

never=$(make_fixture pf-never v0.8.0 "$RENDER_OK" "$STATUS_OK")
printf 'always' > "$tmp/pf-never/render.fail"
pf "$inst" "$never"
expect_fail 'render of the candidate failed after 7 attempts'
[[ $rc == 75 ]]
[[ $(wc -c < "$tmp/pf-never/render.calls") -eq 7 ]]

# A render that fails for any other reason is a real mismatch: exit 1, not a wait.
nonlock=$(make_fixture pf-nonlock v0.8.0 "$RENDER_OK" "$STATUS_OK")
printf 'always' > "$tmp/pf-nonlock/render.fail"
printf '1' > "$tmp/pf-nonlock/render.rc"
pf "$inst" "$nonlock"
[[ $rc == 1 ]]
expect_fail 'render of the candidate failed after 7 attempts'

flaky=$(make_fixture pf-flaky v0.8.0 "$RENDER_OK" "$STATUS_OK")
printf '2' > "$tmp/pf-flaky/render.fail"
pf "$inst" "$flaky"
[[ $rc == 0 && $(wc -c < "$tmp/pf-flaky/render.calls") -eq 3 ]]

export SHIFTGATE_CONFIG=/etc/test/services.yaml
pf "$inst" "$same"
unset SHIFTGATE_CONFIG
[[ $rc == 0 ]]
grep -qF -- '--config /etc/test/services.yaml render --dry-run' "$tmp/pf-inst/argv"
printf 'PASS: preflight passes on identical output and fails on render, state, pending, and exhausted retries\n'

# ------------------------------------------------------- version-change notifier
notify=$root/notify-version-change.sh
export FAKE_PANEWIRE_LOG=$tmp/panewire.log
STATUS_NOTIFY='[{"name":"at-api","state":{"generation":7}},{"name":"at-mcp","state":{"generation":3,"hold":{"digest":"sha256:x"}}},{"name":"ft-board","state":{"generation":9}}]'
old=$(make_fixture nt-old v0.7.0 '' "$STATUS_NOTIFY")
new=$(make_fixture nt-new v0.8.0 '' "$STATUS_NOTIFY")
broken=$(make_fixture nt-broken v0.8.0 '' '{not json')
before=$tmp/nt-before
reset_log() { : > "$FAKE_PANEWIRE_LOG"; }
emits() { grep -c '^emit ' "$FAKE_PANEWIRE_LOG" || true; }

# A change emits exactly one event: old -> new, and each named service's state.
reset_log
SHIFTGATE_INSTALLED=$old bash "$notify" pre auto_trader-design "$before"
[[ $(cat "$before") == v0.7.0 ]]
[[ $(emits) -eq 0 ]]
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" at-api at-mcp ft-board
[[ $(emits) -eq 1 ]]
grep -qF -- '--lane auto_trader-design --type info --event-id shiftgate-self-v0.8.0-' "$FAKE_PANEWIRE_LOG"
grep -qF -- '--text shiftgate v0.7.0 -> v0.8.0; at-api:ok, at-mcp:held, ft-board:ok' "$FAKE_PANEWIRE_LOG"

# Only the named services are summarised.
reset_log
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" at-api
[[ $(emits) -eq 1 ]]
grep -q -- '; at-api:ok$' "$FAKE_PANEWIRE_LOG"

# No change, no event.
reset_log
printf 'v0.8.0\n' > "$before"
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" at-api
[[ $(emits) -eq 0 ]]

# A failing panewire is logged and the unit still succeeds (exit 0).
reset_log
printf 'v0.7.0\n' > "$before"
FAKE_PANEWIRE_RC=1 SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$before" 2> "$tmp/nt.err"
[[ $(emits) -eq 1 ]]
grep -q 'panewire emit failed' "$tmp/nt.err"

# A missing before-file is logged, not guessed at.
reset_log
SHIFTGATE_INSTALLED=$new bash "$notify" post auto_trader-design "$tmp/none" 2> "$tmp/nt.err"
[[ $(emits) -eq 0 ]]
grep -q 'no version recorded' "$tmp/nt.err"

# A binary entry reports its own top-level pending state.
bin=$(make_fixture nt-bin v0.8.0 '' '[{"name":"shiftgate","kind":"binary","pending":{"op":"forward"}}]')
reset_log
printf 'v0.7.0\n' > "$before"
SHIFTGATE_INSTALLED=$bin bash "$notify" post auto_trader-design "$before" shiftgate
[[ $(emits) -eq 1 ]]
grep -q '; shiftgate:pending$' "$FAKE_PANEWIRE_LOG"

# An unreadable status still announces the change, as status unavailable.
reset_log
printf 'v0.7.0\n' > "$before"
SHIFTGATE_INSTALLED=$broken bash "$notify" post auto_trader-design "$before" at-api
[[ $(emits) -eq 1 ]]
grep -qF -- 'shiftgate v0.7.0 -> v0.8.0; status unavailable' "$FAKE_PANEWIRE_LOG"
printf 'PASS: notifier emits once on a change, nothing without one, and exits 0 when panewire fails\n'
