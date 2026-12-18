package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"
	"unicode"
)

const (
	defaultClientVersion = "10.0.16384.10011"
	nsProtocols          = "http://schemas.microsoft.com/DRM/2007/03/protocols"
	nsMessages           = "http://schemas.microsoft.com/DRM/2007/03/protocols/messages"
	nsXMLDSig            = "http://www.w3.org/2000/09/xmldsig#"
	nsXMLEnc             = "http://www.w3.org/2001/04/xmlenc#"
)

// wmrmServerPublicKey is the standard PlayReady WMRM license server public
// key published in the PlayReady protocol. It is not a device credential.
var wmrmServerPublicKey = func() *ecdsa.PublicKey {
	curve := elliptic.P256()
	x, _ := new(big.Int).SetString("c8b6af16ee941aadaa5389b4af2c10e356be42af175ef3face93254e7b0b3d9b", 16)
	y, _ := new(big.Int).SetString("982b27b5cb2341326e56aa857dbfd5c634ce2cf9ea74fca8f2af5957efeea562", 16)
	return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}
}()

// Session holds a signed PlayReady SOAP AcquireLicense challenge and the
// device state required to decrypt the XMR license response.
type Session struct {
	// Challenge is the UTF-8 SOAP AcquireLicense XML document to POST to LAURL.
	Challenge []byte
	// LAURL is the license acquisition URL extracted from the WRMHEADER, if any.
	LAURL string
	// Nonce is the 16-byte random license nonce embedded in the challenge.
	Nonce []byte

	nonce  []byte
	device *Device
	header *WRMHeader
	xmlKey []byte
	xmlIV  []byte
	xmlPub [64]byte
}

// NewSessionFromInitData parses initData (PSSH box, PlayReady Object, or
// WRMHEADER XML) and constructs a signed SOAP AcquireLicense session.
func (d *Device) NewSessionFromInitData(initData []byte) (*Session, error) {
	hdr, err := ParseWRMHeader(initData)
	if err != nil {
		return nil, err
	}
	return d.NewSession(hdr)
}

