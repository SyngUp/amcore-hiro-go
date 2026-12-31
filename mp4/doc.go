// Package mp4 provides pure-Go ISO BMFF / fragmented & progressive MP4
// utilities shared by Apple Music streaming and archival clients:
//
//   - Init segment preparation and encryption stripping ([PrepareInit],
//     [InspectInitEncryption], [SkipPriming]).
//   - Unified streaming fragment-by-fragment decryption supporting both
//     FairPlay CBCS and Widevine CENC (AES-128-CTR with subsamples) in either
//     passthrough or low-latency re-fragmented streaming modes ([DecryptStream],
//     [DecryptFragments]).
//   - Single-pass streaming decryption + cache-hot multi-core bitstream
//     verification directly into progressive faststart M4A containers
//     ([ProgressiveMuxer], [DecryptToProgressiveM4A], [NormalizeALACSampleEntry]).
//   - Pure-Go dual-track audio/video progressive faststart MP4 muxing with
//     time-window chunk interleaving, optional inline streaming CBCS/CBC1/CENC
//     decryption, automatic 64-bit co64/mdat promotion, and lossless
//     codec/HDR/Dolby Vision sample description preservation
//     ([MuxInterleavedMP4], [MuxInterleavedMP4File], [InterleavedTrackDecrypt]).
//   - Hardware-accelerated ETSI TS 102 366 AC-3/E-AC-3 CRC-16 ([AC3CRC16],
//     [AC3CRC16Update]), Dolby & AAC bitstream validation ([VerifyDolbyPacket],
//     [VerifyAACPacket], [AACConfigFromAudioEntry], [ScanNonALACPackets]), and
//     decrypted sample plausibility checks ([PlausibleALAC], [PlausibleAAC],
//     [PlausibleDolby], [PlausibilityChecker]).
//   - Pure-Go zero-dependency iTunes ilst metadata encoder/reader
//     ([TrackTags], [BuildIlstBox], [BuildUdtaMetaBox], [ReplaceMoovMeta],
//     [ParseIlstBox], [ReadTags]), zero-copy in-place head-slot / streaming
//     faststart tag rewriting ([WriteTags]), and faststart migration
//     ([ProbeFaststart], [MigrateFileToFaststart]).
//   - Zero-load ReadAt box probes for audio stream info, embedded lyrics, and
//     catalog IDs ([ProbeAudioInfo], [ReadLyrics], [ReadCatalogID]) plus
//     ISO/IEC 14496-12 loudness parsing ([ReadLoudness], [Loudness]).
//   - Pure-Go ALAC packet decoding, single-pass decode+inspection, escape-frame
//     tail validation, terminator repair, and opt-in bilateral 2x2 VAR /
//     two-sided AR single-sample error concealment ([ALACDecoder],
//     [ALACDecoder.DecodeAndInspectPacket], [DecodedALACSampleHandler],
//     [InspectALACPacket], [PatchALACPacketTerminator],
//     [ConcealALACEscapePacket], [ALACRepairMode], [RepairALAC],
//     [RepairALACWithOptions], [RepairALACFileInPlace],
//     [RepairALACTerminators]) plus MP4 box/sample/ALAC layout verification
//     ([VerifyMP4Layout], [ScanALACPackets]) without external subprocesses.
package mp4
