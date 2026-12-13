#!/usr/bin/env bash
# Rehearse two unpublished module versions using committed files only.
# Nothing is tagged, and the candidate sums never enter the real module cache.
set -euo pipefail
if (( $# < 2 )); then
  echo "usage: bash $0 <root-version> <player-version> [consumer-module-dir ...]" >&2
  exit 2
fi
root_version=$1 player_version=$2
shift 2
for version in "$root_version" "$player_version"; do
  if ! [[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]]; then
    echo "invalid version: $version" >&2
    exit 2
  fi
done
sdk=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
rev=$(git -C "$sdk" rev-parse HEAD)
module=github.com/SyngUp/amcore-hiro-go
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOWORK=off CGO_ENABLED=0
# Resolve third-party releases from the normal download cache, read-only.
# Run the workspace tests first to populate it.
cache=$(go env GOMODCACHE)
export GOPROXY="file://$tmp/proxy,file://$cache/cache/download"
export GOMODCACHE="$tmp/modules" GONOPROXY=none GONOSUMDB="$module" GOFLAGS=-modcacherw

stage() {
  local suffix=$1 version=$2
  local path="$module$suffix" build="$tmp/src/$module$suffix@$version"
  local proxy="$tmp/proxy/github.com/!syng!up/amcore-hiro-go$suffix/@v"
  mkdir -p "$proxy" "$build"
  if [[ -z $suffix ]]; then
    git -C "$sdk" archive "$rev" -- . ':!player' | tar -xf - -C "$build"
  else
    git -C "$sdk" archive "$rev:player" | tar -xf - -C "$build"
    # Nested Go modules inherit the repository license when they lack one.
    if [[ ! -f "$build/LICENSE" ]]; then
      cp "$tmp/src/$module@$root_version/LICENSE" "$build/"
    fi
    go -C "$build" mod edit "-require=$module@$root_version"
    go -C "$build" mod download "$module"
  fi
  cp "$build/go.mod" "$proxy/$version.mod"
  printf '%s\n' "$version" > "$proxy/list"
  printf '{"Version":"%s","Time":"%s"}\n' "$version" "$(git -C "$sdk" show -s --format=%cI "$rev")" > "$proxy/$version.info"
  (cd "$tmp/src" && zip -qrD "$proxy/$version.zip" "$path@$version")
  echo "Checking $path@$version ($rev)"
  go -C "$build" vet -mod=readonly ./...
  go -C "$build" build -mod=readonly ./...
}
stage '' "$root_version"
stage /player "$player_version"

check_consumer() {
  local dir=$1
  local modules=("$module")
  go -C "$dir" mod edit "-require=$module@$root_version"
  if grep -Fq "$module/player " "$dir/go.mod"; then
    go -C "$dir" mod edit "-require=$module/player@$player_version"
    modules+=("$module/player")
  fi
  go -C "$dir" mod download "${modules[@]}"
  for name in "${modules[@]}"; do
    local expected=$root_version
    if [[ $name == "$module/player" ]]; then expected=$player_version; fi
    local selected
    selected=$(go -C "$dir" list -mod=readonly -m -f '{{if .Replace}}replace{{else}}{{.Version}}{{end}}' "$name")
    if [[ $selected != "$expected" ]]; then
      echo "$name: selected $selected instead of $expected" >&2
      exit 1
    fi
  done
  go -C "$dir" build -mod=readonly ./...
}

# Compile both actual archives, even when no downstreams are supplied.
mkdir "$tmp/consumer"
go -C "$tmp/consumer" mod init example.org/sdkcheck
go -C "$tmp/consumer" mod edit "-require=$module/player@$player_version" "-require=$module@$root_version"
go -C "$tmp/consumer" build -mod=mod "$module/cmd/amcore" "$module/player/cmd/amplay"
go -C "$tmp/consumer" build -mod=readonly "$module/cmd/amcore" "$module/player/cmd/amplay"

# Optional compatibility matrix. These previously published modules must
# already be in the regular download cache. Do not upgrade the staged root.
for version in ${COMPAT_PLAYERS:-}; do
  dest=$(mktemp -d "$tmp/legacy.XXXXXX")
  echo "Checking $module/player@$version with root $root_version"
  go -C "$dest" mod init example.org/legacy
  go -C "$dest" mod edit "-require=$module/player@$version" "-require=$module@$root_version"
  go -C "$dest" build -mod=mod "$module/player/..."
  [[ $(go -C "$dest" list -mod=readonly -m -f '{{.Version}}' "$module") == "$root_version" ]]
  [[ $(go -C "$dest" list -mod=readonly -m -f '{{.Version}}' "$module/player") == "$version" ]]
done

for consumer in "$@"; do
  dest=$(mktemp -d "$tmp/consumer.XXXXXX")
  commit=$(git -C "$consumer" rev-parse HEAD)
  top=$(git -C "$consumer" rev-parse --show-toplevel)
  echo "Checking $consumer ($commit)"
  # Archive from the repository root so a nested module keeps its prefix.
  git -C "$top" archive "$commit" | tar -xf - -C "$dest"
  check_consumer "$dest/$(git -C "$consumer" rev-parse --show-prefix)"
done
