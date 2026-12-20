# Using the SDK and the optional player

Choose the smallest entry point that owns the work you want to delegate. These are layers over the same services, not independent implementations.

| Need | Start with | Application owns |
| --- | --- | --- |
| Catalog or a host-managed credential | [`amsdk.NewData`](../amsdk/example_test.go) | Identity and its lifetime |
| Signed-in data, resolution or saving | `amsdk.Open` → `client.Session(ctx)` | Account selection, filenames and job scheduling |
| Existing identity and playback backend | `amsdk.NewSession` | Login lifetime, engine and identity callbacks |
| Play songs with a managed queue | [`player.New(session)`](../player/example_test.go) | UI, media keys and any policy overrides |
| Control every handoff | `player.NewEngine(events)` | Queue, activation tokens, events and handle ownership |

The first two paths use only the root module. Add the nested `player` module only for decoding and output. Use the lower-level `ampapi`, `playback` and `download` packages directly when you need their full request and response types.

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
- `WithAccount` overrides `Config.Account` for one request. The manager default applies when both are empty. Each session pins a login and storefront. Removing or replacing the login (even with the same ID), closing the manager or closing the session closes `session.Done()` and makes `session.Ready()` false. A managed player stops on revocation; hosts with buffered audio must also observe `Done()`. For a deliberate switch close the player first, then obtain another session and create a new player. Changing the manager default does not retarget a session.
- `client.Resolve` and `client.Warm` select the session automatically. `session.Warm` prepares a plan. `session.Invalidate` drops a specific plan before renewal. Requests sharing a plan can cancel independently.
- Open a returned URL with `session.HTTPClient()` or `client.HTTPClient()`. The latter routes multiple active sessions by their private URL prefixes. These addresses are process-local. Keep the client and session open until the response body or track closes. Never persist or log URLs, tokens, headers or raw account objects.
- Apps with an existing identity provider can use `amsdk.NewSession`. Set `Playback.Scope` to a stable opaque account ID and storefront. The zero scope preserves the previous single-user layout. Bind callbacks to one immutable login and replace the whole session on account changes. The session owns its helper host and borrows the supplied engine.
- If the host wraps `http.DefaultTransport`, the SDK preserves that transport for external requests. The wrapper owns the TLS policy, dialer, timeouts and connection pool. To configure CDN proxy routing, pinned addresses or custom dials, supply a concrete `BaseTransport` to `cdnhttp`. A wrapped transport cannot apply those options and returns an error before sending a request.

### Account state and token renewal

`Manager.Accounts()` reports the storefront recorded for each login or device. If it is unknown, the region stays empty and `Manager.Regions()` omits it while up to two workers query Apple. A later successful `amcore.Client.Region(ctx)` lookup also updates the manager. Select by account ID while discovery is pending. The `"us"` fallback returned by `Region` after a failed lookup applies only to that request.

The lower-level `amcore.Client.Session()` returns a snapshot of the session fields and the top-level account map. Treat the shared cookie jar and nested metadata as read-only. Use one writer process per state directory. In-process token updates check that the stored login still matches before updating its session file.

`MediaUserToken(ctx, false)` returns a token, its acquisition time and the local refresh time. After 12 hours a read can still use that token while one background exchange runs. After 24 hours, on a cold start without a token, or on explicit renewal, callers wait for the shared exchange and may cancel independently. Legacy records without a trustworthy acquisition time use the time the client loaded them. A confirmed refusal invalidates the matching credential immediately. The SDK never extends the refresh window on a cache hit.

## From discovery to playback

With a session open, play the first page of search results. Keep the player alive after `Play` returns; `ctx` bounds startup, not the playback lifetime.

```go
songs, err := session.SearchSongs(ctx, "MyGO!!!!!")
if err != nil || len(songs) == 0 {
    return err
}
p, err := player.New(session)
if err != nil {
    return err
}
defer p.Close()
if err := p.Play(ctx, songs...); err != nil {
    return err
}
for range p.Changes() {
    state := p.State()
    if state.Err != nil || state.Ended {
        return state.Err
    }
}
return p.State().Err
```

`Changes` wakes one observer and coalesces notifications. Read `State()` for the latest selection, startup status, error or queue end; poll for continuous position. `AheadErr` describes speculative preparation, not failure of the playing track. `Index` addresses an occurrence in `Queue()` even when adjacent songs have the same ID.

