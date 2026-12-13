# amcore-hiro-go

`github.com/SyngUp/amcore-hiro-go` is a pure-Go (`CGO_ENABLED=0`) Apple Music SDK that integrates the Hiro/Kotone protocol stack into `amcore-go`.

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

Run the single-source CI check script (which sets up a temporary `GOWORK` so `player` builds and tests against the current checkout of the root module; never commit `go.work` or local `replace` directives):

```bash
bash scripts/ci-check.sh
```

This runs `gofmt` verification, `scripts/check-module-boundaries.sh`, workspace `go vet`, `-tags purego`, `-tags noheaac`, cross-platform `CGO_ENABLED=0` builds, and parallel `-race` tests for both `.` and `player` (matching `.github/workflows/ci.yml`). Pass `--job lint-build` or `--job race` to run a single stage.

If `hiro-parity` is installed in `PATH`, also run `hiro-parity` after auth, login, provisioning, storefront, or session/subscription changes.
- **Media container & tag interop**: changes to MP4 container layout, box/atom encoding, or lyrics formatting must verify primary specifications or upstream tagger source (ISO/IEC 14496-12, QuickTime, TagLib, Mutagen, FFmpeg) rather than assuming third-party behavior, and include bidirectional write-roundtrip checks with real third-party tools (e.g. TagLib, Mutagen, FFmpeg/ffprobe) confirming zero `mdat` shift, preserved unknown metadata, and clean decoding.
