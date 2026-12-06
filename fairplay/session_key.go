package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"strings"
)

var (
	dfuncTail27 = [27]byte{
		0x80, 0xd3, 0x5c, 0xe9, 0x7a, 0x0f, 0xa8, 0x45, 0xe6, 0x8b, 0x34, 0xe1, 0x92, 0x47,
		0x00, 0xbd, 0x7e, 0x43, 0x0c, 0xd9, 0xaa, 0x7f, 0x58, 0x35, 0x16, 0xfb, 0xe4,
	}
	dfuncStage3Init = [16]byte{
		0x05, 0x06, 0x89, 0x9e, 0xdf, 0xbe, 0x48, 0x1c, 0x97, 0x4f, 0x0a, 0xdd, 0x1b, 0x18, 0x72, 0xa5,
	}
	dfuncK3 = [16]byte{
		0x2c, 0x27, 0x2c, 0xab, 0x2d, 0x8c, 0x32, 0xfc, 0xac, 0xb3, 0xa4, 0xaa, 0x37, 0x53, 0x45, 0x63,
	}
	dfuncStage3Sbox = [256]byte{
		0xFD, 0x64, 0x21, 0x0E, 0xBA, 0x8C, 0xBF, 0xD7, 0xEE, 0x79, 0x86, 0x63, 0x16, 0x2B, 0xCD, 0x7A,
		0xF5, 0x25, 0xC0, 0x14, 0xA5, 0x80, 0x52, 0x0B, 0xDC, 0xD8, 0xB7, 0x13, 0x7E, 0xC1, 0x2F, 0x2A,
		0x56, 0x04, 0x1B, 0x4C, 0xF8, 0x54, 0x2E, 0xCE, 0x3B, 0xA8, 0xE8, 0xF1, 0x03, 0x6B, 0xED, 0xFE,
		0x58, 0x37, 0x87, 0xDA, 0x93, 0xB6, 0xC9, 0x50, 0x0F, 0xA1, 0x35, 0x60, 0x66, 0x72, 0x6A, 0xDF,
		0x32, 0x94, 0x42, 0xE3, 0x78, 0xE5, 0x5F, 0xB0, 0x19, 0xD9, 0xF0, 0x15, 0x17, 0xB1, 0xEA, 0xA9,
		0x71, 0x73, 0x0D, 0x77, 0x31, 0x92, 0xCC, 0x44, 0xE2, 0xF9, 0x7C, 0x05, 0x9E, 0x97, 0x9D, 0xC8,
		0xC3, 0x06, 0x5D, 0x43, 0x5C, 0x85, 0x6F, 0xBC, 0x3D, 0xF3, 0xD2, 0xAB, 0x09, 0x00, 0x5B, 0x51,
		0x1C, 0xB8, 0x5A, 0xE4, 0x83, 0x38, 0xC2, 0xD3, 0xA7, 0x26, 0x8E, 0x70, 0xC7, 0x18, 0xCB, 0xBD,
		0x74, 0x2D, 0xBE, 0x7F, 0xEF, 0x57, 0xD1, 0x99, 0xE6, 0x6D, 0xE9, 0xD0, 0x9B, 0x40, 0xA3, 0xDD,
		0xCF, 0x90, 0x69, 0xCA, 0x48, 0xD4, 0xA6, 0xB9, 0x11, 0x8F, 0xB4, 0xAC, 0x7B, 0xD5, 0x59, 0xB2,
		0x84, 0x55, 0x67, 0x65, 0x91, 0x1E, 0x3F, 0x82, 0x1F, 0x1D, 0x07, 0x9F, 0x45, 0x8D, 0x34, 0xEB,
		0xE7, 0xC6, 0x88, 0x68, 0x36, 0x75, 0x53, 0x46, 0xAE, 0x89, 0xF7, 0x02, 0xF4, 0x41, 0x33, 0x98,
		0xC5, 0x12, 0xA4, 0xA2, 0xAD, 0x0A, 0x4D, 0x10, 0xB5, 0xFB, 0x08, 0xE0, 0x01, 0x95, 0x22, 0x3C,
		0xAF, 0x3E, 0x96, 0x29, 0x23, 0xFF, 0x49, 0xF6, 0xBB, 0xFA, 0xEC, 0x24, 0x9A, 0x0C, 0xE1, 0x20,
		0x6C, 0x61, 0x28, 0x9C, 0x2C, 0x76, 0xFC, 0xD6, 0x4E, 0xC4, 0x8B, 0xF2, 0x4F, 0x47, 0xDB, 0x4B,
		0x27, 0x4A, 0xDE, 0x30, 0x8A, 0xAA, 0x6E, 0xB3, 0x5E, 0x3A, 0xA0, 0x81, 0x39, 0x62, 0x7D, 0x1A,
	}
)

