#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)

docker run --rm \
  --volume "$script_dir:/units:ro" \
  debian:12 \
  bash -euo pipefail -c '
    apt-get update -qq
    apt-get install -y -qq systemd
    install -d /etc/shiftgate/follow
    printf "TAG=main\n" > /etc/shiftgate/follow/web.env
    printf "#!/bin/sh\nexit 0\n" > /usr/local/bin/shiftgate
    printf "#!/bin/sh\nexit 0\n" > /usr/local/bin/shiftgate-notify
    chmod 0755 /usr/local/bin/shiftgate /usr/local/bin/shiftgate-notify
    install -m 0644 /units/*.service /etc/systemd/system/
    install -m 0644 /units/*.timer /etc/systemd/system/

    for unit in \
      shiftgate-follow@.service \
      shiftgate-follow@.timer \
      shiftgate-check.service \
      shiftgate-check.timer \
      shiftgate-prune.service \
      shiftgate-prune.timer \
      shiftgate-notify@.service \
      shiftgate-follow-self.service \
      shiftgate-follow-self.timer; do
      case "$unit" in
        shiftgate-follow@.service)
          instance=shiftgate-follow@web.service
          ;;
        shiftgate-follow@.timer)
          instance=shiftgate-follow@web.timer
          ;;
        shiftgate-notify@.service)
          instance=shiftgate-notify@web.service
          ;;
        *)
          instance=
          ;;
      esac
      verify_args=("/units/$unit")
      if [ -n "$instance" ]; then
        verify_args+=("$instance")
      fi
      output=$(systemd-analyze verify "${verify_args[@]}" 2>&1) || {
        printf "%s\n" "$output" >&2
        exit 1
      }
      if [ -n "$output" ]; then
        printf "%s\n" "$output" >&2
        exit 1
      fi
      printf "OK %s\n" "$unit"
    done
  '
