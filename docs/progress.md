# Progress

## 2026-12-10

- Design session. Decisions recorded in [design.md](design.md): Go, Apache-2.0,
  webhook + polling, engine-first migration (v0.1 = CLI behind the existing
  trigger), executable hooks with a legacy bash adapter.
- Added LICENSE.

- First code slice:
  - Go module, cobra CLI with the full command shape. Only `validate` and
    `version` work; the rest exit 1 with "not implemented yet". Version comes
    from `-ldflags "-X main.version=..."`.
  - `internal/config`: host and project config types, defaults, `~`
    expansion, strict YAML decoding (unknown fields are errors with their
    line) and validation that reports every problem with its location.
  - `quayside validate`: lints the host config and each existing project's
    `.quayside.yaml`; exit 0 when clean, 3 otherwise.
  - `internal/health`: the health gate as a pure state machine with
    table-driven tests (restart baseline, `starting` at timeout is a warning).
  - `internal/imageref`: repository name of an image reference, digest-pin
    check, and the image name compose gives a service.
  - Forgejo CI workflow (gofmt, vet, race tests, linux amd64/arm64 builds),
    `Makefile`, and commented examples in `examples/` that are loaded by a test.
- Decisions taken where the design was silent:
  - `secrets[].mode` defaults to `"0600"`. `owner` is `user` or `user:group`;
    unless running as root only the current user (without a group) is valid.
  - `health.max_restarts` must be >= 1 (0 would fail every container at once).
  - A container with no healthcheck that is still younger than `stable_after`
    when the timeout is reached is a failure, not a warning: only `starting`
    is tolerated. Restart counting applies before the state rules, so a
    container that reached `max_restarts` fails even if it then exited 0.
  - Path checks (`dest`, `compose.dir`, `legacy_bash`) are lexical; symlinks
    inside the repo are not resolved yet.

## 2026-12-10 (integration)

- `internal/pipeline`: the 15 steps of the design behind injected interfaces
  (git, compose factory, docker engine, decryptor, hook runner, store, clock).
  `Deploy`, `Rollback`, `ListRollbackTargets`, `Release`, `UpToDate`, `Prune`
  and `Secrets`. Each step logs a `==> step` line; failures record the failed
  step; a cancelled context is recorded as `aborted`.
- CLI wired for every v0.1 command; `serve` is still a stub. `ssh-dispatch`
  accepts exactly one token equal to a configured project, otherwise exits 3
  and appends to `state_dir/logs/ssh-dispatch.log`. Mutating commands clean up
  stale `running` rows first.
- Host config: `buildx_keep_storage` (default `10GB`, validated).
- Changes in other packages: `docker.Engine.RemoveTag` (non-forced untag, so
  retention never removes an image another tag or a container still uses),
  `store.SetDeploySHA` (the row exists before the sync that yields the sha).
- Tests: pipeline scenario table with fakes and a fake clock, a subprocess test
  that a deploy survives a closed stdout (with a control run that dies of
  SIGPIPE without `IgnoreHangup`), CLI tests for ssh-dispatch input.
- Decisions where the design was silent:
  - The unpinned third-party image warning applies only when the project has
    no built images; with built images the qs tags are the rollback.
  - A failed deploy records its sha as `current_sha` only once `up` has run
    (the containers may have changed), never as `last_good_sha`.
  - `rollback` works from the checked-out tree and does not sync, so the
    compose files it reads are those of the working tree.
  - Prune failures are logged and do not change a deploy's result.

## 2026-12-10 (hosting and end-to-end)

### Repository hosting

- The primary repository is now a self-hosted Forgejo instance, where CI runs
  on Forgejo Actions. The GitHub repository is a push mirror of it.
- The health gate fails when the project has no containers at all. A
  successful `up` that leaves nothing running must not be tagged as good.

### End-to-end run against real Docker

- `test/e2e/e2e.sh` builds a throwaway project with a bare remote, sops/age
  secrets and hooks, and runs the v0.1 commands against a real Docker engine.
  It passed all 37 checks on an amd64 host and on the arm64 production host,
  both with compose v2. The
  scenarios cover first deploy, the no-op redeploy, an update, a failed health
  gate that must not tag, rollback with hold, release, retention, secret
  drift, a container_name clash and ssh-dispatch validation. The run also
  checks that secrets are masked in the deploy log.
