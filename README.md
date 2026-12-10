# quayside

GitOps deployments for plain `docker compose` on a single host: on-host builds,
sops/age secrets, image-tag rollback, health gates and hooks, with no reverse proxy
and no Kubernetes.

**Archived (2026-12-10).** quayside reached production (eleven projects on one
host, v0.1 engine and v0.2 daemon) and was retired the same day: the
infrastructure already runs Komodo for compose stacks, and a second deploy
platform with its own dashboard was not worth maintaining. The host went
back to its previous script-based chain. The code, the docs and the
unfinished v0.3 CI gate (branch `wip/ci-gate`) stay here for reference.

- [docs/motivation.md](docs/motivation.md): why this exists, what was evaluated and the requirements.
- [docs/design.md](docs/design.md): architecture, config model, deploy pipeline and milestones.
- [docs/adding-a-project.md](docs/adding-a-project.md): deploying a new compose project with the daemon.
- [docs/migrating.md](docs/migrating.md): moving a host from a script-based deploy chain, one project at a time, and then to the daemon.

## License

Apache-2.0. See [LICENSE](LICENSE).
