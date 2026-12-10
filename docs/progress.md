# Progress

## 2026-12-10

- Design session. Decisions recorded in [design.md](design.md): Go, Apache-2.0,
  webhook + polling, engine-first migration (v0.1 = CLI behind the existing
  trigger), executable hooks with a legacy bash adapter.
- Added LICENSE.

## Next

- Scaffold the Go module and `internal/config` with `validate`.
- Health gate as a pure state machine with table tests.
- CI on GitHub Actions (arm64 runners): lint, unit tests, release binaries.
