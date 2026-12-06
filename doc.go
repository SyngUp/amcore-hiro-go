// Package amcore is the native pure-Go (CGO_ENABLED=0) Apple Music core engine
// for authentication, device provisioning, FairPlay Streaming key acquisition,
// playlist dispatch, and hardware-accelerated media decryption.
//
// Call [Open] with a persistent state directory to obtain a multi-account
// [Manager] shared in-process across playback ([amhelper], [playback], [player])
// and download pipelines without any external runtime, emulator, or loopback
// wrapper HTTP daemon.
package amcore