`session.Library().Songs(ctx, library.ItemsOptions{Limit: 25})` returns the same `[]amsdk.Song` as a search. `session.Playlists().Songs(ctx, id)` reads a catalog (`pl.`) or library (`p.`) queue, skipping videos but retaining duplicate songs. For edits use `AllTracks`, which includes the video positions. A repeated catalog continuation returns `ampapi.ErrRepeatedPage`, not a partial queue.

`BrowseSong`, `SongFromItem`, `LibrarySong` and `CatalogSong` convert individual results. A paired song plays and downloads by catalog ID; an unpaired upload uses its library ID and upload path. Library IDs belong to the originating account. Do not carry them to another account. `session.DownloadSong(ctx, song, dst)` uses the default quality; `song.Request(quality, policy)` builds a custom request for `Resolve` or `Download`.

### Data without a player

```go
data := amsdk.NewData(amsdk.DataConfig{
    Scope: playback.Scope{Storefront: "jp"},
})
songs, err := data.SearchSongs(ctx, "MyGO!!!!!")
```

For a signed-in host supply `DataConfig.API` to reuse its `*ampapi.Client`, a stable `Scope.AccountID` for synchronization, and `MediaUserToken`. `amsdk.FixedToken(token)` leaves renewal to the host. A renewable provider takes `(ctx, refresh)` and must always represent the same login. When a host can switch identities, set `DataConfig.Current` to check the captured login and cancel the request context on sign-out. A stale identity returns `amsdk.ErrStaleAccount`.

A catalog playlist with a known storefront can load without a personal token. The SDK requests one for shared playlist artwork or when the account must supply the storefront. Callers sharing a storefront request keep their own cancellation and renewal callbacks.

The SDK can retry the **refused HTTP request** with a replacement token. Earlier pages and completed edits stay untouched. A rate-limited write returns the error without resending. A persistent rate limit during `Library().AlbumURLs` stops further chunks and preserves the retry delay. Album removal and playlist edits that scan tracks reject incomplete scans with `library.ErrUnstablePage`. A returned error does not roll back earlier successful writes. Reconcile before retrying a partially applied operation.

Both `data` and `session` expose:

- `Catalog().Search`, `Charts`, `Song`, `Artist`, `Album` and `Playlist` for grouped discovery and metadata; `Home`, `Lyrics` and `RecentSongs` for personalized data.
- `Library().Items`, `Search`, `Newest`, `Sync`, `Add`, `SetFavorite` and `RemoveAlbum`. Album removal checks for uploads first and returns `library.ErrContainsUploadedTracks` instead of deleting them.
- `Playlists().Tracks`, `Create`, `Add`, `Move`, `Remove`, `Rename` and `Delete`. Construct references from existing IDs with `amsdk.SongFromID`. Removal matches catalog or library IDs within that playlist and removes all matching occurrences.
- `Radio` and `NextSongs` for a recommendation feed. These return finite songs, unlike a live stream.
- `Replay` for the latest eligible annual summary and its top views. A successful response without an eligible year returns `library.ErrReplayUnavailable`; an HTTP refusal is a request error. The SDK does not substitute a playlist or estimate play counts.

### Custom search and transport

Use `data.SearchSongs` for audio or `data.Catalog().Search` for display groups. For a custom view, call `api.Search(ctx, "jp", term, ampapi.SearchOptions{Types: []string{"songs"}})` on the underlying `*ampapi.Client`. Each group has its own `NextOffset`. Resolve each hit through `result.Resolve` before inspecting its relationships. `Attrs().InLibraryKnown` distinguishes a missing mark from an explicit `InLibrary == false`. An absent mark is not a reason to clear previously known membership.

Set `ampapi.Config.OmitDefaultLanguage` to let Apple pick the storefront language when no language is supplied. Explicit choices still win. A host sharing a developer token can read `api.CachedDeveloperToken()` without doing I/O. Pass the exact refused token to `RefreshDeveloperToken(ctx, rejected)` so a late refusal cannot remove a newer token.

