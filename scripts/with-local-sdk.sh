#!/usr/bin/env bash
# Run a consumer's command with this checkout, without editing either go.mod.
set -euo pipefail

if [[ $# -lt 2 || ! -f "$1/go.mod" ]]; then
  echo "usage: bash $0 <consumer module directory> <command> [args...]" >&2
  exit 2
fi
sdk=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
consumer=$(realpath "$1")
shift
module=github.com/SyngUp/amcore-hiro-go
modules=("$sdk" "$consumer")
if awk -v m="$module/player" '$1 == m { found=1 } END { exit !found }' "$consumer/go.mod"; then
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
  done < <(awk -v m="$module" '$1 == m || $1 == m "/player" { print $1, $2 }' "$dir/go.mod")
done
"$@"
