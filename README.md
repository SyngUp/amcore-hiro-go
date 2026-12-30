# amcore-hiro-go

An Apple Music SDK for Go. Search the catalog, work with a listener’s library, save a track, or play a queue in your own process. No wrapper daemon or CGo required.

Use **[`amsdk`](amsdk)** for data, accounts and downloads. Add **[`player`](player)** only if you need decoding and audio output. Both work with `amsdk.Song`, so a search result can go straight into a queue or a download.

[Quickstart](#quickstart) · [Installation](#installation) · [Packages](#package--client-map) · [Playback](#play-a-queue) · [Downloads](#save-a-song) · [Integration guide](docs/sdk.md) · [Migrating](docs/migration.md)

## Quickstart

With Go 1.27.5 or later, try a catalog search without cloning the repository or signing in:

```sh
go run github.com/SyngUp/amcore-hiro-go/cmd/amcore@latest search 'MyGO!!!!!' --storefront jp
```

The command prints JSON. In Go, the same search returns song references with titles, artists and catalog IDs:

```go
package main

import (
    "context"
    "fmt"
    "log"
    "time"

    "github.com/SyngUp/amcore-hiro-go/amsdk"
    "github.com/SyngUp/amcore-hiro-go/playback"
)

func main() {
    ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
    defer cancel()

    data := amsdk.NewData(amsdk.DataConfig{
        Scope: playback.Scope{Storefront: "jp"},
    })
    songs, err := data.SearchSongs(ctx, "MyGO!!!!!")
    if err != nil {
        log.Fatal(playback.Diagnose(err))
    }
    for _, song := range songs {
        fmt.Printf("%s  %s — %s\n", song.CatalogID, song.ArtistName, song.Title)
    }
}
```

## Installation

In your application's Go module, install the root module (current release line: `v1.43.0`) for data, accounts and downloads. Add the separately versioned `player` module (current release line: `player/v1.17.1`) only if you need audio playback:

```sh
go get github.com/SyngUp/amcore-hiro-go@latest
go get github.com/SyngUp/amcore-hiro-go/player@latest  # optional
```

To install the standalone CLI directly:

```sh
go install github.com/SyngUp/amcore-hiro-go/cmd/amcore@latest
```

> **Using `player` with HE-AAC?** Go does not inherit `replace` directives from dependencies. Add the `github.com/egoist/mygo` replacement from [`docs/migration.md`](docs/migration.md#in-process-and-browser-output) to your application's `go.mod` so native and browser HE-AAC decoding work.

Save the quickstart as `main.go` and run `go run .` in your module.

**Testing local SDK changes?** Set `SDK` to the absolute path of this checkout. The following runs your program without adding local replacements to your project:

```sh
bash "$SDK/scripts/with-local-sdk.sh" . go run .
```

For a fresh module that imports the player too, use `bash "$SDK/scripts/with-local-sdk.sh" --player . go run .`. The helper detects an existing player requirement automatically.

The root module depends on `mp4ff` and `x/time`. A catalog client or download service does not need the player's audio backend or WebAssembly decoder.

## Package & Client Map

Start with `amsdk` for most applications; reach for lower-level packages only when your host owns account pools, custom transports, or media pipelines.

| Layer / Package | Key types | When to use |
| --- | --- | --- |
| **[`amsdk`](amsdk)** *(recommended)* | `amsdk.Client`, `amsdk.Session`, `amsdk.Data` | High-level facade for most apps: account-scoped sessions, search, library, playlists, lyrics, stream resolution and downloads (`NewData` works without an account manager). |
| **[`amcore`](.)** *(root module)* | `amcore.Manager`, `amcore.PlaybackAccount`, `amcore.Client` | Direct multi-account / native Store & FairPlay engine: login, 2FA, device provisioning, key acquisition, playlist dispatch and account-pinned playback. |
| **[`ampapi`](ampapi)** (+ [`browse`](ampapi/browse), [`library`](ampapi/library)) | `ampapi.Client`, `browse.Client`, `library.Client` | Direct AMP catalog API, search, charts, Listen Now, personal library sync, playlists, Replay, iCloud upload metadata and rate-limit gating. |
| **[`playback`](playback)** & **[`download`](download)** | `playback.Resolver`, `playback.Stream`, `download.Stream`, `download.Native`, `download.NativeMusicVideo`, `download.ProgressiveM4A` | Quality policy & variant resolution, safe error diagnostics (`playback.Diagnose`), and atomic audio/music-video saving or progressive M4A output. |
| **[`cdnhttp`](cdnhttp)**, **[`hls`](hls)**, **[`mp4`](mp4)**, **[`lyrics`](lyrics)** | `cdnhttp.EdgeTransport`, `hls.MasterPlaylist`, `mp4.FairPlayDecrypter`, `lyrics.Document`, `lyrics.Queue` | Media-pipeline building blocks: resilient CDN/cover HTTP, audio & multi-DRM music-video HLS parsing, ISO BMFF/fMP4 decryption & ALAC repair, and TTML/LRC/ELRC lyrics. |
| **[`videoloop`](videoloop)** | `videoloop.ServeHLS`, `videoloop.ServeClassic`, `videoloop.HLSOptions`, `videoloop.ClassicOptions` | Ephemeral `127.0.0.1` loopback HTTP server for native system video players: on-demand decrypted HLS fMP4 VOD and Classic MP4 Range streams with CEA-608 CC1 extraction (`errors.ErrUnsupported` on `js`). |
| **[`player`](player)** *(nested module)* | `player.Player`, `player.Engine`, `player/spatial`, `player/audio` | Optional decoding, gapless/crossfade queue playback, disk caching, desktop & `js/wasm` audio output, and Dolby Atmos JOC spatial rendering. |

## Open a signed-in session

`amsdk.Open` reads existing native account state. It does **not** log in or provision a new device. For first sign-in use the [account CLI](cmd/amcore) or the login and two-factor methods on `client.Manager()`. Keep the state directory private.

The following snippets run inside a function that takes `ctx context.Context` and returns `error`. Import packages from `github.com/SyngUp/amcore-hiro-go/` by their short names.

```go
client, err := amsdk.Open(amsdk.Config{StateDir: "./accounts"})
if err != nil {
    return err
}
defer client.Close()

session, err := client.Session(ctx)
if err != nil {
    return err
}
songs, err := session.SearchSongs(ctx, "MyGO!!!!!")
if err != nil || len(songs) == 0 {
    return err
}
```

Use `session.Library().Songs` for a library page or `session.Playlists().Songs(ctx, id)` for an ordered queue. Playlist duplicates are preserved; videos are skipped. You can also start with a known ID using `amsdk.SongFromID(id)`.

A session stays pinned to one login and storefront. Closing or replacing that login closes `session.Done()` and stops managed playback. To switch, close the old player and obtain a new session. [Account selection and lifecycle →](docs/sdk.md#opening-a-client)

## Play a queue

```go
p, err := player.New(session, player.WithCrossfade(3*time.Second))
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

`Play` starts playback; it does not wait for the queue to finish. `player.New(session)` defaults to sequential, gapless playback. Change the upcoming queue, repeat mode, shuffle, device, EQ or output policy without rebuilding the player. [Runnable API examples](player/example_test.go) · [Bring your own scheduler](docs/sdk.md#scheduling-tracks-in-the-host)

## Save a song

```go
result, err := session.DownloadSong(ctx, songs[0], download.File{Path: "song.m4a"})
if err != nil {
    return err
}
fmt.Println(result.Bytes, result.Selection.ActualQuality)
return nil
```

The SDK stages the file beside its destination and installs it only on success. It won't replace an existing file unless you opt in. For a strict quality, pass `song.Request` a `playback.QualityPolicy` and use `session.Download`. [Quality and fallback](docs/sdk.md#quality-and-diagnostics) · [Saving an existing stream](docs/sdk.md#saving-a-track)

## Try the reference clients

Build both from this checkout. `amcore` alone is sufficient for a headless system.

```sh
go build -o amcore ./cmd/amcore
bash scripts/with-local-sdk.sh player go -C player build -o "$PWD/amplay" ./cmd/amplay

./amcore search 'MyGO!!!!!' --storefront jp
./amcore library songs --state "$STATE" --limit 10
./amcore replay --state "$STATE"
./amcore download "$SONG_ID" --state "$STATE" --quality lossless --out song.m4a
./amplay devices
./amplay play "$SONG_ID" --state "$STATE" --duration 15s
./amplay play --playlist "$PLAYLIST_ID" --state "$STATE"
```

Set `STATE` to an existing account directory. Use a `catalogId` from search for `SONG_ID` and a catalog (`pl.…`) or library (`p.…`) playlist for `PLAYLIST_ID`. `amplay devices` lists audio outputs; `amcore slots` lists devices registered to the account.

For a local, clear EC-3 JOC MP4, these commands work offline without an account.

```sh
./amplay inspect song.m4a
./amplay play --file song.m4a --spatial binaural
./amplay render song.m4a --layout 7.1.4 --out speakers.wav
```

The optional [spatial decoder and renderer](docs/spatial.md) reconstructs JOC objects and renders headphones or a named speaker layout. It uses an independent rendering model. See the [measurements and limitations in Chinese](docs/spatial-research.zh-CN.md).

## Choose how much to own

| If your application already owns… | Use | The SDK handles |
| --- | --- | --- |
| An API client and user token | [`amsdk.NewData`](docs/sdk.md#data-without-a-player) | Catalog, library, playlists, lyrics and Replay |
| A native account manager | `amsdk.Open` with `Config.Manager` | Scoped sessions, resolution and saving |
| An identity provider and playback backend | `amsdk.NewSession` | Session-bound services and in-process transport |
| A playback queue | [`player.NewEngine`](docs/sdk.md#scheduling-tracks-in-the-host) | Preparation, recovery, decoding and output |
| A download scheduler | [`playback`](playback) + [`download`](download) | Variant selection, stream transfer or progressive M4A output |
| A custom catalog view | [`ampapi.Client.Search`](ampapi/search.go) | Resource relationships, per-group pagination and library membership |

For error handling use `playback.Diagnose(err)` and honor `RetryAfter`. Never log signed URLs, credentials, request headers or raw account state. Use only content you are authorized to access under your subscription and applicable terms.

## Development

See [module verification and release rehearsal](docs/migration.md#verify-a-checkout), the [integration guide](docs/sdk.md) and [license](LICENSE). The native implementation originated in [Hiro](https://github.com/SyngUp/Hiro).