Developer tokens can refresh in the background before expiry. The earliest of the JWT `exp` claim, the provider's stated expiry and `ampapi.Config.TokenTTL` (12 hours by default) is the hard limit. A refresh failure can leave the previous token available only until that limit.

`ampapi.NewClient` installs its own API redirect policy. For a separate mixed artwork/API client, `ampapi.CheckAppleRedirect` permits public HTTP(S) redirects but never reinstates stripped credentials. It does not validate the initial destination. Keep authenticated requests on trusted HTTPS endpoints.

### Override only what differs

`player.New` starts with high quality, ordinary fallback, a sequential queue and gapless prefetch. No disk audio cache or listening history is enabled by default.

| Policy | Hook |
| --- | --- |
| Queue | `SetRepeat`, `SetShuffle`, `SetUpcoming` (replace the tail without restarting), or `WithNext` for automatic choices only. Return a queue index or `-1` to stop. Do not call the player from this synchronous callback. Use `SetUpcoming` for asynchronous feeds. |
| Rendition | `WithQuality` or `WithQualityFor` (may run concurrently for a prefetch). |
| Transfers | `WithRetry` controls bounded transfer recovery. `WithoutPrefetch` defers preparation to natural end and disables joins. `WithCrossfade` requests an overlap. |
| Storage | `WithEngineOptions(player.WithCache(cache))` or `WithEngineOptions(player.WithAudioStore(store))` for a host store. Respect the supplied scoped keys. |
| Output | `p.Engine()` for volume, Sound Check, device, spectrum, DSP and signal path. Do not also activate tracks, manage the ahead slot or close this engine. |
| History | `player.WithActivity(sink)` accepts a local implementation or `session.Reporter(onError)`. Events follow committed catalog playback, not prefetch. Close the player, call `reporter.Flush(timeout)` and then close the session. Do not double-report from the host. |

For full scheduling control start with a standalone engine instead. Neither path imports audio into the root module.

## Quality and diagnostics

`playback.Request` accepts a catalog song, library song, upload or live station. Standard tiers are `efficient`, `high`, `lossless` and `hires`. The stereo Atmos renderings are requested with `atmos-headphones` or `atmos-speakers`. Use `playback.Ask` for a separate stereo fallback tier. Select `ec3` for native E-AC-3. Its default playback uses the discrete core.

For local object rendering, pass `player.WithSpatial(spatial.Binaural)` or a speaker layout to `player.New`. It requests EC-3 by default. An explicit quality selection takes precedence. A standalone engine uses `player.WithSpatialOutput` and leaves rendition selection to the host. Check `SignalPath().Decoded.Spatial`, `SpatialFallback` and the active output mask before reporting a format to users. See [spatial playback](spatial.md) for the supported streams and the difference between local binaural rendering and the service's two-channel AAC.

| Quality policy | Selection |
| --- | --- |
| `PreferQuality` (default) | Start with the requested tier and consider alternatives if it is missing. |
| `Strict` | Require the specified tier, including a rate above 48 kHz for Hi-Res. An unavailable tier returns `playback.ErrQualityUnavailable`. |
| `PreferStability` | For lossless or Atmos requests, try stereo AAC and HE-AAC first. The ordering is fixed and does not track network speed. |

`MaxSampleRate` in Hz and `MaxBitDepth` constrain lossless variants. `MaxBitRate` uses bits per second, with the advertised HLS bandwidth for ALAC and the nominal group rate for AAC. A nonzero cap rejects a fixed AAC source whose rate is unknown. Zero leaves a limit unset. Uploads and other fixed stereo AAC sources use `QualityPolicy.FixedAAC`, so a strict request for another tier fails before playback.

Use `stream.Selection()` for requested and actual tiers, codec, rate, precision, bitrate and fallback reason. For errors, `playback.Diagnose(err)` exposes a safe category, HTTP status, region flag, retryability and `RetryAfter`. Preserve the original error for `errors.Is` or `errors.As` and honor the cooldown before retrying.

Use `playback.ResolveEnhancedVariants(ctx, opts)` with an empty `Codec` to list one source's renditions without fetching media or keys. `playback.SelectEnhancedStream` requires a concrete codec and validates its media playlist. These APIs and the playback helper share source selection. If the device has no HLS master, a usable 48 kHz catalog ALAC rendition remains eligible even when a higher tier was requested. Strict Hi-Res playback still requires more than 48 kHz.

