# Design

Status: draft, December 2026. Requirements and the options that were rejected
are in [motivation.md](motivation.md). This document records how quayside
meets them.

## Decisions

| Topic | Decision |
|---|---|
| Language | Go. One static binary, cross-compiled for `linux/arm64` and `linux/amd64` |
| License | Apache-2.0 |
| Triggers | Forge webhook (HMAC) **plus** git polling as a safety net, plus the manual CLI |
| Migration | Engine first: v0.1 is the CLI only, called by the existing trigger. The daemon and the webhook come in v0.2 |
| Hooks | Executables in `.quayside/hooks/<phase>` that receive environment variables. A compat mode sources a legacy bash hooks file |
| Compose | Shell out to the `docker compose` CLI rather than embedding the compose library, so the host's compose version and its exact semantics apply |
| Secrets | sops decryption through the Go library (`github.com/getsops/sops/v3/decrypt`), with no `sops` binary needed |
| State | SQLite through `modernc.org/sqlite` (pure Go, no cgo) plus one log file per deploy |
| Runs as | An unprivileged user in the `docker` group, as a systemd `--user` service with linger. No root |
| Packaging | Release binaries and a systemd unit. No container image: in-place deploys need the host's real paths, and a container would have to mirror all of them |

## Shape

```
quayside serve            daemon: webhook listener, poller, queue, workers, dashboard
quayside reload           make the daemon reread the host config (same as SIGHUP)
quayside deploy <p>       run a deploy: through the daemon when one runs, else in-process
quayside rollback <p> [<sha>]
quayside status [<p>]     what runs where, from which commit, last result
quayside history <p>      deploys of a project
quayside logs <p> [<id>]  log of a deploy (default: latest)
quayside secrets [--check] [<p>|--all]   decrypt only, never deploys (DR use)
quayside prune [--dry-run]
quayside web [--listen ADDR]   read-only dashboard
quayside validate         lint host config and every project's .quayside.yaml
quayside ssh-dispatch     forced-command entry point for the CI SSH key (until the key is retired)
quayside release <p>      leave the hold state after a rollback and deploy the head
```

The CLI talks to the daemon over a unix socket, `<state_dir>/quayside.sock`,
so manual deploys join the same queue and locks as webhook ones. When no
daemon is running, the CLI takes the same file locks itself. The socket lives
in the state dir rather than in `$XDG_RUNTIME_DIR`: an SSH forced-command
session may not have that variable, and every process that reads the same host
config then finds the same daemon.

## Configuration: two layers

The split decides who has authority. The **host** says *what may be deployed
and where*. The **project repo** says *how*. Nothing the client sends is
trusted beyond a project name, which must match the host config exactly.

Because the repo layer is read **after** the fetch, a change to it applies on
the same push. With the current chain such a change needs two pushes.

### Host: `~/.config/quayside/config.yaml`

```yaml
state_dir: ~/.local/state/quayside
build_concurrency: 1            # global build lock (requirement 3)
buildx_keep_storage: 10GB       # build cache cap kept by prune (default 10GB)
prune:                           # turn off on a host whose images or caches
  images: true                   # quayside does not own (default: both on)
  buildx: true

age_key_file: ~/.config/sops/age/keys.txt

listen:                          # dashboard now, webhook in v0.2
  addr: 127.0.0.1:9180           # put it behind a tunnel or a private network
poll_interval: 5m                # v0.2, safety net for lost webhooks

secret_sources:
  central:                       # a separate secrets repo
    repo: git@forge.example:me/secrets.git
    path: ~/infra/secrets

projects:
  shop:
    repo: git@forge.example:me/shop.git
    path: ~/repositories/shop    # working tree; compose runs here, in place
    # branch: release            # optional; default = remote HEAD via ls-remote --symref
    webhook_secret_file: ~/.config/quayside/hooks/shop.secret
    secrets:
      - source: central
        file: shop/app.env.sops
        dest: .env               # relative to the compose dir
        mode: "0600"
```

