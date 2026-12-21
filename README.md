# shiftgate

Blue-green deploys behind one shared HAProxy per host. shiftgate starts the
idle colour, health-checks it, flips traffic through the HAProxy runtime API
(no reload), drains and stops the old colour, and keeps that container so
you can roll back.

Every service on the host shares one HAProxy instance, and shiftgate
generates its configuration from `services.yaml`. shiftgate is a single
static Go binary with no daemon. You run it by hand, a scheduler on the host
runs `shiftgate follow` to deploy whatever CI last pushed (pull-based: CI
never reaches the host), and `shiftgate check --heal` restarts a hung
container.

```text
                      ┌──────────── one HAProxy per host ────────────┐
client ─▶ bind 127.0.0.1:8080 ─▶ backend bk_web ─┬─ server blue  127.0.0.1:18080  (ready)
                                                 └─ server green 127.0.0.1:18081  (maint)
shiftgate deploy web --digest sha256:… ─▶ start green ─▶ health ─▶ set green ready ─▶ set blue drain ─▶ stop blue
```

## Install

You need Go 1.27 or newer to build, plus Docker and HAProxy 2.8 or newer on
the host.

```sh
go install github.com/mgh3326/shiftgate/cmd/shiftgate@latest
# or build a static binary for the host
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o shiftgate ./cmd/shiftgate
sudo install -m 0755 shiftgate /usr/local/bin/shiftgate
```

Host setup, once:

1. Write `/etc/shiftgate/services.yaml`. Start from
   [`examples/services.yaml`](examples/services.yaml).
2. Let shiftgate own the HAProxy configuration file named in
   `haproxy.config`. The generated file declares the admin socket
   (`stats socket … level admin`) that shiftgate uses for flips.
3. If the images are private, log the host in to the registry once as the
   user that runs shiftgate (for GHCR: `docker login ghcr.io` with a token
   that has only `read:packages`). shiftgate pulls `image@digest` with
   Docker's stored credentials. Without them, a deploy aborts with
   `pull_failed` and the old colour keeps serving.
4. Run `sudo shiftgate render`. It generates the file, validates it with
   `haproxy -c`, installs it and reloads HAProxy. Every colour starts
   disabled until its first deploy.

shiftgate needs permission to use Docker, to write `state_dir` and the
HAProxy config file, and to open the admin socket. In practice it runs as
root or as a dedicated `deploy` user in the `docker` and `haproxy` groups.

## Commands

| Command | What it does |
|---|---|
| `shiftgate deploy <svc> --digest sha256:…` | Pull `image@digest`, start the idle colour, wait for health (bounded), set it `ready` and wait until HAProxy sees it UP, set the old colour to `drain`, commit state, wait for sessions to reach zero (or `drain_timeout`), set the old colour to `maint`, and `docker stop` it (the container is kept). |
| `shiftgate rollback <svc> [--stale-spec]` | Start the kept previous container if it is stopped, health-check it, and flip back. Refused if that container is gone, or if it was started from a run spec the current config no longer gives (see below). `--stale-spec` skips that check. Running it again rolls forward. |
| `shiftgate recover <svc>` | Resolve an operation that was interrupted mid-flip (exit code 3): finish it or revert it after reading HAProxy's live state, or say why only a person can decide. |
| `shiftgate follow <svc> --tag <tag>` | Resolve `image:tag` to a digest through the registry HTTP API. If it differs from the active digest, run the normal deploy. A no-op when it is equal, or when the digest is **held** (see below). Exits 75 if another operation holds the service lock. |
| `shiftgate check [<svc>] [--heal] [--ping-url-env NAME]` | For each blue-green service: the active colour's container runs, its health endpoint answers within `health.timeout`, and HAProxy has it ready and UP. Prints one line per service and exits 1 if any fails. `--heal` restarts the failing active container once and re-checks; it never flips colours. `--ping-url-env` pings the URL in that variable (healthchecks style). |
| `shiftgate status [--json]` | Show committed state, HAProxy server states and container states per service. `--json` adds per-colour `state`, `digest`, `started_at`, `uptime_seconds` and `restart_count`, and `last_op` (the newest `swaps.log` record) for exporters; see [`docs/monitoring.md`](docs/monitoring.md). |
| `shiftgate render [--no-reload] [--dry-run] [--allow-wildcard-bind]` | Generate the HAProxy config from `services.yaml` and the committed state, validate it with `haproxy -c`, install it (the previous file is kept as `.previous`) and reload. 성공한 reload 뒤 모든 blue-green backend가 runtime API에 나타날 때까지 `haproxy.reload_wait`만큼 기다립니다. reload 후 exit 1이면 새 config가 live 상태이며, 원복하려면 `<config>.previous`를 복원한 뒤 HAProxy를 다시 reload합니다. |
| `shiftgate prune [<svc>]` | Remove local images of each service's repository, keeping active, previous, pending, anything a colour container uses, and the newest `keep_digests`. |

**Rollback and the run spec.** Each colour container carries a `shiftgate.spec`
label: a digest of the run spec it was started from (image, env, args, run_args,
env_files paths, network and log options). The digest holds no values. Before a
rollback, shiftgate compares the previous colour's label with the one the current
config gives. If they differ, the rollback is refused and the message names the
two ways out: `shiftgate rollback <svc> --stale-spec` promotes the container as
it is (the swap record carries a warning), and `shiftgate deploy <svc> --digest
<digest>` builds that digest again from the current config. A container created
by an older shiftgate has no label; the rollback goes ahead with a warning.
`status` shows the previous colour as `current`, `stale` or `unknown`. The check
does not cover env file **contents**: shiftgate passes env files by path and
never opens them, so a change inside an env file is not detected. After a
config-only repair, the old colour keeps the old config until a deploy replaces it.

