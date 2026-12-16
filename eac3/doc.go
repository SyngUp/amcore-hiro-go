// Package eac3 implements a pure-Go (CGO_ENABLED=0, zero external dependency)
// AC-3 and Enhanced AC-3 (Dolby Digital / Dolby Digital Plus, ETSI TS 102 366)
// decoder producing discrete multichannel float32 PCM planes (mono, stereo,
// 5.1, and 7.1 dependent substreams) without forced stereo downmixing.
//
// The core ETSI TS 102 366 decoder is adapted from github.com/gravity-zero/ac3go
// (commit c900a36ba623, Copyright (C) 2026 Romain FEREGOTTO, AGPL-3.0-or-later;
// see LICENSE.upstream in this directory) and modified by SyngUp for
// amcore-hiro-go:
//   - Unified into a single dependency-free package (internalized bit reader
//     and PCM layout types).
//   - Configurable dynamic range control scaling (SetDRCScale, including 0 for
//     uncompressed music playback) and consistent option/Reset propagation to
//     7.1 dependent substream decoders.
//   - MP4/fMP4 sample-entry config parsing (ParseDEC3 / ParseDAC3, including
//     Dolby Atmos JOC extension signaling) and progressive/fragmented MP4
//     multichannel reader (OpenMP4).
//   - Trailing auxiliary / EMDF payload extraction (AuxData / FindEMDF) to
//     provide a zero-reparse hook for downstream ETSI TS 103 420 JOC/OAMD
//     3D Atmos research and decoding.
//   - Standard SMPTE/WAV multichannel layout ordering and float32 interleaving
//     (SMPTELayout / AppendInterleavedSMPTE).
package eac3
