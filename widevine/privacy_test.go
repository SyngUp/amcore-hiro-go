package widevine

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"sync"
	"testing"
)

func TestServiceCertificate(t *testing.T) {
	if !bytes.Equal(ServiceCertificateChallenge(), []byte{8, 4}) {
		t.Fatal("bad service certificate request")
	}
	raw, deviceKey := buildTestWVD(t, testWVDOpts{})
	d, err := ParseWVD(raw)
	if err != nil {
		t.Fatal(err)
	}
	root, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const provider = "service.example"
	serial := randomBytes(t, 16)
	sign := func(extra ...field) []byte {
		data := encode(field{1, 3}, field{2, serial}, field{3, 1}, field{4, x509.MarshalPKCS1PublicKey(&server.PublicKey)}, field{7, provider})
		data = append(data, encode(extra...)...)
		digest := sha1.Sum(data)
		sig, err := rsa.SignPSS(rand.Reader, root, crypto.SHA1, digest[:], &rsa.PSSOptions{SaltLength: 20})
		if err != nil {
			t.Fatal(err)
		}
		return encode(field{1, data}, field{2, sig})
	}
	cert := sign()
	for _, packed := range [][]field{
		{{8, []byte{1}}},
		{{8, 3}, {8, []byte{4, 2}}},
		{{8, []byte{0x80, 1}}, {8, []byte{1}}},
	} {
		if _, err := d.withServiceCertificate(sign(packed...), provider, &root.PublicKey); err != nil {
			t.Errorf("packed service types: %v", err)
		}
	}
	if _, err := d.WithServiceCertificate(cert, provider); err == nil {
		t.Fatal("accepted untrusted root")
	}
	if _, err := d.withServiceCertificate(cert, "other.example", &root.PublicKey); err == nil {
		t.Fatal("accepted other provider")
	}
	tampered := bytes.Clone(cert)
	tampered[len(tampered)-1] ^= 1
	for name, b := range map[string][]byte{
		"missing": nil, "tampered": tampered, "wrong type": encode(field{1, 2}, field{2, cert}),
		"duplicate": sign(field{7, provider}), "expired": sign(field{12, 1}), "wrong usage": sign(field{8, 3}),
		"packed wrong usage":     sign(field{8, []byte{3, 4}}),
		"truncated packed usage": sign(field{8, 1}, field{8, []byte{2, 0x80}}),
		"unsupported algorithm":  sign(field{9, 2}), "unsigned": encode(field{1, 3}, field{2, serial}),
	} {
		if got, err := d.withServiceCertificate(b, provider, &root.PublicKey); err == nil || got != nil {
			t.Errorf("accepted %s", name)
		}
	}
	kid := randomBytes(t, 16)
	var lastIV, lastKey []byte
	for _, b := range [][]byte{cert, encode(field{1, 5}, field{2, cert})} {
		private, err := d.withServiceCertificate(b, provider, &root.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		clear(b)
		session, err := private.NewSessionFromPSSH(BuildPSSHBox(kid))
		if err != nil {
			t.Fatal(err)
		}
		signed, _ := decode(session.Challenge)
		request, _ := signed.bytesOf(2)
		sig, _ := signed.bytesOf(3)
		digest := sha1.Sum(request)
		if err := rsa.VerifyPSS(&deviceKey.PublicKey, crypto.SHA1, digest[:], sig, nil); err != nil {
			t.Fatal(err)
		}
		fields, _ := decode(request)
		protected, _ := fields.bytesOf(8)
		if len(fields[1]) != 0 || len(fields[8]) != 1 || bytes.Contains(session.Challenge, d.clientID) {
			t.Fatal("client ID not protected")
		}
		msg, _ := decode(protected)
		id, _ := msg.bytesOf(1)
		sn, _ := msg.bytesOf(2)
		ciphertext, _ := msg.bytesOf(3)
		iv, _ := msg.bytesOf(4)
		wrapped, _ := msg.bytesOf(5)
		key, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, server, wrapped, nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(id) != provider || !bytes.Equal(sn, serial) || len(key) != 16 || bytes.Equal(key, lastKey) || bytes.Equal(iv, lastIV) {
			t.Fatal("incorrect certificate metadata or repeated key/IV")
		}
		lastIV, lastKey = iv, key
		clientID, err := aesCBCDecrypt(key, iv, ciphertext)
		if err != nil || !bytes.Equal(clientID, d.clientID) {
			t.Fatalf("identity round trip: %v", err)
		}
		license := makeSignedLicense(t, &deviceKey.PublicKey, request, []Key{{KID: kid, Type: KeyTypeContent, Key: randomBytes(t, 16)}})
		if _, err := session.Keys(license); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				device := d
				if i%2 == 0 {
					device = private
				}
				s, err := device.NewSession(kid)
				if err != nil {
					t.Error(err)
					return
				}
				f, _ := decode(s.request)
				if (len(f[1]) == 1) != (device == d) || (len(f[8]) == 1) != (device == private) {
					t.Error("session privacy leaked across devices")
				}
			})
		}
		wg.Wait()
		private.service.expires = 1
		if s, err := private.NewSession(kid); s != nil || err == nil {
			t.Fatal("expired certificate fell back to plaintext")
		}
	}
}
