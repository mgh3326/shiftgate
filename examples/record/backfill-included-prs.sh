#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'usage: %s [--commit] <service> <owner/repo>\n' "${0##*/}" >&2
}

commit=0
args=()
for arg in "$@"; do
  if [[ $arg == --commit ]]; then
    commit=1
  else
    args+=("$arg")
  fi
done
if ((${#args[@]} != 2)); then
  usage
  exit 2
fi
service=${args[0]}
repo=${args[1]}
[[ $service =~ ^[A-Za-z0-9._-]{1,128}$ && $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || {
  usage
  exit 2
}

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
prefix="deploy/$service/"
handoffkeep doc list --prefix "$prefix" > "$tmp/page.json"
jq -e 'type == "array"' "$tmp/page.json" >/dev/null || {
  printf 'handoffkeep doc list returned an unexpected response\n' >&2
  exit 1
}
jq -c '.' "$tmp/page.json" > "$tmp/docs.json"
after=$(jq -r '[.[] | .id // 0] | max // 0' "$tmp/page.json")
while [[ $(jq 'length' "$tmp/page.json") -eq 100 ]]; do
  handoffkeep doc list --prefix "$prefix" --after-id "$after" > "$tmp/page.json"
  jq -e 'type == "object" and (.documents | type == "array")' "$tmp/page.json" >/dev/null || {
    printf 'handoffkeep doc list returned an unexpected page\n' >&2
    exit 1
  }
  jq -c --slurpfile prior "$tmp/docs.json" '$prior[0] + .documents' "$tmp/page.json" > "$tmp/docs.next.json"
  mv "$tmp/docs.next.json" "$tmp/docs.json"
  next=$(jq -r '.next_after_id // ([.documents[].id] | max) // empty' "$tmp/page.json")
  [[ -n $next && $next -gt $after ]] || {
    printf 'handoffkeep document pagination did not advance\n' >&2
    exit 1
  }
  after=$next
done

default_branch=$(gh api "repos/$repo" | jq -er '.default_branch | select(type == "string" and length > 0)')
previous_head=
while IFS= read -r key; do
  body_file="$tmp/record.json"
  jq -er --arg key "$key" '.[] | select(.key == $key) | .body | select(type == "string")' "$tmp/docs.json" > "$body_file"
  source=$(jq -r '.source // ""' "$body_file")
  if [[ $source == 'shiftgate '* ]] && jq -e '.included_prs == []' "$body_file" >/dev/null; then
    head=$(jq -r '.head_sha // empty' "$body_file")
    if [[ -z $previous_head || ! $previous_head =~ ^[0-9a-fA-F]{40}$ || ! $head =~ ^[0-9a-fA-F]{40}$ ]]; then
      printf 'cannot backfill %s: previous or current head_sha is unknown\n' "$key" >&2
      printf '%s\t0\t\n' "$key"
    else
      compare="$tmp/compare.json"
      gh api --paginate --slurp "repos/$repo/compare/$previous_head...$head?per_page=100" > "$compare"
      total=$(jq -er '.[0].total_commits | select(type == "number" and . >= 0)' "$compare")
      read_count=$(jq '[.[].commits[]?] | length' "$compare")
      if ((read_count != total)); then
        printf 'cannot backfill %s: compare response truncated (%s of %s commits)\n' "$key" "$read_count" "$total" >&2
        printf '%s\t0\t\n' "$key"
        previous_head=$head
        continue
      fi

      : > "$tmp/pr-numbers"
      while IFS= read -r sha; do
        gh api --paginate --slurp "repos/$repo/commits/$sha/pulls?per_page=100" > "$tmp/pulls.json"
        jq -r --arg branch "$default_branch" '[.[][]? | select(.merged_at != null and .base.ref == $branch) | .number] | .[]' "$tmp/pulls.json" >> "$tmp/pr-numbers"
      done < <(jq -r '.[].commits[]?.sha' "$compare")
      prs=$(sort -nu "$tmp/pr-numbers" | jq -Rsc --arg repo "$repo" 'split("\n") | map(select(length > 0) | "https://github.com/\($repo)/pull/\(.)") | sort')
      count=$(jq 'length' <<<"$prs")
      printf '%s\t%s\t%s\n' "$key" "$count" "$(jq -r 'join(",")' <<<"$prs")"
      if ((commit)); then
        jq --argjson prs "$prs" '.included_prs = $prs' "$body_file" > "$tmp/updated.json"
        handoffkeep doc put --key "$key" --kind report --file "$tmp/updated.json"
      fi
    fi
  fi
  previous_head=$(jq -r '.head_sha // empty' "$body_file")
done < <(jq -r '[.[] | select(.key | startswith($prefix))] | sort_by(.key) | .[].key' --arg prefix "$prefix" "$tmp/docs.json")
