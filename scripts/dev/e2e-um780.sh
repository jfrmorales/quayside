#!/usr/bin/env bash
# Runs the real-Docker e2e suite (test/e2e/e2e.sh) on the UM780.
#
#   scripts/dev/e2e-um780.sh
#
# 1. Builds the Linux binaries in the dev container.
# 2. Makes the fixtures in the dev container, once: an age key and a sops
#    dotenv file encrypted for it, under .dev-out/e2e/ of the remote copy
#    (kept between runs; nothing is installed on the host).
# 3. Runs the suite on the host, where docker is.
set -euo pipefail

HOST=${UM780_HOST:-um780}
HERE=$(dirname "$0")
REMOTE=dev/quayside

"$HERE/um780.sh" make cross
"$HERE/um780.sh" sh -c '
set -e
d=.dev-out/e2e
mkdir -p "$d"
if [ ! -s "$d/age.key" ]; then
    go run filippo.io/age/cmd/age-keygen@v1.3.1 -o "$d/age.key" 2>/dev/null
fi
if [ ! -s "$d/app.env.sops" ]; then
    rcpt=$(grep -o "age1[0-9a-z]*" "$d/age.key" | head -1)
    printf "GREETING=hello\nAPI_TOKEN=s3cr3t-e2e-value-123\n" >"$d/app.env"
    go run github.com/getsops/sops/v3/cmd/sops@v3.13.3 encrypt --age "$rcpt" \
        --input-type dotenv --output-type dotenv "$d/app.env" >"$d/app.env.sops"
    rm "$d/app.env"
fi'

arch=$(ssh "$HOST" uname -m)
case $arch in
x86_64) bin=dist/quayside-linux-amd64 ;;
aarch64) bin=dist/quayside-linux-arm64 ;;
*) echo "unsupported arch $arch" >&2; exit 2 ;;
esac
ssh "$HOST" "cd $REMOTE && QS_BIN=$bin QS_AGE_KEY=.dev-out/e2e/age.key QS_SECRET=.dev-out/e2e/app.env.sops test/e2e/e2e.sh"