// NewSession constructs a signed PlayReady SOAP AcquireLicense challenge for
// header using d's BCERT chain and ECC-P256 signing key. The challenge follows
// the PlayReady protocol version matching the WRMHEADER (version 5 for 4.3,
// version 4 for 4.2, and version 1 otherwise) and includes the AES-128-CBC
// encrypted client data and ECC-256 encrypted WMRM session key material.
func (d *Device) NewSession(header *WRMHeader) (*Session, error) {
	if d == nil || d.signingKey == nil || d.encryptionKey == nil {
		return nil, errors.New("playready: nil device")
	}
	if header == nil || strings.TrimSpace(header.RawXML) == "" {
		return nil, errors.New("playready: empty WRMHEADER")
	}

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	nonceB64 := base64.StdEncoding.EncodeToString(nonce)

	// Per-session XML encryption key: a fresh P-256 key pair whose public X
	// coordinate supplies the AES-128 IV (first 16 bytes) and key (last 16).
	sessionKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("playready: generate session key: %w", err)
	}
	var xBytes [32]byte
	sessionKey.PublicKey.X.FillBytes(xBytes[:])
	aesIV := bytes.Clone(xBytes[:16])
	aesKey := bytes.Clone(xBytes[16:])
	var pubBytes [64]byte
	copy(pubBytes[:32], xBytes[:])
	sessionKey.PublicKey.Y.FillBytes(pubBytes[32:])

	clientDataXML := buildClientDataXML(d.rawCertChain)
	encryptedClient, err := aesCBCEncryptPKCS7(aesKey, aesIV, []byte(clientDataXML))
	if err != nil {
		return nil, fmt.Errorf("playready: encrypt client data: %w", err)
	}
	clientData := append(append([]byte(nil), aesIV...), encryptedClient...)

	wrmserverData, err := elgamalEncryptPoint(wmrmServerPublicKey, &sessionKey.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("playready: encrypt session key for WMRM server: %w", err)
	}

	protocolVersion := playReadyProtocolVersion(header.Version)
	laElem := fmt.Sprintf(
		`<LA xmlns="%s" Id="SignedData" xml:space="preserve">`+
			`<Version>%d</Version>`+
			`<ContentHeader>%s</ContentHeader>`+
			`<CLIENTINFO><CLIENTVERSION>%s</CLIENTVERSION></CLIENTINFO>`+
			`<LicenseNonce>%s</LicenseNonce>`+
			`<ClientTime>%d</ClientTime>`+
			`<EncryptedData xmlns="%s" Type="%sElement">`+
			`<EncryptionMethod Algorithm="%saes128-cbc"></EncryptionMethod>`+
			`<KeyInfo xmlns="%s">`+
			`<EncryptedKey xmlns="%s">`+
			`<EncryptionMethod Algorithm="%s#ecc256"></EncryptionMethod>`+
			`<KeyInfo xmlns="%s"><KeyName>WMRMServer</KeyName></KeyInfo>`+
			`<CipherData><CipherValue>%s</CipherValue></CipherData>`+
			`</EncryptedKey>`+
			`</KeyInfo>`+
			`<CipherData><CipherValue>%s</CipherValue></CipherData>`+
			`</EncryptedData>`+
			`</LA>`,
		nsProtocols,
		protocolVersion,
		header.RawXML,
		defaultClientVersion,
		nonceB64,
		time.Now().Unix(),
		nsXMLEnc, nsXMLEnc,
		nsXMLEnc,
		nsXMLDSig,
		nsXMLEnc,
		nsProtocols,
		nsXMLDSig,
		base64.StdEncoding.EncodeToString(wrmserverData),
		base64.StdEncoding.EncodeToString(clientData),
	)

	laDigest := sha256.Sum256([]byte(laElem))
	laDigestB64 := base64.StdEncoding.EncodeToString(laDigest[:])

	signedInfo := fmt.Sprintf(
		`<SignedInfo xmlns="%s">`+
			`<CanonicalizationMethod Algorithm="http://www.w3.org/TR/2001/REC-xml-c14n-20010315"></CanonicalizationMethod>`+
			`<SignatureMethod Algorithm="%s#ecdsa-sha256"></SignatureMethod>`+
			`<Reference URI="#SignedData">`+
			`<DigestMethod Algorithm="%s#sha256"></DigestMethod>`+
			`<DigestValue>%s</DigestValue>`+
			`</Reference>`+
			`</SignedInfo>`,
		nsXMLDSig, nsProtocols, nsProtocols, laDigestB64,
	)

	sigRaw, err := signECDSARaw(d.signingKey, []byte(signedInfo))
	if err != nil {
		return nil, fmt.Errorf("playready: sign AcquireLicense challenge: %w", err)
	}
	sigB64 := base64.StdEncoding.EncodeToString(sigRaw)
	signPubB64 := base64.StdEncoding.EncodeToString(encodeP256Point(&d.signingKey.PublicKey))

	envelope := fmt.Sprintf(
		`<?xml version="1.0" encoding="utf-8"?>`+
			`<soap:Envelope xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/">`+
			`<soap:Body>`+
			`<AcquireLicense xmlns="%s"><challenge><Challenge xmlns="%s">`+
			`%s`+
			`<Signature xmlns="%s">%s<SignatureValue>%s</SignatureValue>`+
			`<KeyInfo xmlns="%s"><KeyValue><ECCKeyValue><PublicKey>%s</PublicKey></ECCKeyValue></KeyValue></KeyInfo>`+
			`</Signature>`+
			`</Challenge></challenge></AcquireLicense>`+
			`</soap:Body></soap:Envelope>`,
		nsProtocols, nsMessages, laElem, nsXMLDSig, signedInfo, sigB64, nsXMLDSig, signPubB64,
	)

	return &Session{
		Challenge: []byte(envelope),
		LAURL:     header.LAURL,
		Nonce:     bytes.Clone(nonce),
		nonce:     nonce,
		device:    d,
		header:    header,
		xmlKey:    aesKey,
		xmlIV:     aesIV,
		xmlPub:    pubBytes,
	}, nil
}

