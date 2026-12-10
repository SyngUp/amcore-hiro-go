package account

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// appleRootCAsPEM embeds Apple's official root CA certificates used by Apple's
// private PKI endpoints such as gsa.apple.com (Grand Slam Authentication /
// MidService device provisioning). These roots are preinstalled on macOS/iOS
// but absent from standard Linux and Windows system trust stores.
//
// Sources:
//   - https://www.apple.com/appleca/AppleIncRootCertificate.cer
//   - https://www.apple.com/certificateauthority/AppleRootCA-G2.cer
//   - https://www.apple.com/certificateauthority/AppleRootCA-G3.cer
const appleRootCAsPEM = `# Apple Root CA (SHA-256: b0b1730ecbc7ff4505142c49f1295e6eda6bcaed7e2c68c5be91b5a11001f024)
-----BEGIN CERTIFICATE-----
MIIEuzCCA6OgAwIBAgIBAjANBgkqhkiG9w0BAQUFADBiMQswCQYDVQQGEwJVUzET
MBEGA1UEChMKQXBwbGUgSW5jLjEmMCQGA1UECxMdQXBwbGUgQ2VydGlmaWNhdGlv
biBBdXRob3JpdHkxFjAUBgNVBAMTDUFwcGxlIFJvb3QgQ0EwHhcNMDYwNDI1MjE0
MDM2WhcNMzUwMjA5MjE0MDM2WjBiMQswCQYDVQQGEwJVUzETMBEGA1UEChMKQXBw
bGUgSW5jLjEmMCQGA1UECxMdQXBwbGUgQ2VydGlmaWNhdGlvbiBBdXRob3JpdHkx
FjAUBgNVBAMTDUFwcGxlIFJvb3QgQ0EwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAw
ggEKAoIBAQDkkakJH5HbHkdQ6wXtXnmELes2oldMVeyLGYne+Uts9QerIjAC6Bg+
+FAJ039BqJj50cpmnCRrEdCju+QbKsMflZ56DKRHi1vUFjczy8QPTc4UadHJGXL1
XQ7Vf1+b8iUDulWPTV0N8WQ1IxVLFVkds5T39pyez1C6wVhQZ48ItCD3y6wsIG9w
tj8BMIy3Q88PnT3zK0koGsj+zrW5DtleHNbLPbU6rfQPDgCSC7EhFi501TwN22IW
q6NxkkdTVcGvL0Gz+PvjcM3mo0xFfh9Ma1CWQYnEdGILEINBhzOKgbEwWOxaBDKM
aLOPHd5lc/9nXmW8Sdh2nzMUZaF3lMktAgMBAAGjggF6MIIBdjAOBgNVHQ8BAf8E
BAMCAQYwDwYDVR0TAQH/BAUwAwEB/zAdBgNVHQ4EFgQUK9BpR5R2Cf70a40uQKb3
R01/CF4wHwYDVR0jBBgwFoAUK9BpR5R2Cf70a40uQKb3R01/CF4wggERBgNVHSAE
ggEIMIIBBDCCAQAGCSqGSIb3Y2QFATCB8jAqBggrBgEFBQcCARYeaHR0cHM6Ly93
d3cuYXBwbGUuY29tL2FwcGxlY2EvMIHDBggrBgEFBQcCAjCBthqBs1JlbGlhbmNl
IG9uIHRoaXMgY2VydGlmaWNhdGUgYnkgYW55IHBhcnR5IGFzc3VtZXMgYWNjZXB0
YW5jZSBvZiB0aGUgdGhlbiBhcHBsaWNhYmxlIHN0YW5kYXJkIHRlcm1zIGFuZCBj
b25kaXRpb25zIG9mIHVzZSwgY2VydGlmaWNhdGUgcG9saWN5IGFuZCBjZXJ0aWZp
Y2F0aW9uIHByYWN0aWNlIHN0YXRlbWVudHMuMA0GCSqGSIb3DQEBBQUAA4IBAQBc
NplMLXi37Yyb3PN3m/J20ncwT8EfhYOFG5k9RzfyqZtAjizUsZAS2L70c5vu0mQP
y3lPNNiiPvl4/2vIB+x9OYOLUyDTOMSxv5pPCmv/K/xZpwUJfBdAVhEedNO3iyM7
R6PVbyTi69G3cN8PReEnyvFteO3ntRcXqNx+IjXKJdXZD9Zr1KIkIxH3oayPc4Fg
xhtbCS+SsvhESPBgOJ4V9T0mZyCKM2r3DYLP3uujL/lTaltkwGMzd/c6ByxW69oP
IQ7aunMZT7XZNn/Bh1XZp5m5MkL72NVxnn6hUrcbvZNCJBIqxw8dtk2cXmPIS4AX
UKqK1drk/NAJBzewdXUh
-----END CERTIFICATE-----
# Apple Root CA - G2 (SHA-256: c2b9b042dd57830e7d117dac55ac8ae19407d38e41d88f3215bc3a890444a050)
-----BEGIN CERTIFICATE-----
MIIFkjCCA3qgAwIBAgIIAeDltYNno+AwDQYJKoZIhvcNAQEMBQAwZzEbMBkGA1UE
AwwSQXBwbGUgUm9vdCBDQSAtIEcyMSYwJAYDVQQLDB1BcHBsZSBDZXJ0aWZpY2F0
aW9uIEF1dGhvcml0eTETMBEGA1UECgwKQXBwbGUgSW5jLjELMAkGA1UEBhMCVVMw
HhcNMTQwNDMwMTgxMDA5WhcNMzkwNDMwMTgxMDA5WjBnMRswGQYDVQQDDBJBcHBs
ZSBSb290IENBIC0gRzIxJjAkBgNVBAsMHUFwcGxlIENlcnRpZmljYXRpb24gQXV0
aG9yaXR5MRMwEQYDVQQKDApBcHBsZSBJbmMuMQswCQYDVQQGEwJVUzCCAiIwDQYJ
KoZIhvcNAQEBBQADggIPADCCAgoCggIBANgREkhI2imKScUcx+xuM23+TfvgHN6s
XuI2pyT5f1BrTM65MFQn5bPW7SXmMLYFN14UIhHF6Kob0vuy0gmVOKTvKkmMXT5x
ZgM4+xb1hYjkWpIMBDLyyED7Ul+f9sDx47pFoFDVEovy3d6RhiPw9bZyLgHaC/Yu
OQhfGaFjQQscp5TBhsRTL3b2CtcM0YM/GlMZ81fVJ3/8E7j4ko380yhDPLVoACVd
J2LT3VXdRCCQgzWTxb+4Gftr49wIQuavbfqeQMpOhYV4SbHXw8EwOTKrfl+q04tv
ny0aIWhwZ7Oj8ZhBbZF8+NfbqOdfIRqMM78xdLe40fTgIvS/cjTf94FNcX1RoeKz
8NMoFnNvzcytN31O661A4T+B/fc9Cj6i8b0xlilZ3MIZgIxbdMYs0xBTJh0UT8TU
gWY8h2czJxQI6bR3hDRSj4n4aJgXv8O7qhOTH11UL6jHfPsNFL4VPSQ08prcdUFm
IrQB1guvkJ4M6mL4m1k8COKWNORj3rw31OsMiANDC1CvoDTdUE0V+1ok2Az6DGOe
HwOx4e7hqkP0ZmUoNwIx7wHHHtHMn23KVDpA287PT0aLSmWaasZobNfMmRtHsHLD
d4/E92GcdB/O/WuhwpyUgquUoue9G7q5cDmVF8Up8zlYNPXEpMZ7YLlmQ1A/bmH8
DvmGqmAMQ0uVAgMBAAGjQjBAMB0GA1UdDgQWBBTEmRNsGAPCe8CjoA1/coB6HHcm
jTAPBgNVHRMBAf8EBTADAQH/MA4GA1UdDwEB/wQEAwIBBjANBgkqhkiG9w0BAQwF
AAOCAgEAUabz4vS4PZO/Lc4Pu1vhVRROTtHlznldgX/+tvCHM/jvlOV+3Gp5pxy+
8JS3ptEwnMgNCnWefZKVfhidfsJxaXwU6s+DDuQUQp50DhDNqxq6EWGBeNjxtUVA
eKuowM77fWM3aPbn+6/Gw0vsHzYmE1SGlHKy6gLti23kDKaQwFd1z4xCfVzmMX3z
ybKSaUYOiPjjLUKyOKimGY3xn83uamW8GrAlvacp/fQ+onVJv57byfenHmOZ4VxG
/5IFjPoeIPmGlFYl5bRXOJ3riGQUIUkhOb9iZqmxospvPyFgxYnURTbImHy99v6Z
SYA7LNKmp4gDBDEZt7Y6YUX6yfIjyGNzv1aJMbDZfGKnexWoiIqrOEDCzBL/FePw
N983csvMmOa/orz6JopxVtfnJBtIRD6e/J/JzBrsQzwBvDR4yGn1xuZW7AYJNpDr
FEobXsmII9oDMJELuDY++ee1KG++P+w8j2Ud5cAeh6Squpj9kuNsJnfdBrRkBof0
Tta6SqoWqPQFZ2aWuuJVecMsXUmPgEkrihLHdoBR37q9ZV0+N0djMenl9MU/S60E
inpxLK8JQzcPqOMyT/RFtm2XNuyE9QoB6he7hY1Ck3DDUOUUi78/w0EP3SIEIwiK
um1xRKtzCTrJ+VKACd+66eYWyi4uTLLT3OUEVLLUNIAytbwPF+E=
-----END CERTIFICATE-----
# Apple Root CA - G3 (SHA-256: 63343abfb89a6a03ebb57e9b3f5fa7be7c4f5c756f3017b3a8c488c3653e9179)
-----BEGIN CERTIFICATE-----
MIICQzCCAcmgAwIBAgIILcX8iNLFS5UwCgYIKoZIzj0EAwMwZzEbMBkGA1UEAwwS
QXBwbGUgUm9vdCBDQSAtIEczMSYwJAYDVQQLDB1BcHBsZSBDZXJ0aWZpY2F0aW9u
IEF1dGhvcml0eTETMBEGA1UECgwKQXBwbGUgSW5jLjELMAkGA1UEBhMCVVMwHhcN
MTQwNDMwMTgxOTA2WhcNMzkwNDMwMTgxOTA2WjBnMRswGQYDVQQDDBJBcHBsZSBS
b290IENBIC0gRzMxJjAkBgNVBAsMHUFwcGxlIENlcnRpZmljYXRpb24gQXV0aG9y
aXR5MRMwEQYDVQQKDApBcHBsZSBJbmMuMQswCQYDVQQGEwJVUzB2MBAGByqGSM49
AgEGBSuBBAAiA2IABJjpLz1AcqTtkyJygRMc3RCV8cWjTnHcFBbZDuWmBSp3ZHtf
TjjTuxxEtX/1H7YyYl3J6YRbTzBPEVoA/VhYDKX1DyxNB0cTddqXl5dvMVztK517
IDvYuVTZXpmkOlEKMaNCMEAwHQYDVR0OBBYEFLuw3qFYM4iapIqZ3r6966/ayySr
MA8GA1UdEwEB/wQFMAMBAf8wDgYDVR0PAQH/BAQDAgEGMAoGCCqGSM49BAMDA2gA
MGUCMQCD6cHEFl4aXTQY2e3v9GwOAEZLuN+yRhHFD/3meoyhpmvOwgPUnPWTxnS4
at+qIxUCMG1mihDK1A3UT82NQz60imOlM27jbdoXt2QfyFMm+YhidDkLF1vLUagM
6BgD56KyKA==
-----END CERTIFICATE-----
`

