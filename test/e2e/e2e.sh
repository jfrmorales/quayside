#!/usr/bin/env bash
# End-to-end test of quayside against a real Docker engine.
#
# It builds a throwaway project in a scratch directory (a bare "remote", a
# working clone for commits and the deploy tree quayside manages), then runs
# the v0.1 commands through the scenarios that matter: first deploy, no-op
# redeploy, update, failed health gate, rollback + hold, release, secret drift,
# a container_name clash and ssh-dispatch input validation. Then the v0.2
# daemon: CLI deploys through its socket, a signed webhook, a forged one, the
# poller and a clean stop.
#
# Everything it creates is named qs-e2e-* and removed at the end. Pruning is
# turned off in the generated host config, so it never touches other images
# or build caches on the host.
#
# Usage:
#   QS_BIN=/path/to/quayside \
#   QS_AGE_KEY=/path/to/age.key \
#   QS_SECRET=/path/to/app.env.sops \
#   test/e2e/e2e.sh [scratch-dir]
#
# QS_SECRET must be a sops dotenv file encrypted for QS_AGE_KEY that defines
# GREETING and API_TOKEN. Requires docker (with compose v2), git, curl and
# openssl. QS_PORT (default 19181) is the daemon's HTTP port on 127.0.0.1.
set -Eeuo pipefail

: "${QS_BIN:?set QS_BIN to the quayside binary}"
: "${QS_AGE_KEY:?set QS_AGE_KEY to the age identity file}"
: "${QS_SECRET:?set QS_SECRET to the encrypted dotenv file}"
QS_BIN=$(realpath "$QS_BIN")
QS_AGE_KEY=$(realpath "$QS_AGE_KEY")
QS_SECRET=$(realpath "$QS_SECRET")

ROOT=${1:-$(mktemp -d -t qs-e2e.XXXXXX)}
mkdir -p "$ROOT"
ROOT=$(realpath "$ROOT")
REMOTE=$ROOT/remote.git
WORK=$ROOT/work
DEPLOY=$ROOT/deploy/shop
STATE=$ROOT/state
CFG=$ROOT/config.yaml
PORT=${QS_PORT:-19181}
HOOK_SECRET=$ROOT/hook.secret
DAEMON_PID=
CONTAINER=qs-e2e-web
IMAGE=qs-e2e-web

PASS=0
FAIL=0
ok() { PASS=$((PASS + 1)); printf '  \033[32mok\033[0m   %s\n' "$*"; }
ko() { FAIL=$((FAIL + 1)); printf '  \033[31mFAIL\033[0m %s\n' "$*"; }
step() { printf '\n== %s\n' "$*"; }

cleanup() {
	step "cleanup"
	if [ -n "$DAEMON_PID" ]; then kill "$DAEMON_PID" 2>/dev/null || true; wait "$DAEMON_PID" 2>/dev/null || true; fi
	if [ -d "$DEPLOY" ]; then
		(cd "$DEPLOY" && docker compose down --remove-orphans >/dev/null 2>&1) || true
	fi
	docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
	docker image ls --format '{{.Repository}}:{{.Tag}}' | grep "^$IMAGE:" | xargs -r docker image rm -f >/dev/null 2>&1 || true
	if [ "${QS_KEEP:-0}" != 1 ]; then rm -rf "$ROOT"; fi
}
trap cleanup EXIT

# qs runs quayside with the test config; the exit code is kept in $rc.
qs() {
	set +e
	"$QS_BIN" --config "$CFG" "$@" >"$ROOT/last.out" 2>&1
	rc=$?
	set -e
	sed 's/^/     | /' "$ROOT/last.out" | tail -n "${QS_TAIL:-6}"
}
expect_rc() { if [ "$rc" = "$1" ]; then ok "$2 (exit $rc)"; else ko "$2: want exit $1, got $rc"; fi; }