Global flag: `--config FILE` (default `/etc/shiftgate/services.yaml`).

Exit codes:

| Code | Meaning |
|---|---|
| 0 | ok |
| 1 | failed; the old colour is still serving |
| 2 | usage error |
| 3 | recovery required: run `shiftgate recover <svc>` |
| 75 | another operation holds the lock |
| 78 | configuration refused |

### Safety rules

- **A failed health check never flips traffic.** The new colour is stopped
  (kept for `docker logs`) and HAProxy is not touched.
- **A failed flip leaves the old colour serving.** The target is put back in
  maintenance only after a read-back proves the old colour serves again. If
  that cannot be proven, both containers are kept, the intent stays in
  `state.json`, and the command exits 3.
- **One deploy per service at a time.** A second deploy of the same service
  exits 75. `render` and `prune` take a host-wide lock, so a reload never
  interleaves with a flip.
- **Config is validated before every reload.** `render` runs
  `haproxy.check` (default `haproxy -c -f {config}`) on a candidate file
  first. Deploys never reload.
- **Secrets are referenced, never read.** `env_files` paths go to
  `docker run --env-file`. shiftgate never opens or prints them.
- **`pre_deploy` runs before the new colour starts.** A non-zero exit or a
  timeout aborts the deploy (`pre_deploy_failed`): the old colour keeps
  serving and the rollback container is untouched. The output goes to
  `<state_dir>/<svc>/ops/<op_id>.log` (mode 0600), named in `swaps.log`.
- **`check` never changes routing.** `--heal` only restarts the active
  container, once per run, under the service lock. It does not touch the
  other colour, HAProxy or `state.json`; each heal is recorded in
  `swaps.log` as `op: heal`. A container that is missing, not shiftgate's,
  or in HAProxy maintenance is reported, not restarted.
- **`follow` does not undo a rollback.** `rollback` holds the digest it
  moved away from, and a followed deploy that fails because of the image
  (`unhealthy`, `target_not_running`, or a `pre_deploy` command that ran
  and failed) holds its digest, so a bad push is not retried every minute.
  Host-side failures (pull, Docker, HAProxy, a `pre_deploy` that could not
  start, an interrupted run) are retried on the next run. `follow`
  deploys again only when the tag points at a new digest. An explicit
  `deploy` of the held digest clears the hold.
- **Binds are allowlisted.** Every `bind` address must appear in
  `haproxy.allowed_binds`. A wildcard (`0.0.0.0`, `::`, `*`, empty host) is
  refused unless you pass `render --allow-wildcard-bind` or set
  `haproxy.allow_wildcard_bind: true`.

## services.yaml reference

```yaml
state_dir: /var/lib/shiftgate      # state.json, swaps.log and locks per service
keep_digests: 3                    # prune keeps this many recent promoted digests per service
pull_warn_share: 0.8               # warn when over 80% of image layers are new
log: {max_size: 10m, max_file: 3}  # json-file log limits of every container (default 10m x 3)
record:                            # optional deploy record hook
  command: ["/usr/local/bin/shiftgate-record-hk"]  # argv; first entry must be absolute
  target: oci                      # required; [a-z0-9][a-z0-9-]*
  timeout: 30s                     # default 30s; allowed range 1s–5m
haproxy:
  config: /etc/haproxy/haproxy.cfg # generated file (shiftgate owns it)
  socket: /run/haproxy/admin.sock  # admin socket shiftgate dials
  socket_in_config: ""             # socket path as HAProxy sees it (container); default = socket
  check: ["haproxy", "-c", "-f", "{config}"]   # validation command; {config} = candidate path
  reload: ["systemctl", "reload", "haproxy"]   # reload command (render only)
  reload_wait: 10s                 # reload 후 backend 확인 대기 시간 (기본 10s, 1s-2m)
  allowed_binds: ["127.0.0.1", "192.0.2.10"]   # every address a frontend may bind
  allow_wildcard_bind: false
  log: stdout format raw local0
  timeouts: {connect: 5s, client: 1m, server: 1m, tunnel: 0s, http_request: 10s}
services:
  - name: web                      # [a-z][a-z0-9-]*; containers are shiftgate-web-blue / -green
    record: off                    # 선택 사항; 이 서비스의 배포 기록 훅을 끔
    mode: http                     # http | tcp
    binds: ["127.0.0.1:8080"]      # frontend listeners (must be in allowed_binds)
    frontend: ft_web               # default ft_<name>
    backend: bk_web                # default bk_<name>; servers are named blue and green
    image: ghcr.io/example/web     # repository only; deploys pin @sha256
    ports: {blue: 18080, green: 18081}  # host ports, one per colour
    container_port: 8080           # published as 127.0.0.1:<colour port>:<container_port>
    network: ""                    # or "host": no publish; the app listens on the colour port
    env_files: [/etc/shiftgate/web.env]  # passed by path
    env: {LOG_FORMAT: json, APP_COLOR: "{color}"}   # {port} and {color} are expanded; PORT is always set
    run_args: ["--memory=512m", "-v", "/srv/web:/data"]  # extra docker run flags (managed ones refused)
    args: ["serve", "--port", "{port}"]  # command after the image
    health: {http: /healthz, expect_status: 200, timeout: 60s, interval: 1s}  # or {tcp: true}
    check: {inter: 2s, fall: 2, rise: 1}  # HAProxy's own server checks
    drain_timeout: 30s             # wait this long for sessions to finish before stopping the old colour
    stop_timeout: 10s              # docker stop grace period
    log: {max_file: 5}             # per-service override of the top-level log block, field by field; driver: daemon opts out
    pre_deploy:                    # optional one-shot command before the new colour starts
      args: ["alembic", "upgrade", "head"]   # replaces the image CMD; ENTRYPOINT is kept
      timeout: 10m                 # default 10m; on timeout the container is removed and the deploy aborts
      env_files:                   # optional; appended after service env_files (never given to colour containers)
        - /etc/web/migration.env
    registry_auth_file: /etc/shiftgate/registry.env  # optional; for `follow` on a private image

    follow:                        # optional; check public GitHub commit statuses
      github: example/web          # required public GitHub repository (owner/repo)
      require_status: [deploy-ok]  # non-empty list; every context must be successful
      recheck: 5m                  # default 5m; allowed 1m–1h

  - name: legacy-unit              # a static route: rendered, never deployed
    binds: ["192.0.2.10:8768"]
    upstream: 127.0.0.1:8768
    health: {http: /health}
```

