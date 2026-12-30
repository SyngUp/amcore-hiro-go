// Package hls parses Apple Music HLS master and media playlists for audio,
// animated-cover video, and multi-DRM music-video streams.
//
// It unifies master and media playlist parsing, RFC 8216 byte-range resolution,
// and codec/bit-depth/sample-rate variant selection across native FairPlay
// audio HLS (ALAC, AAC stereo/mono, HE-AAC stereo/mono, AAC/HE binaural and
// downmix, Dolby Atmos E-AC-3, AC-3, xHE-AAC, and live radio CMAF), unencrypted
// animated-cover video streams, and multi-DRM music-video playlists (FairPlay,
// PlayReady, and Widevine keys, HEVC/H.264 video variants, independent audio
// renditions, and subtitle/closed-caption tracks).
package hls
