package widevine

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"strings"
)

// SystemID is the 16-byte Widevine DRM system UUID
// (edef8ba9-79d6-4ace-a3c8-27dcd51d21ed).
var SystemID = [16]byte{
	0xed, 0xef, 0x8b, 0xa9, 0x79, 0xd6, 0x4a, 0xce,
	0xa3, 0xc8, 0x27, 0xdc, 0xd5, 0x1d, 0x21, 0xed,
}

// SystemIDString is the hyphenated string form of [SystemID].
const SystemIDString = "edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"

// Widevine DeviceType values encoded in .wvd v2 files.
const (
	DeviceTypeChrome  uint8 = 1
	DeviceTypeAndroid uint8 = 2
)

// Widevine SecurityLevel values (L1/L2/L3).
const (
	SecurityLevelL1 uint8 = 1
	SecurityLevelL2 uint8 = 2
	SecurityLevelL3 uint8 = 3
)

// Device holds a parsed and verified Widevine Device (.wvd v2): its metadata,
// RSA private key, and serialized ClientIdentification message. A Device is
// immutable and safe for concurrent use.
type Device struct {
	DeviceType    uint8
	SecurityLevel uint8
	Flags         uint8
	SystemID      uint32
	ProviderID    string
	SerialNumber  []byte

	clientInfo map[string]string
	key        *rsa.PrivateKey
	clientID   []byte
	service    *serviceCertificate
}

// ClientInfo returns a copy of the NameValue client_info metadata extracted
// from the device's ClientIdentification message.
func (d *Device) ClientInfo() map[string]string {
	if d == nil || len(d.clientInfo) == 0 {
		return nil
	}
	return maps.Clone(d.clientInfo)
}

// Info returns a single client_info value (such as "company_name" or
// "model_name"), or "" if absent.
func (d *Device) Info(name string) string {
	if d == nil {
		return ""
	}
	return d.clientInfo[name]
}

// PublicKey returns the device's RSA public key.
func (d *Device) PublicKey() *rsa.PublicKey {
	if d == nil || d.key == nil {
		return nil
	}
	return &d.key.PublicKey
}

// ParseWVDBase64 decodes a base64-encoded Widevine Device (.wvd v2) blob.
func ParseWVDBase64(b64 string) (*Device, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("widevine: decode base64 device: %w", err)
	}
	return ParseWVD(raw)
}

// ParseWVD parses and validates a binary Widevine Device (.wvd) version 2 blob:
//
//	bytes 0..2: "WVD" magic
//	byte  3:    version (2)
//	bytes 4..6: device type, security level (1=L1, 2=L2, 3=L3), flags
//	bytes 7..8: uint16be private_key_len, followed by PKCS#1/PKCS#8 DER RSA key
//	next 2:     uint16be client_id_len, followed by ClientIdentification protobuf
//
// ParseWVD parses the embedded ClientIdentification and SignedDrmCertificate
// protobufs to extract SystemID and device metadata, and verifies that the
// certificate's RSA public key matches the embedded RSA private key.
func ParseWVD(raw []byte) (*Device, error) {
	bad := errors.New("widevine: invalid WVD v2 device")
	if len(raw) < 11 || raw[0] != 'W' || raw[1] != 'V' || raw[2] != 'D' || raw[3] != 2 {
		return nil, bad
	}
	secLevel := raw[5]
	if secLevel < SecurityLevelL1 || secLevel > SecurityLevelL3 {
		return nil, fmt.Errorf("widevine: unsupported security level %d", secLevel)
	}

	at := 7
	keyLen := int(binary.BigEndian.Uint16(raw[at : at+2]))
	at += 2
	if keyLen == 0 || at+keyLen+2 > len(raw) {
		return nil, bad
	}
	key, err := parseRSAPrivateKey(raw[at : at+keyLen])
	if err != nil {
		return nil, fmt.Errorf("widevine: parse device private key: %w", err)
	}
	at += keyLen

	idLen := int(binary.BigEndian.Uint16(raw[at : at+2]))
	at += 2
	if idLen == 0 || at+idLen != len(raw) {
		return nil, bad
	}
	clientIDRaw := bytes.Clone(raw[at : at+idLen])

	meta, err := parseAndVerifyClientID(clientIDRaw, &key.PublicKey)
	if err != nil {
		return nil, err
	}

	return &Device{
		DeviceType:    raw[4],
		SecurityLevel: secLevel,
		Flags:         raw[6],
		SystemID:      meta.systemID,
		ProviderID:    meta.providerID,
		SerialNumber:  meta.serialNumber,
		clientInfo:    meta.clientInfo,
		key:           key,
		clientID:      clientIDRaw,
	}, nil
}

type clientIDMetadata struct {
	systemID     uint32
	providerID   string
	serialNumber []byte
	clientInfo   map[string]string
}

func parseAndVerifyClientID(clientIDRaw []byte, privPub *rsa.PublicKey) (*clientIDMetadata, error) {
	cid, err := decode(clientIDRaw)
	if err != nil {
		return nil, fmt.Errorf("widevine: parse ClientIdentification: %w", err)
	}
	token, ok := cid.bytesOf(2)
	if !ok || len(token) == 0 {
		return nil, errors.New("widevine: ClientIdentification missing token")
	}
	signedCert, err := decode(token)
	if err != nil {
		return nil, fmt.Errorf("widevine: parse SignedDrmCertificate: %w", err)
	}
	drmCertRaw, ok := signedCert.bytesOf(1)
	if !ok || len(drmCertRaw) == 0 {
		return nil, errors.New("widevine: SignedDrmCertificate missing drm_certificate")
	}
	drmCert, err := decode(drmCertRaw)
	if err != nil {
		return nil, fmt.Errorf("widevine: parse DrmCertificate: %w", err)
	}
	pubDER, ok := drmCert.bytesOf(4)
	if !ok || len(pubDER) == 0 {
		return nil, errors.New("widevine: DrmCertificate missing public_key")
	}
	certPub, err := parseRSAPublicKey(pubDER)
	if err != nil {
		return nil, fmt.Errorf("widevine: parse DrmCertificate public_key: %w", err)
	}
	if !certPub.Equal(privPub) {
		return nil, errors.New("widevine: DrmCertificate public key does not match private key")
	}

	sysID, _ := drmCert.numberOf(5)
	providerRaw, _ := drmCert.bytesOf(7)
	serialRaw, _ := drmCert.bytesOf(2)

	info := make(map[string]string)
	for _, entry := range cid.allBytesOf(3) {
		nv, err := decode(entry)
		if err != nil {
			return nil, fmt.Errorf("widevine: parse client_info entry: %w", err)
		}
		name, okName := nv.bytesOf(1)
		val, _ := nv.bytesOf(2)
		if okName && len(name) > 0 {
			info[string(name)] = string(val)
		}
	}

	return &clientIDMetadata{
		systemID:     uint32(sysID),
		providerID:   string(providerRaw),
		serialNumber: bytes.Clone(serialRaw),
		clientInfo:   info,
	}, nil
}

func parseRSAPrivateKey(der []byte) (*rsa.PrivateKey, error) {
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA private key")
	}
	return key, nil
}

func parseRSAPublicKey(der []byte) (*rsa.PublicKey, error) {
	if key, err := x509.ParsePKCS1PublicKey(der); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("not an RSA public key")
	}
	return key, nil
}