`run_args` may not set flags that shiftgate manages: `--name`, `--label`,
`--network`, `-p`, `--env-file`, `-e`, `--restart`, `-d`, `--rm`,
`--privileged`, `--entrypoint`, `--cap-add`, `--log-driver`, `--log-opt` and
similar. With `follow.require_status` enabled, `run_args` also refuses
`--platform` and the `shiftgate follow` process requires
`DOCKER_DEFAULT_PLATFORM` to be unset or empty. Inspection and both Docker
runs use the host's variant. `pre_deploy.args` supplies application arguments
after the image name. The health path should fail when the service cannot do its work, not only when the process answers: a `/healthz` that ignores the database passed for five hours in the 2026-12-03 outage.

## Deploy records

When `record` is configured, shiftgate runs its command directly once for
each swap log entry from `deploy`, `rollback`, `recover` or a `follow` deploy.
The command receives one JSON object on stdin followed by EOF, after state
is saved, the swap log is appended and the service lock is released.
The command's stdout and stderr are discarded. Hook failures produce a
warning on shiftgate's stderr and preserve the operation result.
컨테이너 레코드 전달에 실패하면 페이로드를
`<state_dir>/<svc>/records/`에 보관하고, 해당 서비스의 다음 작업에서 다시 전달합니다.

| Field | Value |
| --- | --- |
| `approval_ref` | `null` |
| `deployed_at` | Swap log timestamp in UTC RFC 3339. |
| `deployed_ref` | Service image pinned to the target digest, `<image>@<to digest>`. |
| `failed_step` | Swap log result on failure, such as `unhealthy` or `pull_failed`, otherwise `null`. |
| `failed_step_name` | Swap log error text on failure when available, otherwise `null`. |
| `head_sha` | Target image's `org.opencontainers.image.revision` label if it is 40 hexadecimal characters, otherwise `null`. |
| `included_prs` | Container records send `[]`. Release-binary records list sorted, unique URLs for merged PRs on the default branch whose merge commits are between the previous installed tag commit and `head_sha`; rollback records send `[]`. If the previous commit is unknown, GitHub cannot be read completely, or the lookup times out, the record sends `[]` and logs the reason. |
| `job_id` | `null` |
| `previous_ref` | The same revision label from the source slot's image when available and valid, otherwise `null`. |
| `release` | `null` |
| `result` | `success` for swap log result `ok`, otherwise `failure`. |
| `schema` | `deploy-record/v0` |
| `service` | Service name. |
| `source` | `shiftgate <op> op <op_id>` using `deploy`, `rollback`, `recover` or `follow`. |
| `target` | The configured `record.target`. |

The [example hook](examples/record/hk-record.sh) uses `jq` and `handoffkeep`
to store the original payload under `deploy/<service>/<UTC yyyymmddThhmmssZ>`.
Install it at the absolute path configured in `record.command` and make it executable.
The [included PR backfill](examples/record/backfill-included-prs.sh) previews
older empty release-binary records by default; pass `--commit` to update them.
두 호스트에서 `shiftgate` 자체를 실행할 때는 같은 서비스 이름의 기록을 같은 초에 쓰면 경쟁이 남을 수 있으므로, 구분이 필요하면 서비스 이름을 다르게 지정하세요.

## Image layout and pull reports

Put stable dependencies in lower image layers and copy frequently changing
application code afterward. Avoid a recursive ownership change such as
`RUN chown -R ...` after copying the code; use `COPY --chown` for the files
that need it. Docker reuses identical lower layers, while a later recursive
change creates another large layer and can make a small code deploy transfer
almost the whole image.

Each deploy reports the image's layer count, layers shared with the previous
active image, Docker's total image size, and the previous image's layer count
and size. Docker's quiet pull and image inspection do not expose per-deploy
network bytes, so `bytes pulled` is reported as unknown. `pull_warn_share`
defaults to `0.8`; when a previous active image is available, shiftgate warns
if the count of new layers exceeds that share of the new image's layers. The
warning does not fail the deploy.

**Logs.** Every container shiftgate runs gets `--log-driver json-file
--log-opt max-size=<max_size> --log-opt max-file=<max_file>`. The driver is
pinned so the limits apply even when the Docker daemon's default driver is
different. The default is 10m x 3 (at most about 30 MB per container). The
limits apply when a container is created, so a running colour keeps its old
settings until its next deploy. To keep the Docker daemon's own logging
(journald, Loki, …), set `log: {driver: daemon}` at the top level or per
service: shiftgate then sets no log flags, and `run_args` may set
`--log-driver`/`--log-opt` again. A static upstream runs no container and
may not set `log`.

