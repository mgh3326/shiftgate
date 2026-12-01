#!/usr/bin/env bash
set -euo pipefail

tmp=$(mktemp)
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"

key=$(jq -er '
  (.deployed_at | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601
    | strftime("%Y%m%dT%H%M%SZ")) as $stamp
  | "deploy/\(.service)/\($stamp)"
' "$tmp")
handoffkeep doc put --key "$key" --kind report --file "$tmp"
