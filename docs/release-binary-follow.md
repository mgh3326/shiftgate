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

Two entries, one per layout, as they would stand in `~opc/.config/shiftgate/binaries.yaml`:

```yaml
binaries:
  - name: mergewake                       # [a-z][a-z0-9-]*; lock, state and record key
    github: mgh3326/mergewake
    asset: mergewake-linux-arm64          # literal, or a template with {tag}
    require_status: [deploy-ok]
    recheck: 5m
    version: ["{candidate}", "version"]   # must print exactly the tag on its first line
    layout: {file: /home/opc/.local/bin/mergewake}   # replaced in place; the wrapper beside it is never touched
    keep: 3                               # kept as <path>.prev-<tag>-<sha8>
    unit: {name: mergewake.service, scope: user}     # scope user|system; ActiveState and MainPID via systemctl show
    restart: ["/usr/bin/systemctl", "--user", "restart", "mergewake"]
    hooks:
      ready: ["/home/opc/.local/bin/mergewake-health", "--ready", "{unit}"]  # M8: polls ActiveState and the current MainPID itself (active within 10 s, MainPID argv is the daemon within 15 s)
      health: ["/home/opc/.local/bin/mergewake-health", "{pid}"]            # M9, every interval
    health_window: {duration: 3m, interval: 5s}
    timeout: 15m

  - name: panewire-hub
    github: mgh3326/panewire
    asset: "panewire_{tag}_linux_arm64"
    require_status: [ci-ok, deploy-ok]
    version: ["{candidate}", "--version"]
    layout: {symlink: {dir: /home/opc/panewire-hub/bin, name: "panewire-{sha8}", link: panewire-current}}
    keep: 3                               # old symlink targets kept
    unit: {name: panewire-hub.service, scope: system}
    stop: ["/usr/bin/sudo", "-n", "/usr/bin/systemctl", "stop", "panewire-hub"]
    start: ["/usr/bin/sudo", "-n", "/usr/bin/systemctl", "start", "panewire-hub"]
    hooks:
      preflight:                          # H2: the candidate against live data; nothing changed yet
        - ["{candidate}", "catalog", "list"]
        - ["{candidate}", "plan", "--grade", "B", "--t", "T2", "--role", "implementer", "--json"]
      gate: ["/usr/local/bin/panewire", "hub", "restart-gate", "--json", "--operation", "{op_id}", "--phase", "{gate_phase}"]  # H3, H4: early check read-only, locked check binds the incumbent to {op_id} (panewire v0.0.939+)
      before_start: [["/home/opc/panewire-hub/bin/predeploy-dump.sh", "{tag}", "{op_id}"]]  # H5: pins the cohort of the instance the gate bound to {op_id}; dump and inbox copy, both or fail
      ready: ["/usr/local/bin/panewire", "hub", "ready", "--timeout", "3m", "--operation", "{op_id}", "--phase", "{phase}"]    # H8 six in a row, H9 nodes back, for the same operation
      health: ["/usr/bin/curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:9377/healthz"]
      after_ready: ["/home/opc/panewire-hub/bin/postdeploy-errors.sh", "{tag}"]  # H10: runs right after ready (the H9 gate); waits 20 s, stores the count itself
    health_window: {duration: 2m, interval: 5s}
    timeout: 45m
```

Hooks are argv, run directly (no shell). Placeholders: `{candidate}` (the
downloaded file), `{path}` (the installed path), `{tag}`, `{previous_tag}`,
`{sha8}`/`{sha12}` (tag commit), `{op_id}` (the intent's operation id, stable across replay and `recover`), `{phase}` (`forward`, or `rollback` in step 10), `{unit}` (the unit name) for `ready`, `{gate_phase}` for `gate` (`early` in step 6, `locked` in step 8; the early check must be read-only), and `{pid}` for `health`: the MainPID shiftgate pins before `ready` and checks again after it and through the window.

| hook | step | rc 0 | rc 3 | other rc |
|---|---|---|---|---|
| `preflight` (list) | 5 | next | — | the candidate is bad: hold |
| `gate` | 6 (early) and 8 (authoritative, under the host lock, right before stop) | go | wait (no change; next tick) | not now (no change, no hold; exit 1, one notice) |
| `before_start` (list) | 8 | next | — | treated as a failed start: rollback (10) |
| `ready` | 9, and again in 10 | next | — | unhealthy: rollback (10) |
| `after_ready` | 9, right after `ready` | — | — | logged in `swaps.log` warnings; never rolls back |
| `health` | 9, every interval, and again in 10 | pass | — | unhealthy: rollback (10) |

Validation refuses (exit 78): no layout or both; `stop` without `start`; both
`restart` and `stop`; `ready`/`health` without `unit`; a relative argv[0]; any
secret-looking key. shiftgate never reads an env or credential file. A hook
that needs a secret is the owner's own wrapper (for example
`predeploy-dump.sh`, which runs `hk-infisical run … -- bash pw-hub-mysqldump.sh`).
shiftgate does not print hook output, only the hook name and rc.

