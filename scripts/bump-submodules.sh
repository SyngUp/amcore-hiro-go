#!/usr/bin/env bash
# Sync the nested player submodule onto a released root amcore-hiro-go tag
# (e.g. ./scripts/bump-submodules.sh v0.1.0) and verify vet + race tests.
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <root-tag>   (example: $0 v0.1.0)" >&2
  exit 2
fi

ROOT_TAG="$1"
case "$ROOT_TAG" in
  v[0-9]*.[0-9]*.[0-9]*) ;;
  *)
    echo "error: root tag must look like vX.Y.Z, got: $ROOT_TAG" >&2
    exit 2
    ;;
esac

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
export GOPRIVATE="${GOPRIVATE:-github.com/SyngUp/*}"
export GOWORK=off

echo "=== bumping player -> github.com/SyngUp/amcore-hiro-go@$ROOT_TAG ==="
(
  cd "$REPO_ROOT/player"
  go get "github.com/SyngUp/amcore-hiro-go@$ROOT_TAG"
  go mod tidy
  CGO_ENABLED=0 go vet -mod=readonly ./...
  CGO_ENABLED=0 go build -mod=readonly ./...
  go test -mod=readonly -race ./...
  go test -mod=readonly -tags noheaac ./...
)

echo "Done. Review 'git diff', commit with -s, and tag player/vX.Y.Z if needed."
