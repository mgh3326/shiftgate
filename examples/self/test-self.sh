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
