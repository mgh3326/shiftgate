# Release-binary follow (design)

Status: design for hk 7696, decisions 564 A and 565 A. Implementation is split
into hk 7697 a/b/c (below). Nothing here is built yet.

`shiftgate follow` deploys containers behind HAProxy. Some server services are a
single binary run by systemd, with no traffic to flip:

| service | host | unit | binary layout | owner of the invariants |
|---|---|---|---|---|
| mergewake daemon | oci | systemd **user** unit `mergewake.service` of `opc`; `ExecStart=%h/.local/bin/mergewake-daemon` (a wrapper that execs the binary) | one file, `~/.local/bin/mergewake`, replaced in place; the wrapper is never touched | mergewake-design, hk:doc `policy/mergewake-deploy-invariants` (rows M1-M14) |
| panewire hub | oci | system unit `panewire-hub.service`, `User=opc`, `ExecStart=~/panewire-hub/bin/start.sh` | versioned files `bin/panewire-<sha>` and a symlink `bin/panewire-current` | panewire-design, hk:doc `findings/2026-12-01/panewire-hub-invariants-for-shiftgate` (rows H1-H12) |
| shiftgate | pi, oci | none: a CLI run by timers and by other deploy scripts (at-follow, hk-follow) | one file, `/usr/local/bin/shiftgate` | shiftgate-design (rows S1-S3) |

This document gives release-binary follow one state machine and one config shape
for all three. The owners' checks that only they can judge run as hooks.

## 1. Who runs it, and where state lives

A binary is followed by the user who owns it, from that user's config and state.
Nobody needs root to hold or roll back their own service.

| service | runs as | config | state_dir | scheduler | restart |
|---|---|---|---|---|---|
| mergewake | `opc` | `~opc/.config/shiftgate/binaries.yaml` | `~opc/.local/state/shiftgate` | opc user timer `shiftgate-follow@mergewake.timer` | `systemctl --user restart mergewake` |
| panewire hub | `opc` | the same file | the same | opc user timer `shiftgate-follow@panewire-hub.timer` | `sudo -n systemctl stop panewire-hub`, then `start` (two steps; H5 runs between them) |
| shiftgate | root | `/etc/shiftgate/services.yaml`, `binaries:` section | `/var/lib/shiftgate` | root timer `shiftgate-follow@shiftgate.timer` | none |

A config file may hold `services`, `binaries` or both. The `haproxy` block is
needed only when there is a blue-green service. Per-service locks, holds and
records live under that file's `state_dir`.

## 2. Which release is the candidate

Rule (M1, H1, and the same for shiftgate): the newest **published, non-draft,
non-prerelease** GitHub release `vX.Y.Z`; its tag commit has every
`require_status` context at `success`; its `SHA256SUMS` lists the configured
asset. Never older than what runs.

GitHub budget. Anonymous API reads are 60 per hour per IP, shared with
`follow.require_status` for containers (hk 7694) and every other tool on the
host. A follower ticking every minute must spend almost none:

1. `HEAD https://github.com/<owner>/<repo>/releases/latest` (a web URL, not the
   API; read 2026-12-01: `302`, `location: …/releases/tag/v0.5.622`). The tag is
   the last path element. Same as the installed version, or not newer: **done,
   no API call** (`up_to_date`).
2. A newer tag: download `SHA256SUMS` and, later, the asset from
   `https://github.com/<owner>/<repo>/releases/download/<tag>/…` (web, not API).
   An asset missing from `SHA256SUMS`: `waiting no_asset`.
3. One API call: `GET /repos/<owner>/<repo>/commits/<tag>/status`. Its `.sha` is the
   tag commit (`head_sha` of the record), and `.statuses` gives the latest
   state per context. A non-success verdict is stored as `gate` and asked again
   only after `recheck` (default 5m), exactly as in hk 7694.

The release's "latest" flag is GitHub's. A release published without
`deploy-ok` (mergewake publishes only after it; a failed run publishes
nothing) is not looked past: the follower waits, and never installs an older one.

