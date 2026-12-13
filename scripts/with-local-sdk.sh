#!/usr/bin/env bash
# Run a consumer's command with this checkout, without editing either go.mod.
set -euo pipefail

with_player=0
if [[ ${1:-} == --player ]]; then
  with_player=1
  shift
fi

if [[ $# -lt 2 || ! -f "$1/go.mod" ]]; then
  echo "usage: bash $0 [--player] <consumer module directory> <command> [args...]" >&2
  exit 2
fi
sdk=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
consumer=$(realpath "$1")
shift
module=github.com/SyngUp/amcore-hiro-go

# go mod edit writes a standalone "require path version" for the first
# dependency of a new module. Also support the usual grouped require block.
sdk_requirements() {
  awk -v m="$module" '
    $1 == "require" && $2 == "(" { group=1; next }
    $1 == ")" { group=0; next }
    group || $1 == "require" {
      i = group ? 1 : 2
      if ($i == m || $i == m "/player") print $i, $(i+1)
    }' "$1/go.mod"
}
modules=("$sdk")
if [[ $consumer != "$sdk" ]]; then modules+=("$consumer"); fi
if [[ $consumer != "$sdk/player" ]] && { (( with_player )) || grep -qF "$module/player " <<<"$(sdk_requirements "$consumer")"; }; then
  modules+=("$sdk/player")
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOWORK="$tmp/go.work"
go -C "$tmp" work init "${modules[@]}"
# A consumer and the nested player can require different releases. Pin both
# explicitly so graph loading never needs to fetch private SDK versions.
for dir in "${modules[@]}"; do
  while read -r name version; do
    go work edit "-replace=$name@$version=$sdk${name#"$module"}"
  done < <(sdk_requirements "$dir")
done
"$@"
