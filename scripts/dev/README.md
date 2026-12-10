# Development environment

Tests and builds run on the UM780, in a container, through one script:

| Task | Command |
|---|---|
| Tests | `scripts/dev/um780.sh make test` |
| Format and vet | `scripts/dev/um780.sh make lint` |
| Linux binaries | `scripts/dev/um780.sh --fetch dist make cross` |
| Real-Docker e2e suite | `scripts/dev/e2e-um780.sh` |

The working tree, uncommitted changes included, is copied to `~/dev/quayside`
on the UM780. That copy is disposable. Go caches persist in podman volumes.

The e2e runner builds the binaries in the container, makes its age key and
sops fixture there once (kept in `.dev-out/e2e/` of the remote copy), and runs
`test/e2e/e2e.sh` on the UM780 host itself, because it needs the real docker
engine. Everything it creates is named `qs-e2e-*` and removed at the end; the
daemon part uses port 19181 on loopback (`QS_PORT`).

Pitfall: git metadata may not be usable inside the container, so
`GOFLAGS=-buildvcs=false` is set.
