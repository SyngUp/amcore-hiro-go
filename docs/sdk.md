# Using the SDK and the optional player

Start with [the native client examples](../amsdk/example_test.go). The root module supports catalog and library access, stream resolution, downloads and cache management. Add the nested [player module](../player/example_test.go) for local decoding and audio output. Queue order, repeat, shuffle, UI, media keys, filenames and job scheduling belong to the application.

## Opening a client

```go
client, err := amsdk.Open(amsdk.Config{
    StateDir: "./accounts",
    CacheDir: "./cache",
})
if err != nil {
    return err
}
defer client.Close()

ctx = amcore.WithAccount(ctx, accountID)
session, err := client.Session(ctx)
if err != nil {
    return err
}
req := playback.Request{ID: songID, Quality: "hires"}
stream, err := session.Resolve(ctx, req)
if err != nil {
    return err
}
```

- `Open` loads existing accounts. Provisioning and login remain explicit operations on `client.Manager()`. With `Config.Manager`, omit `StateDir`. The caller owns the supplied manager and closes it after the client.
- `WithAccount` overrides `Config.Account` for one request. The manager default applies when both are empty. Each session pins a login and storefront. Remove or replace a login and `session.Ready()` becomes false, even on a fresh login with the same ID. Obtain a new session before resolving again.
- `client.Resolve` and `client.Warm` select the session automatically. `session.Warm` prepares a plan. `session.Invalidate` drops a specific plan before renewal. Requests sharing a plan can cancel independently.
- Open a returned URL with `session.HTTPClient()` or `client.HTTPClient()`. The latter routes multiple active sessions by their private URL prefixes. These addresses are process-local. Keep the client and session open until the response body or track closes. Never persist or log URLs, tokens, headers or raw account objects.
- Apps with an existing identity provider can use `amsdk.NewSession`. Set `Playback.Scope` to a stable opaque account ID and storefront. The zero scope preserves the previous single-user layout. Bind callbacks to one immutable login and replace the whole session on account changes. The session owns its helper host and borrows the supplied engine.
- If the host wraps `http.DefaultTransport`, the SDK preserves that transport for external requests. The wrapper owns the TLS policy, dialer, timeouts and connection pool. To configure CDN proxy routing, pinned addresses or custom dials, supply a concrete `BaseTransport` to `cdnhttp`. A wrapped transport cannot apply those options and returns an error before sending a request.

## Quality and diagnostics

`playback.Request` accepts a catalog song, library song, upload or live station. Standard tiers are `efficient`, `high`, `lossless` and `hires`. The stereo Atmos renderings are requested with `atmos-headphones` or `atmos-speakers`. Use `playback.Ask` for a separate stereo fallback tier.

| Quality policy | Selection |
| --- | --- |
| `PreferQuality` (default) | Start with the requested tier and consider alternatives if it is missing. |
| `Strict` | Require the specified tier, including a rate above 48 kHz for Hi-Res. An unavailable tier returns `playback.ErrQualityUnavailable`. |
| `PreferStability` | For lossless or Atmos requests, try stereo AAC and HE-AAC first. The ordering is fixed and does not track network speed. |

`MaxSampleRate` in Hz and `MaxBitDepth` constrain lossless variants. `MaxBitRate` uses bits per second, with the advertised HLS bandwidth for ALAC and the nominal group rate for AAC. A nonzero cap rejects a fixed AAC source whose rate is unknown. Zero leaves a limit unset. Uploads and other fixed stereo AAC sources use `QualityPolicy.FixedAAC`, so a strict request for another tier fails before playback.

Use `stream.Selection()` for requested and actual tiers, codec, rate, precision, bitrate and fallback reason. For errors, `playback.Diagnose(err)` exposes a safe category, HTTP status, region flag, retryability and `RetryAfter`. Preserve the original error for `errors.Is` or `errors.As` and honor the cooldown before retrying.

## Saving a track

| Entry point | Choose it when |
| --- | --- |
| `client.Download` or `session.Download` | The SDK should resolve a song or upload and save it with the same quality policy as playback. |
| `download.Stream` | The application already has a resolved finite stream and its matching HTTP client. |
| `download.Native` | A single-account client needs a specific HLS codec. |
| `download.ProgressiveM4A` | A download manager owns transfers and checkpoints and needs a seekable, fast-start M4A. |

Specify the destination with `download.File`. Overwrite is off by default. Saving stages a private file in the destination directory and installs it after successful processing. The default no-clobber install needs filesystem support for hard links. The synchronous progress callback receives written bytes and the known total, or zero for an unknown total. Radio has no finite file to save.

## Synchronizing a library

Start `client.SyncLibrary` with an empty `library.Snapshot`. Persist `Changes.Next` in the same transaction as the applied additions, updates and removals. Keep one snapshot per account, storefront and category. Full passes compare the enumerated data with the previous snapshot. Handle an empty `data` array as an empty list. A missing list is an error.

- `RecentOnly` can reuse a matching tail for newest-first songs and albums. A result with `Full == false` never infers deletions. Run full passes periodically for edits and removals in older pages. Artists and playlists always use full passes.
- Offset pagination has no transaction boundary. Overlapping page edges, duplicate checks, totals and a repeated first page detect shifts, but cannot detect every concurrent edit. Retry `library.ErrUnstablePage` from the previous snapshot. Any error or cancellation leaves the previous snapshot intact.
- For additions-only consumers, `library.ScanNewSongs` takes a bounded page source and an ordered head of remembered IDs. A missing boundary yields no additions. The application decides when to re-anchor or advance its checkpoint.

