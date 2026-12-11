// Package amhelper implements the unified local Apple Music playback proxy
// shared by in-process Go callers (such as Ringo) and out-of-process tools
// via cmd/amhelper.
//
// FairPlay playlist dispatch, key acquisition, live radio linear key delivery,
// and media-user-token minting run directly in-process via an [amcore.Manager]
// (or any [FairPlayEngine] / [RadioEngine]) without any external wrapper binary
// or Widevine/WebPlayback fallback.
//
// [Start] listens on 127.0.0.1 under an unguessable 128-bit secret prefix and
// exposes:
//
//	GET  <base>/health              liveness probe ({ok: true})
//	GET  <base>/status              native engine {ready, regions}
//	GET  <base>/accounts            {accounts: [{id, region, name}]}
//	GET  <base>/token?account=      account media-user-token
//	GET  <base>/find/<id>           resolves native HLS variant & loudness without keys
//	GET  <base>/prepare/<id>        resolves native HLS variant, loudness, and fetches keys
//	GET  <base>/song/<id>.m4a       streams decrypted FairPlay audio (1s fMP4 chunks)
//	GET  <base>/radio/<id>.m4a      streams decrypted live radio CMAF HLS (multi-key FairPlay)
//	GET  <base>/cover/<name>        lazily fetches, downscales & serves a blobstore playlist cover
//	POST <base>/cover/<name>        fetches & downscales a blobstore playlist cover
//	POST <base>/upload/<id>         registers a blobstore uploaded song
//	GET  <base>/upload/<id>.m4a     serves an uploaded song with Range & caching
package amhelper
