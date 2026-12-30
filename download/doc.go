// Package download commits authorized Apple Music audio and music-video streams
// to disk using atomic staging beside the destination [File]. Applications
// retain ownership of filenames, scheduling, tags, and post-processing.
//
// Entry points cover four integration levels:
//   - [Stream] saves a finite resolved playback.Stream (catalog song or library
//     upload) using the session's HTTP client.
//   - [Native] downloads a catalog track directly through a single
//     *amcore.Client for a concrete HLS codec (with Classic AAC fallback for
//     audio-only tracks and enhanced HLS selection for music videos).
//   - [NativeMusicVideo] (aliased as [MusicVideo]) downloads an enhanced-HLS
//     music video by pairing video and audio renditions, decrypting FairPlay
//     CBCS tracks, and muxing into a fast-start MP4 (with Classic MV fallback
//     unless disabled).
//   - [ProgressiveM4A] decrypts an application-managed transfer into a
//     seekable, fast-start M4A so custom download managers can keep their own
//     fetch, retry, and checkpoint logic.
package download
