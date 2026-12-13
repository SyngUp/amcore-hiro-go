# amcore-hiro-go

> **Stability notice:** The `main` branch of this repository rapidly tracks the upstream implementation in [Hiro](https://github.com/SyngUp/Hiro) and may introduce unexpected issues or breaking changes. Please prefer tagged stable releases for production or downstream use.

`amcore-hiro-go` is a pure-Go (`CGO_ENABLED=0`) Apple Music core library, bringing native playback, download, and catalog capabilities into Go without external wrapper daemons, QEMU/VM guests, white-box templates, or CGo.

Its original implementation comes from [Hiro](https://github.com/SyngUp/Hiro), from which the project also takes its name (after [Hiro Shinosawa (篠澤広)](https://bangumi.tv/character/153582)).

> **Usage notice:** This library is intended solely for accessing and saving authorized media within the scope of a personal, valid Apple Music subscription account. Users are responsible for complying with the Apple Terms of Service and all applicable laws.

## Getting started

Browse with [`amsdk.NewData`](amsdk/example_test.go), or open an existing native account with `amsdk.Open`. A session can turn a search or library page into songs ready to download or play. The [optional player module](player/example_test.go) can manage the queue for you, accept your policies or leave all scheduling to your application. See the [SDK integration guide](docs/sdk.md) for examples and ownership rules.

## Design Principles

1. **Strict `CGO_ENABLED=0` across all platforms** — Native Go implementations for device provisioning, ADI/OTP, SAP signing, FairPlay SPC/CKC key acquisition, live radio linear FairPlay key delivery, hardware-accelerated AES-128-CBC decryption, HLS parsing, TTML lyrics, and streaming fMP4 decryption/re-fragmentation/ALAC repair.
2. **Two-module isolation**:
   - **Root module (`github.com/SyngUp/amcore-hiro-go`)**: Minimal transitive dependencies (`github.com/Eyevinn/mp4ff` and `golang.org/x/time`). Root `amcore`, `account`, `fairplay`, `hls`, `lyrics`, and `activity` keep external deps near zero.
   - **Nested `player` module (`github.com/SyngUp/amcore-hiro-go/player`)**: Isolates heavyweight audio output and WASM decoder dependencies (`purego`, `mygo`, `wazero`, `go-aac`, `simd`) so headless CLI/server consumers never pull them in.
3. **In-process multi-account orchestration** — Root package `amcore` (`Manager`, `Client`, `KeyStore`) manages multiple accounts, single-flight key/token acquisition, mtime-bounded disk key caching, and `session.json` AMP token persistence directly in process.
4. **Hardened defaults** — Atomic `0600`/`0700` state files, single-flight deduplication, 429 cooldown gates, HTTPS-only credential pinning in `ampapi`, and automatic 401/403 `Media-User-Token` refresh retries.

---

## Package Inventory

### Root Module (`github.com/SyngUp/amcore-hiro-go`)

| Package | Third-Party Deps | Purpose |
| :--- | :--- | :--- |
| **`amsdk`** | Sibling root pkgs | Data-only services, pinned sessions, song references, in-process transport, scoped downloads and library sync. |
| **`cache`** | None | Shared cache statistics and selective clearing by class. |
| **`download`** | Sibling root pkgs | Atomic saving of finite streams, native HLS downloads and progressive M4A output. |
| **`ampapi/library`** | Sibling root pkgs | Library operations, scoped snapshot reconciliation and bounded additions-only scans. |
| **`amcore`** (root) | None (internal pkgs only) | Multi-account `Manager` (login/2FA, region/selector routing, single-flight `Key`/`M3U8`/`MediaUserToken`, subscription lease lifecycle, live radio `RadioStation`/`RadioPlayAsset`/`RadioKey`, `Check`, `SubscriptionStatus`, `ListDeviceSlots`/`RemoveDeviceSlot`), single-account `Client`, and memory+disk LRU `KeyStore` with mtime eviction. |
| **`account`** | None (stdlib only) | Store device provisioning (`ProvisionStore`), ADI/OTP headers, SAP request signing, direct Apple ID + 2FA login (`StoreClient`), signed-actions `/apiToken` -> unsigned `createMusicToken` AMP token exchange & `session.json` caching, session failure classification, subscription checks, and remote device slot management. |
| **`fairplay`** | None (stdlib only) | Device identity & 111-char GUID derivation, SPC v2 builder, CKC parser/unwrapper, 708-byte `sbsync` + `subPlaybackDispatch` helpers, and multi-block hardware assembly AES-128-CBC kernels (`amd64`: AES-NI / AVX2 VAES / AVX-512 VAES; `arm64`: ARMv8 Crypto; `-tags purego` portable fallback). |
| **`hls`** | None (stdlib only) | Apple Music audio (ALAC, Atmos EC-3/AC-3, stereo/mono AAC, HE-AAC, HE spatial, xHE-AAC) & animated-cover video HLS master/media playlist parsing, multi-key live radio CMAF playlist support, codec/bit-depth/sample-rate variant scoring, and RFC 8216 byte-range resolution. |
| **`lyrics`** | None (stdlib only) | TTML timed lyrics parser (syllable timing, translations, transliterations) and LRC/ELRC/plain converters. |
| **`ampapi`** | `golang.org/x/time` | Apple Music AMP catalog API, iCloud upload asset lookup (`UploadAsset`), TTML lyrics, developer JWT management, and 429 cooldown gating. |
| **`mp4`** | `github.com/Eyevinn/mp4ff` | Streaming fMP4 box parser, CBCS/CENC sample decryption, plausibility-checked `KeySource` refresh, passthrough/refragment encoding, ALAC terminator repair & opt-in bilateral VAR escape-frame concealment, and `ludt` loudness parsing. |
| **`amhelper`** | Sibling root pkgs | In-process (`StartInProcess`) or secret-prefixed `127.0.0.1` loopback playback proxy backed directly by `*amcore.Manager` (`FairPlayEngine` + `RadioEngine`) with live radio CMAF streaming (`StreamRadio` / `GET /radio/{id}.m4a`), native song streaming, covers, and iCloud uploads. |
| **`playback`** | Sibling root pkgs | Shared song, live radio, and iCloud upload -> playable local stream resolver routing all catalog qualities through native FairPlay `amhelper`. |
| **`activity`** | None (stdlib only) | Apple Music play-activity reporting. |
| **`cmd/amcore`** | Sibling root pkgs | Standalone CLI for device identity, provisioning verification, Apple ID login/2FA, account checks, device slot management, and direct track download/decryption. |
| **`cmd/amhelper`** | Sibling root pkgs | Standalone stdin/stdout JSON-handshake proxy binary for out-of-process consumers. |

### Nested Module (`github.com/SyngUp/amcore-hiro-go/player`)

| Package | Purpose |
| :--- | :--- |
| **`player`** | Optional song queue, shuffle, repeat, gapless playback and crossfades over the same engine as host-managed scheduling, live radio, recovery and DSP. |
| **`player/audio`** | Device enumeration and switching, frame-clock mixing, parametric EQ and optional direct integer PCM on supported endpoints. |
| **`player/heaac`** | Embedded WASM HE-AAC decoder (`wazero`), optional via `-tags noheaac`. |

---

## Development & Verification

Use a temporary Go workspace (`GOWORK`) so the nested `player` module tests against the root checkout:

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


To check an unpublished SDK against a consumer, run the following **from the consumer checkout**. The first argument is the Go module directory. The command runs in the caller's working directory. The script creates and removes a temporary workspace and only includes `player` if the consumer requires it.

```bash
bash "$SDK/scripts/with-local-sdk.sh" . go test ./...
bash "$SDK/scripts/with-local-sdk.sh" helper npm run check
```

Set `SDK` to the absolute path of this checkout. This checks source compatibility, not published versions. Before publishing a pair of module tags, verify the root first. Pin the nested module to the published root version, then build both modules with `GOWORK=off` and `-mod=readonly`. Repeat the independent build for consumers once both versions are available.