## 3. Config

```yaml
binaries:
  - name: mergewake                       # [a-z][a-z0-9-]*; lock, state and record key
    github: mgh3326/mergewake
    asset: mergewake-linux-arm64          # literal, or a template with {version} and {tag}
    require_status: [deploy-ok]
    recheck: 5m
    version: ["{candidate}", "version"]   # must print exactly the tag on its first line
    layout:                               # one of the two
      file: /home/opc/.local/bin/mergewake          # replace this file in place
      # symlink: {dir: /home/opc/panewire-hub/bin, name: "panewire-{sha12}", link: panewire-current}
    keep: 3                               # previous binaries kept (file: <path>.prev-<tag>; symlink: old targets)
    unit: {name: mergewake.service, scope: user}   # scope user|system; shiftgate reads ActiveState and MainPID with systemctl show
    hooks:                                # every hook: argv, no shell; {candidate} {path} {tag} {previous_tag}; health also gets {pid} (the unit's MainPID)
      preflight:                                        # candidate runs against live data; nothing changed yet
        - ["{candidate}", "catalog", "list"]
        - ["{candidate}", "plan", "--grade", "B", "--t", "T2", "--role", "implementer", "--json"]
      gate: ["/usr/local/bin/panewire", "hub", "restart-gate"]   # 0 go, 3 wait, anything else = not now
      before_start: [["bash", "/home/opc/panewire-hub/bin/predeploy-dump.sh", "{tag}"]]  # after stop, before start
      ready: ["/usr/local/bin/panewire", "hub", "ready", "--timeout", "3m"]   # one-shot, after start, before the window; 0 = ready (bounded by its own timeout and by `timeout`)
      health: ["/home/opc/.local/bin/mergewake-health", "{pid}"]   # 0 = healthy; run each interval during the window
    stop: ["sudo", "-n", "systemctl", "stop", "panewire-hub"]      # optional; without it, `restart` is used
    start: ["sudo", "-n", "systemctl", "start", "panewire-hub"]
    restart: ["systemctl", "--user", "restart", "mergewake"]
    health_window: {duration: 3m, interval: 5s}    # every health run must pass; the first failure ends the window
    timeout: 30m                                   # whole run, hooks included
```

Validation refuses (exit 78): no layout or both; `stop` without `start`;
neither `restart` nor `stop`/`start` while `health` is set; `health` without `unit`; a relative path in
argv[0]; any secret-looking key. shiftgate never reads an env or credential
file. A hook that needs a secret runs the owner's own wrapper (for example
`hk-infisical run … -- bash pw-hub-mysqldump.sh`), and shiftgate does not
print hook output, only the hook name and rc.

## 4. Commands

| command | effect |
|---|---|
| `shiftgate follow <bin>` | one run of the state machine below |
| `shiftgate deploy <bin> --release vX.Y.Z` | the same run for a named release; it may be older (an explicit downgrade); it clears a hold on that tag |
| `shiftgate rollback <bin>` | install the newest kept previous binary through the same install, restart and health steps; holds the tag it left |
| `shiftgate recover <bin>` | resolve an intent left by a crash (table 2, row R) |
| `shiftgate hold <svc\|bin> --reason TEXT` / `unhold <svc\|bin>` | a person's hold: `follow` makes no change while it is set (M7). Containers get it too. |
| `shiftgate status [--json]` | binaries appear with `installed_tag`, `sha256`, `previous`, `hold`, `gate`, `last_op` |

## 5. State machine, and what each failure leaves (table 2)

The intent (`pending: {op_id, tag, phase, previous}`) is written to
`state.json` before the first side effect and updated at each phase. That makes
every step recoverable after a crash.

