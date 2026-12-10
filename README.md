# quayside

GitOps deployments for plain `docker compose` on a single host: on-host builds,
sops/age secrets, image-tag rollback, health gates and hooks, with no reverse proxy
and no Kubernetes.

**Status:** v0.1 (the engine and CLI) deploys every project of one production
host. v0.2, the daemon, is implemented and passes the real-Docker e2e suite:
`quayside serve` takes webhooks from Forgejo, Gitea and GitHub, polls the
remotes as a safety net, queues deploys (one per project, with coalescing) and
serves the read-only dashboard. The CLI joins its queue over a unix socket. See
[examples/systemd/quayside.service](examples/systemd/quayside.service).

The dashboard (projects, history, live deploy logs, rollback targets) has no
authentication: bind it to a private interface. `quayside web` serves it alone
on a host without the daemon.

- [docs/motivation.md](docs/motivation.md): why this exists, what was evaluated and the requirements.
- [docs/design.md](docs/design.md): architecture, config model, deploy pipeline and milestones.
- [docs/adding-a-project.md](docs/adding-a-project.md): deploying a new compose project with the daemon.
- [docs/migrating.md](docs/migrating.md): moving a host from a script-based deploy chain, one project at a time, and then to the daemon.

## License

Apache-2.0. See [LICENSE](LICENSE).
