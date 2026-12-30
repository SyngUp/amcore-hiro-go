#!/usr/bin/env bash
# Rehearse two unpublished module versions using committed files only.
# Nothing is tagged, and the candidate sums never enter the real module cache.
set -euo pipefail
usage() {
  echo "usage: bash $0 [--test] [--origin-main] <root-version> <player-version> [consumer-module-dir ...]" >&2
  exit 2
}

run_tests=0
consumer_ref=HEAD
if [[ ${CHECK_CONSUMER_TESTS:-0} == 1 ]]; then
  run_tests=1
fi
while (( $# > 0 )); do
  case "$1" in
    --test)
      run_tests=1
      shift
      ;;
    --origin-main)
      consumer_ref=refs/remotes/origin/main
      shift
      ;;
    --)
      shift
      break
      ;;
    -*)
      echo "unknown option: $1" >&2
      usage
      ;;
    *)
      break
      ;;
  esac
done
if (( $# < 2 )); then
  usage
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
# Keep build-cache keys independent of the random archive and module-cache paths.
export GOMODCACHE="$tmp/modules" GONOPROXY=none GONOSUMDB="$module" GOFLAGS="-modcacherw -trimpath"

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
  local targets=("$module@$root_version")
  if grep -Fq "$module/player " "$dir/go.mod"; then
    modules+=("$module/player")
    targets+=("$module/player@$player_version")
  fi
  # Resolve candidate modules and any newly introduced/bumped transitive deps
  # (as a real downstream upgrade via `go get` does) before -mod=readonly checks.
  go -C "$dir" get "${targets[@]}"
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
  if (( run_tests )); then
    local mod_name
    mod_name=$(go -C "$dir" list -mod=readonly -m -f '{{.Path}}')
    case "$mod_name" in
      ringo)
        echo "Testing $mod_name offline contract suite..."
        env \
          -u LIVE -u LIVE_BENCH \
          -u APPLE_MUSIC_TOKEN_FILE -u APPLE_MUSIC_WRITE_TOKEN_FILE \
          -u APPLE_MUSIC_NATIVE_DIR -u APPLE_MUSIC_WRAPPER \
          -u APPLE_MUSIC_SONG -u APPLE_MUSIC_HIRES_SONG \
          -u APPLE_MUSIC_48K_SONG -u APPLE_MUSIC_ATMOS_SONG \
          go -C "$dir" test -count=1 -mod=readonly \
          ./internal/applemusic ./internal/credstore ./internal/lyrics ./internal/music ./internal/video
        ;;
      *mygo-music-apple-music*)
        echo "Testing $mod_name offline contract suite..."
        go -C "$dir" test -mod=readonly ./...
        ;;
      amdl)
        echo "Testing $mod_name offline contract suite..."
        go -C "$dir" test -count=1 -mod=readonly ./internal/applemusic ./internal/wrapper
        # QualityQuery exercises ResolveEnhancedVariants. Only select synthetic
        # fMP4/ALAC fixtures: sibling decrypt and tag-editor tests need external tools.
        local media='^Test(SelectEnhancedStream|SelectEnhancedMedia|ResolveEnhancedVariants|ResolveEnhancedHLS'
        media+='|Enhanced|QualityQuery|QualityMasterInventory|ManifestRequestRetries429'
        media+='|AttachCrossRegion|JobRouteTracker|SingleAccountPlaybackSummary|InProcessRequestsPickTheirRoute'
        media+='|Retry|TrackFetch.*Retry|OutputReconciliation|ReconcileSidecars'
        media+='|DecryptToFlatAudioFileCrossFragmentALACConcealment$'
        media+='|AppleALAC(Header|InvisibleEscapeDamage)ReplayWithoutFFmpeg$)'
        go -C "$dir" test -count=1 -mod=readonly ./internal/media -run "$media"
        ;;
      *)
        echo "Vetting $mod_name (unknown consumer, no contract test mapping)..."
        go -C "$dir" vet -mod=readonly ./...
        ;;
    esac
  fi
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

consumer_dirs=()
consumer_labels=()
for consumer in "$@"; do
  dest=$(mktemp -d "$tmp/consumer.XXXXXX")
  top=$(git -C "$consumer" rev-parse --show-toplevel)
  if ! commit=$(git -C "$top" rev-parse --verify --quiet "$consumer_ref^{commit}"); then
    echo "error: cannot resolve $consumer_ref in $top" >&2
    exit 1
  fi
  if [[ $consumer_ref == HEAD ]] && git -C "$top" rev-parse --verify --quiet origin/main >/dev/null; then
    if ! git -C "$top" merge-base --is-ancestor origin/main "$commit"; then
      if [[ ${ALLOW_STALE_CONSUMER:-0} != 1 ]]; then
        origin_main=$(git -C "$top" rev-parse --short origin/main)
        head_short=$(git -C "$top" rev-parse --short "$commit")
        echo "error: consumer $consumer HEAD ($head_short) does not contain origin/main ($origin_main); sync the downstream checkout or set ALLOW_STALE_CONSUMER=1" >&2
        exit 1
      fi
      echo "warning: consumer $consumer HEAD ($commit) does not contain origin/main (allowed by ALLOW_STALE_CONSUMER=1)" >&2
    fi
  fi
  # Archive from the repository root so a nested module keeps its prefix.
  git -C "$top" archive "$commit" | tar -xf - -C "$dest"
  consumer_dirs+=("$dest/$(git -C "$consumer" rev-parse --show-prefix)")
  consumer_labels+=("$consumer ($commit)")
done

if (( ${#consumer_dirs[@]} <= 1 )); then
  for i in "${!consumer_dirs[@]}"; do
    echo "Checking ${consumer_labels[$i]}"
    check_consumer "${consumer_dirs[$i]}"
  done
else
  pids=()
  logs=()
  for i in "${!consumer_dirs[@]}"; do
    log="$tmp/consumer-${i}.log"
    logs+=("$log")
    (
      export GOMODCACHE="$tmp/modules-${i}"
      echo "Checking ${consumer_labels[$i]}"
      check_consumer "${consumer_dirs[$i]}"
    ) >"$log" 2>&1 &
    pids+=("$!")
  done
  failed=0
  for i in "${!pids[@]}"; do
    if wait "${pids[$i]}"; then
      cat "${logs[$i]}"
    else
      cat "${logs[$i]}" >&2
      failed=1
    fi
  done
  exit "$failed"
fi