Keep `DeviceManifest`, `WebPlaybackFallback` and `InvalidateDeviceManifest` on the same login. Inventory evicts stale URLs and leaves retries to the caller. Stream selection and interactive playback can refresh a stale URL once. Never log the returned URLs.

Set `Request.Ahead` for speculative preparation. Store and request-gate operations still record cooldowns and skip extra attempts. A temporary failure ends speculative preparation. Only confirmed missing codecs enter the resolver's seven-day negative cache.

When providing your own fetcher, return `playback.HTTPFailure(response)` on a rejected media request and close the response body. `playback.RedactURLs` preserves error identity while masking signed URLs in the error message; it is not a general-purpose credential scrubber.

## Saving a track

| Entry point | Choose it when |
| --- | --- |
| `session.DownloadSong` | You have an `amsdk.Song` and want the default rendition. |
| `client.Download` or `session.Download` | The SDK should resolve a song or upload and save it with the same quality policy as playback. |
| `download.Stream` | The application already has a resolved finite stream and its matching HTTP client. |
| `download.Native` | A single-account client needs a specific HLS codec. |
| `download.NativeMusicVideo` or `session.DownloadMusicVideo` | A catalog music video should be downloaded from the enhanced HLS video+audio master and muxed into one faststart MP4. |
| `download.ProgressiveM4A` | A download manager owns transfers and checkpoints and needs a seekable, fast-start M4A. |

Specify the destination with `download.File`. Overwrite is off by default. Saving stages a private file in the destination directory and installs it after successful processing. The default no-clobber install needs filesystem support for hard links. The synchronous progress callback receives written bytes and the known total, or zero for an unknown total. Radio has no finite file to save.

`download.NativeMusicVideo` uses the account's webPlayback manifest first (with built-in FairPlay enabled for up to 1080p HEVC/HDR/H.264), iterates through ranked `OrderMVVideoVariants` video renditions paired with an independent audio rendition (`SelectMVAudioRendition`), acquires FairPlay keys (deriving video keys from ExtendedCK payloads when present), decrypts the segmented fMP4 tracks with CBCS and the CKC content IV, and muxes them with `mp4.MuxInterleavedMP4`. When enhanced HLS is unavailable or every eligible HLS variant fails with a non-fatal error, it falls back to Classic MV assets (respecting the requested resolution cap) unless `DisableClassicFallback` is set. `download.Native` also tries enhanced HLS first for music videos before falling back to Classic. `MusicVideoOptions` controls the video quality tier, codec/dynamic-range preference, 4K and hardware DRM caps, audio rendition policy, Classic fallback opt-out, optional manifest overrides, and FPS certificate injection.

## Synchronizing a library

Start `client.SyncLibrary` with an empty `library.Snapshot`. Persist `Changes.Next` in the same transaction as the applied additions, updates and removals. Keep one snapshot per account, storefront and category. Full passes compare the enumerated data with the previous snapshot. Handle an empty `data` array as an empty list. A missing list is an error.

- `RecentOnly` can reuse a matching tail for newest-first songs and albums. A result with `Full == false` never infers deletions. Run full passes periodically for edits and removals in older pages. Artists and playlists always use full passes.
- Offset pagination has no transaction boundary. Overlapping page edges, duplicate checks, totals and a repeated first page detect shifts, but cannot detect every concurrent edit. Retry `library.ErrUnstablePage` from the previous snapshot. Any error or cancellation leaves the previous snapshot intact.
- For additions-only consumers, `library.ScanNewSongs` takes a bounded page source and an ordered head of remembered IDs. A missing boundary yields no additions. The application decides when to re-anchor or advance its checkpoint.

## Managing the cache

`CacheStats` reports memory entries, files and bytes by class. `ClearCache` accepts `cache.Playback`, `Manifests`, `Keys`, `Covers`, `Uploads` and `Audio`. No filter selects all managed classes. Clearing SDK data closes the affected session, invalidating its URLs. Resolve again afterwards. User downloads, login files and app preferences stay outside this operation.

`cache.Group{client, songCache}` combines the SDK with a `player.Cache`. SDK operations select one account. A player cache manages its entire directory, including all identities sharing it. For independent per-account purging, create each player cache under `session.Scope().Dir(audioRoot)`. Active download parts are left alone.