- Pruning can now be turned off per step (`prune.images`, `prune.buildx`).
  The e2e run turns both off, so it never touches other images or build
  caches on the host.

### First production project

- quayside now deploys its first real project on the production host. It runs
  next to the old deploy chain: the old SSH dispatcher hands over only the
  projects that have been migrated. quayside's lock files are symlinks to the
  old chain's lock files, so a deploy from one chain waits for the other. The
  exclusion was checked with flock on the shared file. Pruning stays with the
  old chain for now, and the old prune script keeps the `:qs-*` tags.

### Second project, with secrets

- The second production project takes its sops secrets from a central
  repository. `quayside secrets --check` reported `ok` against the files the
  old chain had written, before the first deploy.
- Bug found and fixed: the sops CLI stores files named `*.env.sops` in the
  binary format, because it picks the format from the last extension.
  quayside stripped `.sops` and read them as dotenv. The stored format is now
  detected from the content, with real-sops tests for both kinds.
- Pitfall found: a repo with a development `docker-compose.yml` and a
  `docker-compose.prod.yml` needs `compose.files`, or quayside would deploy the
  development file.
- [migrating.md](migrating.md) records the coexistence model, the lock
  sharing and the per-project checklist.

- Follow-up: when `compose.files` is not set and the compose dir holds more
  than one compose file, the project config is now invalid, both for
  `validate` and at deploy time (exit 3), instead of picking one in a fixed
  order.

### Dashboard

- `quayside web [--listen ADDR]`: read-only dashboard in the new `internal/web`
  package. Overview with a recent-deploys feed, project page (config summary,
  hold, rollback targets, paginated history, hint commands), deploy page with
  step anchors and live follow of a running log, `/api/status`, `/healthz`.
  Server-rendered, embedded assets, CSP without inline scripts, light and dark.
- The listener binds with `IP_FREEBIND` on Linux, so a WireGuard address that
  is not up yet at boot is not a problem. The mux is shared: v0.2 adds
  `/hooks/` to it. No authentication by design.
- Logs are served only through the path the store records, and only when it
  resolves inside `state_dir/logs`; responses are capped at 5 MiB.
- Added `examples/systemd/quayside-web.service` (user unit, hardened).
- Decision: opening the store runs migrations, so the very first start on an
  empty state dir creates the database. After that the dashboard never writes.

### Dashboard in production

- `quayside web` runs on the production host as a systemd user unit, bound to
  the WireGuard address only, with no authentication by design. A firewall
  rule allows its port on the VPN interface and nowhere else.
- The installer had bugs, found in review and fixed:
  - `install -d -m 700` on an existing directory changes its mode. It had
    tightened the old chain's log directories from 775 to 700; they were
    restored by hand.
  - Lock links were created for every log directory instead of only for the
    deployable projects.
  - The new binary was installed before it was validated against the config.
  - The service was declared healthy on `is-active` alone. Waiting for
    `/healthz` instead then caught a crash loop.
- The crash loop came from hardening that a `--user` unit cannot apply
  (`ProtectKernel*`, `ProtectControlGroups`): the service exited with
  status=218/CAPABILITIES. Those settings are now out of the example unit.

### Third project

- A third production project, with one sops secret and no hooks, moved over
  without changes to quayside.
- Bug found and fixed: secret masking also hid trivial values. The
  deploy log showed `prune.images: ***`, most likely because the project's
  `.env` has a value such as `false`. Booleans and nulls are no longer masked.

### Fourth project

- A fourth project, again with one secret and no hooks, moved over. Its deploy
  log confirms the masking fix on the production host.

### All projects moved

- The remaining seven projects moved over, so the old script now only serves
  two special cases that were never part of it.
- A project whose secret must belong to another uid moved without `secrets:`:
  the chain that updates the secrets repository writes that file, with the
  right owner.
- A legacy smoke test failed because hooks now run with `set -e`, and it ended
  without a word. The hook was fixed, and the shim now names the command that
  failed.
- Values equal to the project name are no longer masked.
- Pruning had been done by the old deploy script, so after the move nothing
  pruned. The build cache prune is now on, and images are pruned by a cron job.

## 2026-12-10 (v0.2: the daemon)

- Decision: quayside is meant to be the deploy path for new compose projects,
  on the production VPS and on other hosts (the UM780, more nodes later), not
  only a replacement for the old chain. Each host runs its own daemon; a host
  the forge cannot reach relies on the poller.