### Project: `.quayside.yaml` in the project repo

```yaml
compose:
  dir: deploy                    # default "."
  files: [compose.yaml, compose.prod.yaml]

health:
  timeout: 3m
  stable_after: 20s              # a container without a healthcheck counts as up after this long
  max_restarts: 2

rollback:
  keep: 3                        # :qs-<sha> tags kept per image

hooks:
  timeout: 10m
  legacy_bash: scripts/ci-hooks.sh   # optional compat mode, see Hooks
```

A missing `.quayside.yaml` means defaults. When `compose.files` is not set,
the compose dir must hold exactly one compose file (`compose.yaml`,
`docker-compose.yml` or a dotted variant such as `docker-compose.prod.yml`). If
it holds several, validation fails and asks for `compose.files`, because a
guess could deploy a development file. Secrets can also live in the project
repo (`source: repo`), but **destinations and modes only ever come from the
host config**, so a project repo cannot write files outside its own tree.

## Deploy pipeline

```
 1. acquire project lock                    (flock, state_dir/locks/project.<p>)
 2. resolve branch                          host config, else ls-remote --symref; never guessed
 3. git fetch + reset --hard origin/<b>     ignored files (.env, data) survive;
                                            submodule update if .gitmodules exists
 4. load .quayside.yaml                     from the fetched commit
 5. decrypt secrets                         atomic write, only if changed
 6. hook pre-deploy                         failure = abort, nothing changed yet
 7. acquire global build lock               always after the project lock: no deadlock
 8. compose build --pull
 9. release global build lock               only the build is serialized
10. compose up -d --no-build                on a container_name clash with a non-running
                                            container: remove it, retry once
11. health gate                             see below
12. hooks post-deploy, smoke-test           failure = red, NOT tagged
13. tag built images :qs-<sha>, keep N      only images from services with `build:`
14. prune                                   under the global build lock, see Housekeeping
15. record result, report commit status (v0.3)
```

Lock files live in `state_dir/locks/`: `project.<p>` per project,
`build.N` for build slot N (`build_concurrency` slots; a build takes any free
one) and `secrets.<s>` per central secrets source. The order is always project,
then build or secrets, so there is no deadlock. A project in hold is rejected
(exit code 3, recorded as `rejected`) right after the lock, before anything is
fetched. An invalid `.quayside.yaml` is also a rejection.

The sha being deployed is always the one that step 3 produced. A trigger
never chooses it (see Triggers).

**Exit codes**, so that a CI job can read them: `0` the deploy is good, `1` it
failed (the failed step is logged and recorded), `2` the deploy is good but
has warnings (health still `starting` at the timeout, unpinned third-party
images), `3` rejected before any change (unknown project, project in hold,
invalid config).

Notes from incidents in the chain this replaces:

- **The deploy keeps going after its trigger disconnects.** In v0.1 a closed SSH
  channel must not kill the run. quayside ignores SIGHUP and SIGPIPE once the
  pipeline has started, and the output writer drops stdout after the first
  write error while the log file keeps everything. Go turns an `EPIPE` on fd
  1/2 into a fatal SIGPIPE unless that signal is handled, so the handling is
  required and has a test. The next run waits on the lock. In v0.2 this is
  moot, because runs belong to the daemon.
- **Secret values never reach a log.** Every value that step 5 decrypts is
  added to a redactor that masks it in hook output and compose output before
  anything is written.
- **Every failure is logged with its step and cause.** The log goes to a file
  under `state_dir/logs/<p>/<id>.log` and also to stdout.
- **Built images come from compose, not from name heuristics:**
  `docker compose config --format json` lists the services that have `build:`.
  The image a service produces is its `image:` field, or `<project>-<service>`
  when it has none, which is compose's default name. Tagging an official image by mistake
  (`nginx:qs-…`) followed by a rollback would overwrite a tag that other stacks
  share.
