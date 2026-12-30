# Moving to the layered SDK

The root and player are independently versioned Go modules. Applications using only catalog data, library sync or downloads do not need the player. This guide covers the current layered SDK release line (root `v1.43.0` and player `player/v1.17.1`; see [Installation](../README.md#installation)).

## Adopt one layer at a time

| Existing integration | First change | Keep in the host |
| --- | --- | --- |
| `ampapi.Client` and a token provider | Pass both to `amsdk.NewData`. Use `SearchSongs`, `Library()` and `Playlists()` without opening a manager. | Account selection, token ownership and cancellation |
| `amcore.Manager` | Pass `amsdk.Config{Manager: mgr}` to `amsdk.Open`. The manager is borrowed. | Login flow, application settings and the final `mgr.Close()` |
| Manual song-ID conversions | Use `SongFromID`, `CatalogSong`, `BrowseSong` or `SongFromItem`. | Presentation metadata and occurrence IDs |
| Custom playback queue | Use `Engine.PrepareSong` on the existing engine. | Activation tokens, handoffs and history |
| No custom scheduling | Use `player.New(session)` and observe `Changes()`/`State()`. | UI and media controls, not a second queue |
| Single-account `download.Native` | Keep it for a concrete codec. Use `Session.Download` for a quality policy or uploads. | Filenames, postprocessing and job retries |

Public `ampapi` gate, flight and cache types remain compatible. New code can import `schedule` directly. `wrapper`, `ampapi` and `cdnhttp` now share priority context values: tag the context once, without copying ranks when switching transports. Share an actual gate instance if requests must share a budget.

## Sharing playback behavior across hosts

- In-process players can pass `player.WithLyrics(language, lookup)` and read `Player.Lyrics()` on `Changes()`. Use `lyrics.ReadPlayback` for local sidecars with optional catalog fallback. Bind the lookup to the same account and pass its context through unchanged.
- When the player runs in a different process, forward `PlayerState.PrefetchID` alongside the current song. Feed both to one `lyrics.Queue` per session **instead of** also enabling `WithLyrics`. Use `lyrics.NewRemoteQueue` when the lookup itself crosses HTTP and cannot be reprioritized in flight. Install a warm result from `Update` immediately; on notification read `Current`. Cancel the session and call `Wait` before releasing its sources.
- Hosts with their own media buffers can use `queue.Order` for occurrence-based navigation, `schedule.PrefetchReady` for admission, and `pcm` for alignment. Send the same successor to audio and lyrics. Preserve background priority and zero extra retries across RPC with `schedule.WithPrefetch`.
- Use `playback.StereoRequest.Select` and `playback.ResolveStereoStreams` for stereo-only endpoints. The `playback/stereo` types are usable without the native player.
- For opt-in history across IPC, decode host events with `activity.Forward` and use `PlaybackAccount.Reporter` with a revocable consent context. Close the event channel on normal exit; cancel consent on opt-out.

### In-process and browser output

- For local file recognition, use `player.DecodeFileTo16k(ctx, file, size)` with an open file and its byte size. The caller owns the file and sets the size limit. This streams up to five minutes into 16 kHz mono PCM for `recognize.EncodeWindows`. For in-memory clips and browser Web Audio, keep using `player.DecodeClipTo16k`.
- File playback and live radio now use MyGo for AAC. Remove imports of `player/heaac` and the `noheaac` build tag. For HE-AAC (SBR or parametric stereo), select the same MyGo fork as [player/go.mod](../player/go.mod) in the **application** module. Go does not inherit dependency replacements:

  ```sh
  go mod edit -replace=github.com/egoist/mygo=github.com/LYJW131/mygo@v0.0.0-20261219035934-c62117e5bcf0
  go mod tidy
  ```

  macOS uses AudioToolbox, Windows uses Media Foundation and Linux needs GStreamer with the base and AAC decoder plugins (`gstreamer1.0-plugins-base gstreamer1.0-libav` on Debian/Ubuntu). Browser HE-AAC requires WebCodecs with AAC support. The portable decoder supports AAC-LC only.
- For finite media a custom `player.Session` can return a `playback.Stream` with an `Open` callback instead of a URL. Bind it to the exact resolved representation; a retry can reopen it, and a refresh replaces it. Pass cancellation through to the reader. Return a full 200 response for sequential sources, or honor the supplied Range and validator for a partial response. Live playlists still require a URL.
- For js/wasm, serve the JavaScript returned by `audio.BrowserWorklet()` alongside the application. Call `audio.UnlockBrowser(moduleURL)` in the user gesture, then `audio.WaitBrowser(ctx)` in a goroutine before playback. A blank URL uses a blob when allowed. Keep one context across queues and call `audio.CloseBrowser()` on page shutdown. The shared mixer resamples to the AudioContext rate; this is not a claim about the hardware rate.
- Use `audio.BrowserSinkSupported()` before presenting output selection. The list contains only endpoints the browser exposes. A pending browser permission or device promise must never block the UI callback.

## Behavior to check

- **Login changes.** A `Session` owns one login, not the manager's mutable default. On sign-out cancel outstanding host requests, close the player, then replace the session. With `NewData`, supply `DataConfig.Current` to reject late results and use a separate context to interrupt in-flight calls. Do not share library IDs, sync snapshots or audio cache directories across accounts.
- **Host routing.** To coordinate a hybrid client, pass a shared `*amcore.AccountHealth` in `ManagerOptions.Health`. Feed `Observe` from `OnAccountOutcome` and from non-pooled calls using canonical IDs and your own device cooldown. Clear observations after re-login. `Candidates` expects an ordered account snapshot, default first. An explicit ID, name, DSID or legacy alias does not fail over. An ambiguous alias returns `explicit=true` with no candidates. Reserve remote fallback for storefronts, never for an unresolved login.
- **Search.** The default client language stays `en-US`. Opt into `OmitDefaultLanguage` to omit the fallback. Use `ampapi.Client.Search` for resource relationships and presence-aware library marks. Decode `ampapi.Resource` to populate `Attrs().InLibraryKnown`; standalone `Attributes` still uses ordinary Go JSON fields, so existing adapters can embed it and shadow `InLibrary`. The display-oriented `browse` view still reports positive marks.
- **Writes.** A 429 is returned to the caller without replaying a playlist edit. Reconcile before retrying partial operations. Incomplete library scans return `library.ErrUnstablePage`; repeated catalog continuations return `ampapi.ErrRepeatedPage`.
- **Audio.** `playback.ResolveEnhancedVariants` lists choices, not a playable file. Use `SelectEnhancedStream` for an exact codec, or `Session.Resolve` for automatic selection. Check the actual rendition. Different containers can carry identical samples.
- **Media requests.** `Client.CDNHeaders()` now returns only the user agent. `download.Native` does not pass the Store cookie jar to media hosts. If you supply a transport, do not inject account credentials into media requests. A per-request timeout can still allow another source; cancel the parent context to stop selection entirely.

See [the SDK guide](sdk.md) for cancellation, playback lifetime, downloads and cache ownership. The [root CLI](../cmd/amcore) and [player CLI](../player/cmd/amplay) use the public APIs.

## Verify a checkout

Run from the SDK root with Bash. The helper creates a temporary workspace and keeps the checkout clean.

```sh
bash scripts/with-local-sdk.sh player bash scripts/check-module-boundaries.sh
CGO_ENABLED=0 go vet ./...
go test -race ./...
bash scripts/with-local-sdk.sh player env CGO_ENABLED=0 go -C player vet ./...
bash scripts/with-local-sdk.sh player go -C player test -race ./...
bash scripts/with-local-sdk.sh player env CGO_ENABLED=0 go -C player test ./...
```

For local integration, run `bash "$SDK/scripts/with-local-sdk.sh" . go test ./...` from a downstream module. For an app with a nested helper run `bash "$SDK/scripts/with-local-sdk.sh" helper npm run check` from the app root. This verifies source compatibility, not version selection.

### Rehearse independent versions

After committing each checkout and warming the Go download cache, run the following with `git`, `tar`, `zip` and Go installed. Pass actual module directories, including the helper subdirectory for a nested consumer.

```sh
go mod download "$(go -C player list -m -f '{{.Path}}@{{.Version}}' github.com/egoist/mygo)"
COMPAT_PLAYERS="v1.17.0" \
  bash scripts/check-candidate.sh v1.43.0 v1.17.1 \
    "$RINGO" "$MYGO/helper" "$AMDL"
```

The script stages **committed files only**. It always uses the SDK's `HEAD`. Consumers default to `HEAD`, which must include `origin/main` when available. Pass `--origin-main` before the versions to archive each consumer's local `origin/main` directly, regardless of the checked-out branch. Fetch those refs first; the script does not fetch them.

Use `--test` to run offline consumer contracts as well as builds. CI checks Ringo and AMDL on `main`, including AMDL's pure-Go media selection, routing, retry, recovery and ALAC fixtures. For an intentional breaking migration, put `[breaking-downstream]` in the PR title, description or head commit message, or set the repository variable `SKIP_DOWNSTREAM_CONTRACTS=1`. The job logs a warning when skipped.

The script uses an isolated local file proxy and module cache, pins temporary copies, disables workspaces, and builds a fresh consumer and the supplied modules with `-mod=readonly`. `COMPAT_PLAYERS` optionally tests older player versions already in your download cache against the staged root. No tag, registry write, checkout edit or local SDK replacement is involved. A successful rehearsal does not prove the published tags exist or verify their checksums.

### Release order

1. Publish the root version first. Verify that Go can fetch the tag with `GOWORK=off go mod download github.com/SyngUp/amcore-hiro-go@"$ROOT_VERSION"`.
2. Run `GOWORK=off bash scripts/bump-submodules.sh "$ROOT_VERSION"` and review the player module's actual dependency and checksums. Test and commit before publishing the separate `player/` tag.
3. Update each downstream to the published root and, only where needed, player versions. Run `GOWORK=off go build -mod=readonly ./...` and the application's tests. Never copy rehearsal checksums into a consumer.
4. Verify supported player versions against the new root as well (`COMPAT_PLAYERS`). The `player` module must import only public SDK contracts (never `internal/` packages).
