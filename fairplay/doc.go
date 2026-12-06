// Package fairplay implements pure-Go Apple Music FairPlay Streaming (FPS)
// key acquisition and hardware-accelerated AES-128-CBC sample decryption:
//
//   - Device identity derivation, 111-character GUID generation, MovieID,
//     SPC v2 container construction, and CKC parsing/unwrapping to recover
//     the raw 16-byte AES-128 content encryption key (CEK) and IV.
//   - 708-byte sbsync packet construction and subPlaybackDispatch XML plist
//     helpers.
//   - Hardware-accelerated multi-block AES-128-CBC sample decryption using
//     VAES-512 / VAES-256 / AES-NI on amd64, ARMv8 Crypto extensions on arm64,
//     and crypto/aes fallback elsewhere.
//
// A [Key] is immutable and safe for concurrent use across goroutines.
package fairplay
