package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
)

const (
	defaultClientVersion = "10.0.16384.10011"
	nsProtocols          = "http://schemas.microsoft.com/DRM/2007/03/protocols"
	nsMessages           = "http://schemas.microsoft.com/DRM/2007/03/protocols/messages"
	nsXMLDSig            = "http://www.w3.org/2000/09/xmldsig#"
)

// Session holds a signed PlayReady SOAP AcquireLicense challenge and the
// device state required to decrypt the XMR license response.
type Session struct {
	// Challenge is the UTF-8 SOAP AcquireLicense XML document to POST to LAURL.
	Challenge []byte
	// LAURL is the license acquisition URL extracted from the WRMHEADER, if any.
	LAURL string
	// Nonce is the 16-byte random license nonce embedded in the challenge.
	Nonce []byte

	device *Device
	header *WRMHeader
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
// header using d's BCERT chain and ECC-P256 signing key.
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
	certChainB64 := base64.StdEncoding.EncodeToString(d.rawCertChain)
	signPubB64 := base64.StdEncoding.EncodeToString(encodeP256Point(&d.signingKey.PublicKey))

	laElem := fmt.Sprintf(
		`<LA xmlns="%s" Id="SignedData" xml:space="preserve">`+
			`<Version>1</Version>`+
			`<ContentHeader>%s</ContentHeader>`+
			`<CLIENTINFO><CLIENTVERSION>%s</CLIENTVERSION></CLIENTINFO>`+
			`<LicenseNonce>%s</LicenseNonce>`+
			`<Data><CertificateChains><CertificateChain>%s</CertificateChain></CertificateChains></Data>`+
			`</LA>`,
		nsProtocols, header.RawXML, defaultClientVersion, nonceB64, certChainB64,
	)

	laDigest := sha256.Sum256([]byte(laElem))
	laDigestB64 := base64.StdEncoding.EncodeToString(laDigest[:])

	signedInfo := fmt.Sprintf(
		`<SignedInfo xmlns="%s">`+
			`<CanonicalizationMethod Algorithm="http://www.w3.org/TR/2001/REC-xml-c14n-20010315"></CanonicalizationMethod>`+
			`<SignatureMethod Algorithm="http://schemas.microsoft.com/DRM/2007/03/protocols#ecdsa-sha256"></SignatureMethod>`+
			`<Reference URI="#SignedData">`+
			`<DigestMethod Algorithm="http://schemas.microsoft.com/DRM/2007/03/protocols#sha256"></DigestMethod>`+
			`<DigestValue>%s</DigestValue>`+
			`</Reference>`+
			`</SignedInfo>`,
		nsXMLDSig, laDigestB64,
	)

	sigRaw, err := signECDSARaw(d.signingKey, []byte(signedInfo))
	if err != nil {
		return nil, fmt.Errorf("playready: sign AcquireLicense challenge: %w", err)
	}
	sigB64 := base64.StdEncoding.EncodeToString(sigRaw)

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
		Nonce:     nonce,
		device:    d,
		header:    header,
	}, nil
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

	pubRaw, err := base64.StdEncoding.DecodeString(parsed.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("playready: decode challenge PublicKey: %w", err)
	}
	pub, err := decodeP256Point(pubRaw)
	if err != nil {
		return nil, err
	}

	sigRaw, err := base64.StdEncoding.DecodeString(parsed.SignatureValue)
	if err != nil {
		return nil, fmt.Errorf("playready: decode challenge SignatureValue: %w", err)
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
// ECC-P256 encryption key.
func (s *Session) Keys(response []byte) ([]Key, error) {
	if s == nil || s.device == nil || s.device.encryptionKey == nil {
		return nil, errors.New("playready: nil session")
	}
	trimmed := bytes.TrimSpace(response)
	if len(trimmed) == 0 {
		return nil, errors.New("playready: empty license response")
	}
	if bytes.HasPrefix(trimmed, []byte("XMR ")) {
		return ParseXMR(trimmed, s.device.encryptionKey)
	}

	xmrBlobs, err := extractLicensesFromSOAP(trimmed)
	if err != nil {
		return nil, err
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

func extractLicensesFromSOAP(xmlBytes []byte) ([][]byte, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var out [][]byte
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "License" {
			continue
		}
		var b64 string
		if err := dec.DecodeElement(&b64, &se); err != nil {
			return nil, fmt.Errorf("playready: decode SOAP License element: %w", err)
		}
		b64 = strings.TrimSpace(b64)
		if b64 == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("playready: decode base64 XMR license: %w", err)
		}
		out = append(out, raw)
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
