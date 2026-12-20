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
printf '[]\n' > "$tmp/docs.json"
printf '[]\n' > "$tmp/provenance.json"
after=0
while :; do
  handoffkeep doc list --prefix "$prefix" --after-id "$after" > "$tmp/page.json"
  jq -e 'type == "object" and (.documents | type == "array")' "$tmp/page.json" >/dev/null || {
    printf 'handoffkeep doc list returned an unexpected page\n' >&2
    exit 1
  }
  jq -c --slurpfile prior "$tmp/docs.json" '$prior[0] + .documents' "$tmp/page.json" > "$tmp/docs.next.json"
  mv "$tmp/docs.next.json" "$tmp/docs.json"
  next=$(jq -r '.next_after_id // empty' "$tmp/page.json")
  [[ -n $next ]] || break
  [[ $next =~ ^[0-9]+$ && $next -gt $after ]] || {
    printf 'handoffkeep document pagination did not advance\n' >&2
    exit 1
  }
  after=$next
done

default_branch=$(gh api "repos/$repo" | jq -er '.default_branch | select(type == "string" and length > 0)')
while IFS= read -r key; do
  handoffkeep doc get "$key" > "$tmp/document.json"
  jq -er '.body | select(type == "string")' "$tmp/document.json" > "$tmp/record.json"
  # Older deploy records written by hand may have a body that is not a JSON
  # object (a note). They are not shiftgate records: skip them.
  jq -e 'type == "object"' "$tmp/record.json" >/dev/null 2>&1 || continue
  source=$(jq -r '.source // ""' "$tmp/record.json")
  if [[ $source == 'shiftgate '* ]] && jq -e '.included_prs == []' "$tmp/record.json" >/dev/null; then
    head=$(jq -r '.head_sha // empty' "$tmp/record.json")
    release=$(jq -r '.release // empty' "$tmp/record.json")
    result=$(jq -r '.result // empty' "$tmp/record.json")
    op=$(jq -r '(.source // "") | split(" ")[1] // ""' "$tmp/record.json")
    previous_ref=$(jq -r '.previous_ref // empty' "$tmp/record.json")
    if [[ $release == '' || $result != success || ( $op != follow && $op != deploy ) ]]; then
      printf '%s\t0\t\n' "$key"
    else
      base=$(jq -r --arg ref "$previous_ref" '[.[] | select(.deployed_ref == $ref and .head_sha != null)] | last | .head_sha // empty' "$tmp/provenance.json")
      if [[ -z $previous_ref || ! $base =~ ^[0-9a-fA-F]{40}$ || ! $head =~ ^[0-9a-fA-F]{40}$ ]]; then
        printf 'cannot backfill %s: previous_ref has no unambiguous successful release provenance\n' "$key" >&2
        printf '%s\t0\t\n' "$key"
      else
        compare="$tmp/compare.json"
        gh api --paginate --slurp "repos/$repo/compare/$base...$head?per_page=100" > "$compare"
        total=$(jq -er '.[0].total_commits | select(type == "number" and . >= 0)' "$compare")
        read_count=$(jq '[.[].commits[]?] | length' "$compare")
        if ((read_count != total)); then
          printf 'cannot backfill %s: compare response truncated (%s of %s commits)\n' "$key" "$read_count" "$total" >&2
          printf '%s\t0\t\n' "$key"
        else
          commit_shas=$(jq -c '[.[].commits[]?.sha] | unique' "$compare")
          : > "$tmp/pr-numbers"
          while IFS= read -r sha; do
            gh api --paginate --slurp "repos/$repo/commits/$sha/pulls?per_page=100" > "$tmp/pulls.json"
            jq -r --arg branch "$default_branch" --argjson commits "$commit_shas" \
              '[.[][]? | .merge_commit_sha as $merge | select(.merged_at != null and .base.ref == $branch and $merge != null and ($commits | index($merge)) != null) | .number] | .[]' \
              "$tmp/pulls.json" >> "$tmp/pr-numbers"
          done < <(jq -r '.[].commits[]?.sha' "$compare")
          prs=$(sort -nu "$tmp/pr-numbers" | jq -Rsc --arg repo "$repo" 'split("\n") | map(select(length > 0) | "https://github.com/\($repo)/pull/\(.)") | sort')
          count=$(jq 'length' <<<"$prs")
          printf '%s\t%s\t%s\n' "$key" "$count" "$(jq -r 'join(",")' <<<"$prs")"
          if ((commit)) && ((count > 0)); then
            jq --argjson prs "$prs" '.included_prs = $prs' "$tmp/record.json" > "$tmp/updated.json"
            handoffkeep doc put --key "$key" --kind report --file "$tmp/updated.json"
          fi
        fi
      fi
    fi
  fi

  # Only successful release-binary installs advance provenance. A failed
  # attempt never became the base; a successful rollback did.
  if jq -e '
    .result == "success" and .release != null and
    (.head_sha | type == "string" and test("^[0-9a-fA-F]{40}$")) and
    (.deployed_ref | type == "string" and length > 0) and
    ((.source // "") | startswith("shiftgate ")) and
    ((.source // "" | split(" ")[1]) as $op | $op == "follow" or $op == "deploy" or $op == "rollback")
  ' "$tmp/record.json" >/dev/null; then
    jq -c --slurpfile prior "$tmp/provenance.json" --arg key "$key" \
      '$prior[0] + [{deployed_ref:.deployed_ref,head_sha:.head_sha,key:$key}]' \
      "$tmp/record.json" > "$tmp/provenance.next.json"
    mv "$tmp/provenance.next.json" "$tmp/provenance.json"
  fi
done < <(jq -r '[.[] | select(.key | startswith($prefix))] | sort_by(.key) | .[].key' --arg prefix "$prefix" "$tmp/docs.json")
