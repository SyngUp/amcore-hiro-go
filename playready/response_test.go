package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// Construct canonical fragments independently of the verifier. The wire
// encoding uses inherited namespaces and empty-element shorthand.
func testResponse(t *testing.T, signer *ecdsa.PrivateKey, chain, nonce []byte, licenses ...[]byte) []byte {
	t.Helper()
	return testResponseWithNamespaces(t, signer, chain, nonce, "", licenses...)
}

func testResponseWithNamespaces(t *testing.T, signer *ecdsa.PrivateKey, chain, nonce []byte, inherited string, licenses ...[]byte) []byte {
	t.Helper()
	b64 := base64.StdEncoding.EncodeToString
	var list strings.Builder
	for _, license := range licenses {
		fmt.Fprintf(&list, `<License>%s</License>`, b64(license))
	}
	data := fmt.Sprintf(`<LicenseResponse xmlns="%s" Id="SignedData"><Version>1</Version><Licenses>%s</Licenses><LicenseNonce>%s</LicenseNonce><ResponseID>abcd</ResponseID><SigningCertificateChain>%s</SigningCertificateChain></LicenseResponse>`, nsProtocols, list.String(), b64(nonce), b64(chain))
	canonical := func(fragment, ns string) []byte {
		return []byte(strings.Replace(fragment, `xmlns="`+ns+`"`, `xmlns="`+ns+`"`+inherited, 1))
	}
	digest := sha256.Sum256(canonical(data, nsProtocols))
	info := fmt.Sprintf(`<SignedInfo xmlns="%s"><CanonicalizationMethod Algorithm="http://www.w3.org/TR/2001/REC-xml-c14n-20010315"></CanonicalizationMethod><SignatureMethod Algorithm="%s#ecdsa-sha256"></SignatureMethod><Reference URI="#SignedData"><DigestMethod Algorithm="%s#sha256"></DigestMethod><DigestValue>%s</DigestValue></Reference></SignedInfo>`, nsXMLDSig, nsProtocols, nsProtocols, b64(digest[:]))
	sig, err := signECDSARaw(signer, canonical(info, nsXMLDSig))
	if err != nil {
		t.Fatal(err)
	}
	info = strings.Replace(info, ` xmlns="`+nsXMLDSig+`"`, "", 1)
	info = strings.Replace(info, "></DigestMethod>", "/>", 1)
	return fmt.Appendf(nil, `<?xml version="1.0"?><soap:Envelope xmlns:soap="%s"><soap:Body><AcquireLicenseResponse xmlns="%s"><AcquireLicenseResult><Response xmlns="%s">%s<Signature xmlns="%s">%s<SignatureValue>%s</SignatureValue></Signature></Response></AcquireLicenseResult></AcquireLicenseResponse></soap:Body></soap:Envelope>`, nsSOAP, nsProtocols, nsMessages, data, nsXMLDSig, info, b64(sig))
}

