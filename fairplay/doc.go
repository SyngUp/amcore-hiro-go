// Package fairplay implements pure-Go Apple Music FairPlay Streaming (FPS)
// key acquisition, white-box template key extraction, and hardware-accelerated
// AES-128-CBC sample decryption:
//
//   - Device identity derivation, 111-character GUID generation, MovieID,
//     SPC v2 container construction, and CKC parsing/unwrapping to recover
//     the raw 16-byte AES-128 content encryption key (CEK) and IV.
//   - 708-byte sbsync packet construction and subPlaybackDispatch XML plist
//     helpers.
//   - Remote wrapper /key response parsing ([ParseTemplate]): compact
//     AES-128-CBC payloads (native-lite), additive aesKey/aesIv payloads, and
//     x86_64 Temari white-box templates (SyngUp/wrapper lite and wrapper-manager
//     relays), extracting and 3-block self-verifying a standard [Key].
//   - Hardware-accelerated multi-block AES-128-CBC sample decryption using
//     VAES-512 / VAES-256 / AES-NI on amd64, ARMv8 Crypto extensions on arm64,
//     and crypto/aes fallback elsewhere.
//
// The x86_64 white-box round translation (rounds_gen.go, rounds.go, and the
// white-box block routine in template.go) is adapted from Temari v0.5.1
// (https://github.com/WorldObservationLog/Temari), distributed under the MIT
// License:
//
//	MIT License
//
//	Copyright (c) 2025 Temari contributors
//
//	Permission is hereby granted, free of charge, to any person obtaining a copy
//	of this software and associated documentation files (the "Software"), to deal
//	in the Software without restriction, including without limitation the rights
//	to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
//	copies of the Software, and to permit persons to whom the Software is
//	furnished to do so, subject to the following conditions:
//
//	The above copyright notice and this permission notice shall be included in all
//	copies or substantial portions of the Software.
//
//	THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
//	IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
//	FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
//	AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
//	LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
//	OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
//	SOFTWARE.
//
// A [Key] is immutable and safe for concurrent use across goroutines.
package fairplay