- `internal/server`:
  - Queue: one worker per project; triggers that arrive during a deploy
    collapse into one pending entry with the newest sha; dedup on sha against
    the running and the pending entry; `--force` sticks; a running deploy is
    never cancelled.
  - Webhook `POST /hooks/{project}` on the dashboard's listener: HMAC-SHA256
    from Forgejo, Gitea or GitHub headers, constant-time compare, 1 MiB cap,
    ping, other events and other branches answered 202 and ignored. The
    secret file is read on every request, so rotation needs no reload.
  - Poller: first pass at start, then every `poll_interval`. Rules in
    `NeedsDeploy`, table-tested.
  - Socket API at `<state_dir>/quayside.sock` (0600) and its client: the CLI
    streams the deploy by following the log file, and falls back to running
    in-process when no daemon listens.
- `quayside serve` and `quayside reload`. SIGHUP rereads the host config
  (refused if invalid or if `state_dir` changed). SIGTERM drains: no new work,
  running deploys get `--grace`, a second signal aborts them.
- Pipeline: `Deps.OnStart` reports the deploy id and log as soon as the run
  has them; `DeployIfNeeded` holds the "up to date" check that the CLI and the
  daemon share.
- The dashboard reads the host config through a function, so a reload
  reaches it.
- `quayside status` shows the daemon's running and pending deploys.
- `examples/systemd/quayside.service`: `KillMode=mixed` so that a stop only
  signals the daemon, `TimeoutStopSec` above the grace, `ExecReload`.
- Decisions where the design was silent:
  - The socket is in the state dir, not in `$XDG_RUNTIME_DIR`: SSH
    forced-command sessions may lack that variable.
  - The poller does not retry a sha whose last attempt failed or was
    rejected; it does retry an aborted one. A never-deployed project is
    queued, which is what makes "add to config + reload" enough.
  - Unknown projects and projects without a webhook secret both answer 404.
  - A client of the socket may only record the triggers `manual` and `ssh`.
- e2e: 19 new checks (CLI through the socket, forged and signed webhooks,
  other branch, clean stop, fallback without a daemon, poller without
  redeploys). 56/56 on the UM780 (amd64). `scripts/dev/e2e-um780.sh` runs
  the suite there and makes its age/sops fixtures in the dev container.
- New guide: [adding-a-project.md](adding-a-project.md). The migration guide
  has a section on moving a host to the daemon.

### The daemon in production

- The production host runs `quayside serve` (unit `quayside.service`) instead
  of `quayside web`. The CI still calls `ssh-dispatch`, which now hands each
  deploy to the daemon's queue; the poller runs every 5m.
- Before the first start, every remote head was compared with the deployed
  commit. One project was a `[skip ci]` docs commit ahead, which the poller
  would have deployed on its first pass. It was deployed by hand first. Note:
  the poller and the webhook ignore `[skip ci]`.
- Forgejo blocks webhooks to private addresses by default
  (`ALLOWED_HOST_LIST = external`), and the daemon listens on a WireGuard
  address.
- Decision, the same day: no push webhooks and no poller on that host. Every
  deploy job there runs the tests before the SSH call, and uses
  `paths-ignore`, so the CI is the gate; the poller and a webhook would deploy
  heads the CI has not passed or skips. The daemon runs with `--no-poll`; the
  poller had been on for eight minutes and queued nothing. The CI keeps
  calling `ssh-dispatch`, which now goes through the daemon's queue. The docs
  say how to choose the trigger, and a commit-status gate is an open question
  for v0.3.
- Pitfall: Forgejo reads `[skip ci]` anywhere in a commit message, the body
  included. A commit whose body only mentioned it started no run.

## 2026-12-10 (retired)

- Decision: quayside is retired. The same infrastructure already deploys its
  compose stacks with Komodo (with an agent on the production host), and the
  dashboard, the main thing quayside added there, is not something anyone
  checks. Two deploy platforms are not worth one maintainer.
- The production host went back to its previous chain exactly as it was
  before the migration (dispatcher, image pruning, crontab), with one fix
  kept. A dispatched deploy went through the old chain green. The daemon, the
  binary, the state, the firewall rule, the `:qs-*` tags and the
  `.quayside.yaml` files of the projects are gone.
- The repository is archived.

## Next

Nothing: the project is archived.