- **Image references are parsed properly:** `registry:5000/foo` has a port, not
  a tag. Use `github.com/distribution/reference`.
- **No own build and everything pinned by digest:** there is nothing to tag and
  that is not a failure, because `git revert` gives an exact rollback. If an
  image is unpinned *and* not built, the deploy shows a warning.
- **A successful deploy that leaves nothing to roll back to is red.** For
  example, a build whose tagging failed.

### Health gate

This covers every container with the label
`com.docker.compose.project=<project>`, including those of services removed
from the compose file that compose left running as orphans. Each one gets
one of these results:

| Result | States |
|---|---|
| ok | `healthy`; `exited 0` (one-shot task); running with no healthcheck for at least `stable_after` |
| wait | `starting`; running with no healthcheck for less than `stable_after` |
| fail | `unhealthy`, `restarting`, `exited ≠0`, `created`, unless it recovers before `timeout` |
| fail now | `max_restarts` or more restarts during the wait |

`starting` when `timeout` runs out is a **warning, not a failure**. Some apps
have a `start_period` of several minutes, and holding the locks that long
costs more than the check is worth. A crash loop already shows up as restarts.

### Triggers

A trigger is only a **request to deploy project P**. Nothing else in it is
trusted: the branch comes from the host config, and the sha is whatever the
fetch brings.

- **v0.1, SSH:** `quayside ssh-dispatch` is the forced-command of the CI key,
  and it replaces the dispatcher script. It reads `SSH_ORIGINAL_COMMAND`,
  accepts exactly one token that must equal a project name in the host config,
  never passes it through a shell, and runs the deploy. Because the deploy
  logic lives in the binary and the project's config in its repo, a change to
  either applies on the next run. The old "a change takes two pushes" problem
  only remains for upgrades of quayside itself.
- **v0.2, webhook:** `POST /hooks/<project>`. The HMAC is checked with that
  project's secret. Forgejo and Gitea send `X-Forgejo-Signature` or
  `X-Gitea-Signature`, GitHub sends `X-Hub-Signature-256`, and the comparison
  is in constant time. Pushes to other branches are ignored by reading the
  payload's `ref`, which is safe because the sha is still taken from the
  fetch. The request body is capped at 1 MiB. The endpoint answers `202` as
  soon as the request is queued.
- **v0.2, poller:** once at start and then every `poll_interval`, it runs
  `git ls-remote` per project and queues the project when its head needs a
  deploy. It sees nothing while the project is in hold, and skips a project
  the queue already has. A head needs a deploy unless it is deployed with a
  good result, or it is the sha of the last attempt and that attempt failed or
  was rejected: a broken commit is not retried every interval, and a new push
  or a manual deploy tries again. An attempt that was aborted (the daemon
  stopped, the host rebooted) is retried. A project that was never deployed is
  queued, so adding one to the host config and reloading deploys it. On a host
  the forge cannot reach (behind NAT), the poller is the only trigger.
- **Manual:** `quayside deploy <p>`. `--force` redeploys the same sha.

### Queue (v0.2)

- One worker per project. Builds stay serialized by the global build lock
  (`build_concurrency` file locks), which CLI runs share.
- **Coalescing:** a running deploy is never cancelled. Triggers that arrive
  meanwhile collapse into one pending entry carrying the newest sha, so three
  quick pushes give at most two deploys. `--force` sticks to the entry.
- If the webhook and the poller report the same sha, it is deployed once
  (dedup on `project+sha`, against the running and the pending entry).
- A queued deploy that is not forced is skipped when the head is already
  deployed with a good result (the same check as `quayside deploy`).

### Daemon (v0.2)

`quayside serve` runs the queue, the poller, the webhook and the dashboard in
one process, and serves the CLI on the socket.