func playReadyProtocolVersion(headerVersion string) int {
	switch strings.TrimSpace(headerVersion) {
	case "4.3.0.0":
		return 5
	case "4.2.0.0":
		return 4
	default:
		return 1
	}
}

func buildClientDataXML(certChain []byte) string {
	return fmt.Sprintf(
		`<Data><CertificateChains><CertificateChain> %s </CertificateChain></CertificateChains>`+
			`<Features><Feature Name="AESCBC"></Feature><REE><AESCBCS></AESCBCS></REE></Features></Data>`,
		base64.StdEncoding.EncodeToString(certChain),
	)
}

// VerifiedChallenge contains the verified elements extracted from a PlayReady
// SOAP AcquireLicense XML challenge.
type VerifiedChallenge struct {
	Header           *WRMHeader
	CertChain        *BCertChain
	SigningPublicKey *ecdsa.PublicKey
	Nonce            []byte
}

// VerifyChallenge validates the XMLDSig SHA-256 digest and ECDSA-P256-SHA256
// signature of a PlayReady SOAP AcquireLicense challenge and returns its
// embedded WRMHEADER, BCERT chain, and signing public key.
func VerifyChallenge(challengeXML []byte) (*VerifiedChallenge, error) {
	laSlice, err := extractElementSlice(challengeXML, "<LA ", "</LA>")
	if err != nil {
		return nil, fmt.Errorf("playready: locate LA element: %w", err)
	}
	signedInfoSlice, err := extractElementSlice(challengeXML, "<SignedInfo ", "</SignedInfo>")
	if err != nil {
		return nil, fmt.Errorf("playready: locate SignedInfo element: %w", err)
	}

	var parsed struct {
		DigestValue    string
		SignatureValue string
		PublicKey      string
		CertChain      string
		Nonce          string
	}
	dec := xml.NewDecoder(bytes.NewReader(challengeXML))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		readText := func() string {
			var s string
			_ = dec.DecodeElement(&s, &se)
			return strings.TrimSpace(s)
		}
		switch se.Name.Local {
		case "DigestValue":
			parsed.DigestValue = readText()
		case "SignatureValue":
			parsed.SignatureValue = readText()
		case "PublicKey":
			parsed.PublicKey = readText()
		case "CertificateChain":
			parsed.CertChain = readText()
		case "LicenseNonce":
			parsed.Nonce = readText()
		}
	}

	gotDigest, err := base64.StdEncoding.DecodeString(parsed.DigestValue)
	if err != nil || len(gotDigest) != sha256.Size {
		return nil, errors.New("playready: invalid challenge DigestValue")
	}
	wantDigest := sha256.Sum256(laSlice)
	if !bytes.Equal(gotDigest, wantDigest[:]) {
		return nil, errors.New("playready: challenge LA digest mismatch")
	}

	sigRaw, err := base64.StdEncoding.DecodeString(parsed.SignatureValue)
	if err != nil {
		return nil, fmt.Errorf("playready: decode challenge SignatureValue: %w", err)
	}
	pubRaw, err := base64.StdEncoding.DecodeString(parsed.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("playready: decode challenge PublicKey: %w", err)
	}
	pub, err := decodeP256Point(pubRaw)
	if err != nil {
		return nil, err
	}
	if !verifyECDSARaw(pub, signedInfoSlice, sigRaw) {
		return nil, errors.New("playready: invalid challenge ECDSA-P256 signature")
	}

	wrmSlice, err := extractElementSlice(laSlice, "<WRMHEADER", "</WRMHEADER>")
	if err != nil {
		return nil, fmt.Errorf("playready: locate WRMHEADER in challenge: %w", err)
	}
	hdr, err := ParseWRMHeader(wrmSlice)
	if err != nil {
		return nil, err
	}

	var chain *BCertChain
	if parsed.CertChain != "" {
		rawChain, err := base64.StdEncoding.DecodeString(parsed.CertChain)
		if err != nil {
			return nil, fmt.Errorf("playready: decode challenge CertificateChain: %w", err)
		}
		chain, err = ParseBCertChain(rawChain)
		if err != nil {
			return nil, err
		}
	}
	nonce, _ := base64.StdEncoding.DecodeString(parsed.Nonce)

	return &VerifiedChallenge{
		Header:           hdr,
		CertChain:        chain,
		SigningPublicKey: pub,
		Nonce:            nonce,
	}, nil
}