func aesECBEncrypt(key, block []byte) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(block)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("kotone: ECB block length %d not multiple of 16", len(block))
	}
	out := make([]byte, len(block))
	for off := 0; off < len(block); off += aes.BlockSize {
		c.Encrypt(out[off:off+aes.BlockSize], block[off:off+aes.BlockSize])
	}
	return out, nil
}

func aesECBDecrypt(key, block []byte) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(block)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("kotone: ECB block length %d not multiple of 16", len(block))
	}
	out := make([]byte, len(block))
	for off := 0; off < len(block); off += aes.BlockSize {
		c.Decrypt(out[off:off+aes.BlockSize], block[off:off+aes.BlockSize])
	}
	return out, nil
}

func aesCBCEncrypt(key, iv, plain []byte) ([]byte, error) {
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("kotone: CBC IV must be 16 bytes, got %d", len(iv))
	}
	if len(plain) == 0 || len(plain)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("kotone: CBC plaintext length %d must be positive multiple of 16", len(plain))
	}
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(c, iv).CryptBlocks(out, plain)
	return out, nil
}

func aesCBCDecrypt(key, iv, ct []byte) ([]byte, error) {
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("kotone: CBC IV must be 16 bytes, got %d", len(iv))
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("kotone: CBC ciphertext length %d must be positive multiple of 16", len(ct))
	}
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(c, iv).CryptBlocks(out, ct)
	return out, nil
}

// DFunc computes the 16-byte DASk = D(R2) from the 21-byte R2 value.
func DFunc(r2 []byte) ([]byte, error) {
	if len(r2) != 21 {
		return nil, fmt.Errorf("kotone: R2 must be 21 bytes, got %d", len(r2))
	}
	var buf48 [48]byte
	copy(buf48[:21], r2)
	copy(buf48[21:], dfuncTail27[:])

	// Stage 1: H16 = SHA-1(R2 || TAIL27)[:16]
	sum := sha1.Sum(buf48[:])
	h16 := sum[:16]

	// Stage 3: 47-round 16-lane S-box state machine + final-byte XOR
	st := dfuncStage3Init
	for i := 0; i < 47; i++ {
		c := buf48[i]
		for j := range st {
			st[j] = dfuncStage3Sbox[st[j]^c]
		}
	}
	last := buf48[47]
	for j := range st {
		st[j] ^= last
	}

	// Stage 5: AES-128-ECB(K3, H16) ^ S3
	y, err := aesECBEncrypt(dfuncK3[:], h16)
	if err != nil {
		return nil, err
	}
	dask := make([]byte, 16)
	for i := 0; i < 16; i++ {
		dask[i] = y[i] ^ st[i]
	}
	return dask, nil
}

// DeriveHUFromConfig derives 20-byte HU = SHA-1(config or default).
func DeriveHUFromConfig(configHex string) []byte {
	if configHex != "" {
		cleaned := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(configHex)), "0x")
		sum := sha1.Sum([]byte(strings.ToUpper(cleaned)))
		return sum[:]
	}
	sum := sha1.Sum([]byte("0123456789ABCDEF"))
	return sum[:]
}

