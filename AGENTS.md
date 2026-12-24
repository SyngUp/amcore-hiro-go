# amcore-hiro-go

`github.com/SyngUp/amcore-hiro-go` is a pure-Go (`CGO_ENABLED=0`) Apple Music SDK that integrates the Hiro/Kotone protocol stack into `amcore-go`.

## Module Layout (2 Modules)

- **Root module (`github.com/SyngUp/amcore-hiro-go`)**:
  - `amsdk`: data-only services, scoped sessions, songs and playlist queues. `download`, `cache`, `schedule` and `cdnhttp` provide composable lower-level services.
  - `amcore` (root): multi-account `Manager`, single-account `Client`, memory+disk LRU `KeyStore`
  - `account`: Store provisioning, ADI/OTP, SAP signing, native Apple ID + 2FA login, signed-actions `/apiToken` -> `createMusicToken` exchange & `session.json` token cache, session expiry classification, subscription checks, remote device slots
  - `fairplay`: device identity/GUID, SPC v2, CKC unwrap, `sbsync`/`subPlaybackDispatch`, and hardware-accelerated AES-128-CBC kernels
  - `hls`, `lyrics`, `ampapi`, `mp4`, `recognize`, `amhelper`, `playback`, `activity`, `internal/plist`, `cmd/amcore`, `cmd/amhelper`
- **Nested module (`github.com/SyngUp/amcore-hiro-go/player`)**:
  - `player`, `player/audio` (output + 4-platform zero-CGO mic/system capture), `player/cmd/amplay` (isolates `purego`/`mygo`/`go-aac`/`simd` from root consumers). MyGo owns AAC decoding for both files and radio; `player.DecodeClipTo16k` provides pure-Go + browser Web Audio clip decoding for song recognition.

## Ownership Boundary

- Keep protocol, DRM, account/session, MP4, lyrics, playback resolution, and audio engine logic inside `amcore-hiro-go`; downstream apps (`ringo`, `apple-music-downloader`, `mygo-music-apple-music`) should consume cohesive high-level APIs (`*amcore.Manager`, `playback.Resolver`, `mp4.DecryptFragments`, etc.).
- Do not export internal crypto/table/parsing primitives from `account` or `fairplay` solely for unit tests; use same-package `*_test.go` files instead.
- Keep player imports on public root APIs. Check `docs/migration.md` for independent-version rehearsal; never commit simulated module sums.

## Operation Contracts

Do not collapse interactive playback and bulk download policies into a single global mode or add an overarching intent enum; preserve these four behavioral contracts across `amcore`, `playback`, `amhelper`, `player`, `schedule`, and `cdnhttp`:

| Operation | Account & Storefront Scope | Priority & Preemption | Retry & Pacing Budget |
| --- | --- | --- | --- |
| **Foreground Playback** (`playback.Resolver`, `amhelper` `/prepare/<id>`, `player.Engine`) | Pinned single-account `Manager.BindPlayback` (zero cross-region blind trials; storefront-scoped `playback.HintStore`). | Interactive (untagged context); joining an in-flight `schedule.FlightGroup` promotes contended semaphore waiters, and `ClaimAhead` bypasses prefetch watermarks. | Bounded protocol retries; runs at most 1 ahead Range worker while chunk 0 streams over the network. |
| **Speculative Prefetch** (`player.Engine.Prefetch`, `?ahead=1`, `playback.Request{Ahead: true}`, `Manager.PrefetchKey`) | Same bound `PlaybackAccount` and storefront `HintStore` as the active session. | `schedule.BackgroundPriority` (`ampapi.BackgroundPriority`); deferred until active track download reaches 50% and canceled cleanly on queue skips. | Zero extra retries (`schedule.WithMaxRetries(ctx, 0)`). |
| **Quality & Metadata Probe** (`QueryQuality`, catalog/browse `AudioHints` discovery) | Public AMP catalog (`extendedAssetUrls` + tri-state `AudioHints`) first; Store dispatch fallback only when >48 kHz or uncached manifests are required, without holding a playback `Lease`. | Interactive API priority (untagged) so UI inspection outranks background batch jobs. | Shared `schedule.RequestGate` pacing; never overwrites `HintStore` with empty traits from unexpanded song objects. |
| **Batch Download** (`ManagerOptions{CrossRegionMode: CrossRegionEAFP}`, `cdnhttp.SegmentedDownloader`) | Storefront-routed `amcore.WithRegion(ctx, storefront)` with per-job `NewCrossRegionScope()` (`3076` regional denials suspend peer blind trials only within that job scope). | Ranked `schedule.WithPriority` + `WithSubpriority` behind interactive requests. | Header-RTT adaptive `RequestGate` (`ResetAdaptiveBaseline` on route change; unpaced CDN 429 host isolation) + preserved `ChunkRetries` on failed segmented transfers for host backpressure. |

## Checking a Change

Run the single-source CI check script (which sets up a temporary `GOWORK` so `player` builds and tests against the current checkout of the root module; never commit `go.work` or local `replace` directives):

```bash
bash scripts/ci-check.sh
```

This runs `gofmt` verification, `scripts/check-module-boundaries.sh`, workspace `go vet`, `-tags purego`, native player tests, cross-platform `CGO_ENABLED=0` builds, and parallel `-race` tests for both `.` and `player` (matching `.github/workflows/ci.yml`). Linux player tests require GStreamer base and libav plugins. Pass `--job lint-build` or `--job race` to run a single stage.

If `hiro-parity` is installed in `PATH`, also run `hiro-parity` after auth, login, provisioning, storefront, or session/subscription changes.

- **Downstream contract gate**: CI enforces `scripts/check-candidate.sh --test` against the `main` branches of `LYJW131/ringo` and `AMDL-Web/apple-music-downloader` as a required check (`Downstream contracts (Ringo & AMDL)`). Only annotate a PR or head commit with `[breaking-downstream]` during coordinated multi-repo breaking SDK migrations.
- **Media container & tag interop**: changes to MP4 container layout, box/atom encoding, or lyrics formatting must verify primary specifications or upstream tagger source (ISO/IEC 14496-12, QuickTime, TagLib, Mutagen, FFmpeg) rather than assuming third-party behavior, and include bidirectional write-roundtrip checks with real third-party tools (e.g. TagLib, Mutagen, FFmpeg/ffprobe) confirming zero `mdat` shift, preserved unknown metadata, and clean decoding.
