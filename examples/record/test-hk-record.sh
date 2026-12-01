#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/bin"
cat > "$tmp/bin/handoffkeep" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail

calls=${FAKE_CALLS:?}
puts=${FAKE_PUTS:?}
case "$1 $2" in
  'doc get')
    key=${3:?}
    printf 'get:%s\n' "$key" >> "$calls"
    if [[ ${FAKE_EXIST_ALL:-0} == 1 || ${FAKE_EXISTING_KEY:-} == "$key" ]]; then
      printf '{"key":"%s"}\n' "$key"
      exit 0
    fi
    printf 'handoffkeep: not_found\n' >&2
    exit 1
    ;;
  'doc put')
    shift 2
    key=
    while (($#)); do
      case "$1" in
        --key) key=${2:?}; shift 2 ;;
        --file) file=${2:?}; shift 2 ;;
        *) shift ;;
      esac
    done
    printf 'put:%s\n' "$key" >> "$calls"
    cat "$file" > "$puts"
    ;;
  *)
    printf 'unexpected command: %s %s\n' "$1" "$2" >&2
    exit 2
    ;;
esac
FAKE
chmod +x "$tmp/bin/handoffkeep"

cat > "$tmp/payload.json" <<'JSON'
{"deployed_at":"2026-12-01T10:53:21.123456Z","service":"web"}
JSON

base=deploy/web/20261201T105321Z
next=deploy/web/20261201T105322Z
export PATH="$tmp/bin:$PATH"
export FAKE_CALLS="$tmp/calls"
export FAKE_PUTS="$tmp/puts"

run_hook() {
  : > "$FAKE_CALLS"
  : > "$FAKE_PUTS"
  env FAKE_EXISTING_KEY="${FAKE_EXISTING_KEY:-}" \
    FAKE_EXIST_ALL="${FAKE_EXIST_ALL:-0}" \
    bash "$root/hk-record.sh" < "$tmp/payload.json"
}

run_hook
[[ $(cat "$FAKE_CALLS") == "get:$base
put:$base" ]]
[[ $(cat "$FAKE_PUTS") == '{"deployed_at":"2026-12-01T10:53:21.123456Z","service":"web"}' ]]

export FAKE_EXISTING_KEY="$base"
run_hook
[[ $(cat "$FAKE_CALLS") == "get:$base
get:$next
put:$next" ]]

export FAKE_EXIST_ALL=1
if run_hook > "$tmp/all.stdout" 2> "$tmp/all.stderr"; then
  printf 'expected exhaustion to exit 1\n' >&2
  exit 1
else
  status=$?
  [[ $status == 1 ]]
fi
[[ $(wc -l < "$FAKE_CALLS") -eq 60 ]]
[[ ! -s "$FAKE_PUTS" ]]
grep -q '60초' "$tmp/all.stderr"

printf 'PASS: free key, collision increment, and 60 occupied keys\n'
