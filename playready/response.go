package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

const (
	nsSOAP  = "http://schemas.xmlsoap.org/soap/envelope/"
	c14nURI = "http://www.w3.org/TR/2001/REC-xml-c14n-20010315"
)

// Restrict XMLDSig to the PlayReady AcquireLicenseResponse profile:
// https://learn.microsoft.com/playready/overview/license-server
// Every security-sensitive element has one exact parent and namespace.
// The only repeatable field in this table is License.
type responseElement struct {
	parent, ns  string
	attr, value string
}

var responseProfile = map[string]responseElement{
	"Envelope":                {"", nsSOAP, "", ""},
	"Body":                    {"Envelope", nsSOAP, "", ""},
	"AcquireLicenseResponse":  {"Body", nsProtocols, "", ""},
	"AcquireLicenseResult":    {"AcquireLicenseResponse", nsProtocols, "", ""},
	"Response":                {"AcquireLicenseResult", nsMessages, "", ""},
	"LicenseResponse":         {"Response", nsProtocols, "Id", "SignedData"},
	"Licenses":                {"LicenseResponse", nsProtocols, "", ""},
	"License":                 {"Licenses", nsProtocols, "", ""},
	"LicenseNonce":            {"LicenseResponse", nsProtocols, "", ""},
	"SigningCertificateChain": {"LicenseResponse", nsProtocols, "", ""},
	"Signature":               {"Response", nsXMLDSig, "", ""},
	"SignedInfo":              {"Signature", nsXMLDSig, "", ""},
	"CanonicalizationMethod":  {"SignedInfo", nsXMLDSig, "Algorithm", c14nURI},
	"SignatureMethod":         {"SignedInfo", nsXMLDSig, "Algorithm", nsProtocols + "#ecdsa-sha256"},
	"Reference":               {"SignedInfo", nsXMLDSig, "URI", "#SignedData"},
	"DigestMethod":            {"Reference", nsXMLDSig, "Algorithm", nsProtocols + "#sha256"},
	"DigestValue":             {"Reference", nsXMLDSig, "", ""},
	"SignatureValue":          {"Signature", nsXMLDSig, "", ""},
}

type signedResponse struct {
	data, info signedFragment
	fields     map[string][]byte
	licenses   [][]byte
}

var escapeText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#xD;")

// A PlayReady signer can sign standalone fragments before building the
// envelope, or canonicalize the nodes in the final document. Inclusive
// C14N 1.0 adds the in-scope namespace axis at each fragment root.
type signedFragment struct {
	bytes.Buffer
	nsOffset  int
	inherited string
}

var escapeNamespace = strings.NewReplacer("&", "&amp;", "<", "&lt;", `"`, "&quot;", "\t", "&#x9;", "\n", "&#xA;", "\r", "&#xD;")

func (f *signedFragment) inherit(ancestors []xml.StartElement) {
	scope := map[string]string{}
	for _, elem := range ancestors {
		for _, attr := range elem.Attr {
			if attr.Name.Space == "xmlns" && attr.Name.Local != "xml" {
				scope[attr.Name.Local] = attr.Value
			}
		}
	}
	var decl strings.Builder
	for _, prefix := range slices.Sorted(maps.Keys(scope)) {
		decl.WriteString(` xmlns:` + prefix + `="` + escapeNamespace.Replace(scope[prefix]) + `"`)
	}
	f.nsOffset = f.Len()
	f.inherited = decl.String()
}

func (f *signedFragment) inclusive() []byte {
	b := f.Bytes()
	if f.inherited == "" {
		return b
	}
	out := make([]byte, 0, len(b)+len(f.inherited))
	out = append(out, b[:f.nsOffset]...)
	out = append(out, f.inherited...)
	return append(out, b[f.nsOffset:]...)
}