**`pre_deploy`.** The command runs as `docker run --rm` with the new image
(`image@digest`), the colour's `env_files` followed by any
`pre_deploy.env_files` (so migration-only env files never reach the serving
colour containers), `env` (with `{color}` and `{port}` of the colour being
deployed), `network` and `run_args` as the colour, no published port and no
restart policy. It runs after the pull and before anything else changes, **while the old colour still serves traffic**. A
database migration in `pre_deploy` must therefore be backward compatible
with the running version (expand, deploy, then contract in a later release).
That is the same rule a Kubernetes rolling update imposes. Move the
migration out of the container's start command, otherwise the new colour
would run it again on start.

**`registry_auth_file`.** An env-style file (mode 0600) with two keys,
`REGISTRY_USERNAME` and `REGISTRY_PASSWORD` (a read-only token is enough).
Only `follow` reads it, to resolve tags. `docker pull` still uses Docker's
own stored login, so a private image also needs `docker login` on the host.
Public images need neither.

## Walkthrough

```console
$ sudo shiftgate render
rendered /etc/haproxy/haproxy.cfg (validated) and reloaded

$ shiftgate deploy web --digest sha256:1111…
shiftgate: web: deploy sha256:1111… → blue (op 3f1c…)
shiftgate: web: blue now serves sha256:1111…
deploy web: nothing → blue@sha256:1111… (op 3f1c…)

$ shiftgate deploy web --digest sha256:2222…
shiftgate: web: deploy sha256:2222… → green (op 9a0e…)
shiftgate: web: green now serves sha256:2222…
deploy web: blue@sha256:1111… → green@sha256:2222… (op 9a0e…)

$ shiftgate status
SERVICE  ACTIVE  DIGEST               PREVIOUS                  LAST SWAP             RESULT  HAPROXY                              CONTAINERS
web      green   sha256:2222…         blue@sha256:1111…         2026-11-01T07:00:00Z  ok      blue=maint/down,green=ready/up       blue=stopped,green=running

$ shiftgate rollback web          # green → blue (starts the kept blue container)
$ shiftgate deploy web --digest sha256:bad…
shiftgate: web: green is unhealthy; HAProxy untouched, stopping it
shiftgate: deploy web: unhealthy: health check did not pass within 1m0s: … (the previous colour keeps serving)
$ echo $?
1
```

`swaps.log` keeps one JSON line per operation (`op_id`, from and to colour
and digest, `result`, `error`, `warnings`).

## Pull-based deploys

With `follow`, CI only builds and pushes. A scheduler on the host asks the
registry which digest a tag points at and deploys it through the normal
deploy path (pull, `pre_deploy`, health, flip, drain). Nothing that runs in
CI can reach the host: no SSH key, no tailnet access, no deploy credential.
The host needs only read access to the registry.

```console
$ shiftgate follow web --tag main          # main points at a new digest
deploy web: blue@sha256:1111… → green@sha256:2222… (op 9a0e…)
$ shiftgate follow web --tag main          # nothing new
follow web: main is sha256:2222…, already active
$ shiftgate rollback web                   # 2222 is bad; back to 1111
$ shiftgate follow web --tag main          # main still points at 2222
follow web: main is sha256:2222…, held (rolled_back, op 4c1d…); waiting for a new digest
```

[`examples/github-actions/build-push.yml`](examples/github-actions/build-push.yml)
is a push-only workflow for this setup.

`follow` resolves the tag with the OCI distribution API: a `HEAD` of
`/v2/<repo>/manifests/<tag>`, an anonymous bearer token for public images
(or `registry_auth_file` credentials for private ones), and the
`Docker-Content-Digest` header (or a hash of the manifest when a registry
omits it). For a multi-arch image that is the index digest, the same one
`docker pull image@digest` and `docker/build-push-action` report.

With `follow.require_status` configured, shiftgate pulls the candidate
digest and uses its OCI labels `org.opencontainers.image.revision` (a
40-character commit SHA) and `org.opencontainers.image.source` (a public
`https://github.com/<owner>/<repo>` URL with an optional `.git` suffix).
The source repository must match `follow.github` case-insensitively.
A mismatch returns `waiting (source_mismatch)` without a GitHub request.
Shiftgate requests statuses from the configured repository. Every listed
commit status context must report `success` in the same response before
deployment. Shiftgate requests GitHub's maximum page size of 100. When a
required context is absent from the first page and GitHub reports more
statuses, shiftgate reads further pages, up to 10. Every page must report the
same commit and total; otherwise, or when 10 pages end with a required
context unseen and more statuses left, the result is
`waiting (status_unreadable)`. A required context absent from the whole list
keeps the digest waiting as pending.
Missing labels, pending or failed statuses, and GitHub read errors produce
`waiting` with exit 0. Shiftgate stores the waiting result in `state.json`
and reuses it for that digest until `recheck` elapses. A new digest gets a
fresh check, and active and held digests skip the check. Anonymous GitHub
requests share a budget of 60 per hour per IP across all services.

To run a host command before every new digest that `follow` will deploy, set
`follow.before_deploy`. For example, brewdial starts its database backup unit:

```yaml
    follow:
      before_deploy:
        command: [/usr/bin/systemctl, start, brewdial-predeploy-backup.service]
        timeout: 5m
```

The backup unit should use `Type=oneshot` and `RemainAfterExit=no` so
`systemctl start` waits for the backup and each new deployment runs it again.
The unit runs under systemd, outside the hook's process group. Set a unit
startup timeout shorter than the hook timeout and leave time for termination.
For a 5m hook, for example, use `TimeoutStartSec=4m` and
`TimeoutStopSec=30s`. See [systemd.service(5)](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html).