- **Socket API** (HTTP over the unix socket, mode 0600): `POST /v1/deploy`
  queues a deploy and streams NDJSON events (`accepted`, `started` with the
  deploy id and log path, `done` with the outcome). The CLI follows the log
  file while the deploy runs and exits with the usual codes. A client that
  disconnects does not stop the deploy. `GET /v1/queue` lists running and
  pending entries (shown by `quayside status`), `POST /v1/reload` rereads the
  host config. A client may record only the triggers `manual` and `ssh`.
- A second daemon on the same state dir refuses to start. A stale socket
  file left by a dead one is replaced.
- **Reload** (SIGHUP, `quayside reload`, `systemctl --user reload`): the new
  host config must validate, or the old one stays. A change of `state_dir` is
  refused, and a change of `listen.addr` applies at the next restart. Each run
  reads the host config of the moment it starts.
- **Stop:** on SIGTERM the daemon stops taking work and waits up to `--grace`
  (default 10m) for the running deploys; pending entries are dropped, and the
  poller finds them again after a restart. A second SIGTERM, or the end of the
  grace period, aborts what still runs, and the pipeline records it as
  aborted. The systemd unit uses `KillMode=mixed`, so that only the daemon,
  not the git and compose processes of a running deploy, gets the SIGTERM.

## Rollback

The tag suffix is the first 12 characters of the commit sha.
`quayside rollback <p>` lists the `:qs-<sha>` tags it can go back to: those
that exist for **every** built image of the project, newest first.
`quayside rollback <p> <sha>` re-tags each built image `<image>:qs-<sha>` →
`<image>:<compose tag>` and runs `compose up -d --no-build --pull never`.
Without `--pull never`, a service with `pull_policy: always` would replace the
restored image. It takes seconds
and gives back the exact image that was running.

The project then goes into a **hold** state, which shows in `status`:

- triggers are recorded but not deployed until `quayside release <p>`, and
- `release` deploys the current head.

A rollback is all or nothing: when one built image lacks its tag, nothing is
re-tagged or restarted. The hold is set as soon as the first image is
re-tagged, whatever the health gate then says.

This fixes a trap in the current chain, where the next push silently undoes an
emergency rollback.

What a rollback does not do, and the CLI prints it: revert database
migrations, change the code in the working tree, or touch secrets.

## Secrets

- The source is a sops file in the project repo or in a named central repo.
  quayside updates the central repo with `pull --ff-only`, under a lock of its
  own because several projects share it. A local change makes the pull fail
  rather than get overwritten.
- Decrypted with age through the sops library. Output formats are dotenv,
  JSON, YAML and binary. The format a file is *stored* in is detected from its
  encrypted content, never from its name: the sops CLI picks the format from
  the last extension, so a `.env.sops` file is usually in the binary format.
  Binary secrets that look like dotenv have their values masked one by one.
- The file is written to a temp file in the destination directory,
  `fsync`'d and renamed, only if the content changed. The run reports whether
  it changed.
- `mode` is per file. `owner` is applied only when quayside runs as root or
  the owner is the current user. Anything else is a config error at
  `validate`, never a silent skip.
- `quayside secrets --check` compares the decrypted content with what is on
  disk and writes nothing. `quayside secrets` without `--check` decrypts only
  and never starts containers, because disaster-recovery runbooks rely on that.

## Hooks

Phases: `pre-deploy`, `post-deploy`, `smoke-test`. Each one is an executable
at `.quayside/hooks/<phase>` (any language). It runs in the compose dir, as
the quayside user, with a timeout. Its environment:

```
QUAYSIDE_PROJECT  QUAYSIDE_SHA  QUAYSIDE_PREV_SHA  QUAYSIDE_BRANCH
QUAYSIDE_COMPOSE_DIR  COMPOSE_FILE (colon-separated, so a plain `docker compose` works)
QUAYSIDE_PHASE  QUAYSIDE_DEPLOY_ID
```

