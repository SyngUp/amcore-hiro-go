# Object audio from EC-3

[中文技术报告与实测](spatial-research.zh-CN.md) · [SDK guide](sdk.md) · [Data and licences](../player/spatial/NOTICE.md)

The optional [player/spatial](../player/spatial) package decodes E-AC-3 JOC and OAMD in Go. It reconstructs individual signals from a lossy downmix and side information. Its speaker panner and headphone renderer are independent implementations. There is no claim of Dolby certification, recovery of studio master stems or parity with a particular device.

## Play or inspect a file

Build from the repository root. This pairs the two modules from this checkout without editing their module files. The runtime decoder uses neither FFmpeg nor a SOFA reader. Device playback still requires the platform audio libraries.

```sh
CGO_ENABLED=0 bash scripts/with-local-sdk.sh player go -C player build -o "$PWD/amplay" ./cmd/amplay

./amplay inspect song.m4a
./amplay inspect song.m4a --positions > positions.jsonl
./amplay heads
./amplay render song.m4a --layout binaural --out headphones.wav
./amplay render song.m4a --layout binaural --head D1 --room mid --dynamics --out ku100-room.wav
./amplay render song.m4a --layout 5.1.2 --out height.wav
./amplay render song.m4a --layout 7.1.4 --out room.wav
./amplay play --file song.m4a --spatial binaural --head D1 --room mid --dynamics
./amplay devices
./amplay play --file song.m4a --spatial 7.1.4 --device "$DEVICE_ID"
```

These commands operate on a clear progressive or fragmented MP4. No session is opened. The first two commands do not open an output device. With an existing session, `./amplay play "$SONG_ID" --state "$STATE" --spatial binaural` requests EC-3 and renders locally. To hear the service's stereo rendition, use `--quality atmos-binaural` alone. To hear the core on its own, use `--quality ec3` alone.

* `inspect` validates each EMDF pair. It counts access units per downmix index, total slots and dynamic objects. Band, precision and transition statistics count transmitted matrix rows. `SequenceBreaks` excludes the first packet and the normal 1023 → 1 wrap. `MissingCodecData` and `ReservedWarp` count accepted profile deviations.
* `--positions` writes one JSON record per update. `Sample` is a presentation sample per channel, possibly negative during priming. `Ramp` is in samples. Coordinates run left to right, front to back and down to up. Height zero is the ear plane. A bed's label determines its position.
* `render` creates a new unclipped float32 WAVEFORMATEXTENSIBLE file. It refuses to replace an existing file and removes its partial output on failure. RIFF sizes are limited to 32 bits. Check peaks before converting to an integer format.
* `play` reports the local render and the actual mixer layout. If a multichannel open fails, a stereo route can be used when available. That fold-down excludes LFE. Select `binaural` explicitly for headphone filtering. A pinned device that cannot open reports an error.

## Integrate with the player

Import `github.com/SyngUp/amcore-hiro-go/player` and `github.com/SyngUp/amcore-hiro-go/player/spatial`. With an existing SDK session, create a player as follows.

```go
p, err := player.New(session, player.WithSpatial(spatial.Binaural))
if err != nil {
    return err
}
defer p.Close()
if err := p.Play(ctx, song); err != nil {
    return err
}
// Keep p alive until the queue finishes or the caller stops playback.
```

`WithSpatial` defaults to EC-3. `WithQuality` and `WithQualityFor` take precedence. For a standalone engine, pass `player.WithSpatialOutput(layout)` to `player.NewEngine` and select the rendition separately. Output options apply to local files, fresh transfers, cached tracks and prefetches. The compressed cache key stays independent of the layout. AAC, ALAC, FLAC and plain AC-3 retain their own format. `player.ProbeFile` reports `ec3` for EC-3 regardless of object metadata. EC-3 with local rendering enabled must have usable JOC and OAMD. Open ordinary EC-3 without the option. Invalid or unsupported spatial metadata raises an error, including mid-track.

At startup and after seeks, the engine collects one third of a second of decoded spatial audio before the mixer consumes it. A short or failed stream releases its remaining samples immediately at the end of decoding. This prevents a fast device queue fill from overtaking the first few packets. Under load it may take longer to hear the first sound. Direct reads from `spatial.Stream` do not have this extra threshold.

Check the following fields of `Engine.SignalPath()` after activation.

| Field | Meaning |
| --- | --- |
| `Source` | Compressed track, for example six channels |
| `SpatialRequested` | Host's selected rendering mode |
| `Decoded.Spatial`, `Decoded.ChannelMask` | Actual local object render and interleaved order, empty for a plain core or AAC |
| `Output.Active`, `Output.Channels`, `Output.ChannelMask` | Negotiated process output before external processing |
| `SpatialFallback` | Different source rendition or an active output with a different speaker map |