The command's first argument must be an absolute executable path. The timeout
defaults to 5m and accepts 10s–30m. The command runs under the service lock,
only for `follow` and only once a new digest is eligible for deployment. If
`require_status` is configured, its pull and status check happen before the
command. With a hook-only configuration, the command runs before the image pull.
Shiftgate discards command output. A nonzero exit, timeout or failure to start
returns exit 1 for that tick and the next `follow` can retry the digest.

The outer `shiftgate-follow@.service` unit must outlast one whole tick, so
size `TimeoutStartSec` as the sum of:

- the registry lookup (up to 30s per request, a token request and a `HEAD`);
- the pull and inspect, plus the status check when `require_status` is set
  (up to 10 requests of 10s each);
- the `before_deploy` timeout (up to 30m) and its kill grace (about 5s);
- the deploy: pull, `pre_deploy`, `health.timeout`, `drain_timeout` and
  `stop_timeout`;
- the render wait, `haproxy.reload_wait`.

[`examples/systemd/shiftgate-follow@.service`](examples/systemd/shiftgate-follow@.service)
sets `TimeoutStartSec=45min`: the 30m hook maximum plus 15m for everything
else. Raise it when a pull or deploy of yours needs more than that, and
leave it at the sum without a hook.

The hold lives in `state.json` (`hold: {digest, reason, op_id, at}`). It
is released when the tag resolves to any other digest, or when the held
digest is deployed explicitly with `shiftgate deploy`.

`follow` converges on the tag. If you `deploy` a digest by hand that the
tag does not point at, the next `follow` run replaces it with the tag's
digest when it is eligible. Pause the follow job while you run a
hand-picked version.

### Following a release binary

Use `binaries:` to install an executable at a file path or behind a stable symlink.
`shiftgate follow shiftgate` checks the latest published GitHub release, its
required commit statuses and the asset checksum before replacing the file.
The version command must print the release tag on its own line. A
binary-only config can omit `services` and `haproxy`. Create `state_dir`
before using a binary config, and use a canonical install path with an
existing, symlink-free parent directory.

```yaml
binaries:
  - name: shiftgate
    record: off
    github: mgh3326/shiftgate
    asset: shiftgate-linux-arm64
    require_status: [deploy-ok]
    recheck: 5m
    version: ["/usr/local/libexec/shiftgate-release-version", "{candidate}"]
    layout: {file: /usr/local/bin/shiftgate}
    keep: 3
    timeout: 15m
```

In this example, `shiftgate-release-version` is a local wrapper that runs
the supplied candidate with its `version` subcommand and prints the `vX.Y.Z` tag. Use
`deploy shiftgate --release vX.Y.Z` for a named release, `rollback shiftgate`
for the newest kept copy, and `recover shiftgate` after an interrupted
install. `hold shiftgate --reason TEXT` pauses follow and `unhold shiftgate`
resumes it. See [the release-binary design](docs/release-binary-follow.md)
for state and recovery details.