**Compat mode:** when `hooks.legacy_bash` is set, each phase runs through a
small bash shim embedded in the binary:

```bash
set -Eeuo pipefail
C=(); IFS=: read -ra _f <<<"$COMPOSE_FILE"; for f in "${_f[@]}"; do C+=(-f "$f"); done
PROY=$QUAYSIDE_PROJECT SHA=$QUAYSIDE_SHA
source "$1"
declare -F "$2" >/dev/null || exit 87    # the file does not define this phase
trap 'rc=$?; echo "hook: command failed with status $rc: $BASH_COMMAND" >&2' ERR
"$2"
```

The shim rebuilds the `C` array of `-f` arguments, which cannot be exported,
so legacy hooks that call `docker compose "${C[@]}"` keep working unchanged.
The phase function names map as `pre-deploy` → `pre_deploy`, and so on.

The shim exits with code 87 when the file does not define the phase function
(the `declare -F` test above), and quayside reads 87 as "hook not run". A
legacy hook function that itself exits 87 is therefore also read as "not run".
Pick another exit code for failures.

Trust model, unchanged from today: hooks come from the project repo and run
with the deploy user's rights. Being in the host config is what grants that
trust.

## Housekeeping

`prune` runs after every deploy and on its own command. Each step can be
turned off.

- It runs under the global build lock, so it never removes an image between
  another project's build and its `up`.
- It removes images that no container uses (running or stopped) **and** that
  carry no `:qs-*` tag **and** have a `Metadata.LastTagTime` more than 24 h old (an image that was never
  tagged has an empty or zero time, and counts as old).
  The `Created` field is the build time of the image, not when it arrived on
  this host: a base image pulled today can be years old. The 24 h guard covers
  `up`s that do not go through quayside.
  `docker image prune` alone is not enough: under the containerd image store,
  images pinned by digest have no tag and never count as dangling.
- It runs `docker buildx prune --keep-storage <cap>` for **every** builder
  that `docker buildx ls` reports, not just `default`. The cap is
  `buildx_keep_storage` in the host config, `10GB` by default.
- A failure while pruning is logged but does not change the result of the
  deploy that ran it.

## State and observability

- SQLite `state_dir/quayside.db` has a `deploys` table: id, project, sha,
  trigger, started, finished, result, failed step, and log path. It runs in
  WAL mode with a `busy_timeout`, because in v0.1 several CLI processes write
  to it at once.
- A run killed halfway (OOM, reboot) leaves a row in `running`. On start, a
  row in `running` whose project lock is free is marked `aborted`.
- The host config is read on every CLI run. The daemon reads it at startup
  and again on SIGHUP or `quayside reload`. A new config that fails
  validation is rejected and the old one stays.
- Per-project state: current sha, the last good sha, and hold.
- v0.3 adds commit statuses to Forgejo/Gitea/GitHub, notifications (webhook
  out, ntfy), a Prometheus `/metrics` endpoint on the same listener, and a
  read-only TUI (`quayside status -w`).

### Dashboard

`quayside web [--listen ADDR]` serves a read-only dashboard: an overview of
every configured project (current and last good sha, hold, last result), the
history and rollback targets of a project, and each deploy's log, which is
followed live while the deploy runs. `/api/status` returns the same overview as
JSON and `/healthz` answers `ok`. Pages are server-rendered with
`html/template`, embedded in the binary, and use no external CSS, JS or fonts.
The scripts live in an embedded file, so the Content-Security-Policy forbids
inline scripts.

- **Read-only by construction.** The handlers see the store through a
  read-only interface. The dashboard never takes a deploy lock and never runs
  `AbortStale`, so a row left `running` by a dead process stays `running` until
  a CLI run cleans it up. Docker is asked only for the rollback targets, and
  the answer is cached for 30 s. Only GET and HEAD are accepted. There are no
  action buttons: rollback and release are shown as commands to copy.
