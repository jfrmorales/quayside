set -Eeuo pipefail
C=(); IFS=: read -ra _f <<<"$COMPOSE_FILE"; for f in "${_f[@]}"; do C+=(-f "$f"); done
PROY=$QUAYSIDE_PROJECT SHA=$QUAYSIDE_SHA
source "$1"
declare -F "$2" >/dev/null || exit 87    # the file does not define this phase
trap 'rc=$?; echo "hook: command failed with status $rc: $BASH_COMMAND" >&2' ERR
"$2"