func TestSignedSOAP(t *testing.T) {
	root, issuer, signer := genP256(t), genP256(t), genP256(t)
	parent := testCertificate(t, CertTypeIssuer, issuer, root, KeyUsageIssuerServer)
	chain := testChain(testCertificate(t, CertTypeServer, signer, issuer, KeyUsageSignResponse), parent)
	prd, enc, _ := buildTestPRD(t, testPRDOpts{})
	d, err := ParsePRD(prd)
	if err != nil {
		t.Fatal(err)
	}
	if d.VerifyCertificateChain() == nil {
		t.Fatal("trusted synthetic PRD")
	}
	s, err := d.NewSessionFromInitData([]byte(`<WRMHEADER version="4.0.0.0"><DATA><KID>AAECAwQFBgcICQoLDA0ODw==</KID></DATA></WRMHEADER>`))
	if err != nil {
		t.Fatal(err)
	}
	key := Key{KID: randBytes(t, 16), Key: randBytes(t, 16), KeyType: KeyTypeAESCTR}
	xmr := buildTestXMR(t, &enc.PublicKey, true, []Key{key})
	nonce := bytes.Clone(s.Nonce)
	raw := testResponse(t, signer, chain, nonce, xmr, xmr)
	clear(s.Nonce) // Exported metadata cannot change the signed session binding.
	for _, strict := range []bool{true, false} {
		keys, err := s.keys(raw, strict, &root.PublicKey)
		if err != nil || len(keys) != 2 || !bytes.Equal(keys[0].Key, key.Key) {
			t.Fatalf("strict=%t: %v", strict, err)
		}
	}
	t.Run("inclusive C14N", func(t *testing.T) {
		const inherited = ` xmlns:a="urn:inner" xmlns:soap="` + nsSOAP + `" xmlns:z="urn:z"`
		xml := testResponseWithNamespaces(t, signer, chain, nonce, inherited, xmr)
		xml = bytes.Replace(xml, []byte("<soap:Envelope "), []byte(`<soap:Envelope xmlns:z="urn:z" xmlns:a="urn:outer" `), 1)
		xml = bytes.Replace(xml, []byte("<soap:Body>"), []byte(`<soap:Body xmlns:a="urn:inner">`), 1)
		if keys, err := s.keys(xml, true, &root.PublicKey); err != nil || len(keys) != 1 {
			t.Fatalf("inherited namespaces: %v", err)
		}
		changed := bytes.Replace(xml, []byte("urn:inner"), []byte("urn:other"), 1)
		if _, err := s.keys(changed, true, &root.PublicKey); err == nil {
			t.Fatal("accepted modified inherited namespace")
		}
	})
	for _, fn := range []func([]byte) ([]Key, error){s.Keys, s.VerifiedKeys} {
		if _, err := fn(raw); err == nil {
			t.Fatal("accepted untrusted signed response")
		}
	}
	unsigned := []byte("<Response><License>" + base64.StdEncoding.EncodeToString(xmr) + "</License></Response>")
	for _, legacy := range [][]byte{xmr, unsigned, append([]byte(" \t"), xmr...), append(bytes.Clone(xmr), '\n'), append(append([]byte(" "), xmr...), '\r', '\n')} {
		if _, err := s.Keys(legacy); err != nil {
			t.Fatal(err)
		}
		if _, err := s.VerifiedKeys(legacy); err == nil {
			t.Fatal("accepted unsigned fallback")
		}
	}
	replace := func(old, new string) []byte {
		if !bytes.Contains(raw, []byte(old)) {
			t.Fatalf("missing fixture text %s", old)
		}
		return bytes.Replace(raw, []byte(old), []byte(new), 1)
	}
	badMAC := bytes.Clone(xmr)
	badMAC[len(badMAC)-1] ^= 1
	wrongUsage := testChain(testCertificate(t, CertTypeServer, signer, issuer, KeyUsageSign), parent)
	for name, b := range map[string][]byte{
		"tamper":              replace("<Version>1", "<Version>2"),
		"wrong session":       testResponse(t, signer, chain, randBytes(t, 16), xmr),
		"missing nonce":       replace("<LicenseNonce>"+base64.StdEncoding.EncodeToString(nonce)+"</LicenseNonce>", ""),
		"bad signature":       testResponse(t, genP256(t), chain, nonce, xmr),
		"wrong signing usage": testResponse(t, signer, wrongUsage, nonce, xmr),
		"inner MAC":           testResponse(t, signer, chain, nonce, xmr, badMAC),
		"duplicate ID":        replace("<soap:Body>", `<soap:Body Id="SignedData">`),
		"extra license":       replace("</Response>", "<License>AAAA</License></Response>"),
		"second response":     replace("</LicenseResponse>", "</LicenseResponse><LicenseResponse/>"),
		"wrong URI":           replace("#SignedData", "#Other"),
		"transform":           replace("<DigestMethod", "<Transforms/><DigestMethod"),
		"algorithm":           replace("#ecdsa-sha256", "#ecdsa-sha1"),
		"wrong namespace":     replace("<Licenses>", `<Licenses xmlns="other">`),
		"nested signature":    replace("<License>", "<License><Signature/>"),
		"trailing":            append(bytes.Clone(raw), '<'),
	} {
		for _, strict := range []bool{true, false} {
			if keys, err := s.keys(b, strict, &root.PublicKey); err == nil || keys != nil {
				t.Errorf("accepted %s, strict=%t", name, strict)
			}
		}
	}
}

func TestRawXMRPaddingBoundary(t *testing.T) {
	// A final LF in the declared MAC belongs to the signature. Only the
	// following CRLF is transport padding.
	mac := bytes.Repeat([]byte{'\n'}, 16)
	obj := appendXMRObj(nil, xmrFlagMustUnderstand, xmrObjSignature, append([]byte{0, 1, 0, 16}, mac...))
	padded := append(bytes.Clone(obj), '\r', '\n')
	var scan xmrScan
	if err := walkXMRObjects(padded, 24, true, &scan); err != nil || !bytes.Equal(scan.signature, mac) {
		t.Fatalf("MAC boundary: %v", err)
	}
	if err := walkXMRObjects(padded, 24, false, &xmrScan{}); err == nil {
		t.Fatal("accepted padding inside a nested object")
	}
	if err := walkXMRObjects(append(padded, 'x'), 24, true, &xmrScan{}); err == nil {
		t.Fatal("accepted non-whitespace trailer")
	}
}