// SessionKeyR1Params holds optional overrides for BuildSessionKeyR1.
type SessionKeyR1Params struct {
	SK        []byte
	HU        []byte
	R1        []byte
	IV        []byte
	Integrity []byte
	Rand      io.Reader
}

func fillRandom(r io.Reader, n int) ([]byte, error) {
	if r == nil {
		r = rand.Reader
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// BuildSessionKeyR1 builds the 112-byte SessionKeyR1 and 16-byte SessionKeyR1Integrity.
func BuildSessionKeyR1(r2 []byte, params SessionKeyR1Params) (skr1, integrity []byte, err error) {
	if len(r2) != 21 {
		return nil, nil, fmt.Errorf("kotone: R2 must be 21 bytes, got %d", len(r2))
	}
	sk := params.SK
	if sk == nil {
		if sk, err = fillRandom(params.Rand, 16); err != nil {
			return nil, nil, err
		}
	}
	hu := params.HU
	if hu == nil {
		if hu, err = fillRandom(params.Rand, 20); err != nil {
			return nil, nil, err
		}
	}
	r1 := params.R1
	if r1 == nil {
		if r1, err = fillRandom(params.Rand, 44); err != nil {
			return nil, nil, err
		}
	}
	iv := params.IV
	if iv == nil {
		if iv, err = fillRandom(params.Rand, 16); err != nil {
			return nil, nil, err
		}
	}
	integ := params.Integrity
	if integ == nil {
		if integ, err = fillRandom(params.Rand, 16); err != nil {
			return nil, nil, err
		}
	}
	if len(sk) != 16 || len(hu) != 20 || len(r1) != 44 || len(iv) != 16 || len(integ) != 16 {
		return nil, nil, errors.New("kotone: invalid SessionKeyR1 component lengths")
	}

	dask, err := DFunc(r2)
	if err != nil {
		return nil, nil, err
	}
	pt96 := make([]byte, 96)
	copy(pt96[0:16], sk)
	copy(pt96[16:36], hu)
	copy(pt96[36:80], r1)
	copy(pt96[80:96], integ)

	ct96, err := aesCBCEncrypt(dask, iv, pt96)
	if err != nil {
		return nil, nil, err
	}
	out := make([]byte, 112)
	copy(out[0:16], iv)
	copy(out[16:112], ct96)
	return out, append([]byte(nil), integ...), nil
}

// SessionKeyR1Decoded holds the decrypted SessionKeyR1 fields.
type SessionKeyR1Decoded struct {
	Valid     bool
	DASk      []byte
	SK        []byte
	HU        []byte
	R1        []byte
	Integrity []byte
}

// VerifySessionKeyR1 decrypts SessionKeyR1 with D(R2) and verifies trailing 16 B == integrity.
func VerifySessionKeyR1(r2, skr1, integrity []byte) (SessionKeyR1Decoded, error) {
	if len(skr1) != 112 {
		return SessionKeyR1Decoded{}, fmt.Errorf("kotone: SessionKeyR1 must be 112 bytes, got %d", len(skr1))
	}
	if len(integrity) != 16 {
		return SessionKeyR1Decoded{}, fmt.Errorf("kotone: SessionKeyR1Integrity must be 16 bytes, got %d", len(integrity))
	}
	dask, err := DFunc(r2)
	if err != nil {
		return SessionKeyR1Decoded{}, err
	}
	pt96, err := aesCBCDecrypt(dask, skr1[:16], skr1[16:112])
	if err != nil {
		return SessionKeyR1Decoded{}, err
	}
	return SessionKeyR1Decoded{
		Valid:     bytes.Equal(pt96[80:96], integrity),
		DASk:      dask,
		SK:        append([]byte(nil), pt96[0:16]...),
		HU:        append([]byte(nil), pt96[16:36]...),
		R1:        append([]byte(nil), pt96[36:80]...),
		Integrity: append([]byte(nil), pt96[80:96]...),
	}, nil
}