## Managing the cache

`CacheStats` reports memory entries, files and bytes by class. `ClearCache` accepts `cache.Playback`, `Manifests`, `Keys`, `Covers`, `Uploads` and `Audio`. No filter selects all managed classes. Clearing SDK data closes the affected session, invalidating its URLs. Resolve again afterwards. User downloads, login files and app preferences stay outside this operation.

`cache.Group{client, songCache}` combines the SDK with a `player.Cache`. SDK operations select one account. A player cache manages its entire directory, including all identities sharing it. For independent per-account purging, create each player cache under `session.Scope().Dir(audioRoot)`. Active download parts are left alone.

An unconstrained cache lookup may serve a better tier than the one requested. Policy-constrained probes also include the policy and requested tier. `player.TrackRequestFromStream` fills in the scoped audio key. For an offline probe before resolution, use `playback.ScopedID(session.Scope().AudioKey(req.Policy, req.Quality), req.ID)` as `CacheID` and leave the URL empty. A miss returns `player.ErrCacheMiss`. Store only the stream attributes needed for replay.

## Playing and scheduling tracks

[The two-song example](../player/example_test.go) demonstrates the event contract. Keep the engine alive for the playback lifetime and close it before closing the SDK.

1. Set the HTTP client on `player.NewEngine`. Convert a resolved stream with `player.TrackRequestFromStream`. Give each prepared rendition a key unique to the account, track and quality decision.
2. For finite songs, set `track.Recovery.Refresh = player.RefreshStream(session, req, stream)`. A bounded retry continues the existing decoder when a strong validator or a byte-for-byte prefix confirms continuity. A changed representation is rejected. A short startup deadline can be passed to `PrepareTrack` with a separate playback lifetime. `OpenTrack` uses a single context throughout.
3. `Activate` consumes an opened handle. Use its token to call `QueueNext` with another handle and a nonnegative overlap. On failure the caller still owns that second handle. Alternatively, finish `Prefetch` and schedule it with `QueueAhead`. Speculative prefetch alone never advances the queue. Use `ClearAhead` when the choice changes.
4. Zero overlap joins on the next output frame. Positive overlap uses complementary cosine gains on the mixer clock. The outgoing decoder can buffer the overlap plus its normal read-ahead, up to 16 MiB of PCM, so the fade follows the decoded end even when the fragment index rounds the duration. Larger fades use the estimated length until EOF is known. Late buffering can shorten the fade or delay a join. Shared output resamples a different source rate to the current clock. The decoder honors AAC edit lists. An additional iTunSMPB trim requires an exact length match. Unmarked or inconsistent encodings can retain silence.
5. Dispatch callbacks onto the application's own event loop. Check activation tokens even for repeated IDs. `Transitioned` replaces the preceding track's `Ended` and supplies a new token. `Error` with a nonzero token stops that activation with `Snapshot.Failed`. Keep the same queue entry and reopen at the reported position on retry. Token zero denotes speculative failure. `Ended` alone means a natural end.

`Engine.OpenFile` accepts an existing clear M4A on a trusted local path. `KindRadio` with quality `live` uses a bounded forward-only AAC decoder. Radio bypasses song caching, seeks, byte-range recovery and scheduled joins. Device changes preserve buffered PCM, though frames held by the old hardware may be lost.

## Output, DSP and direct PCM

Enumerate with `player.OutputDevices(ctx)` and pass a returned ID to `Engine.SetOutput`. The empty ID follows the system default. Output is shared within the process. A failed change restores the former selection when available. Only one engine can own an exclusive route.

| Platform | Shared selection | Direct PCM |
| --- | --- | --- |
| Linux | PulseAudio sinks and ALSA endpoints | Named ALSA `hw:` device with an exact integer format. A busy device is rejected. |
| Windows | Named WASAPI render endpoint | Exclusive WASAPI when the driver accepts the requested integer format. |
| macOS | Named CoreAudio device via AudioQueue | Unsupported. |

`SignalPath()` separates the advertised source, decoded format, mixer clock, backend format and hardware rate. A zero hardware rate means unknown. `Cached` distinguishes an offline hit from a fresh transfer. `BitPerfectRequested` records intent and `BitPerfect` requires an active, verified direct route. This describes the application's PCM output boundary. Later hardware processing is outside the measurement.

Direct output requires verified 16- or 24-bit stereo ALAC, unity gain, normal speed and no pan, EQ, Sound Check, processing, resampling or crossfade. Adjacent tracks may join only with matching decoded formats. Different formats require a new activation. Treat `player.ErrBitPerfect` as a failed request and let the user choose whether to return to shared mode.

In shared mode `Engine.SetDSP` accepts a parametric `audio.Equalizer` with up to 32 bands and a per-voice `NewProcessor` factory. Each voice owns its filter state, including during a crossfade. Processors run after resampling on interleaved stereo samples. They must never block, retain a buffer or call into the player. A zero `DSPConfig` restores bypass.
