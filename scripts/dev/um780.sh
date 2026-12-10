#!/usr/bin/env bash
# Runs a command of this repository on the UM780, inside the dev container.
#
#   scripts/dev/um780.sh make test
#   scripts/dev/um780.sh --fetch dist make cross
set -euo pipefail

HOST=${UM780_HOST:-um780}
REPO=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
REMOTE=dev/quayside
IMAGE=quayside-dev

fetch=
if [[ ${1:-} == --fetch ]]; then
    fetch=${2:?--fetch needs a path}
    shift 2
fi
[[ $# -gt 0 ]] || { echo "usage: $0 [--fetch <path>] <command>" >&2; exit 2; }

ssh "$HOST" "mkdir -p $REMOTE"
rsync -az --delete --exclude .dev-out/ --exclude dist/ "$REPO/" "$HOST:$REMOTE/"

TAG=$(sha256sum "$REPO/scripts/dev/Containerfile" | cut -c1-12)
ssh "$HOST" "podman image exists $IMAGE:$TAG || podman build -t $IMAGE:$TAG -f $REMOTE/scripts/dev/Containerfile $REMOTE/scripts/dev"

cmd=$(printf '%q ' "$@")
ssh "$HOST" "cd $REMOTE && podman run --rm --init -v \"\$PWD\":/w:Z -w /w \
    -v quayside-gomod:/go/pkg/mod -v quayside-gocache:/root/.cache/go-build \
    -e GOFLAGS=-buildvcs=false $IMAGE:$TAG $cmd"

if [[ -n $fetch ]]; then
    rsync -az "$HOST:$REMOTE/${fetch%/}" "$REPO/"
fi