An inactive output cannot establish hardware support. Check the mask again after a route change. Direct bit-perfect output remains restricted to eligible stereo ALAC or FLAC.

`Engine.SetSpatialOutput(layout)` changes the local EC-3 JOC render layout at runtime (clearing prefetched ahead tracks) so desktop apps can switch between core playback, binaural headphones, and speaker layouts without recreating the engine.

`Engine.SetHeadOrientation(spatial.Orientation{Yaw: 30})` updates the fixed listener pose shared by binaural tracks, including prefetches. Yaw turns right, pitch looks up and roll tilts the right ear down, in degrees. The zero value recenters. Changing the orientation re-pans queued deferred OAMD updates and ramps smoothly on the next rendered frame even when no OAMD update occurs at sample zero.

### Binaural head models, room externalization & loudness dynamics

For `spatial.Binaural`, `spatial.BinauralOptions` selects the HRTF head model, optional room externalization, and optional loudness/true-peak dynamics:

* **20 built-in Apache-2.0 SADIE II head models** (`spatial.HeadModels()`, `amplay heads`): `D2` (KEMAR, default), `D1` (Neumann KU100), and 18 measured human subjects `H3`–`H20`, plus `CustomIR` (`spatial.CustomHRIRLen` = 5632 float32 taps at 48 kHz) for custom 11-direction HRIR sets. Filter banks are lazily FFT-compiled on first use.
* **Room externalization** (`RoomDry` default, `RoomNear`, `RoomMid`, `RoomFar`): adds pre-HRIR directional early reflections and a post-HRIR 4-line Hadamard FDN diffuse tail with zero steady-state allocations.
* **Loudness dynamics** (`Dynamics: true`): applies `+3.5 dB` makeup gain followed by a 2 ms (96-sample) lookahead 4× Catmull-Rom stereo-linked true-peak limiter capped at `-1.0 dBTP` to close the typical headphone level gap against loudness-matched streaming renders without clipping.
* **Runtime updates**: pass `player.WithBinauralOptions(opts)` at engine creation or call `Engine.SetBinauralOptions(opts)` at runtime. Switching between built-in head models hot-swaps the active binaural stream immediately without restarting playback; changing room, dynamics, or `CustomIR` applies on the next open/prefetch.

### Live AirPods head tracking (`player/headtrack`)

Import `github.com/SyngUp/amcore-hiro-go/player/headtrack` for pure-Go (`CGO_ENABLED=0`) macOS 14+ AirPods / Beats head tracking via `CoreMotion`'s `CMHeadphoneMotionManager` (`purego/objc`, 50 Hz serialized updates):

```go
tracker := headtrack.New() // or headtrack.WithAutoRecenter(4 * time.Second)
if err := tracker.Start(); err == nil {
    defer tracker.Close()
    _ = engine.SetSpatialOutput(spatial.Binaural)
    _ = engine.SetHeadTracker(tracker) // switches to ~75-105 ms low-latency buffering
}
// Later, when the user faces forward:
tracker.Recenter()
```

* **macOS packaging requirement**: host `.app` bundles must declare `NSMotionUsageDescription` in `Contents/Info.plist` and launch via LaunchServices. `tracker.Start()` checks the bundle's `Info.plist` beforehand and returns `headtrack.ErrMissingUsageDescription` rather than letting macOS TCC abort a bare CLI process.
* **System Spatial Audio**: when using local binaural head tracking with AirPods on macOS, disable macOS Control Center's "Spatialize Stereo" to avoid double HRTF coloration and doubled head rotation.
* **Non-macOS platforms**: `headtrack.Start()` returns `headtrack.ErrUnsupported`, while `headtrack.Quaternion` and `headtrack.Filter` remain usable with custom or external sensors.

## Layout contract

Use the labels or mask as well as the channel count. In particular, both 7.1 and 5.1.2 have eight samples per PCM frame. The layout determines device reopening, resampling, mixing and DSP.

| `spatial.Layout` | CLI | Mask | Interleaved order |
| --- | --- | --- | --- |
| `Binaural` | `binaural` | `0x3` | L R |
| `Surround51` | `5.1` | `0x60f` | L R C LFE Ls Rs |
| `Surround71` | `7.1` | `0x63f` | L R C LFE Lb Rb Ls Rs |
| `Surround512` | `5.1.2` | `0x560f` | L R C LFE Ls Rs Tfl Tfr |
| `Surround714` | `7.1.4` | `0x2d63f` | L R C LFE Lb Rb Ls Rs Tfl Tfr Tbl Tbr |

