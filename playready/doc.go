// Package playready implements a pure-Go Microsoft PlayReady DRM protocol
// client skeleton with zero third-party dependencies and zero embedded device
// credentials.
//
// Callers supply their own PlayReady Device (.prd v2/v3) blobs via [ParsePRD]
// or [ParsePRDBase64], parse WRMHEADER XML / PlayReady Object / ISO BMFF PSSH
// boxes via [ParseWRMHeader], build ECDSA-P256 signed SOAP AcquireLicense XML
// challenges via [Device.NewSession] / [Device.NewSessionFromInitData], and
// unwrap XMR binary licenses via [Session.Keys] using ECC-P256 ElGamal
// decryption.
//
// This package is decoupled from the default FairPlay path in amcore so
// downstream consumers that do not need PlayReady incur zero overhead.
package playready
