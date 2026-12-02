#!/usr/bin/env bash
# Prints the release tag of a shiftgate candidate on its own line.
#
# `shiftgate version` prints "shiftgate <tag>" (or "shiftgate dev" for a local
# build). The binary follow reads the tag from a line of its own
# (README, Following a release binary), so this wrapper is installed as the
# binaries[].version command of the self-follow config.
#
#   usage: release-version.sh <candidate>
set -euo pipefail

if (($# != 1)); then
  printf 'usage: release-version.sh <candidate>\n' >&2
  exit 2
fi

out=$("$1" version)
tag=
while read -r word; do
  if [[ $word =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    if [[ -n $tag && $tag != "$word" ]]; then
      printf 'release-version: %s printed conflicting tags %s and %s\n' "$1" "$tag" "$word" >&2
      exit 1
    fi
    tag=$word
  fi
done < <(printf '%s\n' "$out" | tr -s '[:space:]' '\n')

if [[ -z $tag ]]; then
  printf 'release-version: %s printed no release tag\n' "$1" >&2
  exit 1
fi
printf '%s\n' "$tag"
