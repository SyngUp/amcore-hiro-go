# amcore-hiro-go

`github.com/SyngUp/amcore-hiro-go` is the private, pure-Go (`CGO_ENABLED=0`) native Apple Music core library fusing the Hiro/Kotone protocol stack directly into `amcore-go`.

## Module Layout (2 Modules)

- **Root module (`github.com/SyngUp/amcore-hiro-go`)**:
  - `amsdk`: data-only services, scoped sessions, songs and playlist queues. `download`, `cache`, `schedule` and `cdnhttp` provide composable lower-level services.
  - `amcore` (root): multi-account `Manager`, single-account `Client`, memory+disk LRU `KeyStore`
  - `account`: Store provisioning, ADI/OTP, SAP signing, native Apple ID + 2FA login, signed-actions `/apiToken` -> `createMusicToken` exchange & `session.json` token cache, session expiry classification, subscription checks, remote device slots
  - `fairplay`: device identity/GUID, SPC v2, CKC unwrap, `sbsync`/`subPlaybackDispatch`, and hardware-accelerated AES-128-CBC kernels
  - `hls`, `lyrics`, `ampapi`, `mp4`, `amhelper`, `playback`, `activity`, `internal/plist`, `cmd/amcore`, `cmd/amhelper`
- **Nested module (`github.com/SyngUp/amcore-hiro-go/player`)**:
  - `player`, `player/audio`, `player/heaac`, `player/cmd/amplay` (isolates `purego`/`mygo`/`wazero`/`go-aac`/`simd` from root consumers)

## Ownership Boundary

- Keep protocol, DRM, account/session, MP4, lyrics, playback resolution, and audio engine logic inside `amcore-hiro-go`; downstream apps (`ringo`, `apple-music-downloader`, `mygo-music-apple-music`) should consume cohesive high-level APIs (`*amcore.Manager`, `playback.Resolver`, `mp4.DecryptFragments`, etc.).
- Do not export internal crypto/table/parsing primitives from `account` or `fairplay` solely for unit tests; use same-package `*_test.go` files instead.
- Keep player imports on public root APIs. Check `docs/migration.md` for independent-version rehearsal; never commit simulated module sums.

## Checking a Change

Always test with a temporary `GOWORK` so `player` builds and tests against the current checkout of the root module (never commit `go.work` or local `replace` directives):

```bash
GOWORK=$(mktemp /tmp/amcore-hiro-go.XXXXXX.work)
trap 'rm -f "$GOWORK"' EXIT
ROOT_VER=$(awk '$1 == "github.com/SyngUp/amcore-hiro-go" { print $2; exit }' player/go.mod)
printf 'go 1.27.5\n\nuse (\n\t%s\n\t%s/player\n)\n\nreplace github.com/SyngUp/amcore-hiro-go %s => %s\n' "$PWD" "$PWD" "$ROOT_VER" "$PWD" > "$GOWORK"

GOWORK="$GOWORK" CGO_ENABLED=0 go vet ./...
(cd player && GOWORK="$GOWORK" CGO_ENABLED=0 go vet ./...)
unformatted=$(gofmt -l . | while IFS= read -r f; do head -n 5 "$f" | grep -qE '^// Code generated .* DO NOT EDIT\.$' || echo "$f"; done)
test -z "$unformatted" || { echo "$unformatted" >&2; exit 1; }
GOWORK="$GOWORK" go test -race ./...
(cd player && GOWORK="$GOWORK" go test -race ./... && GOWORK="$GOWORK" go test -tags noheaac ./...)
```

If `hiro-parity` is installed in `PATH`, also run `hiro-parity` after auth, login, provisioning, storefront, or session/subscription changes.