| # | step | side effects so far | on failure: undone | exit | hold? | record | notice |
|---|---|---|---|---|---|---|---|
| 0 | lock (per binary), read state; an intent present → stop | none | — | 3 | — | no | OnFailure unit |
| 1 | hold set by a person → stop | none | — | 0 (`held`) | — | no | no |
| 2 | resolve candidate (section 2); not newer → stop | none | — | 0 (`up_to_date` / `waiting <reason>`) | no | no | no |
| 3 | download asset to `state_dir/<bin>/dl/<tag>`, verify against `SHA256SUMS` (M2, H1) | a file in state_dir | file removed | 1 | no (host-side; retried next tick) | no | OnFailure |
| 4 | `version` prints the tag (M3, H1) | the same | file removed | 1 | **yes** `bad_version` | yes, failure | OnFailure |
| 5 | `preflight` hooks (H2) | the same | file removed | 1 | **yes** `preflight_failed` | yes, failure | OnFailure |
| 6 | `gate` hook (H3, H4): 3 = wait; other non-zero = not now | the same | — (file kept for the next tick) | 0 (`waiting gate`) / 1 | no | no | only on non-zero other than 3 |
| 7 | write intent `phase: installing`; keep previous (M5, H11); place the candidate (file: write `<path>.new` in the same directory, chmod, `restorecon` if SELinux is on (H6), rename over `<path>` (M6); symlink: install `<dir>/<name>`, label, nothing switched yet) | previous kept; new file placed | file layout: rename previous back; symlink: remove the new file | 3 if the undo fails, else 1 | yes `install_failed` | yes, failure | OnFailure |
| 8 | `stop` (when set); `before_start` hooks (H5); switch the symlink; `start` — or `restart` (M8) | **service restarted on the new binary** | rollback (step 10) | — | — | — | — |
| 9 | `ready` hook once, if set (H8's six-in-a-row, H9's nodes back): non-zero = unhealthy. Then the health window (M8, M9, H8): the unit stays `active` with one MainPID for the whole window (core), and the `health` hook passes every interval | the same | rollback (step 10) | — | — | — | — |
| 10 | rollback on failure in 8 or 9 (M10, H11): put the previous binary back (rename / symlink), restart, run the health window once more on it | previous restored | — | 1 if the previous is healthy | **yes** `health_failed` | yes, failure, `failed_step` named | OnFailure (one) |
| 10b | the previous also fails health (M11) | both tried | nothing more; no loop | 3 | yes | yes, failure | OnFailure (one) |
| 11 | success: clear intent, commit `installed_tag`, prune kept files beyond `keep` | done | — | 0 (`deployed`) | no | yes, success (M12, H12) | none (M13) |
| R | `recover` with an intent: `phase` ≤ 7 → undo as in 7, hold the tag `interrupted`; phase 8-10 → step 10 (rollback, health) | — | — | 0 / 1 / 3 as above | yes `interrupted` | yes | — |

Exit 1 means: **the previous binary is what runs**. Exit 3 means a person must
look: `shiftgate status <bin>` names the phase, and `recover` acts on it. This is
the same meaning as for containers, and unlike `render` it always has an intent
for `recover` to act on.

## 6. The merged invariant table

**core** = shiftgate enforces it for every binary. **hook** = the owner's
command, run by shiftgate at the named step; shiftgate judges only its rc.

