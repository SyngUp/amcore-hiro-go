#!/usr/bin/env bash
# Check or bump amcore-hiro-go (and its nested player module) across local
# downstream checkouts using released semver tags.
#
# Usage:
#   ./scripts/sync-downstreams.sh --check [--root /path/to/Projects]
#   ./scripts/sync-downstreams.sh --apply [--root /path/to/Projects]
set -euo pipefail

MODE="check"
PROJECTS_ROOT=""
REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)

detect_projects_root() {
  local parent grand common_dir common_repo common_parent common_grand
  parent=$(dirname "$REPO_ROOT")
  if [ -f "$parent/apple-music-downloader/go.mod" ]; then
    printf '%s\n' "$parent"
    return
  fi
  grand=$(dirname "$parent")
  if [ -f "$grand/apple-music-downloader/go.mod" ]; then
    printf '%s\n' "$grand"
    return
  fi
  if common_dir=$(git -C "$REPO_ROOT" rev-parse --git-common-dir 2>/dev/null); then
    common_repo=$(cd "$REPO_ROOT" && cd "$common_dir/.." && pwd)
    common_parent=$(dirname "$common_repo")
    if [ -f "$common_parent/apple-music-downloader/go.mod" ]; then
      printf '%s\n' "$common_parent"
      return
    fi
    common_grand=$(dirname "$common_parent")
    if [ -f "$common_grand/apple-music-downloader/go.mod" ]; then
      printf '%s\n' "$common_grand"
      return
    fi
  fi
  printf '%s\n' "$parent"
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --check) MODE="check" ;;
    --apply) MODE="apply" ;;
    --root)
      shift
      if [ "$#" -eq 0 ] || [ -z "$1" ]; then
        echo "--root requires a directory argument" >&2
        exit 2
      fi
      PROJECTS_ROOT="$1"
      ;;
    -h|--help)
      sed -n '2,8p' "$0"
      exit 0
      ;;
    *)
      echo "unknown option: $1" >&2
      exit 2
      ;;
  esac
  shift
done

if [ -z "$PROJECTS_ROOT" ]; then
  PROJECTS_ROOT=$(detect_projects_root)
fi

git -C "$REPO_ROOT" fetch --tags origin --quiet 2>/dev/null || true

latest_tag() {
  local pattern="$1"
  git -C "$REPO_ROOT" tag --list "$pattern" --sort=-v:refname | head -n 1
}

ROOT_VER=$(latest_tag 'v[0-9]*')
PLAYER_VER=$(latest_tag 'player/v[0-9]*' | sed 's|^player/||')

echo "Latest amcore-hiro-go tags:"
echo "  amcore-hiro-go:        ${ROOT_VER:-none}"
echo "  amcore-hiro-go/player: ${PLAYER_VER:-none}"

check_or_bump_mod() {
  local repo_name="$1"
  local mod_dir="$2"
  local go_mod="$mod_dir/go.mod"
  if [ ! -f "$go_mod" ]; then
    echo "  [skip] missing $go_mod"
    return 0
  fi

  local pkgs=()
  local drift=0
  local spec
  for spec in \
    "github.com/SyngUp/amcore-hiro-go:$ROOT_VER" \
    "github.com/SyngUp/amcore-hiro-go/player:$PLAYER_VER"; do
    local mod_path="${spec%%:*}"
    local want="${spec#*:}"
    [ -z "$want" ] && continue
    local cur
    cur=$(awk -v m="$mod_path" '$1 == m { print $2; exit }' "$go_mod")
    [ -z "$cur" ] && continue
    if [ "$cur" != "$want" ]; then
      echo "  [drift] $repo_name: $mod_path $cur -> $want"
      pkgs+=("${mod_path}@${want}")
      drift=1
    else
      echo "  [ok]    $repo_name: $mod_path $cur"
    fi
  done

  if [ "$MODE" = "apply" ] && [ "$drift" -eq 1 ]; then
    (
      cd "$mod_dir"
      go get "${pkgs[@]}"
      go mod tidy
      go vet ./...
    )
  fi
}

echo ""
echo "=== Checking downstream modules under $PROJECTS_ROOT ==="
check_or_bump_mod "apple-music-downloader" "$PROJECTS_ROOT/apple-music-downloader"
check_or_bump_mod "ringo" "$PROJECTS_ROOT/ringo"
check_or_bump_mod "mygo-music-apple-music/helper" "$PROJECTS_ROOT/mygo-music-apple-music/helper"
