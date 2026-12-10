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

## Next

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