var (
	systemAndAppleRootsOnce sync.Once
	systemAndAppleRootsPool *x509.CertPool
)

// IsAppleGSAHost reports whether host is an Apple Grand Slam Authentication
// (GSA/GSD) endpoint served under Apple's private Root CAs (gsa.apple.com,
// gsas.apple.com, gsd.apple.com, *.gsa.apple.com, or *.gsd.apple.com).
func IsAppleGSAHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "gsa.apple.com" ||
		h == "gsas.apple.com" ||
		h == "gsd.apple.com" ||
		strings.HasSuffix(h, ".gsa.apple.com") ||
		strings.HasSuffix(h, ".gsd.apple.com")
}

func isAppleHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "apple.com" || strings.HasSuffix(h, ".apple.com")
}

// AppleRootCAsPEM returns a copy of the embedded official Apple Root CA
// certificates in PEM format (Apple Root CA, G2, and G3).
func AppleRootCAsPEM() []byte {
	return []byte(appleRootCAsPEM)
}

// SystemAndAppleRootCAs returns a read-only *x509.CertPool containing the
// operating system trust store (when available) augmented with Apple's official
// root CAs. On Windows and macOS Go's verifier tries the platform verifier first
// and falls back to the appended Apple roots when needed.
//
// Callers should restrict use of this pool to Apple GSA hosts ([IsAppleGSAHost])
// rather than trusting Apple's private root CAs for unrelated domains.
func SystemAndAppleRootCAs() *x509.CertPool {
	systemAndAppleRootsOnce.Do(func() {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(appleRootCAsPEM)) {
			panic("account: failed to parse embedded Apple Root CA PEM")
		}
		systemAndAppleRootsPool = pool
	})
	return systemAndAppleRootsPool
}

