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

## Next

- Real-docker end-to-end run on an arm64 host (build tag `e2e`): name clash,
  orphans, tagging and retention, rollback and release, prune.
- v0.2: `serve` (webhook, poller, queue with coalescing, socket API).
- Release binaries and the systemd unit.

## Earlier plan (done or superseded)


- `internal/gitops` (fetch, reset, branch resolution) and `internal/lock`
  behind interfaces with in-memory fakes.
- `internal/compose` and `internal/docker` wrappers; wire the health gate to
  real container snapshots (including orphans of the compose project).
- `internal/secrets` (sops decrypt, atomic write, `--check`) and
  `internal/hooks`.
- `internal/store` (SQLite history) and the pipeline, then `deploy`.
- Release binaries and an e2e suite (build tag `e2e`) once there is something
  to deploy.

### Repository hosting

- The primary repository is now a self-hosted Forgejo instance, where CI runs
  on Forgejo Actions. The GitHub repository is a push mirror of it.
- The health gate fails when the project has no containers at all. A
  successful `up` that leaves nothing running must not be tagged as good.

### End-to-end run against real Docker

- `test/e2e/e2e.sh` builds a throwaway project with a bare remote, sops/age
  secrets and hooks, and runs the v0.1 commands against a real Docker engine.
  The first run passed all 37 checks on an amd64 host with compose v2. The
  scenarios cover first deploy, the no-op redeploy, an update, a failed health
  gate that must not tag, rollback with hold, release, retention, secret
  drift, a container_name clash and ssh-dispatch validation. The run also
  checks that secrets are masked in the deploy log.
- Pruning can now be turned off per step (`prune.images`, `prune.buildx`).
  The e2e run turns both off, so it never touches other images or build
  caches on the host.

## Next

- Run the e2e suite on the arm64 production host, then migrate the first real
  project by making `ssh-dispatch` the forced-command of the CI key.
- v0.2: daemon, webhook, poller and queue.