An unconstrained cache lookup may serve a better tier than the one requested. Policy-constrained probes also include the policy and requested tier. `player.TrackRequestFromStream` fills in the scoped audio key. For an offline probe before resolution, use `playback.ScopedID(session.Scope().AudioKey(req.Policy, req.Quality), req.ID)` as `CacheID` and leave the URL empty. A miss returns `player.ErrCacheMiss`. Store only the stream attributes needed for replay.

## Scheduling tracks in the host

[The two-song example](../player/example_test.go) demonstrates the event contract. Keep the engine alive for the playback lifetime and close it before closing the SDK.

1. Call `engine.SetHTTPClient(session.HTTPClient())`. Use `engine.PrepareSong(ctx, lifetime, session, key, req)` for the managed player's offline probe, resolution and renewal. Give each prepared occurrence a unique key. Set `req.Ahead` for speculative work.
2. For a custom source, convert a resolved stream with `player.TrackRequestFromStream` and set `track.Recovery.Refresh = player.RefreshStream(session, req, stream)` for finite songs. A bounded retry continues the existing decoder when a strong validator or a byte-for-byte prefix confirms continuity. A changed representation is rejected. A short startup deadline can be passed to `PrepareTrack` with a separate playback lifetime. `OpenTrack` uses a single context throughout.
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

Direct output requires verified 16- or 24-bit stereo ALAC or FLAC, unity gain, normal speed and no pan, EQ, Sound Check, processing, resampling or crossfade. Adjacent tracks may join only with matching decoded formats. Different formats require a new activation. Treat `player.ErrBitPerfect` as a failed request and let the user choose whether to return to shared mode.

In shared mode `Engine.SetDSP` accepts a parametric `audio.Equalizer` with up to 32 bands and a per-voice `NewProcessor` factory. Each voice owns its filter state, including during a crossfade. Processors run after resampling. Stereo uses `Process`. Multichannel output calls `audio.LayoutProcessor.ProcessLayout` with interleaved samples in speaker-mask order and bypasses stereo-only processors. Processors must never block, retain a buffer or call into the player. A zero `DSPConfig` restores bypass.

For a short-lived command, call `audio.WaitForOutput(ctx)` after natural completion and before closing the engine. The end callback runs when the mixer finishes, while samples may still be queued at the device. Gapless handoffs can proceed on the mixer clock without waiting.

## Standalone license clients

The [Widevine](../widevine/doc.go) and [PlayReady](../playready/doc.go) packages leave transport and credentials to the caller. The default FairPlay path is unchanged. Keep device blobs, challenges and responses out of logs.

### Widevine privacy mode

Send `widevine.ServiceCertificateChallenge()` to the configured service and pass its binary response to `device.WithServiceCertificate(response, expectedProvider)`. Configure the expected provider ID independently of the response. The method accepts a directly root-signed RSA service certificate, either bare or inside a service-certificate message. It checks the signature, provider, validity period and service usage.

Create sessions on the returned device copy. Every request from that copy encrypts the client identity with fresh key material. The original device still sends the client identity in the clear inside the request. If the certificate expires, refresh it and create a new copy. Treat any verification failure as an error.

### PlayReady response authentication

After `playready.ParsePRD`, call `device.VerifyCertificateChain()` before starting a session. Parsing alone checks the device format and local key pairing. The extra check authenticates the device keys through the Microsoft root. For a standalone CHAI blob, `playready.VerifyBCertChain` returns the verified chain. Check the leaf type and key usage for the intended operation. These checks do not fetch revocation lists.

Use `session.VerifiedKeys(response)` for the [signed SOAP response format](https://learn.microsoft.com/playready/overview/license-server). It requires a matching license nonce and verifies the response signing certificate chain, the signature over SignedInfo, the digest of LicenseResponse and the integrity of each enclosed XMR license. It supports the default-namespace PlayReady profile with one local `#SignedData` reference and no transforms. A response for another session fails even if its signature is valid.

The compatibility method `session.Keys` verifies signed SOAP but also accepts unsigned SOAP and raw XMR. Choose the required policy before receiving the response. Never retry a failed strict check through the compatibility method.
