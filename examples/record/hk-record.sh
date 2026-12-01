#!/usr/bin/env bash
set -euo pipefail

tmp=$(mktemp)
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"

base_key=$(jq -er '
  (.deployed_at | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601
    | strftime("%Y%m%dT%H%M%SZ")) as $stamp
  | "deploy/\(.service)/\($stamp)"
' "$tmp")

key=$base_key
for ((offset = 0; offset < 60; offset++)); do
  if result=$(handoffkeep doc get "$key" 2>&1); then
    key=$(jq -nr --arg key "$base_key" --argjson offset "$((offset + 1))" '
      ($key | capture("^(?<prefix>deploy/.*/)(?<stamp>[0-9]{8}T[0-9]{6}Z)$")) as $parts
      | ($parts.stamp | strptime("%Y%m%dT%H%M%SZ") | mktime + $offset
        | gmtime | strftime("%Y%m%dT%H%M%SZ")) as $next
      | $parts.prefix + $next
    ')
  elif [[ $result == *not_found* ]]; then
    handoffkeep doc put --key "$key" --kind report --file "$tmp"
    exit
  else
    printf 'handoffkeep 문서 키를 확인하지 못했습니다: %s\n' "$result" >&2
    exit 1
  fi
done

printf '사용 가능한 배포 기록 키를 60초 범위에서 찾지 못했습니다.\n' >&2
exit 1
