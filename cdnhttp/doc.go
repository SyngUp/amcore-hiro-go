// Package cdnhttp provides resilient, pure-Go HTTP transport and download
// primitives tailored for Apple Music CDN, artwork, and store/GSA traffic.
//
// It includes:
//   - [EdgeTransport]: HTTP/1.1 keep-alive connection pool with a non-keep-alive
//     hedge transport, per-host bad-IP deprioritization, same-family hedge IP
//     avoidance, pinned CDN edge IP round-robin pooling, and [WatchingBody].
//   - [ProxyTransport] / [NewProxyHTTPClient]: hot-swappable proxy routing with
//     idle-connection eviction on change, GSA-scoped Apple Root CAs, and proxy
//     credential redaction ([SanitizeProxyError]).
//   - [FetchCover]: bounded-budget artwork retrieval with speculative alternate-
//     edge hedging, body stall detection, and no silent resolution downgrades on
//     transient 5xx/timeout/stall errors.
//   - [NewCoverEdgeTransport] and [FetchCoverWithPolicy]: optional artwork
//     IP pools, staged hedging with a shared [CoverHedgeBudget], winner
//     affinity and per-candidate [CoverFetchStats].
//   - [SegmentedDownloader]: adaptive single-stream / multi-segment Range
//     downloader with dual-channel non-destructive tail hedging, strong
//     If-Range/Content-Range validation, global concurrency & [ByteBudget]
//     backpressure, and crash-safe fsync resume checkpoints ([ResumeState]).
//   - [CheckpointStream] / [CheckpointTailReader]: zero-dependency stream-overlap
//     primitives allowing a consumer to read a growing checkpoint while yielding
//     its CPU/decrypt permit whenever it catches up to the network writer.
package cdnhttp
