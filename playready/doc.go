// Package playready implements a pure-Go Microsoft PlayReady DRM protocol
// client with zero third-party dependencies and zero embedded device
// credentials.
//
// Callers supply their own PlayReady Device (.prd v2/v3) blobs via [ParsePRD]
// or [ParsePRDBase64], parse WRMHEADER XML / PlayReady Object / ISO BMFF PSSH
// boxes via [ParseWRMHeader], build ECDSA-P256 signed SOAP AcquireLicense XML
// challenges via [Device.NewSession] / [Device.NewSessionFromInitData], and
// unwrap XMR binary licenses via [Session.Keys] using ECC-P256 ElGamal
// decryption.
//
// Use [Device.VerifyCertificateChain] after parsing a device and
// [Session.VerifiedKeys] to require authenticated SOAP with a matching nonce.
// The supported XMLDSig profile uses default namespaces on LicenseResponse
// and SignedInfo, C14N 1.0 without comments, a single #SignedData reference,
// SHA-256 and ECDSA-P256. [Session.Keys] also accepts unsigned SOAP and raw
// XMR for compatibility. Certificate checks do not include revocation.
//
// This package is decoupled from the default FairPlay path in amcore so
// downstream consumers that do not need PlayReady incur zero overhead.
package playready