For a systemd unit, set its name and `user` or `system` scope and supply an
explicit `restart` command, or `stop` and `start` commands (see below). The
installed file must already have an identifiable version. The mergewake user
unit, for example, uses:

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
```

Lifecycle commands take argv with an absolute executable path. They accept
`{candidate}` (the candidate file), `{path}` (the installed path), `{tag}`,
`{previous_tag}`, `{sha8}` and `{sha12}` (tag commit prefixes), `{op_id}`
(the journaled operation ID), and `{phase}` (`forward`, or `rollback` while
the previous build is restored). Only `ready` accepts `{unit}`, only
`health` accepts `{pid}`, and only `gate` accepts `{gate_phase}`: `early` for
the first check under the host lock, which must not change state, and
`locked` for the authoritative check right before the switch.

- `preflight` runs a list of commands before staging. A failure holds the release.
- `gate` runs before staging and again under the host lock before switching.
  Exit 3 waits for the next attempt. Any other nonzero code fails the attempt.
- `ready` runs after restart once shiftgate has pinned a non-zero MainPID.
  The same PID must still be present when the command returns.
- `after_ready` runs after that PID check. Its exit code is logged.
- `health` requires an explicit `health_window` with `duration` and
  `interval`. Shiftgate checks the unit is active with the pinned PID and
  runs the command at each interval.

Shiftgate logs the lifecycle command name and exit code and discards its
output. A hook that leaves a background process holding either inherited
lock descriptor can cause exit 75 until that process exits.

After a post-switch failure, Shiftgate restores the previous binary,
restarts the unit and runs its readiness and health checks on a fresh timeout.
Successful restoration holds the failed tag and returns exit 1. A failed
rollback returns exit 3 and leaves an intent that `recover` can resume.

Use `stop` and `start` in place of `restart` when something must run while
the service is down, such as a database dump. They come together, exclude
`restart` and need `unit`. `hooks.before_start` is a list of commands for that
gap and needs them. Refused configurations exit 78.

- The `gate` runs once, before `stop`: it authorizes the stop, and it is not
  asked again once the service is down.
- After `stop` the unit counts as stopped when it is `inactive` or `failed`
  with no main PID. Then each `before_start` runs with `{phase}` `forward`,
  shiftgate switches the binary and runs `start`, and `ready` and the window
  follow as for `restart`.
- If `stop` fails, the unit is not stopped after it, or a `before_start`
  fails, nothing is switched. Shiftgate starts the unchanged build and runs
  `ready` and the window on it, removes its staged file and exits 1 with hold
  `stop_failed` or `before_start_failed`. Without the hold every tick would
  stop and start the service again. If that verification fails, the exit is 3
  and the intent stays for `recover`.
- If `start` or a later check fails, the rollback stops the unit if it runs,
  switches back, runs each `before_start` with `{phase}` `rollback`, starts the
  unit and verifies it. The hold is `start_failed` or `health_failed`.
- `recover` after a crash before the switch starts the unchanged build if the
  unit is down, verifies it, and holds `interrupted`. After the switch it rolls
  back as above.
- A `before_start` that returned 0 is journaled and does not run again when a
  rollback resumes on a stopped unit. One whose result was not journaled runs
  again with the same `{op_id}`. If the resumed rollback finds the unit
  running, it stops the unit again and runs every `before_start` again with
  the same `{op_id}`, journaled or not. Every `before_start` must therefore
  accept a repeat.

For versioned executables, set `layout.symlink` in place of `layout.file`.
Use an existing, canonical, symlink-free `dir` dedicated to one configured
binary. Unmanaged files such as startup scripts can stay in that directory.
Set a basename template `name` containing `{sha8}` (the release commit prefix)
and/or `{tag}`, and a basename `link`. The link points to a regular
executable directly in the same directory. Shiftgate can adopt a target
whose name predates the template by running the version command on it.
It installs each release under its rendered name and switches the link
atomically. Rollback points the link back to the previous target.
Pruning retains the active target, the previous target, and the newest
`keep` other regular files matching the name template, by modification time.
If two release tags point to the same commit, a commit-only template renders
the same name for both. Shiftgate reuses a name only when the checksums
match. Include `{tag}` alongside `{sha8}` when those releases ship different
assets.

```yaml
binaries:
  - name: panewire-hub
    github: mgh3326/panewire
    asset: "panewire_{tag}_linux_arm64"
    require_status: [ci-ok, deploy-ok]
    version: ["{candidate}", "--version"]
    layout: {symlink: {dir: /home/opc/panewire-hub/bin, name: "panewire-{sha8}", link: panewire-current}}
    keep: 3
    unit: {name: panewire-hub.service, scope: system}
    stop: ["/usr/bin/sudo", "-n", "/usr/bin/systemctl", "stop", "panewire-hub"]
    start: ["/usr/bin/sudo", "-n", "/usr/bin/systemctl", "start", "panewire-hub"]
    hooks:
      preflight:
        - ["{candidate}", "catalog", "list"]
        - ["{candidate}", "plan", "--grade", "B", "--t", "T2", "--role", "implementer", "--json"]
      gate: ["/usr/local/bin/panewire", "hub", "restart-gate", "--json", "--operation", "{op_id}", "--phase", "{gate_phase}"]
      before_start:                       # after stop, before start: the MySQL dump and the inbox copy
        - ["/home/opc/panewire-hub/bin/predeploy-dump.sh", "{tag}", "{op_id}"]
      ready: ["/usr/local/bin/panewire", "hub", "ready", "--timeout", "3m", "--operation", "{op_id}", "--phase", "{phase}"]
      health: ["/usr/bin/curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:9377/healthz"]
      after_ready: ["/home/opc/panewire-hub/bin/postdeploy-errors.sh", "{tag}"]
    health_window: {duration: 2m, interval: 5s}
    timeout: 45m
```

The gate, the dump and `ready` share one `{op_id}`: the locked gate binds the
incumbent hub instance to that operation, the dump pins that instance's cohort,
and `ready` checks the same operation in `{phase}`. The incumbent hub must
already run a panewire release with phase-aware `restart-gate` and the
operation-capable hook CLI (panewire `docs/hub-drain.md`, "shiftgate hooks for
the hub").

#### Self-follow

A host can keep its own `shiftgate` current with the binary follow above. The
config lists the binary with a `preflight` hook; the other keys are the same as
in the example above:

```yaml
binaries:
  - name: shiftgate
    record: off
    github: mgh3326/shiftgate
    asset: shiftgate-linux-arm64
    require_status: [deploy-ok]
    recheck: 5m
    version: ["/usr/local/libexec/shiftgate/release-version.sh", "{candidate}"]
    layout: {file: /usr/local/bin/shiftgate}
    hooks:
      preflight: [["/usr/local/libexec/shiftgate/preflight.sh", "{candidate}"]]
    keep: 3
    timeout: 15m