served() { docker exec "$CONTAINER" wget -qO- http://127.0.0.1:8080/ 2>/dev/null || true; }
sha_of() { git -C "$WORK" rev-parse HEAD; }
has_tag() { docker image inspect "$IMAGE:qs-${1:0:12}" >/dev/null 2>&1; }
latest_log() { ls -t "$STATE"/logs/shop/*.log | head -1; }

commit() { # commit <version> [broken]
	local port=8080
	[ "${2:-}" = broken ] && port=9999
	echo "version $1" >"$WORK/index.html"
	sed -i "s/-p\", \"[0-9]*\"/-p\", \"$port\"/" "$WORK/Dockerfile"
	git -C "$WORK" add -A
	git -C "$WORK" commit -qm "version $1"
	git -C "$WORK" push -q origin HEAD:main
}

step "setup in $ROOT"
git init -q --bare -b main "$REMOTE"
git clone -q "$REMOTE" "$WORK" 2>/dev/null
git -C "$WORK" config user.email e2e@example.invalid
git -C "$WORK" config user.name e2e
mkdir -p "$WORK/secrets" "$WORK/.quayside/hooks"
cp "$QS_SECRET" "$WORK/secrets/app.env.sops"
cat >"$WORK/Dockerfile" <<'EOF'
FROM busybox:1.37
COPY index.html /www/index.html
CMD ["httpd", "-f", "-p", "8080", "-h", "/www"]
EOF
cat >"$WORK/compose.yaml" <<EOF
services:
  web:
    build: .
    image: $IMAGE
    container_name: $CONTAINER
    env_file: .env
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://127.0.0.1:8080/"]
      interval: 2s
      timeout: 2s
      retries: 3
      start_period: 2s
EOF
cat >"$WORK/.quayside.yaml" <<'EOF'
health:
  timeout: 40s
  stable_after: 5s
rollback:
  keep: 2
hooks:
  timeout: 1m
EOF
cat >"$WORK/.quayside/hooks/pre-deploy" <<'EOF'
#!/bin/sh
echo "pre-deploy for $QUAYSIDE_PROJECT at $QUAYSIDE_SHA"
EOF
cat >"$WORK/.quayside/hooks/smoke-test" <<'EOF'
#!/bin/sh
set -e
# Echo a secret on purpose: the deploy log must show it masked.
docker exec qs-e2e-web sh -c 'echo "token is $API_TOKEN"'
docker exec qs-e2e-web wget -qO- http://127.0.0.1:8080/ | grep -q version
EOF
chmod +x "$WORK"/.quayside/hooks/*
printf '.env\n' >"$WORK/.gitignore"
commit 1
openssl rand -hex 24 >"$HOOK_SECRET"
chmod 600 "$HOOK_SECRET"
mkdir -p "$(dirname "$DEPLOY")"
git clone -q "$REMOTE" "$DEPLOY" 2>/dev/null
cat >"$CFG" <<EOF
state_dir: $STATE
age_key_file: $QS_AGE_KEY
poll_interval: 2s
prune:
  images: false
  buildx: false
projects:
  shop:
    repo: $REMOTE
    path: $DEPLOY
    webhook_secret_file: $HOOK_SECRET
    secrets:
      - source: repo
        file: secrets/app.env.sops
        dest: .env
        mode: "0600"
EOF
qs validate
expect_rc 0 "validate"

step "1. first deploy"
V1=$(sha_of)
qs deploy shop
expect_rc 0 "deploy v1"
[[ "$(served)" == "version 1" ]] && ok "serves version 1" || ko "serves: $(served)"
has_tag "$V1" && ok "tagged :qs-${V1:0:12}" || ko "no :qs tag for v1"
[ "$(stat -c %a "$DEPLOY/.env")" = 600 ] && ok ".env written with mode 0600" || ko ".env mode"
LOG=$(latest_log)
if grep -q 's3cr3t-e2e-value-123' "$LOG"; then ko "secret leaked into $LOG"; else ok "secret absent from the log"; fi
grep -q 'token is \*\*\*' "$LOG" && ok "secret masked in the log" || ko "masked secret not found in the log"

step "2. redeploy, nothing new"
qs deploy shop
expect_rc 0 "deploy again"
grep -qi 'up to date' "$ROOT/last.out" && ok "reports up to date" || ko "no 'up to date' message"

step "3. update"
commit 2
V2=$(sha_of)
qs deploy shop
expect_rc 0 "deploy v2"
[[ "$(served)" == "version 2" ]] && ok "serves version 2" || ko "serves: $(served)"
has_tag "$V2" && ok "tagged :qs-${V2:0:12}" || ko "no :qs tag for v2"

step "4. broken release fails the health gate"
commit 3 broken
V3=$(sha_of)
QS_TAIL=4 qs deploy shop
expect_rc 1 "deploy v3 (broken)"
has_tag "$V3" && ko "broken build was tagged" || ok "broken build not tagged"

step "5. rollback to v1 puts the project on hold"
qs rollback shop
expect_rc 0 "list rollback targets"
grep -q "${V1:0:12}" "$ROOT/last.out" && grep -q "${V2:0:12}" "$ROOT/last.out" && ok "lists v1 and v2" || ko "targets missing"
qs rollback shop "${V1:0:12}"
expect_rc 0 "rollback to v1"
[[ "$(served)" == "version 1" ]] && ok "serves version 1 again" || ko "serves: $(served)"
qs deploy shop
expect_rc 3 "deploy rejected while on hold"

step "6. fix and release"
commit 4

qs release shop
expect_rc 0 "release deploys the head"
[[ "$(served)" == "version 4" ]] && ok "serves version 4" || ko "serves: $(served)"
qs deploy shop
expect_rc 0 "deploys again after release"

step "7. retention keeps 2 tags"
n=$(docker image ls --format '{{.Tag}}' "$IMAGE" | grep -c '^qs-' || true)
[ "$n" = 2 ] && ok "2 :qs tags kept" || ko "$n :qs tags kept, want 2"

step "8. secret drift"
qs secrets --check shop
expect_rc 0 "no drift"
echo 'TAMPERED=1' >>"$DEPLOY/.env"
qs secrets --check shop
expect_rc 1 "drift detected"
qs secrets shop
expect_rc 0 "secrets rewritten"
qs secrets --check shop
expect_rc 0 "no drift after rewrite"

step "9. container_name clash with a leftover container"
docker rm -f "$CONTAINER" >/dev/null
docker create --name "$CONTAINER" busybox:1.37 true >/dev/null
commit 5
qs deploy shop
expect_rc 0 "deploy v5 recovers the name"
[[ "$(served)" == "version 5" ]] && ok "serves version 5" || ko "serves: $(served)"

step "10. ssh-dispatch input validation"
for bad in '' 'shop extra' 'unknown' 'shop; id' '$(id)'; do
	set +e
	SSH_ORIGINAL_COMMAND=$bad "$QS_BIN" --config "$CFG" ssh-dispatch >/dev/null 2>&1
	rc=$?
	set -e
	expect_rc 3 "ssh-dispatch rejects '$bad'"
done
set +e
SSH_ORIGINAL_COMMAND=shop "$QS_BIN" --config "$CFG" ssh-dispatch >/dev/null 2>&1
rc=$?
set -e
expect_rc 0 "ssh-dispatch accepts 'shop'"

step "11. status and history"
QS_TAIL=3 qs status
expect_rc 0 "status"
QS_TAIL=12 qs history shop
expect_rc 0 "history"

start_daemon() { # start_daemon [serve flags...]
	"$QS_BIN" --config "$CFG" serve --listen "127.0.0.1:$PORT" --grace 2m "$@" >>"$ROOT/daemon.log" 2>&1 &
	DAEMON_PID=$!
	for _ in $(seq 100); do
		[ -S "$STATE/quayside.sock" ] && curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && return 0
		sleep 0.1
	done
	ko "daemon did not come up"; tail -5 "$ROOT/daemon.log"; return 1
}
stop_daemon() {
	kill -TERM "$DAEMON_PID"
	set +e
	wait "$DAEMON_PID"
	rc=$?
	set -e
	DAEMON_PID=
}
wait_served() { # wait_served <text> <seconds>
	for _ in $(seq "$2"); do
		[[ "$(served)" == "$1" ]] && return 0
		sleep 1
	done
	return 1
}
wait_finished() { # the latest deploy is no longer running
	for _ in $(seq 120); do
		[ "$("$QS_BIN" --config "$CFG" history shop -n 1 | awk 'NR == 2 {print $6}')" != running ] && return 0
		sleep 1
	done
	return 1
}
last_trigger() { "$QS_BIN" --config "$CFG" history shop -n 1 | awk 'NR == 2 {print $3}'; }
webhook() { # webhook <body> <secret> -> prints the HTTP status
	local sig
	sig=$(printf '%s' "$1" | openssl dgst -sha256 -hmac "$2" -r | cut -d' ' -f1)
	curl -s -o "$ROOT/hook.out" -w '%{http_code}' -X POST "http://127.0.0.1:$PORT/hooks/shop" \
		-H 'Content-Type: application/json' -H 'X-Forgejo-Event: push' \
		-H "X-Forgejo-Signature: $sig" --data-binary "$1"
}

step "12. daemon: CLI deploys go through the socket"
start_daemon --no-poll
qs deploy shop
expect_rc 0 "deploy through the daemon"
grep -qi 'up to date' "$ROOT/last.out" && ok "the daemon reports up to date" || ko "no 'up to date' from the daemon"
QS_TAIL=2 qs deploy --force shop
expect_rc 0 "forced deploy through the daemon"
grep -q '==> result: succeeded' "$ROOT/last.out" && ok "the CLI follows the deploy log" || ko "no followed log in the CLI output"
grep -q 'deploy shop (manual)' "$ROOT/daemon.log" && ok "the daemon ran it" || ko "the daemon log does not show the deploy"

step "13. daemon: webhook"
commit 6
V6=$(sha_of)
BODY=$(printf '{"ref":"refs/heads/main","after":"%s"}' "$V6")
code=$(webhook "$BODY" "wrong-secret")
[ "$code" = 401 ] && ok "a forged webhook is refused (401)" || ko "forged webhook: HTTP $code"
[[ "$(served)" == "version 5" ]] && ok "still serves version 5" || ko "serves: $(served)"
code=$(webhook '{"ref":"refs/heads/other","after":"x"}' "$(cat "$HOOK_SECRET")")
[ "$code" = 202 ] && grep -q ignored "$ROOT/hook.out" && ok "a push to another branch is ignored" || ko "other branch: HTTP $code $(cat "$ROOT/hook.out")"
code=$(webhook "$BODY" "$(cat "$HOOK_SECRET")")
[ "$code" = 202 ] && ok "a signed webhook is accepted (202)" || ko "signed webhook: HTTP $code $(cat "$ROOT/hook.out")"
wait_served "version 6" 120 && ok "serves version 6" || ko "serves: $(served)"
wait_finished || ko "the webhook deploy did not finish"
[ "$(last_trigger)" = webhook ] && ok "recorded as a webhook deploy" || ko "last trigger: $(last_trigger)"
has_tag "$V6" && ok "tagged :qs-${V6:0:12}" || ko "no :qs tag for v6"

step "14. daemon: clean stop"
stop_daemon
expect_rc 0 "SIGTERM stops the daemon"
[ ! -e "$STATE/quayside.sock" ] && ok "socket removed" || ko "socket left behind"
qs deploy shop
expect_rc 0 "without a daemon the CLI deploys by itself"

step "15. daemon: the poller"
start_daemon
commit 7
wait_served "version 7" 120 && ok "the poller deployed version 7" || ko "serves: $(served)"
wait_finished || ko "the poll deploy did not finish"
[ "$(last_trigger)" = poll ] && ok "recorded as a poll deploy" || ko "last trigger: $(last_trigger)"
sleep 5
n=$("$QS_BIN" --config "$CFG" history shop -n 0 | grep -c ' poll ' || true)
[ "$n" = 1 ] && ok "the poller does not redeploy an unchanged head" || ko "$n poll deploys, want 1"
stop_daemon
expect_rc 0 "stop"

printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" = 0 ]
