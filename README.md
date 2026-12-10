# quayside

GitOps deployments for plain `docker compose` on a single host: on-host builds,
sops/age secrets, image-tag rollback, health gates and hooks, with no reverse proxy
and no Kubernetes.

**Status:** v0.1 engine in progress. The CLI (deploy, rollback, release, status,
history, logs, secrets, prune, ssh-dispatch) is wired and tested against fakes;
it has not run against a real Docker host yet. The daemon (`serve`) is v0.2.

`quayside web` serves a read-only dashboard (projects, history, live deploy
logs, rollback targets) with no external assets. It has no authentication: bind
it to a private interface. See the Dashboard section of the design doc and
[examples/systemd/quayside-web.service](examples/systemd/quayside-web.service).

- [docs/motivation.md](docs/motivation.md): why this exists, what was evaluated and the requirements.
- [docs/design.md](docs/design.md): architecture, config model, deploy pipeline and milestones.
- [docs/migrating.md](docs/migrating.md): moving a host from a script-based deploy chain, one project at a time.

## License

Apache-2.0. See [LICENSE](LICENSE).