// WithAppleRootCAs returns a cloned *tls.Config whose RootCAs trust Apple's
// official root CAs in addition to the system store (or any caller-supplied
// cfg.RootCAs). When cfg is nil, a new TLS 1.2+ config is returned.
//
// Prefer scoping any transport using this config to [IsAppleGSAHost] endpoints.
func WithAppleRootCAs(cfg *tls.Config) *tls.Config {
	applePool := SystemAndAppleRootCAs()
	if cfg == nil {
		return &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    applePool,
		}
	}
	out := cfg.Clone()
	if out.RootCAs == nil {
		out.RootCAs = applePool
		return out
	}
	if out.RootCAs == applePool {
		return out
	}
	pool := out.RootCAs.Clone()
	pool.AppendCertsFromPEM([]byte(appleRootCAsPEM))
	out.RootCAs = pool
	return out
}

func gsaCheckRedirect(base func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") || !IsAppleGSAHost(req.URL.Hostname()) {
			host := ""
			if req.URL != nil {
				host = req.URL.Hostname()
			}
			return fmt.Errorf("auth: refusing GSA redirect to non-GSA target %q", host)
		}
		if base != nil {
			return base(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

func annotateGSATLSError(err error) error {
	if err == nil {
		return nil
	}
	var ua x509.UnknownAuthorityError
	if errors.As(err, &ua) {
		return fmt.Errorf("%w (Apple GSA private root CA verification failed; update client if Apple rotated its root CA)", err)
	}
	return err
}

// httpClientForGSA returns an *http.Client scoped strictly to Apple GSA
// provisioning requests. It trusts Apple's embedded root CAs while preserving
// caller proxy, timeout, dialer, and custom RootCAs settings when base uses
// nil or *http.Transport, and refuses HTTP redirects to non-GSA hosts. The
// returned cleanup closes idle connections on any temporary cloned transport.
func httpClientForGSA(base *http.Client) (*http.Client, func()) {
	noop := func() {}
	if base == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = WithAppleRootCAs(tr.TLSClientConfig)
		return &http.Client{
			Transport:     tr,
			Timeout:       30 * time.Second,
			CheckRedirect: gsaCheckRedirect(nil),
		}, tr.CloseIdleConnections
	}

	cl := *base
	cl.CheckRedirect = gsaCheckRedirect(base.CheckRedirect)

	if base.Transport == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = WithAppleRootCAs(tr.TLSClientConfig)
		cl.Transport = tr
		return &cl, tr.CloseIdleConnections
	}

	tr, ok := base.Transport.(*http.Transport)
	if !ok {
		return &cl, noop
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.RootCAs == SystemAndAppleRootCAs() {
		return &cl, noop
	}
	cloned := tr.Clone()
	cloned.TLSClientConfig = WithAppleRootCAs(cloned.TLSClientConfig)
	cl.Transport = cloned
	return &cl, cloned.CloseIdleConnections
}
