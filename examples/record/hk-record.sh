#!/usr/bin/env bash
set -euo pipefail

run_locked() {
  local tmp=$1
  local base_key key offset
  base_key=$(jq -er '
    (.deployed_at | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601
      | strftime("%Y%m%dT%H%M%SZ")) as $stamp
    | "deploy/\(.service)/\($stamp)"
  ' "$tmp")

  key=$base_key
  for ((offset = 0; offset < 60; offset++)); do
    if handoffkeep doc get "$key" > "$tmp.get" 2> "$tmp.err"; then
      if ! jq -erj '.body | select(type == "string")' "$tmp.get" > "$tmp.body"; then
        printf '기존 배포 기록의 본문을 읽지 못했습니다.\n' >&2
        return 1
      fi
      if cmp -s "$tmp.body" "$tmp"; then
        return 0
      fi
      # A backfill can enrich a release-binary record after handoffkeep
      # accepted it but before shiftgate received the acknowledgment. On retry,
      # preserve that enriched same-operation record instead of creating a
      # second timestamp key. Containers and unrelated records do not match.
      if jq -e --slurpfile incoming "$tmp" '
        . as $stored
        | $incoming[0] as $retry
        | $stored.release != null
          and ($stored.source | type == "string" and startswith("shiftgate "))
          and ($retry.included_prs == [])
          and ($stored.included_prs | type == "array" and length > 0)
          and (($stored | del(.included_prs)) == ($retry | del(.included_prs)))
      ' "$tmp.body" >/dev/null 2>&1; then
        return 0
      fi
      key=$(jq -nr --arg key "$base_key" --argjson offset "$((offset + 1))" '
        ($key | capture("^(?<prefix>deploy/.*/)(?<stamp>[0-9]{8}T[0-9]{6}Z)$")) as $parts
        | ($parts.stamp | strptime("%Y%m%dT%H%M%SZ") | mktime + $offset
          | gmtime | strftime("%Y%m%dT%H%M%SZ")) as $next
        | $parts.prefix + $next
      ')
    elif [[ $(<"$tmp.err") == 'handoffkeep: not_found' ]]; then
      handoffkeep doc put --key "$key" --kind report --file "$tmp"
      return
    else
      printf 'handoffkeep 문서 키를 확인하지 못했습니다: %s\n' "$(<"$tmp.err")" >&2
      return 1
    fi
  done

  printf '사용 가능한 배포 기록 키를 60초 범위에서 찾지 못했습니다.\n' >&2
  return 1
}

if [[ ${1:-} == --locked ]]; then
  run_locked "${2:?}"
  exit $?
fi

tmp=$(mktemp)
trap 'rm -f -- "$tmp" "$tmp.get" "$tmp.err" "$tmp.body"' EXIT
cat > "$tmp"

service=$(jq -er '.service' "$tmp")
lock_dir=${SHIFTGATE_RECORD_LOCK_DIR:-/run/lock}
lock_file=$lock_dir/shiftgate-record-$service.lock
if [[ ! -d $lock_dir ]]; then
  printf '배포 기록 잠금 디렉터리가 없습니다: %s\n' "$lock_dir" >&2
  exit 1
fi

if lock_output=$(flock -w 30 -E 75 "$lock_file" "$0" --locked "$tmp" 2>&1); then
  [[ -z $lock_output ]] || printf '%s\n' "$lock_output"
else
  status=$?
  if [[ $status == 75 ]]; then
    printf '30초 안에 배포 기록 잠금을 얻지 못했습니다.\n' >&2
  else
    printf '배포 기록 잠금을 얻지 못했습니다: %s\n' "$lock_output" >&2
  fi
  exit 1
fi
