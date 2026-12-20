#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
holder_pid=
cleanup() {
  if [[ -n $holder_pid ]]; then
    kill "$holder_pid" 2>/dev/null || true
    wait "$holder_pid" 2>/dev/null || true
  fi
  rm -rf -- "$tmp"
}
trap cleanup EXIT
mkdir -p "$tmp/bin" "$tmp/locks" "$tmp/store"
cat > "$tmp/bin/flock" <<'FAKE'
#!/usr/bin/env python3
import fcntl
import os
import subprocess
import sys
import time

args = sys.argv[1:]
timeout = None
busy_code = 1
nonblocking = False
while args and args[0].startswith("-"):
    option = args.pop(0)
    if option == "-w":
        timeout = float(args.pop(0))
    elif option == "-E":
        busy_code = int(args.pop(0))
    elif option == "-n":
        nonblocking = True
    elif option in ("-x", "-s"):
        pass
    else:
        raise SystemExit(2)
path = args.pop(0)
if not args:
    raise SystemExit(2)
fd = os.open(path, os.O_CREAT | os.O_RDWR, 0o600)
operation = fcntl.LOCK_EX | (fcntl.LOCK_NB if nonblocking or timeout is not None else 0)
deadline = None if timeout is None else time.monotonic() + timeout
while True:
    try:
        fcntl.flock(fd, operation)
        break
    except BlockingIOError:
        if nonblocking or (deadline is not None and time.monotonic() >= deadline):
            raise SystemExit(busy_code)
        time.sleep(0.01)
raise SystemExit(subprocess.run(args).returncode)
FAKE
chmod +x "$tmp/bin/flock"
cat > "$tmp/bin/handoffkeep" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail

calls=${FAKE_CALLS:?}
puts=${FAKE_PUTS:?}
store=${FAKE_STORE:?}
key_path=${3//\//_}
case "$1 $2" in
  'doc get')
    key=${3:?}
    printf 'get:%s\n' "$key" >> "$calls"
    if [[ -n ${FAKE_LOOKUP_ERROR:-} ]]; then
      printf '%s\n' "$FAKE_LOOKUP_ERROR" >&2
      exit 1
    fi
    if [[ ${FAKE_EXIST_ALL:-0} == 1 ]]; then
      jq -n --arg key "$key" --arg body 'occupied by a different record' '{key:$key,body:$body}'
      exit 0
    fi
    if [[ ${FAKE_EXISTING_DOC:-} == "$key" ]]; then
      if [[ -n ${FAKE_EXISTING_FILE:-} ]]; then
        jq -n --arg key "$key" --rawfile body "$FAKE_EXISTING_FILE" '{key:$key,body:$body}'
      else
        jq -n --arg key "$key" --arg body 'occupied by a different record' '{key:$key,body:$body}'
      fi
      exit 0
    fi
    if [[ -f $store/$key_path ]]; then
      jq -n --arg key "$key" --rawfile body "$store/$key_path" '{key:$key,body:$body}'
      exit 0
    fi
    if [[ ${FAKE_DELAY_KEY:-} == "$key" ]] && flock -n "${FAKE_LOCK_FILE:?}" true 2>/dev/null; then
      touch "$FAKE_BARRIER_DIR/$BASHPID"
      for _ in {1..200}; do
        [[ $(find "$FAKE_BARRIER_DIR" -type f | wc -l) -ge 2 ]] && break
        sleep 0.01
      done
      [[ $(find "$FAKE_BARRIER_DIR" -type f | wc -l) -ge 2 ]]
    fi
    printf 'handoffkeep: not_found\n' >&2
    exit 1
    ;;
  'doc put')
    shift 2
    key=
    file=
    while (($#)); do
      case "$1" in
        --key) key=${2:?}; shift 2 ;;
        --file) file=${2:?}; shift 2 ;;
        *) shift ;;
      esac
    done
    key_path=${key//\//_}
    printf 'put:%s\n' "$key" >> "$calls"
    printf '%s\n' "$key" >> "$puts"
    cp "$file" "$store/$key_path"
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
third=deploy/web/20261201T105323Z
export PATH="$tmp/bin:$PATH"
export FAKE_CALLS="$tmp/calls"
export FAKE_PUTS="$tmp/puts"
export FAKE_STORE="$tmp/store"
export SHIFTGATE_RECORD_LOCK_DIR="$tmp/locks"
export FAKE_LOCK_FILE="$tmp/locks/shiftgate-record-web.lock"
export FAKE_BARRIER_DIR="$tmp/barrier"
mkdir -p "$FAKE_BARRIER_DIR"
unset FAKE_EXIST_ALL FAKE_EXISTING_DOC FAKE_EXISTING_FILE FAKE_LOOKUP_ERROR

reset_logs() {
  : > "$FAKE_CALLS"
  : > "$FAKE_PUTS"
}

run_hook() {
  reset_logs
  bash "$root/hk-record.sh" < "$tmp/payload.json"
}

run_hook
[[ $(cat "$FAKE_CALLS") == "get:$base
put:$base" ]]
cmp -s "$tmp/payload.json" "$FAKE_STORE/deploy_web_20261201T105321Z"

export FAKE_EXISTING_DOC="$base"
run_hook
[[ $(cat "$FAKE_CALLS") == "get:$base
get:$next
put:$next" ]]

export FAKE_EXISTING_FILE="$tmp/payload.json"
run_hook
[[ $(cat "$FAKE_CALLS") == "get:$base" ]]
[[ ! -s "$FAKE_PUTS" ]]

unset FAKE_EXISTING_DOC FAKE_EXISTING_FILE
export FAKE_LOOKUP_ERROR='connection reset at /not_found'
if run_hook > "$tmp/error.stdout" 2> "$tmp/error.stderr"; then
  printf 'expected lookup failure to exit 1\n' >&2
  exit 1
else
  status=$?
  [[ $status == 1 ]]
fi
[[ $(cat "$FAKE_CALLS") == "get:$base" ]]
[[ ! -s "$FAKE_PUTS" ]]
unset FAKE_LOOKUP_ERROR

export FAKE_EXIST_ALL=1
if run_hook > "$tmp/all.stdout" 2> "$tmp/all.stderr"; then
  printf 'expected exhaustion to exit 1\n' >&2
  exit 1
else
  status=$?
  [[ $status == 1 ]]
fi
[[ $(grep -c '^get:' "$FAKE_CALLS") -eq 60 ]]
[[ ! -s "$FAKE_PUTS" ]]
grep -q '60초' "$tmp/all.stderr"
unset FAKE_EXIST_ALL

reset_logs
rm -f "$FAKE_STORE"/*
cat > "$tmp/payload-t.json" <<'JSON'
{"deployed_at":"2026-12-01T10:53:21Z","service":"web","record":"already here"}
JSON
cat > "$tmp/payload-t1.json" <<'JSON'
{"deployed_at":"2026-12-01T10:53:22Z","service":"web","record":"second deployment"}
JSON
printf '%s\n' 'occupied at T' > "$FAKE_STORE/deploy_web_20261201T105321Z"
export FAKE_DELAY_KEY="$next"
rm -f "$FAKE_BARRIER_DIR"/*
run_file() {
  bash "$root/hk-record.sh" < "$1" > "$2.stdout" 2> "$2.stderr"
}
run_file "$tmp/payload-t.json" "$tmp/run-t" &
pid_t=$!
run_file "$tmp/payload-t1.json" "$tmp/run-t1" &
pid_t1=$!
wait "$pid_t"
wait "$pid_t1"
[[ -f "$FAKE_STORE/deploy_web_20261201T105322Z" && -f "$FAKE_STORE/deploy_web_20261201T105323Z" ]] || {
  printf 'concurrent T/T+1 runs did not create three distinct keys\n' >&2
  exit 1
}
if cmp -s "$tmp/payload-t.json" "$FAKE_STORE/deploy_web_20261201T105322Z"; then
  cmp -s "$tmp/payload-t1.json" "$FAKE_STORE/deploy_web_20261201T105323Z" || {
    printf 'concurrent run bodies do not match their keys\n' >&2
    exit 1
  }
else
  cmp -s "$tmp/payload-t1.json" "$FAKE_STORE/deploy_web_20261201T105322Z" &&
    cmp -s "$tmp/payload-t.json" "$FAKE_STORE/deploy_web_20261201T105323Z" || {
    printf 'concurrent run bodies do not match their keys\n' >&2
    exit 1
  }
fi
[[ $(grep -c '^put:' "$FAKE_CALLS") -eq 2 ]]
[[ -f "$FAKE_STORE/deploy_web_20261201T105321Z" ]]
[[ $(find "$FAKE_STORE" -type f | wc -l) -eq 3 ]]
unset FAKE_DELAY_KEY

reset_logs
cat > "$tmp/binary-retry.json" <<'JSON'
{"deployed_at":"2026-12-01T10:53:24Z","service":"web","schema":"deploy-record/v0","source":"shiftgate follow op same-op","release":"v1.2.3","result":"success","included_prs":[]}
JSON
jq '.included_prs=["https://github.com/example/repo/pull/42"]' "$tmp/binary-retry.json" > "$tmp/binary-backfilled.json"
binary_doc=deploy/web/20261201T105324Z
export FAKE_EXISTING_DOC="$binary_doc"
export FAKE_EXISTING_FILE="$tmp/binary-backfilled.json"
bash "$root/hk-record.sh" < "$tmp/binary-retry.json"
[[ $(cat "$FAKE_CALLS") == "get:$binary_doc" ]]
[[ ! -s "$FAKE_PUTS" ]]
unset FAKE_EXISTING_DOC FAKE_EXISTING_FILE

lock_file=$SHIFTGATE_RECORD_LOCK_DIR/shiftgate-record-web.lock
flock -x "$lock_file" sleep 60 &
holder_pid=$!
for _ in {1..100}; do
  if ! flock -n "$lock_file" true 2>/dev/null; then
    break
  fi
  sleep 0.01
done
reset_logs
if bash "$root/hk-record.sh" < "$tmp/payload.json" > "$tmp/locked.stdout" 2> "$tmp/locked.stderr"; then
  printf 'expected lock timeout to exit 1\n' >&2
  exit 1
else
  status=$?
  [[ $status == 1 ]]
fi
kill "$holder_pid"
wait "$holder_pid" 2>/dev/null || true
holder_pid=
[[ ! -s "$FAKE_PUTS" ]]
grep -q '30초' "$tmp/locked.stderr"

printf 'PASS: key probing, idempotency, concurrent T/T+1, lookup failure, exhaustion, and lock timeout\n'