- **Shares the v0.2 listener.** The address is `--listen`, else `listen.addr`,
  else `127.0.0.1:9180`. The HTTP server lives in `internal/web` with a
  top-level mux, so v0.2 adds `/hooks/` to the same listener and the same
  process. The read-only guard wraps only the dashboard routes.
- **`IP_FREEBIND` on Linux.** The production address can be a WireGuard IP that
  does not exist yet when the service starts. With `IP_FREEBIND` the bind
  succeeds anyway, and the service needs no ordering against the VPN unit.
  Other platforms bind normally.
- **No authentication, by design.** The dashboard shows commit shas, deploy
  logs and paths, and it cannot change anything. Access control is the
  network: bind it to loopback or to a private interface. Logs are redacted
  when they are written, and secrets are listed by destination, never by
  value. The log served for a deploy is the file the store records, and only
  if it resolves (symlinks included) inside `state_dir/logs`. Each response is
  capped at 5 MiB.
- The host config is read at startup; restart the service to apply a change.
  `.quayside.yaml` is read on every page view.

## Code layout

```
cmd/quayside/          main, cobra commands
internal/config/       host + project config, validation
internal/gitops/       fetch, reset, branch resolution     (interface Git)
internal/compose/      compose CLI wrapper, config parsing (interface Compose)
internal/docker/       inspect, tag, image list, prune      (interface Engine)
internal/secrets/      sops decrypt, atomic write, check
internal/hooks/        phase runner, legacy adapter
internal/health/       gate state machine (pure, table-tested)
internal/pipeline/     the steps above, wired through interfaces
internal/lock/         flock: per project + global build
internal/store/        sqlite history
internal/web/          read-only dashboard; its mux takes /hooks/ in v0.2
internal/server/       queue, webhook (HMAC), poller, socket API and its client
```

**Testing.** Every external effect goes through an interface (`Git`,
`Compose`, `Engine`) and has an in-memory fake, so the pipeline is tested as a
table of scenarios with no Docker. Example scenarios: a name clash on `up`,
health stuck on `starting`, a failing smoke test that must not tag. The health
gate and image-reference parsing are pure functions. A separate e2e suite
(build tag `e2e`) runs against real Docker in CI on arm64 runners.

## Milestones

**v0.1 — engine.** It replaces the current deploy script behind the existing
trigger.
config + validate · ssh-dispatch · git · secrets (+ `--check`) · legacy and new hooks ·
locks · compose up with orphan recovery · health gate · tagging ·
rollback/hold/release · prune · history + logs · status.
`ssh-dispatch` replaces the dispatcher script as the forced-command.
Migration: one project at a time, by adding it to the host config and
removing it from the old map.

**v0.2 — daemon.** `serve`, webhook (Forgejo/Gitea/GitHub, HMAC), poller, queue
with coalescing, socket API. After this the inbound SSH key is retired.

**v0.3 — feedback.** Commit statuses, notifications, metrics, TUI.

## Open questions

- Should infrastructure stacks (pinned by digest, deployed with `up -d` only)
  be projects with `build: false`, or a separate kind? Leaning towards the
  same kind with a flag.
- Where does a deploy report its result to the CI job once the CI only fires a
  webhook? A commit status (v0.3) is probably enough.
- **A CI gate for the webhook and the poller.** Both deploy the head as soon
  as they see it, so a project whose CI runs tests before deploying keeps the
  CI as its trigger (SSH forced-command into `ssh-dispatch`, which gives the
  job the log and the exit code). Letting the poller and the webhook wait for
  a green commit status on the forge would give gated projects the safety net
  and allow retiring the SSH key. It needs a forge API token and is v0.3
  material.
- The dashboard and the webhook share one listener. A host whose dashboard
  must stay on a VPN while the forge can only reach a public address would
  need a second, webhook-only listener.
- Should the daemon update itself? Probably not: it is a binary upgrade done
  by hand or by the host's package tooling.
