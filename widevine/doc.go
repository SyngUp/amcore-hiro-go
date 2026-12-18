// Package widevine implements a pure-Go Widevine Modular DRM protocol client
// with zero third-party dependencies and zero embedded device
// credentials.
//
// Callers supply their own Widevine Device (.wvd v2) blobs via [ParseWVD] or
// [ParseWVDBase64], parse ISO BMFF PSSH boxes or raw WidevinePsshData payloads
// via [ParsePSSH], build RSA-PSS signed license challenges via
// [Device.NewSession] / [Device.NewSessionFromPSSH], and verify and unwrap
// license responses via [Session.Keys] / [Session.ContentKeys].
//
// For privacy mode, send [ServiceCertificateChallenge] to the service and
// use the copy returned by [Device.WithServiceCertificate] for all requests.
// The original device sends the unencrypted ClientIdentification.
//
// This package is decoupled from the default FairPlay path in amcore so
// downstream consumers that do not need Widevine incur zero overhead.
package widevine
