// Package amsdk assembles native Apple Music services for applications. It
// depends only on the root module. A player can use [Client.HTTPClient] to open
// returned streams without a local listener.
//
// Core entry points:
//   - [Client]: opens or borrows an [amcore.Manager], routes per-account
//     in-process stream URLs, and shares public catalog [playback.HintStore]
//     observations across sessions.
//   - [Session]: owns a single account's [playback.Resolver], in-process media
//     host, and HTTP transport for stream resolution, downloads, cache
//     management, and listening activity reporting.
//   - [Data]: provides account- or storefront-scoped API access without
//     starting a media host.
//   - [Catalog]: storefront-aware public discovery and metadata (search,
//     songs, albums, artists, playlists, charts).
//   - [Library]: authenticated personal library sync, browsing, favorites, and
//     additions.
//   - [Playlists]: catalog and library playlist listing, creation, renaming,
//     reordering, and track edits.
package amsdk