| id | invariant | step | core / hook | for |
|---|---|---|---|---|
| M1, H1 | only a published release with `deploy-ok` (and, for the hub, `ci-ok`) on its tag commit | 2 | core (`require_status`) | all |
| M2, H1 | bytes installed = bytes released (`SHA256SUMS`) | 3, and re-hashed after placement | core | all |
| M3, H1 | the candidate runs and prints its tag | 4 | core (`version`) | all |
| M4 | never older, never the same again; older only by explicit `deploy --release` | 2 | core | all |
| M5, H11 | previous binary kept for rollback | 7 | core (`keep`) | all |
| M6 | atomic install; touch only the binary (never the wrapper, config or state) | 7 | core (`layout`; the wrapper is outside `file:`) | all |
| M7 | one deploy at a time; a person's hold stops it | 0, 1 | core (lock, `hold`) | all |
| M8 | the restart reaches the new process (MainPID argv is the daemon, not the wrapper) | 9 | hook (`health` gets `{pid}`) | mergewake |
| M9 | 3-minute health window: same MainPID, no ERROR rows from the new PID, one `hk change sync run` with `errors:0` | 9 | hook (`health`); window length core | mergewake |
| M10, H11 | unhealthy → automatic rollback | 10 | core | all |
| M11 | a failing rollback is a person's job; no loop | 10b | core (exit 3, hold, one notice) | all |
| M12, H12 | every attempt leaves a deploy-record/v0 in hk | 4-11 | core (the `record` hook of PR #14) | all |
| M13 | no notice for a normal deploy | 11 | core | all |
| M14 | no secrets read or printed | all | core (no env reads; hook output not printed) | all |
| H2 | the candidate works against live data before anything changes (`catalog list`, `plan`) | 5 | hook (`preflight`) | hub |
| H3 | no node mid-landing a hub spawn | 6 | hook (`gate`: `panewire hub restart-gate`, panewire hk 7700) | hub |
| H4 | no live reviewer job loses its result | 6 | hook (the same `gate`) | hub |
| H5 | a non-empty MySQL dump after stop, before start | 8 | hook (`before_start`: panewire's `bin/predeploy-dump.sh {tag}`, panewire hk 7728) | hub |
| H6 | SELinux label `bin_t` on the placed file | 7 | core (`restorecon` when SELinux is enabled, then check the label) | all on oci |
| H7 | migrations apply once, at start, additive | 8 | not shiftgate's: the hub does it; a non-additive one is held by its design session (`hold`) | hub |
| H8 | `is-active` and `/healthz` for 6 checks 5 s apart within 2 min | 9 | hook (`ready`: `panewire hub ready`, panewire hk 7728); then `health` = `/healthz` only, every interval; `is-active` core | hub |
| H9 | placement ADMITTED with the expected hosts back within 3 min | 9 | hook (`ready`, the same command) | hub |
| H10 | ERROR line count recorded | 11 | hook output is not printed, so this moves to the hub's own log; the record's `failed_step` covers failures | hub |
| S1 | a new shiftgate binary renders byte-identical HAProxy config and reads the same state as the running one, with no op pending | 5 | hook (`preflight`: `examples/self/preflight.sh {candidate}`, the check run by hand on 2026-12-01 for v0.3.0 and v0.4.0) | shiftgate |
| S2 | the running process is never the one being replaced mid-flip | 0 | core: the self-follow takes the host lock, so no deploy, render or prune of any service runs meanwhile | shiftgate |
| S3 | on the pi, the trading host, self-follow is enabled only with auto_trader-design's agreement, and that lane can hold it | — | process (hk 7701) | shiftgate |

## 7. Implementation split (hk 7697)

PR #15, a small change, needed four review rounds because the brief did not
settle what a partial side effect leaves. Each slice below names its rows of
table 2 and table 6 in its brief.

- **7697a: resolve, verify, place, intent, hold, record. No restart.**
  Steps 0-7, 11, R; `hold`/`unhold` for binaries and containers; `status`.
  Tracer: shiftgate's own binary into a temp `file:` layout in tests, with a
  fake GitHub web and API server. Grade A+, T3.
- **7697b: restart, health window, automatic rollback, `preflight` and `gate` hooks.**
  Steps 5, 6, 8-10b, including the one-shot `ready` hook. Tracer: a fake unit command in tests; then mergewake (hk 7698). Grade A+, T3.
- **7697c: `symlink` layout, `stop`/`start` split, `before_start` hook, SELinux.**
  Tracer: the hub (hk 7699, after panewire hk 7700). Grade A, T3.

hk 7701 (shiftgate's own binary) needs 7697a and the S1 preflight. panewire-design
offered panewire's node executor (hk 7676) for this binary instead. Which one
installs shiftgate on the pi and oci is decided at hk 7701, when both exist.
