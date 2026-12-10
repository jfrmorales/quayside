# Migrating from a script-based deploy chain

This guide covers moving a host from a home-grown deploy chain (CI → SSH
forced-command → deploy script) to quayside one project at a time, with both
chains running side by side. It is written from a real migration. The
pitfalls listed below are the ones that came up.

## Coexistence model

```
push -> CI -> ssh deploy@host "<project>" -> old dispatcher script
                 ├─ <project> migrated -> quayside ssh-dispatch
                 └─ otherwise          -> old deploy script (unchanged)
```

- Keep a plain list of migrated projects next to the dispatcher (one name per
  line). The dispatcher compares the requested name against it exactly and
  `exec`s `quayside ssh-dispatch`, which validates the name again against its
  own host config. `SSH_ORIGINAL_COMMAND` stays in the environment for it.
- To move a project back to the old chain, remove its line from the list.
- Keep the host config (`config.yaml`) in the infrastructure repository, with
  `~/.config/quayside/config.yaml` a symlink to it. A push to that repository
  then updates the config.
- Remember that sshd reads a forced-command script from disk *before* any pull.
  A change to the dispatcher applies from the next SSH call, not the current one.

## Share the locks

Both chains must exclude each other, both per project and for the global build
lock. quayside uses `flock` on plain files under `state_dir/locks/`, and flock
follows symlinks. If those files are symlinks to the old chain's lock files,
both chains lock **the same file**:

```
locks/build.0              -> <old chain's global build lock>
locks/project.<name>       -> <old chain's per-project lock>
locks/secrets.<source>     -> <lock the old chain holds while pulling that repo>
```

- This needs `build_concurrency: 1`, so that there is a single `build.0` slot.
- Link the project locks of **every** project the old chain knows, not only
  the migrated ones. Then a manual `quayside deploy` cannot overlap an old
  deploy either.
- Check the exclusion once. Hold the old lock with `flock <file> sleep 5 &`,
  then try a non-blocking `flock` on the quayside path: it must fail.
- quayside releases a secrets-source lock right after its `pull --ff-only` and
  before it takes the build lock. A chain that never takes project locks
  therefore cannot deadlock with it.

## Leave housekeeping to one chain

While both chains run, turn quayside's pruning off:

```yaml
prune:
  images: false
  buildx: false
```

quayside's image pruning would delete the old chain's rollback tags. Make the
old prune script keep `:qs-*` tags as well, or it deletes quayside's rollback
images, which no container uses.

If the old deploy script is what runs the pruning, nothing runs it once the
last project has moved. Turn on `prune.buildx`, and either turn on
`prune.images` or schedule the old prune script (cron or a timer).

## Per project

1. **Compose files.**
   - If the repo has more than one compose file (a development
     `docker-compose.yml`, an override, a `docker-compose.prod.yml`), set
     `compose.files` in `.quayside.yaml`. quayside refuses to guess
     (exit 3 with a validation problem), because in such repos
     `docker-compose.yml` is usually the development file.
   - If the compose file is in a subdirectory, set `compose.dir`.
2. **Compose project name.** quayside runs compose in the compose dir without
   `-p`, like a script that does `cd <dir> && docker compose -f ...`. Compare
   the `com.docker.compose.project` label of the running containers with what
   quayside will use. A different project name means different named volumes,
   and the app would start with empty data.
3. **Secrets.**
   - Copy the destination path and mode from the old decrypt script.
   - Run `quayside secrets --check <project>` before the first deploy. It must
     report `ok`, which proves that both chains write the same bytes.
   - Files named `*.env.sops` are often stored in the sops **binary** format,
     because the sops CLI picks the format from the last extension. quayside
     detects the stored format from the content, so both kinds work.
4. **Hooks.** Point `hooks.legacy_bash` at the old hooks file, or move the
   hooks to `.quayside/hooks/<phase>`. Every phase runs with `set -e`. A script
   that called them as `if ! smoke_test; then` had `set -e` off inside the
   function, so a command that exits non-zero on purpose (`openssl s_client`
   against a server that asks for a client certificate) now ends the hook. Add
   `|| true` where the exit status does not decide.
5. **First deploy by hand:** `quayside deploy <project>`. If the image did not
   change, compose leaves the running container alone.
6. **Enable** the project in the dispatcher list and check the routing with a
   CI run. A run with no new commit answers "up to date", which still proves
   the path through the dispatcher.

## Rollback during the migration

A project deployed by quayside rolls back with `quayside rollback <project>`,
which uses the `:qs-<sha>` tags. The old rollback script only knows the old
chain's tags. Its older tags still work for images built before the
migration.

## Moving to the daemon (v0.2)

Once the projects deploy through `quayside ssh-dispatch`, the daemon takes
over the runs: with a daemon running, `ssh-dispatch` and `quayside deploy`
hand the deploy to its queue and follow its log.

**Keep the CI as the trigger when it gates deploys.** If the deploy jobs run
tests before the SSH call, a push webhook or the poller would deploy commits
the CI has not passed (or skips on purpose). On such a host run the daemon
with `--no-poll`, skip step 4 and keep the SSH key; the daemon still brings
the queue, the coalescing and the dashboard. That was the case on the first
production host.

1. **Install** the new binary and validate it against the live config
   (`quayside validate`) before restarting anything.
2. **Look before the first start.** On start the poller queues every project
   whose remote head is not deployed with a good result. Run
   `quayside status` and compare with the remote heads; a project the CI
   never deployed (a failed job, a push while the host was down) deploys on
   the first pass. A head whose last attempt failed is left alone.
3. **Swap the units.** `quayside serve` serves the dashboard itself on the same
   address, so stop `quayside-web.service` first:
   ```sh
   systemctl --user disable --now quayside-web
   systemctl --user enable --now quayside       # examples/systemd/quayside.service
   journalctl --user -u quayside -f
   ```
   The unit needs `KillMode=mixed` and a `TimeoutStopSec` longer than
   `--grace`, or a restart kills the git and compose processes of a running
   deploy.
4. **Webhooks, one project at a time** (only for projects the CI does not gate). Write a secret
   (`umask 077; openssl rand -hex 32 > ~/.config/quayside/hooks/<p>.secret`),
   set `webhook_secret_file`, `quayside reload`, and add the webhook in the
   forge (see [adding-a-project.md](adding-a-project.md); the forge may have
   to allow the daemon's private address). Use the forge's
   "test delivery": a 202 means the signature matched (the daemon log shows
   what it did with it), a 401 means the secret differs.
5. **Retire the SSH path** once no project needs it: remove the deploy job
   from the CI workflows, then the forced-command key from `authorized_keys`
   and the old dispatcher.

Housekeeping does not change: the daemon prunes after each deploy as the CLI
did, following `prune.images` and `prune.buildx`.
