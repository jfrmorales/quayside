# Adding a project

This is the path for a new compose project on a host that runs the quayside
daemon (`quayside serve`). It takes one host config entry and, optionally,
one webhook in the forge. Moving an existing deploy chain is covered in
[migrating.md](migrating.md).

## 1. In the project repository

The repository only has to be a compose project that runs with
`docker compose up -d --build`. quayside adds nothing to the compose file.

- **One compose file**, or list them. If the compose dir holds more than one
  (`docker-compose.yml` for development and `docker-compose.prod.yml`, say),
  set `compose.files` in `.quayside.yaml`. quayside refuses to guess.
- **Give built services an `image:` name.** Rollback tags that image
  (`<image>:qs-<sha>`). Without one, compose names it `<project>-<service>`,
  which also works but is less obvious.
- **Healthchecks** make the health gate meaningful. A container without one
  counts as up after `health.stable_after` (default 20s) without restarts.
- **Secrets never go in the repo in clear.** Either encrypt them with sops for
  the host's age key and commit them (`source: repo`), or keep them in the
  central secrets repository. Add the decrypted destination (`.env`) to
  `.gitignore`: the deploy resets tracked files to the commit and leaves
  ignored files alone.
- Optional `.quayside.yaml` at the repo root ([example](../examples/.quayside.yaml)):
  compose dir and files, health gate timing, rollback retention and hook
  timeout. It is read after the fetch, so a change applies on the same push.
- Optional hooks: executables in `.quayside/hooks/pre-deploy`, `post-deploy`
  and `smoke-test`. A failing `smoke-test` makes the deploy red and leaves it
  untagged, so it never becomes a rollback target.

## 2. On the host

```sh
git clone git@forge.example:me/shop.git ~/repositories/shop
```

Add the project to the host config (`~/.config/quayside/config.yaml`,
[example](../examples/config.yaml)):

```yaml
projects:
  shop:
    repo: git@forge.example:me/shop.git
    path: ~/repositories/shop
    webhook_secret_file: ~/.config/quayside/hooks/shop.secret   # only for webhooks
    secrets:
      - source: central          # or "repo"
        file: shop/app.env.sops
        dest: .env               # relative to the compose dir
```

Then:

```sh
quayside validate    # host config and every .quayside.yaml
quayside reload      # the daemon rereads the config
```

To deploy at once and watch it: `quayside deploy shop`. With the poller on,
a project that was never deployed is also deployed on its next pass.

## 3. Choose what triggers a deploy

**If the project's CI runs tests, the CI is the trigger.** The webhook and
the poller deploy the head of the branch as soon as they see it: before the
tests finish, when they fail, and for commits the CI skips (`[skip ci]`,
`paths-ignore`). A gated project deploys from the CI instead: the deploy job
runs the tests and then calls `quayside ssh-dispatch` through an SSH
forced-command, which hands the deploy to the daemon's queue and streams its
log and exit code back to the job (see [migrating.md](migrating.md) for the
forced-command). Run the daemon with `--no-poll` on a host whose projects are
all gated, and give them no `webhook_secret_file`.

**If the project has no CI, push is the trigger:** the poller alone (a push
deploys within `poll_interval`) or a webhook as well (at once), as below.

### Webhook

```sh
umask 077; openssl rand -hex 32 > ~/.config/quayside/hooks/shop.secret
```

In Forgejo or Gitea: *Settings → Webhooks → Add webhook → Forgejo* (or
*Gitea*), target URL `http://<listen.addr>/hooks/shop`, content type
`application/json`, the secret from the file, trigger *Push events*. On
GitHub: content type `application/json`, the same secret, *Just the push
event*. The forge must reach `listen.addr`. Pushes to branches other than the
deployed one are ignored.

Forgejo and Gitea refuse webhooks to private addresses by default
(`[webhook] ALLOWED_HOST_LIST = external`). For a daemon on a LAN or VPN
address, add it on the forge, for example
`FORGEJO__webhook__ALLOWED_HOST_LIST=external,10.8.0.5` in its environment.
Otherwise the delivery fails on the forge side and never reaches quayside.

`[skip ci]` in a commit message means nothing to quayside: the webhook and
the poller deploy the head of the branch whatever the message says.

## 4. Check

- `quayside status shop`: current and last good commit, last result, and the
  daemon's queue.
- `quayside logs shop`: the log of the last deploy.
- The dashboard at `http://<listen.addr>/`.
- `quayside rollback shop` lists the commits it can go back to.

## Several hosts

Each host runs its own daemon with its own host config. A project belongs to
the config of the host that runs it. Nothing is shared between hosts but the
repositories: a central secrets repository can serve several hosts if its
files are encrypted for each host's age key.

A host the forge cannot reach, such as a machine at home behind NAT, works
with the poller alone. Leave `webhook_secret_file` out and lower
`poll_interval` if a few minutes is too slow.
