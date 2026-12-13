// Package amcore is the native pure-Go (CGO_ENABLED=0) Apple Music core engine
// for authentication, device provisioning, FairPlay Streaming key acquisition,
// playlist dispatch, and hardware-accelerated media decryption.
//
// Applications usually start with github.com/SyngUp/amcore-hiro-go/amsdk.
// Use [Open] directly when the host owns account selection, login or device
// management. The resulting [Manager] can be shared with the SDK in-process.
package amcore
