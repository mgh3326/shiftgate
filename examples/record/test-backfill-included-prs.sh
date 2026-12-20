#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir -p "$tmp/bin"
cat > "$tmp/bin/handoffkeep" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
  'doc list')
    shift 2
    prefix=
    after=0
    while (($#)); do
      case "$1" in
        --prefix) prefix=${2:?}; shift 2 ;;
        --after-id) after=${2:?}; shift 2 ;;
        *) shift ;;
      esac
    done
    jq -cn --arg prefix "$prefix" --argjson after "$after" --slurpfile all "$FAKE_DOCS" '
      ($all[0] | map(select(.id > $after and (.key | startswith($prefix))) | .) | sort_by(.id)) as $rows
      | ($rows[:100]) as $page
      | {documents:[$page[] | del(.body)], next_after_id:(if ($rows|length) > 100 then $page[-1].id else null end)}'
    ;;
  'doc get')
    key=${3:?}
    jq -ce --arg key "$key" '.[] | select(.key == $key)' "$FAKE_DOCS"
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
    printf '%s\n' "$key" >> "$FAKE_PUTS"
    cp "$file" "$FAKE_WRITTEN"
    ;;
  *)
    printf 'unexpected handoffkeep command: %s\n' "$*" >&2
    exit 2
    ;;
esac
FAKE
cat > "$tmp/bin/gh" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE_GH_CALLS"
case "$*" in
  'api repos/example/repo')
    printf '{"default_branch":"main"}\n'
    ;;
  'api --paginate --slurp repos/example/repo/compare/'*)
    printf '[{"total_commits":1,"commits":[{"sha":"%040d"}]}]\n' 3
    ;;
  'api --paginate --slurp repos/example/repo/commits/'*'/pulls?per_page=100')
    printf '[[{"number":42,"merged_at":"2026-12-02T00:00:00Z","merge_commit_sha":"%040d","base":{"ref":"main"}},{"number":43,"merged_at":"2026-12-02T00:00:00Z","merge_commit_sha":"%040d","base":{"ref":"main"}}]]\n' 3 9
    ;;
  *)
    printf 'unexpected gh command: %s\n' "$*" >&2
    exit 2
    ;;
esac
FAKE
chmod +x "$tmp/bin/handoffkeep" "$tmp/bin/gh"
cat > "$tmp/docs.json" <<'JSON'
[
  {"id":100,"key":"deploy/web/20261201T100000Z","body":"{\"result\":\"success\",\"source\":\"shiftgate follow op prior\",\"release\":\"v1.0.0\",\"head_sha\":\"1111111111111111111111111111111111111111\",\"deployed_ref\":\"tool-v1.0.0@sha256:prior\",\"previous_ref\":null,\"included_prs\":[\"https://github.com/example/repo/pull/1\"]}"},
  {"id":2,"key":"deploy/web/20261201T103000Z","body":"{\"result\":\"failure\",\"source\":\"shiftgate deploy op failed\",\"release\":\"v1.1.0\",\"head_sha\":\"9999999999999999999999999999999999999999\",\"deployed_ref\":\"tool-v1.1.0@sha256:failed\",\"previous_ref\":\"tool-v1.0.0@sha256:prior\",\"included_prs\":[]}"},
  {"id":3,"key":"deploy/web/20261201T110000Z","body":"{\"result\":\"success\",\"source\":\"shiftgate follow op current\",\"release\":\"v1.2.0\",\"head_sha\":\"2222222222222222222222222222222222222222\",\"deployed_ref\":\"tool-v1.2.0@sha256:current\",\"previous_ref\":\"tool-v1.0.0@sha256:prior\",\"included_prs\":[]}"},
  {"id":4,"key":"deploy/web/20261201T120000Z","body":"{\"result\":\"success\",\"source\":\"shiftgate rollback op rollback\",\"release\":\"v1.0.0\",\"head_sha\":\"1111111111111111111111111111111111111111\",\"deployed_ref\":\"tool-v1.0.0@sha256:prior\",\"previous_ref\":\"tool-v1.2.0@sha256:current\",\"included_prs\":[]}"},
  {"id":6,"key":"deploy/web/2026-11-05T1957-v0.9.0","body":"# hand-written deploy note\nnot JSON"},
  {"id":5,"key":"deploy/web/20261201T130000Z","body":"{\"result\":\"success\",\"source\":\"shiftgate follow op container\",\"release\":null,\"head_sha\":\"3333333333333333333333333333333333333333\",\"deployed_ref\":\"image@sha256:container\",\"previous_ref\":\"image@sha256:old\",\"included_prs\":[]}"}
]
JSON
jq -c '
  .[0:1] + [range(6;106) as $id | {
    id:$id,
    key:("deploy/web/20261202T" + (("000000" + ($id|tostring))[-6:]) + "Z"),
    body:"{\"source\":\"manual\"}"
  }] + .[1:]
' "$tmp/docs.json" > "$tmp/docs.next.json"
mv "$tmp/docs.next.json" "$tmp/docs.json"
export PATH="$tmp/bin:$PATH"
export FAKE_DOCS="$tmp/docs.json"
export FAKE_PUTS="$tmp/puts"
export FAKE_WRITTEN="$tmp/written.json"
export FAKE_GH_CALLS="$tmp/gh-calls"
expected=$'deploy/web/20261201T103000Z\t0\t\ndeploy/web/20261201T110000Z\t1\thttps://github.com/example/repo/pull/42\ndeploy/web/20261201T120000Z\t0\t\ndeploy/web/20261201T130000Z\t0\t'
output=$(bash "$root/backfill-included-prs.sh" web example/repo)
[[ $output == "$expected" ]] || {
  printf 'unexpected dry-run output:\n%s\n' "$output" >&2
  exit 1
}
[[ ! -e $FAKE_PUTS ]] || {
  printf 'dry run wrote a handoffkeep document\n' >&2
  exit 1
}
grep -q 'compare/1111111111111111111111111111111111111111...2222222222222222222222222222222222222222' "$FAKE_GH_CALLS" || {
  printf 'backfill did not use previous_ref provenance for the compare base\n' >&2
  exit 1
}
bash "$root/backfill-included-prs.sh" --commit web example/repo > "$tmp/commit.out"
[[ $(cat "$FAKE_PUTS") == 'deploy/web/20261201T110000Z' ]]
[[ $(jq -r '.included_prs[0]' "$FAKE_WRITTEN") == 'https://github.com/example/repo/pull/42' ]]
printf 'PASS: metadata-only paged backfill uses successful previous_ref provenance, filters merge commits, and updates the same key\n'