A custom `audio.Decoder` can expose `ChannelMask() uint32`. With no mask the mixer assumes 5.1, 7.1 and 7.1.4 for 6, 8 and 12 channels. WAV 5.1.2(back) input with mask `0x503f` sends its only surround pair to the side pair. Other custom orders need conversion by the caller. The single height pair is top front for WAV. CoreAudio's native 5.1.2 tag uses its own height pair. Verify the physical placement with channel identifiers before using a real installation.

## Decode outside the engine

* `spatial.OpenMP4(r, layout)` takes an `io.ReadSeeker`. The caller owns the file. `spatial.NewStream(md, layout)` takes over an existing `*eac3.MP4Decoder` and preserves its DRC, dither and trim settings. Use discrete output. For a player download, `player.OpenSpatialMP4Stream(dl, layout)` takes ownership only on success.
* `Stream.Read` returns a count of float32 values. Provide space for a whole interleaved frame and process the returned prefix. `SetPosition` and `Len` use samples **per channel**. Unknown fragmented length is −1 until EOF. Serialize reads and seeks. `Len` and `SetOrientation` are safe during reads. Bind a shared `spatial.Listener` with `UseListener` before concurrent use.
* `Stream.WriteWAV(ctx, w)` exports from the current position into an `io.WriteSeeker`. The caller owns the output and any partial data. A successful write leaves the cursor just past the payload.
* For frame processing, enable `md.Decoder().SetDecodeDependent(true)` before `md.NextAccessUnit()`. After each successful read, pass `md.Decoder().AuxData()` to `spatial.ParseMetadata` or pass the decoder itself to a per-track `spatial.Decoder.Decode`. Avoid mixing packet and interleaved reads. For an external core, `DecodePCM` expects 1536 samples each in L, R, C, Ls, Rs order, optionally followed by Lb/Rb or Tfl/Tfr. Supply LFE separately.
* The first successful `Decode` queues a frame and can return `nil, nil`. Each returned frame includes its own metadata. Consume it before the next decoder call. At EOF call `Decoder.Flush` once. `Renderer.Render` needs space for `spatial.Samples * layout.Channels()` floats. `Renderer.Drain` can return up to 510 interleaved floats for headphones. Account for `Renderer.Latency()` per channel and original presentation length. `Stream` already handles both, including MP4 priming.
* Seek warms six access units initially. An interrupted OAMD gain ramp can depend on earlier updates. The stream extends the search until a completed ramp or the beginning of the track. A pathological continuous overlap can require replay from the start.

## Scope and validation

The supported transport is one independent substream and an optional synchronous D0, six blocks per access unit. JOC downmix indices 0 through 4 are supported. Binaural output requires 48 kHz. The renderer uses a room-coordinate equal-power panner, 20 selectable Apache-2.0 SADIE II measured HRIR sets (11 directions each, plus delayed LFE and optional `CustomIR`), optional clean-room room externalization (`near`/`mid`/`far`), and an optional true-peak loudness limiter. It does not implement ISF rendering, proprietary Apple/Dolby personalized HRTF weights, screen transforms or custom downmix trim curves. See [the measurement report](spatial-research.zh-CN.md) for limits of the sparse and non-unity gain paths.

Use `errors.Is` with `spatial.ErrNoJOC`, `spatial.ErrInvalid`, `spatial.ErrUnsupported` and `io.ErrUnexpectedEOF`. Call `Metadata.CheckProfile()` for the additional codec data and warp checks. Bounds checks on EMDF protection fields do not authenticate their contents.

```sh
CGO_ENABLED=0 bash scripts/with-local-sdk.sh player go test ./eac3 ./player/spatial ./player/audio
CGO_ENABLED=0 bash scripts/with-local-sdk.sh player go test ./player/spatial -run '^$' -bench '^BenchmarkSpatial$' -benchmem -cpu=1
CGO_ENABLED=0 bash scripts/with-local-sdk.sh player go test ./player/spatial -run '^$' -fuzz '^FuzzMetadata$' -fuzztime 30s -parallel 4
AMCORE_SPATIAL_TEST_FILE="$PWD/song.m4a" CGO_ENABLED=0 bash scripts/with-local-sdk.sh player go test ./player/spatial -run '^TestLocalSpatialFile$' -count=1 -v
bash scripts/ci-check.sh
```

The optional file test compares seeks with continuous PCM for headphones, 5.1.2 and 7.1.4. CI builds synthetic packets from repository tone fixtures. Do not commit catalog audio, session state or captured payloads.
