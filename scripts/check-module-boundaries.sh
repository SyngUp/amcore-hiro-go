#!/usr/bin/env bash
# Run in a workspace containing both modules. The root must also stand alone.
set -euo pipefail
sdk=github.com/SyngUp/amcore-hiro-go
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
export CGO_ENABLED=0
deps=$(GOWORK=off go -C "$root" list -mod=readonly -deps ./...)
if grep -E "^($sdk/player|github.com/(ebitengine/purego|egoist/mygo|tetratelabs/wazero|tphakala/(go-aac|simd)))(/|$)" <<<"$deps"; then
  echo 'The SDK root must not depend on the audio engine.' >&2
  exit 1
fi
# The player delegates AAC to MyGo. A second decoder with a JIT can get a
# hardened macOS process killed before it can report a decode error.
player_deps=$(GOOS=darwin GOARCH=arm64 go -C "$root/player" list -mod=readonly -deps ./...)
if grep -qE '^github.com/tetratelabs/wazero(/|$)' <<<"$player_deps"; then
  echo 'The player must not link wazero.' >&2
  exit 1
fi
# Check imports, not transitive dependencies: public SDK packages may use
# internal packages, but an independently versioned player cannot rely on them.
imports=$(go -C "$root/player" list -mod=readonly -f '{{range .Imports}}{{println .}}{{end}}{{range .TestImports}}{{println .}}{{end}}{{range .XTestImports}}{{println .}}{{end}}' ./...)
if grep -F "$sdk/internal/" <<<"$imports"; then
  echo 'The player module must use public SDK contracts.' >&2
  exit 1
fi