**Record.** Each attempt from step 4 on gives the `record` hook of PR #14 one
deploy-record/v0 with the same 15 keys: `service` = name; `target` = `record.target`;
`head_sha` = the tag commit (`.sha` of the status call); `deployed_ref` =
`<asset>@sha256:<sum>`; `previous_ref` = `<previous asset>@sha256:<previous sum>`
or the local reference described in the filesystem contract (M12); `release` =
the tag; `source` = `shiftgate <op> op <op_id>`; `result`, `failed_step`,
`failed_step_name` from table 2; `job_id`, `approval_ref` null; `included_prs`
follows the rule below.
For a release-binary record, `included_prs` is the sorted, unique list of
GitHub pull request URLs whose merge commits are in the GitHub comparison from
the previously installed tag commit to `head_sha`, and whose base is the
repository's default branch. A rollback lists no PRs. The first install, an
unknown previous commit, an unreadable or truncated GitHub response, or a
lookup timeout sends `[]` and logs one reason; it does not change the deploy
result. The lookup shares the configured record-hook timeout. Container
records continue to send `[]`.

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

The intent (`pending: {op_id, tag, phase, previous, rollback_step}`) is written
to `state.json` (atomic write, fsync) before the first side effect and updated
at each phase. Every crash therefore leaves a phase for `recover`.

**Locks.** Step 0 takes the binary's lock. From step 6 on, the run also holds
the host lock of the config's `state_dir` exclusively (M7). So two binaries of
one owner never deploy at once. On a host where the binary is shiftgate itself (root's config), no container
deploy, render or prune under root's `state_dir` runs meanwhile (S2). Other
owners' runs need no shared lock with it: opc's follows of mergewake or the hub
execute `/usr/local/bin/shiftgate`, but the switch is a rename, so a running
process keeps the old inode, and those runs touch no HAProxy and no container.
Containers and binaries under different `state_dir`s do not share a lock:
nothing in the mergewake daemon or the hub depends on a container flip.

**Replay.** Every action from step 7 on is idempotent and checked before it is
taken. The previous binary is kept by **copy** (`<path>.prev-<tag>-<sha8>`, or the old
symlink target), never moved. A restore writes a private work file from that copy, gives it the SELinux context of
the final path (as in step 7), renames it over `<path>`, and verifies the final
path's context. Before any switch or restore, shiftgate compares the installed
file's sha256 and context (or the link's target) with what the step wants; if
both already match, the action is skipped.

Staging records in the intent whether this operation **created** the staged
target. A symlink target that already exists (for example the kept binary that
`rollback` re-installs) is verified by sha256 and reused. Cleanup removes a
target only if this operation created it and the link does not point to it. A crash at any point therefore
leaves a phase that `recover` can repeat safely.