// Keys parses a PlayReady license response (either a SOAP
// AcquireLicenseResponse XML containing base64 <License> elements or raw
// binary XMR bytes) and decrypts all content keys using the session device's
// ECC-P256 encryption key. Signed SOAP is authenticated. For transports
// requiring authenticated responses, use [Session.VerifiedKeys] to prevent
// downgrade to an unsigned response.
func (s *Session) Keys(response []byte) ([]Key, error) {
	return s.keys(response, false, rootIssuer)
}

// VerifiedKeys requires a signed SOAP response bound to this session.
// It rejects unsigned SOAP and raw XMR, even when their inner MAC is valid.
func (s *Session) VerifiedKeys(response []byte) ([]Key, error) {
	return s.keys(response, true, rootIssuer)
}

func (s *Session) keys(response []byte, strict bool, root *ecdsa.PublicKey) ([]Key, error) {
	if s == nil || s.device == nil || s.device.encryptionKey == nil {
		return nil, errors.New("playready: nil session")
	}
	if !strict {
		raw := bytes.TrimLeftFunc(response, unicode.IsSpace)
		if bytes.HasPrefix(raw, []byte("XMR\x00")) {
			return parseXMR(raw, s.device.encryptionKey, true)
		}
	}
	if len(response) > 8<<20 {
		return nil, errors.New("playready: oversized SOAP response")
	}
	trimmed := bytes.TrimSpace(response)
	var xmrBlobs [][]byte
	var err error
	if !strict {
		xmrBlobs, err = extractLicensesFromSOAP(trimmed)
		if err != nil {
			return nil, err
		}
	}
	if xmrBlobs == nil {
		xmrBlobs, err = verifyResponse(trimmed, s.nonce, root)
		if err != nil {
			return nil, err
		}
	}
	var all []Key
	for _, blob := range xmrBlobs {
		ks, err := ParseXMR(blob, s.device.encryptionKey)
		if err != nil {
			return nil, err
		}
		all = append(all, ks...)
	}
	if len(all) == 0 {
		return nil, errors.New("playready: license response contains no keys")
	}
	return all, nil
}

// Return nil, nil on signature metadata so the caller must authenticate
// the entire document. Never skip descendants while detecting signatures.
func extractLicensesFromSOAP(xmlBytes []byte) ([][]byte, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var out [][]byte
	var body bytes.Buffer
	var inLicense bool
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("playready: decode SOAP: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > 32 || inLicense {
				return nil, errors.New("playready: invalid SOAP nesting")
			}
			switch t.Name.Local {
			case "Signature", "SignedInfo", "SignatureValue", "SigningCertificateChain":
				return nil, nil
			case "License":
				inLicense = true
				body.Reset()
			}
		case xml.CharData:
			if inLicense {
				body.Write(t)
			}
		case xml.EndElement:
			depth--
			if inLicense {
				raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body.String()))
				if err != nil || len(raw) == 0 {
					return nil, errors.New("playready: invalid base64 XMR license")
				}
				out = append(out, raw)
				inLicense = false
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("playready: SOAP response contains no License elements")
	}
	return out, nil
}

func extractElementSlice(doc []byte, openPrefix, closeTag string) ([]byte, error) {
	start := bytes.Index(doc, []byte(openPrefix))
	if start < 0 {
		return nil, fmt.Errorf("missing %s", openPrefix)
	}
	end := bytes.Index(doc[start:], []byte(closeTag))
	if end < 0 {
		return nil, fmt.Errorf("missing %s", closeTag)
	}
	return doc[start : start+end+len(closeTag)], nil
}