// Canonicalize the two standalone default-namespace fragments while
// collecting values in the very same pass. No arbitrary references,
// transforms, prefixed signed nodes or general XML attribute sets.
func parseSignedResponse(raw []byte) (*signedResponse, error) {
	if len(raw) > 8<<20 {
		return nil, errors.New("playready: oversized SOAP response")
	}
	result := &signedResponse{fields: make(map[string][]byte)}
	seen := make(map[string]bool)
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var stack []xml.StartElement
	var fragment *signedFragment
	var text bytes.Buffer
	var scalar bool
	for {
		offset := dec.InputOffset()
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("playready: decode signed SOAP: %w", err)
		}
		switch t := token.(type) {
		case xml.StartElement:
			name := t.Name.Local
			if len(stack) >= 32 || scalar {
				return nil, errors.New("playready: invalid SOAP nesting")
			}
			parent := ""
			if len(stack) > 0 {
				parent = stack[len(stack)-1].Name.Local
			}
			spec, known := responseProfile[name]
			if known {
				if spec.parent != parent || spec.ns != t.Name.Space || (seen[name] && name != "License") {
					return nil, fmt.Errorf("playready: misplaced or duplicate %s", name)
				}
				seen[name] = true
			} else if parent == "" || fragment == &result.info || parent == "Signature" || parent == "Licenses" {
				return nil, fmt.Errorf("playready: unexpected SOAP element %s", name)
			}
			start := name == "LicenseResponse" || name == "SignedInfo"
			if name == "LicenseResponse" {
				fragment = &result.data
			}
			if name == "SignedInfo" {
				fragment = &result.info
			}
			attrs := make(map[xml.Name]bool)
			for _, a := range t.Attr {
				if attrs[a.Name] {
					return nil, fmt.Errorf("playready: duplicate attribute on %s", name)
				}
				attrs[a.Name] = true
				if a.Name == (xml.Name{Local: "xmlns"}) {
					continue
				}
				if spec.attr != "" && a.Name == (xml.Name{Local: spec.attr}) && a.Value == spec.value {
					continue
				}
				if fragment != nil || a.Name.Space == "http://www.w3.org/XML/1998/namespace" || strings.EqualFold(a.Name.Local, "id") {
					return nil, fmt.Errorf("playready: unsupported attribute on %s", name)
				}
			}
			if spec.attr != "" && !attrs[xml.Name{Local: spec.attr}] {
				return nil, fmt.Errorf("playready: missing %s on %s", spec.attr, name)
			}
			if fragment != nil {
				ns := nsProtocols
				if fragment == &result.info {
					ns = nsXMLDSig
				}
				if t.Name.Space != ns || !bytes.HasPrefix(raw[offset:], []byte("<"+name)) || raw[offset+1+int64(len(name))] == ':' {
					return nil, fmt.Errorf("playready: unsupported signed namespace on %s", name)
				}
				fragment.WriteString("<" + name)
				if start {
					fragment.WriteString(` xmlns="` + ns + `"`)
					fragment.inherit(stack)
				}
				if spec.attr != "" {
					fragment.WriteString(" " + spec.attr + `="` + spec.value + `"`)
				}
				fragment.WriteByte('>')
			}
			switch name {
			case "License", "LicenseNonce", "SigningCertificateChain", "SignatureValue", "DigestValue":
				scalar = true
				text.Reset()
			}
			stack = append(stack, t.Copy())
		case xml.CharData:
			if len(stack) == 0 && len(bytes.TrimSpace(t)) != 0 {
				return nil, errors.New("playready: data outside SOAP")
			}
			if fragment != nil {
				escapeText.WriteString(fragment, string(t))
			}
			if scalar {
				text.Write(t)
			}
		case xml.EndElement:
			name := t.Name.Local
			if fragment != nil {
				fragment.WriteString("</" + name + ">")
			}
			if name == "SignedInfo" || name == "LicenseResponse" {
				fragment = nil
			}
			if scalar {
				value, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(text.String()))
				if err != nil || len(value) == 0 {
					return nil, fmt.Errorf("playready: invalid base64 %s", name)
				}
				if name == "License" {
					result.licenses = append(result.licenses, value)
				} else {
					result.fields[name] = value
				}
				scalar = false
			}
			stack = stack[:len(stack)-1]
		case xml.ProcInst:
			if offset != 0 || t.Target != "xml" {
				return nil, errors.New("playready: unsupported SOAP processing instruction")
			}
		default:
			return nil, errors.New("playready: unsupported SOAP markup")
		}
	}
	for name := range responseProfile {
		if !seen[name] {
			return nil, fmt.Errorf("playready: missing SOAP %s", name)
		}
	}
	return result, nil
}

func verifyResponse(raw, nonce []byte, root *ecdsa.PublicKey) ([][]byte, error) {
	r, err := parseSignedResponse(raw)
	if err != nil {
		return nil, err
	}
	// Use the same namespace context for both checks. Never mix a
	// standalone digest with an in-document SignedInfo, or vice versa.
	info := r.info.Bytes()
	digest := sha256.Sum256(r.data.Bytes())
	if !bytes.Equal(digest[:], r.fields["DigestValue"]) {
		digest = sha256.Sum256(r.data.inclusive())
		if !bytes.Equal(digest[:], r.fields["DigestValue"]) {
			return nil, errors.New("playready: LicenseResponse digest mismatch")
		}
		info = r.info.inclusive()
	}
	if len(nonce) != 16 || !bytes.Equal(nonce, r.fields["LicenseNonce"]) {
		return nil, errors.New("playready: license nonce mismatch")
	}
	chain, err := parseBCertChain(r.fields["SigningCertificateChain"], root)
	if err != nil {
		return nil, fmt.Errorf("playready: response certificate chain: %w", err)
	}
	leaf := chain.Leaf()
	if leaf.CertType != CertTypeServer && leaf.CertType != CertTypeLicenseSigner {
		return nil, errors.New("playready: invalid response certificate type")
	}
	for _, key := range leaf.Keys {
		if key.HasUsage(KeyUsageSignResponse) && verifyECDSARaw(key.PublicKey, info, r.fields["SignatureValue"]) {
			return r.licenses, nil
		}
	}
	return nil, errors.New("playready: no valid authorized response signature")
}
