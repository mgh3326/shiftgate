#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir -p "$tmp/bin"
cat > "$tmp/bin/handoffkeep" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1 $2" == 'doc list' ]]; then
  cat "${FAKE_DOCS:?}"
elif [[ "$1 $2" == 'doc put' ]]; then
  printf '%s\n' "$*" >> "${FAKE_PUTS:?}"
  shift 2
  while (($#)); do
    case "$1" in
      --key) key=${2:?}; shift 2 ;;
      --file) file=${2:?}; shift 2 ;;
      *) shift ;;
    esac
  done
  cp "$file" "${FAKE_WRITTEN:?}"
else
  printf 'unexpected handoffkeep command: %s\n' "$*" >&2
  exit 2
fi
FAKE
cat > "$tmp/bin/gh" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  'api repos/example/repo')
    printf '{"default_branch":"main"}\n'
    ;;
  'api --paginate --slurp repos/example/repo/compare/'*)
    printf '[{"total_commits":2,"commits":[{"sha":"%040d"},{"sha":"%040d"}]}]\n' 1 2
    ;;
  'api --paginate --slurp repos/example/repo/commits/'*'/pulls?per_page=100')
    printf '[[{"number":42,"merged_at":"2026-12-02T00:00:00Z","base":{"ref":"main"}}]]\n'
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
  {"id":1,"key":"deploy/web/20261201T100000Z","body":"{\"head_sha\":\"1111111111111111111111111111111111111111\",\"included_prs\":[\"https://github.com/example/repo/pull/1\"],\"source\":\"shiftgate follow op one\"}"},
  {"id":2,"key":"deploy/web/20261201T110000Z","body":"{\"head_sha\":\"2222222222222222222222222222222222222222\",\"included_prs\":[],\"source\":\"shiftgate follow op two\"}"},
  {"id":3,"key":"deploy/web/20261201T120000Z","body":"{\"head_sha\":\"3333333333333333333333333333333333333333\",\"included_prs\":[],\"source\":\"manual\"}"}
]
JSON
export PATH="$tmp/bin:$PATH"
export FAKE_DOCS="$tmp/docs.json"
export FAKE_PUTS="$tmp/puts"
export FAKE_WRITTEN="$tmp/written.json"
output=$(bash "$root/backfill-included-prs.sh" web example/repo)
expected=$'deploy/web/20261201T110000Z\t1\thttps://github.com/example/repo/pull/42'
[[ $output == "$expected" ]] || {
  printf 'unexpected dry-run output:\n%s\n' "$output" >&2
  exit 1
}
[[ ! -e $FAKE_PUTS ]] || {
  printf 'dry run wrote a handoffkeep document\n' >&2
  exit 1
}
bash "$root/backfill-included-prs.sh" --commit web example/repo > "$tmp/commit.out"
[[ $(cat "$FAKE_PUTS") == 'doc put --key deploy/web/20261201T110000Z --kind report --file '* ]]
[[ $(jq -r '.included_prs[0]' "$FAKE_WRITTEN") == 'https://github.com/example/repo/pull/42' ]]
printf 'PASS: backfill dry run prints empty shiftgate records and writes nothing\n'
