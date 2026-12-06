#!/usr/bin/env bash
# Check or bump amcore-hiro-go (and its nested player module) across local
# private downstream checkouts using released semver tags.
#
# Usage:
#   ./scripts/sync-downstreams.sh --check [--root /path/to/Private/SyngUp]
#   ./scripts/sync-downstreams.sh --apply [--root /path/to/Private/SyngUp]
set -euo pipefail

MODE="check"
PROJECTS_ROOT=$(cd "$(dirname "$0")/.." && dirname "$(pwd)")

while [ "$#" -gt 0 ]; do
  case "$1" in
    --check) MODE="check" ;;
    --apply) MODE="apply" ;;
    --root)
      shift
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

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
export GOPRIVATE="${GOPRIVATE:-github.com/SyngUp/*}"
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
check_or_bump_mod "amdl-hiro-port" "$PROJECTS_ROOT/amdl-hiro-port"
check_or_bump_mod "ringo-hiro-port" "$PROJECTS_ROOT/ringo-hiro-port"
