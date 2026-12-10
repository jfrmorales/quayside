# Development environment

Tests and builds run on the UM780, in a container, through one script:

| Task | Command |
|---|---|
| Tests | `scripts/dev/um780.sh make test` |
| Format and vet | `scripts/dev/um780.sh make lint` |
| Linux binaries | `scripts/dev/um780.sh --fetch dist make cross` |

The working tree, uncommitted changes included, is copied to `~/dev/quayside`
on the UM780. That copy is disposable. Go caches persist in podman volumes.

Pitfall: git metadata may not be usable inside the container, so
`GOFLAGS=-buildvcs=false` is set.
