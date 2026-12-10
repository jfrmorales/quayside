# Motivation

## The problem

quayside comes from a real setup: one ARM64 (aarch64) VPS running about a dozen
`docker compose` projects plus a few infrastructure stacks, deployed on every push.

The current deploy chain is home-grown:

```
push to the default branch (self-hosted Forgejo)
  └─ CI job
       └─ ssh deploy@vps "<project>"            (forced-command, single key)
            └─ dispatcher: validates <project> against a deploy map
                 └─ deploy script:
                      ├─ git fetch + reset --hard origin/<branch>
                      ├─ decrypt secrets (sops + age) into .env files
                      ├─ optional project hooks: pre_deploy
                      ├─ docker compose up -d --build   (global build lock)
                      ├─ wait until containers are running/healthy
                      ├─ optional project hooks: post_deploy, smoke_test
                      ├─ tag built images :ci-<sha>  (keep last N, for rollback)
                      └─ prune images and buildx cache
```

It works and every rough edge in it is documented, but it is about 1,000 lines of
bash spread over several scripts, and much of that is boilerplate any compose
deployment needs:

- **No visibility.** There is no history or deploy state beyond log files, and no
  single "what is running, from which commit" view.
- **Push model over SSH.** The CI needs a key into the host, and the forced-command
  is read *before* the repo is updated, so changing the deploy logic takes two pushes.
- **Hard to test.** Testing the chain needs fake `docker` and `sops` shims.
- **Onboarding a project is manual,** with steps spread across several files.

## What we evaluated (December 2026)

| Option | Why it does not fit |
|---|---|
| Kubernetes (k3s) | Single node: no HA gain, constant overhead. Clashes with `network_mode: host` services, per-app isolated networks and a service that must bind `0.0.0.0:443` directly. |
| Komodo (stacks) | No native sops. In "files on server" mode it still needs an external CI + adapter (a sibling setup needed ~1,500 lines of glue). |
| doco-cd | Closest fit (native sops/age, webhooks, plain compose). But it deploys each revision from its own clone, so **relative bind mounts (`./data`) are lost** between revisions. It decrypts sops files only from the deployed repo (no central secrets repo), has no rollback, and building from `build:` is undocumented. |
| Coolify, Dokploy, CapRover, Kamal | Install and own a reverse proxy on 80/443. Most are PaaS-shaped rather than compose-native. |
| Dokku | Not compose-based. |
| Portainer GitOps, Watchtower, Harbormaster, SwarmCD | No sops and/or no image builds. |

None covers all of: plain compose, no proxy, on-host builds, central sops repo,
image-tag rollback, hooks, and in-place deploys.

## Requirements

Must have, derived from the current chain:

1. **Plain compose files, unchanged.** That includes `network_mode: host`, external
   networks and relative bind mounts. No reverse proxy, and no ports taken.
2. **In-place deploys.** Compose runs in the project's working tree, so relative
   bind mounts keep pointing at the same data across revisions.
3. **On-host builds** (`build:`), arm64 first-class, with a **global build lock** so
   two heavy builds (e.g. Next.js, 2–4 GB each) never run at once on a small host.
4. **Secrets with sops + age**, including from a **central secrets repo** separate
   from the project repos. Decrypted files go to the destination path with a mode
   and owner per file, and a `--check` mode verifies disk == repo.
5. **Rollback:** tag every verified build `:<prefix>-<sha>` (retention N) and roll
   back by re-tagging and recreating, without rebuilding (rebuilds are not
   reproducible). Stacks fully pinned by digest roll back via git revert.
6. **Health gate:** wait for containers to be running/healthy and fail the deploy
   if they are not. Only tag what passed.
7. **Hooks:** pre-deploy, post-deploy and smoke-test, per project, from the
   project's repo.
8. **Triggers:** a webhook from Forgejo/Gitea (and GitHub), plus a manual CLI. No
   inbound SSH from CI.
9. **Concurrency safety:** one deploy per project at a time, deploys queued rather
   than cancelled mid-way, and recovery from a half-created container that holds
   a fixed `container_name`.
10. **Housekeeping:** prune dangling and digest-pinned unused images, and cap the
    buildx cache for *every* builder in use (not just `default`).
11. **Declarative per-project config** instead of a central map.
12. **Observability:** deploy history and per-deploy logs that survive the CI job.

Nice to have: a deploy status reported back to the forge (commit status),
notifications, a small read-only web UI or TUI, and Prometheus metrics.

## Non-goals

- Multi-node scheduling, HA or service discovery. That is Kubernetes' job.
- Reverse proxy, TLS or DNS management.
- Being a PaaS. quayside deploys compose projects. It does not create them.