```

Install the three scripts from `examples/self`, then the units from
`examples/systemd`:

```sh
sudo install -d /usr/local/libexec/shiftgate
sudo install -m 0755 examples/self/release-version.sh /usr/local/libexec/shiftgate/release-version.sh
sudo install -m 0755 examples/self/preflight.sh /usr/local/libexec/shiftgate/preflight.sh
sudo install -m 0755 examples/self/notify-version-change.sh /usr/local/libexec/shiftgate/notify-version-change.sh
sudo install -m 0644 examples/systemd/shiftgate-follow-self.service examples/systemd/shiftgate-follow-self.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now shiftgate-follow-self.timer
```

- `preflight.sh` renders both binaries with `render --dry-run` (each render is
  retried 6 times, 10 s apart, for the host lock) and requires identical output,
  identical service state (generation excluded) and no pending operation.
  Any other result holds the release, except exit 75 (host lock busy): that is
  a wait, retried on a later tick with no hold.
- The timer runs `follow shiftgate` 15 minutes after each run; exit 75 (another
  operation holds the lock) counts as success.
- While it installs, the root `state_dir` host lock keeps container deploys,
  `render` and `prune` out (S2 in [the release-binary design](docs/release-binary-follow.md)).
- The notifier is off in the unit file. Uncomment its lines in
  `shiftgate-follow-self.service` to send one `info` event per version change,
  to the lane named there.

### Push-based CI over SSH (alternative)

[`examples/github-actions/shiftgate-deploy.yml`](examples/github-actions/shiftgate-deploy.yml)
is a reusable workflow. It builds and pushes to GHCR, joins the tailnet and
runs `shiftgate deploy <svc> --digest <pushed digest>` over SSH.
[`caller.yml`](examples/github-actions/caller.yml) shows how a repository
calls it. Restrict the deploy key with the forced command in
[`examples/ssh-forced-command.sh`](examples/ssh-forced-command.sh), which
accepts only `shiftgate deploy <svc> --digest sha256:<64 hex>`. Neither file
is wired to any repository here.

## Scheduling check, follow and prune

shiftgate has no daemon; a scheduler runs it. Three jobs cover what a
cluster would do continuously:

| Job | Schedule | What it replaces |
|---|---|---|
| `shiftgate follow <svc> --tag main` | every minute, one per followed service | CI pushing a deploy over SSH; image automation in a cluster |
| `shiftgate check --heal --ping-url-env HC_PING_URL` | every minute | liveness probes, and an external dead-man's switch |
| `shiftgate prune` | daily | kubelet image garbage collection |

Exit code 75 means another operation holds the lock; the next run retries,
so treat it as success. Run `check` independently of `follow`: a failed
deploy must not stop the monitor. While a deploy is pulling or running
`pre_deploy`, `check` keeps probing the colour that still serves (it reports
but cannot heal it, because the deploy holds the lock); during a flip it
skips the service.

**Dagu.** [`examples/dagu/`](examples/dagu/) has one DAG per job
(`shiftgate-follow-web.yaml`, `shiftgate-check.yaml`,
`shiftgate-prune.yaml`), written for Dagu 2.x field names and validated with
Dagu 2.21. The check DAG loads the ping URL from
`/etc/shiftgate/dagu.env` with `dotenv`.

**systemd.** [`examples/systemd/`](examples/systemd/) provides a timer for
each job. Install the units and the example notifier from the repository root:

```sh
sudo install -m 0644 examples/systemd/shiftgate-follow@.service /etc/systemd/system/
sudo install -m 0644 examples/systemd/shiftgate-follow@.timer /etc/systemd/system/
sudo install -m 0644 examples/systemd/shiftgate-check.service /etc/systemd/system/
sudo install -m 0644 examples/systemd/shiftgate-check.timer /etc/systemd/system/
sudo install -m 0644 examples/systemd/shiftgate-prune.service /etc/systemd/system/
sudo install -m 0644 examples/systemd/shiftgate-prune.timer /etc/systemd/system/
sudo install -m 0644 examples/systemd/shiftgate-notify@.service /etc/systemd/system/
sudo install -m 0755 examples/systemd/shiftgate-notify.example.sh /usr/local/bin/shiftgate-notify
sudo install -d -m 0755 /etc/shiftgate/follow
printf 'TAG=main\n' | sudo tee /etc/shiftgate/follow/web.env >/dev/null
sudo chmod 0640 /etc/shiftgate/follow/web.env
sudo systemctl daemon-reload
sudo systemctl enable --now shiftgate-follow@web.timer shiftgate-check.timer shiftgate-prune.timer
```

`/etc/shiftgate/follow/web.env`는 `TAG=<tag>` 한 줄만 둡니다. 예시 알림
프로그램은 `logger`에 실패한 unit을 기록합니다. 호스트는
`/usr/local/bin/shiftgate-notify` 실행 파일을 제공해야 하며, 이를 webhook
전달기, `panewire emit` 래퍼 또는 `logger` 구현으로 바꿀 수 있습니다.
저장소에는 logger 예시만 포함합니다.

follow timer는 부팅 2분 뒤 시작하고, 각 run이 끝난 뒤 60초 후 다음 run을
시작하므로 겹치지 않습니다. check timer도 이전 run이 끝난 뒤 60초마다
실행됩니다. check의 ping URL 방식은 배포하지 않습니다. 이 방식을 쓰려면
호스트가 별도 env 파일을 제공하고 `shiftgate-check.service`의 로컬 사본을
`EnvironmentFile=`과 `--ping-url-env HC_PING_URL`을 사용하도록 설정하세요.
prune은 매일 현지 시간 04:17에 실행되고, 꺼져 있던 동안 놓친 실행은 다음
부팅 때 보충됩니다.

종료 코드 0은 성공, 75는 lock 점유(성공으로 취급하고 다음 run에 재시도),
1은 실패(이전 colour가 계속 트래픽을 받음), 3은 복구 필요, 78은 설정
거부를 뜻합니다. 손으로 고른 digest를 실행하는 동안 follow를 멈추려면:

```sh
sudo systemctl stop shiftgate-follow@web.timer
```

**cron.** The same with `/etc/cron.d/shiftgate` (the user `deploy` is the
one that runs shiftgate; `logger` sends the output to the journal, which
rotates it):

```cron
SHELL=/bin/sh
PATH=/usr/local/bin:/usr/bin:/bin
# /etc/shiftgate/cron.env (mode 0600): HC_PING_URL=https://hc-ping.example/<uuid>
* * * * *  deploy  shiftgate follow web --tag main 2>&1 | logger -t shiftgate-follow
* * * * *  deploy  set -a; . /etc/shiftgate/cron.env; set +a; shiftgate check --heal --ping-url-env HC_PING_URL 2>&1 | logger -t shiftgate-check
17 4 * * * deploy  shiftgate prune 2>&1 | logger -t shiftgate-prune
```

`set -a` exports the sourced variable to `shiftgate`; without it, `check`
would not see the URL. The ping URL is a secret: `check` reads it from the
variable named by `--ping-url-env` and never prints it. It POSTs the
report to the URL on success and to `<url>/fail` when any service is still
failing, so the ping service alerts both on failures and when checks stop
arriving.

## k3s → shiftgate

For one service on one host, shiftgate replaces a single-node k3s cluster
with Docker, HAProxy and a scheduler. What changes:

| Need | k3s | shiftgate |
|---|---|---|
| Zero-downtime release | Deployment rolling update gated by readiness probes | `deploy`: start the idle colour, health gate, runtime-API flip, drain |
| Rollback | `kubectl rollout undo` (scales the previous ReplicaSet back up) | `rollback`: starts the kept previous container, no pull; one step back only |
| Restart a crashed container | kubelet, CrashLoopBackOff | Docker `--restart unless-stopped`; `restart_count` in `status --json` |
| Restart a hung container | liveness probe, every few seconds | `check --heal` from the scheduler: once per run (per minute), no backoff |
| Memory and CPU limits | `resources.limits` | `run_args: ["--memory=512m", "--cpus=1"]` |
| Migrations before the new version | Helm `pre-upgrade` hook, Job or init container | `pre_deploy`; it runs while the old colour serves, so it must be backward compatible |
| Log rotation | kubelet (`containerLogMaxSize` 10Mi, 5 files) | `log: {max_size, max_file}`, default 10m x 3 |
| Image garbage collection | kubelet, at disk-usage thresholds | `prune` on a schedule; keeps `keep_digests`, never disk-triggered |
| Deploy on image push | Flux or Argo CD image automation, Keel | `follow --tag` on a schedule; holds rolled-back and failed digests |
| Metrics | kube-state-metrics, metrics-server | `status --json` → textfile → Alloy ([`docs/monitoring.md`](docs/monitoring.md)); container CPU and memory need a Docker integration such as cAdvisor |
| Ingress and service routing | Ingress controller, Service, kube-proxy | one generated HAProxy, colour ports on loopback |
| Secrets | Secret objects, RBAC | `env_files` by path; Unix permissions only |

**You gain:** no control plane, datastore or CNI to run and upgrade on a
small (ARM) host; an explicit health gate and drain per release; rollback
without a pull; an audit line per operation in `swaps.log`; deploys that
need no inbound access from CI.

**You give up:** more than one node, scheduling and failover between nodes;
probes evaluated by an always-on agent (check runs per minute instead);
declarative desired state reconciled continuously; `kubectl` and the
Kubernetes API, Helm charts and operators; CronJob, DaemonSet and
StatefulSet semantics (use the scheduler and Docker volumes); network
policies.

## Migrating a service that runs as a plain systemd binary

Say `web` runs today as `web.service` (`ExecStart=/opt/web/web
--port 8080`), and HAProxy, or nothing, forwards `:80` to it.

1. **Containerise it.** Build an image whose process listens on `$PORT`
   (or on `{port}` passed through `args`), with an HTTP health endpoint.
   Push it and note the digest.
2. **Move the environment.** Copy the unit's `Environment=` and
   `EnvironmentFile=` contents into an env file such as
   `/etc/shiftgate/web.env` (mode 0600) and list it under `env_files`. If
   the binary reads files or sockets on the host, mount them with
   `run_args: ["-v", "/srv/web:/srv/web"]`. For host networking (the binary
   expected `127.0.0.1` services), set `network: host` and pass the port
   through `args`.
3. **Pick ports.** Keep the public listener as the HAProxy `bind`
   (`127.0.0.1:8080`). Choose two free colour ports (`18080`, `18081`).
   They must not equal the bind port on loopback, so the old binary and the
   new colours can coexist during cut-over.
4. **Keep the routes you already have, then render.** `render` replaces
   the whole HAProxy file with what `services.yaml` declares, so first
   declare every route HAProxy must keep serving. For example, the frontend
   that forwards traffic to the old binary today becomes a static service:
   `{name: web-legacy, binds: ["127.0.0.1:8080"], upstream: "127.0.0.1:8081", health: {http: /healthz}}`.
   Add `web` itself on a temporary bind (for example `127.0.0.1:8090`),
   check the result with `shiftgate render --dry-run`, and then run
   `shiftgate render`. Until you are sure, you can also leave your
   hand-written config in place and point `haproxy.config` at a separate
   file.
5. **First deploy, then cut over.** `shiftgate deploy web --digest sha256:…`
   starts blue, health-checks it, and enables it in HAProxy on the temporary
   bind. Check it there. Then remove `web-legacy`, move `web`'s bind to the
   real address (`127.0.0.1:8080`), run `shiftgate render`, and stop the old
   unit (`systemctl disable --now web.service`).
6. **Rollback during migration.** Until a second shiftgate deploy exists,
   `shiftgate rollback` has nothing to go back to. To go back, re-enable
   `web.service`, restore the `web-legacy` static route on the real bind,
   and run `render`.
7. **Clean up.** After a few deploys, `shiftgate prune web` removes old
   images. Delete the old binary and unit when you no longer need them.

## Development

```sh
go vet ./...
go test -p 2 ./...     # Docker and HAProxy tests skip when missing locally
SHIFTGATE_REQUIRE_DOCKER=1 SHIFTGATE_REQUIRE_HAPROXY=1 go test ./...   # what CI runs
```

[`docs/design.md`](docs/design.md) describes the data shape, the state
machine, the design consult and the first-adopter mapping.
[`docs/monitoring.md`](docs/monitoring.md) shows how to scrape
`status --json` with Grafana Alloy.

## License

MIT