| # | step | side effects so far | on failure: undone | exit | hold? | record | notice |
|---|---|---|---|---|---|---|---|
| 0 | binary lock; read state. An intent present → stop | none | — | 3 | — | no | OnFailure unit |
| 1 | a person's hold → stop | none | — | 0 (`held`) | — | no | no |
| 2 | resolve the candidate (section 2); not newer → stop | none | — | 0 (`up_to_date` / `waiting <reason>`) | no | no | no |
| 3 | download to `state_dir/<bin>/dl/<tag>`; verify against `SHA256SUMS` (M2, H1) | a file in state_dir | file removed | 1 | no (host-side; retried next tick) | no | OnFailure |
| 4 | `version` prints the tag (M3, H1) | the same | file removed | 1 | **yes** `bad_version` | failure | OnFailure |
| 5 | `preflight` hooks (H2) | the same | file removed | 1 | **yes** `preflight_failed` | failure | OnFailure |
| 6 | host lock; early `gate` (H3, H4), to avoid staging while busy | the same | file kept for the next tick | 0 (`waiting gate`) on 3; 1 on other | no | no | only on rc other than 0/3 |
| 7 | intent `phase: staging`; copy the previous binary to its kept name (M5, H11); stage the candidate without switching anything (file: a private work file in the same directory, chmod, SELinux context of the final path (H6); symlink: `<dir>/<name>`, context); re-hash the staged file (M2) | kept copy; staged file | staged file removed; intent cleared | 1 | **yes** `stage_failed` | failure | OnFailure |
| 8 | intent `phase: starting`; authoritative `gate` (rc 3 or other → remove the staged file, clear the intent, exit as in 6: nothing was switched); `stop` (when set); `before_start` hooks (H5); switch (rename the private work file over `<path>` (M6), or switch the symlink); verify the final path's context (H6); `start` — or `restart` | **service restarted on the new binary** | on success: step 9, or straight to step 11 when the binary has no `unit` (shiftgate itself: nothing to restart; the `version` check of step 4 is re-run on the final path instead, and a failure there restores the previous file as in step 10 and exits 1). On failure after the switch: step 10. On failure before it (nothing switched): `start` the unchanged service if it was stopped, then run step 10's `ready` and window on it without any switch. Both pass: remove the staged file, clear the intent, exit 1, hold `start_failed`. They fail: 10b (exit 3, intent kept). The start fails: 10c (`rollback_start`, exit 3) | from 10 | from 10 | from 10 | from 10 |
| 9 | intent `phase: verifying`; wait (bounded, 10 s) for a non-zero MainPID and pin it; `ready` once (M8, H8, H9); the MainPID must still be the pinned one (`exec` keeps the PID, so a different PID means the unit restarted, which is a failure); `after_ready` (H10); the window: the unit stays `active` with the pinned MainPID (core) and `health {pid}` passes every interval (M9, H8) | the same | on success: step 11. On failure: step 10 | from 10 | from 10 | from 10 | from 10 |
| 10 | intent `phase: rolling_back`, `rollback_step` updated before each action: restore the previous binary from its kept copy (or switch the symlink back), `stop`+`start` or `restart`, then `ready` and the window on it (M10, H11). On success: one atomic state write (the hold, the previous tag back as `installed_tag`, intent `phase: rollback_finalizing` holding the failure record payload); the `record` hook with that payload (kept for retry on failure, as in 11b); clear the intent; exit 1 | previous restored | — | 1 | **yes** `health_failed` or `start_failed` | failure, `failed_step` = the step of 8/9 that failed | OnFailure (one) |
| 10b | in 10, the previous fails `ready` or the window (M11) | both tried | nothing more; no loop; intent kept | 3 | yes | failure, `failed_step: rollback_health` | OnFailure (one) |
| 10c | in 10, restoring the previous, or its stop/start/restart, fails | partial | nothing more; intent kept with the failed `rollback_step` | 3 | yes | failure, `failed_step: rollback_<restore\|stop\|start\|restart>` | OnFailure (one) |
| 11 | success. (a) one atomic state write: `installed_tag`, its asset and sum, intent `phase: finalizing` holding the complete record payload (with `deployed_at` and `source`). (b) `record` hook with that saved payload. If the hook fails, the payload is kept as `state_dir/<bin>/records/<op_id>.json` (the result stays success, PR #14), and every later run of this binary first retries its kept payloads, deleting each one its hook accepts. (c) clear the intent. (d) prune kept files beyond `keep` (errors logged only) | done | — | 0 (`deployed`) | no | success (M12, H12) | none (M13) |
| R | `recover <bin>` with an intent: `staging` → remove the staged file, clear, hold `interrupted`, exit 1; `starting` before the switch → the same as a failure before the switch in step 8 (start if stopped, then step 10's `ready` and window with no switch; then as `staging`, or 10b/10c); `starting` after the switch, or `verifying` → step 10; `rolling_back` → repeat step 10 from `rollback_step` (each action checked first, see Replay); `rollback_finalizing` → run 10's finish (record with the saved payload, clear the intent) and exit 1; `finalizing` → run 11b-d with the **saved** payload, exit 0 | — | — | as the step it runs | as that step | yes | as that step |

A replayed record is byte-identical to the first one. A record hook must
therefore treat an existing key whose body equals the payload as success; that
is part of hk 7721's rollout check for `examples/record/hk-record.sh`.

Exit 1 means: **the previous binary is what runs**. Exit 3 means a person must
look: `shiftgate status <bin>` names the phase and the failed rollback step,
and `recover` acts on it. This matches the container meaning. Unlike `render`,
an exit 3 here always leaves an intent for `recover` to act on.

### Filesystem contract

This contract covers the unitless `layout.file` path. The operator provisions
`state_dir` and controls writes to it and the install directory. Recovery
requires the layout and its parent chain to stay available for an open intent.
It returns exit 3 if the configured path differs from the intent or it
cannot identify the files needed to undo the switch.

- **A — Install path.** Config load requires an absolute, clean path without
  a `..` component, a symlink in its parent chain, or a basename over 200
  bytes. Path validation failures return 78. Step 8 checks the parent
  again before rename. If it changed, shiftgate removes its own staging
  file, returns exit 1 with `install directory changed during the run`,
  and sets no hold. The owner controls writes between the check and rename.
- **B — File names.** Kept copies use `<path>.prev-<tag>-<sha8>` where
  `sha8` is the first eight hex digits of the file checksum. Work files
  use `.<base8>.<opid8>.<kind>` in the install directory. `base8` is
  the first eight hex digits of SHA-256 of the basename. `opid8` is the
  first eight digits of the operation ID. The kinds are `stage`,
  `restore`, and `backup`. Private names are under 32 bytes. Binary
  configs must have distinct paths and avoid other binaries' kept and
  private work names.
- **C — File ownership.** Shiftgate journals each private name before
  creating it with `O_EXCL`. It saves the device and inode before
  writing bytes. Completion records that the bytes, mode, owner,
  context and fsync are finished. The private stage or restore file
  renames directly over the installed file. A crash before the inode
  is recorded leaves the private name in the diagnostic. The same
  operation may recreate its reserved stage during recovery. An
  occupied foreign kept path returns exit 1 with its path and sets
  no hold. Kept files are published with Linux
  `renameat2(RENAME_NOREPLACE)` or a link and unlink on other platforms.
  Creation, publication, rename, cleanup and directory fsync use the
  install directory handle opened at step 7. The directory is synced
  before advancing or clearing a rename-dependent intent, including
  when recovery sees the restored bytes already present.
- **D — Journal durability.** Configs with binaries require an existing
  `state_dir`. Shiftgate syncs this directory before saving the journal
  and syncs the state file and its per-binary directory on atomic
  publication. Provisioning and durability above `state_dir` belong
  to the operator.
- **E — Layout identity.** The intent stores `layout.file`. Recovery
  checks it before touching files for the operation.
- **F — Installed drift.** Follow verifies a tracked executable against
  its recorded SHA-256 before querying GitHub or reporting `up_to_date`.
  A missing or changed file returns exit 1 with `drift` and preserves
  state and backups.
- **G — Adopted records.** When the previous file was adopted and has no
  release asset metadata, `previous_ref` is
  `local:<kept copy basename>@sha256:<sum>`.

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
| M6 | atomic install; touch only the binary (never the wrapper, config or state) | 7 (stage), 8 (the rename or link switch) | core (`layout`; the wrapper is outside `file:`) | all |
| M7 | one deploy at a time; a person's hold stops it | 0, 1, 7-11 | core (binary lock; the `state_dir` host lock in 7-11; `hold`) | all |
| M8 | the restart reaches the new process: active within 10 s, MainPID argv is the daemon within 15 s | 9, and 10 for the previous | hook (`ready`: `mergewake-health --ready {unit}`; it polls the unit itself); core then pins the MainPID | mergewake |
| M9 | 3-minute health window: same MainPID, no ERROR rows from the new PID, one `hk change sync run` with `errors:0` | 9, and 10 | hook (`health`: `mergewake-health {pid}`, a script mergewake-design ships); same MainPID and window length core | mergewake |
| M10, H11 | unhealthy → automatic rollback | 10 | core | all |
| M11 | a failing rollback is a person's job; no loop | 10b | core (exit 3, hold, one notice) | all |
| M12, H12 | every attempt leaves a deploy-record/v0 in hk | 4-11 | core (the `record` hook of PR #14) | all |
| M13 | no notice for a normal deploy | 11 | core | all |
| M14 | no secrets read or printed | all | core (no env reads; hook output not printed) | all |
| H2 | the candidate works against live data before anything changes (`catalog list`, `plan`) | 5 | hook (`preflight`) | hub |
| H3 | no node mid-landing a hub spawn | 6 (early), 8 (authoritative: the run that authorizes the stop) | hook (`gate`: `panewire hub restart-gate`, panewire hk 7700) | hub |
| H4 | no live reviewer job loses its result | 6 (early), 8 (authoritative) | hook (the same `gate`) | hub |
| H5 | a non-empty MySQL dump, and a copy of `var/hub-inbox.sqlite3` when it exists, after stop and before start | 8 | hook (`before_start`: panewire's `bin/predeploy-dump.sh {tag}`, panewire hk 7728; it fails unless both are made) | hub |
| H6 | the installed file has the SELinux context the policy sets for its **final** path (`bin_t` under `/usr/local/bin`, `home_bin_t` under `~/.local/bin`) | 7, 8 | core: when SELinux is enabled, read `matchpathcon <final path>`, `chcon` the staged file to that context (rename keeps the inode's label), and after the switch verify the final path with `matchpathcon -V`; a mismatch is a failed start (10) | all on oci |
| H7 | migrations apply once, at start, additive | 8 | not shiftgate's: the hub does it; a non-additive one is held by its design session (`hold`) | hub |
| H8 | `is-active` and `/healthz` for 6 checks 5 s apart within 2 min | 9 | hook (`ready`: `panewire hub ready`, panewire hk 7728); then `health` = `/healthz` only, every interval; `is-active` core | hub |
| H9 | placement ADMITTED with the expected hosts back within 3 min | 9 | hook (`ready`, the same command) | hub |
| H10 | ERROR line count recorded 20 s after the H9 gate | 9 | hook (`after_ready`: panewire's `postdeploy-errors.sh {tag}`, run right after `ready`, before the window and the record; it waits 20 s and stores the count where panewire reads it); its rc is only logged | hub |
| S1 | a new shiftgate binary renders byte-identical HAProxy config and reads the same state as the running one, with no op pending | 5 | hook (`preflight`: `examples/self/preflight.sh {candidate}`, the check run by hand on 2026-12-01 for v0.3.0 and v0.4.0) | shiftgate |
| S2 | no flip, render or prune is mid-way while shiftgate replaces itself | 6-11 | core: the self-follow holds root's `state_dir` host lock, which every container deploy, render and prune takes; other owners' runs keep the old inode (rename) and touch no HAProxy or container | shiftgate |
| S3 | on the pi, the trading host, self-follow is enabled only with auto_trader-design's agreement, and that lane can hold it | — | process (hk 7701) | shiftgate |

## 7. Implementation split (hk 7697)

PR #15, a small change, needed four review rounds because the brief did not
settle what a partial side effect leaves. Each slice below names its rows of
table 2 and table 6 in its brief.

- **7697a: resolve, verify, place, intent, hold, record. No restart.**
  Steps 0-7, the switch of step 8 without stop/start (all shiftgate's own binary needs), 11, R; `hold`/`unhold` for binaries and containers; `status`.
  Tracer: shiftgate's own binary into a temp `file:` layout in tests, with a
  fake GitHub web and API server. Grade A+, T3.
- **7697b: restart, health window, automatic rollback, `preflight` and `gate` hooks.**
  Steps 5, 6, 8-10c, the `gate` re-check, the `ready` and `after_ready` hooks, and `recover` for phases after 7. (The host lock of step 7 is slice a's.) Tracer: a fake unit command in tests; then mergewake (hk 7698). Grade A+, T3.
- **7697c: `symlink` layout, `stop`/`start` split, `before_start` hook, SELinux.**
  Tracer: the hub (hk 7699, after panewire hk 7700). Grade A, T3.

hk 7701 (shiftgate's own binary) needs 7697a and the S1 preflight. panewire-design
offered panewire's node executor (hk 7676) for this binary instead. Which one
installs shiftgate on the pi and oci is decided at hk 7701, when both exist.
