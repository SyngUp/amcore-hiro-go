// Package wrapper implements a lightweight HTTP client for remote Apple Music
// wrapper servers: SyngUp/wrapper (wrapper-lite, x86_64 white-box templates
// including Rinha additive fields), multi-region relays,
// AMDL-Web/wrapper-manager v2, and AMDL-Web/native-lite (compact aes128cbc
// negotiation and keyEpoch lease tracking).
//
// All /key responses resolve into the same hardware-accelerated [*fairplay.Key]
// used by the in-process Hiro engine, sharing the same 32-byte key cache format
// and parallel MP4 decryption pipeline.
package wrapper
