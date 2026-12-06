package fairplay

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// KeySize and IVSize are the byte lengths of a FairPlay AES-128-CBC content
// key and initialization vector.
const (
	KeySize = 16
	IVSize  = 16
	// BinaryKeySize is the serialized binary representation (key || iv).
	BinaryKeySize = KeySize + IVSize
)

// aesCBCKey holds an expanded AES-128-CBC decryption schedule for one content key.
type aesCBCKey struct {
	key   [KeySize]byte
	iv    [IVSize]byte
	decRK [11][16]byte

	blkOnce sync.Once
	blk     cipher.Block
}

func newAESCBCKey(key [KeySize]byte, iv [IVSize]byte) (*aesCBCKey, error) {
	return &aesCBCKey{
		key:   key,
		iv:    iv,
		decRK: expandAES128DecryptKeys(key),
	}, nil
}

func (k *aesCBCKey) stdBlock() cipher.Block {
	k.blkOnce.Do(func() {
		blk, err := aes.NewCipher(k.key[:])
		if err != nil {
			panic(err)
		}
		k.blk = blk
	})
	return k.blk
}

func (k *aesCBCKey) decryptSample(sample []byte) {
	aligned := len(sample) &^ 15
	if aligned == 0 {
		return
	}
	cbcDecryptAES128(k, sample[:aligned])
}

// Key is an immutable, hardware-accelerated FairPlay AES-128-CBC content key.
// It is safe for concurrent use by multiple goroutines.
type Key struct {
	aes *aesCBCKey
}

// NewKey constructs a [Key] from a 16-byte AES-128 content key and 16-byte IV.
func NewKey(key, iv []byte) (*Key, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("fairplay: invalid key length %d (want %d)", len(key), KeySize)
	}
	if len(iv) != IVSize {
		return nil, fmt.Errorf("fairplay: invalid IV length %d (want %d)", len(iv), IVSize)
	}
	var k [KeySize]byte
	var v [IVSize]byte
	copy(k[:], key)
	copy(v[:], iv)
	ak, err := newAESCBCKey(k, v)
	if err != nil {
		return nil, err
	}
	return &Key{aes: ak}, nil
}

// DecryptSample decrypts sample in place: the 16-byte-aligned prefix runs
// through the hardware-accelerated AES-128-CBC path, leaving any shorter tail
// unchanged. Safe for concurrent use; each call starts from the key's IV.
func (k *Key) DecryptSample(sample []byte) {
	if k == nil || k.aes == nil {
		return
	}
	k.aes.decryptSample(sample)
}

// FastPath reports that Key uses hardware-accelerated AES-128-CBC decryption.
func (k *Key) FastPath() bool {
	return k != nil && k.aes != nil
}

// KeyBytes returns a copy of the 16-byte AES-128 content key.
func (k *Key) KeyBytes() []byte {
	if k == nil || k.aes == nil {
		return nil
	}
	out := make([]byte, KeySize)
	copy(out, k.aes.key[:])
	return out
}

// IVBytes returns a copy of the 16-byte CBC initialization vector.
func (k *Key) IVBytes() []byte {
	if k == nil || k.aes == nil {
		return nil
	}
	out := make([]byte, IVSize)
	copy(out, k.aes.iv[:])
	return out
}

// MarshalBinary encodes k as 32 raw bytes (key || iv).
func (k *Key) MarshalBinary() ([]byte, error) {
	if k == nil || k.aes == nil {
		return nil, errors.New("fairplay: nil key")
	}
	out := make([]byte, BinaryKeySize)
	copy(out[:KeySize], k.aes.key[:])
	copy(out[KeySize:], k.aes.iv[:])
	return out, nil
}

// UnmarshalKey decodes a [Key] from either its 32-byte binary representation
// (key || iv) or a compact JSON object {"key":"<b64>","iv":"<b64>"}.
func UnmarshalKey(raw []byte) (*Key, error) {
	if len(raw) == BinaryKeySize && raw[0] != '{' {
		return NewKey(raw[:KeySize], raw[KeySize:])
	}
	var obj struct {
		Key string `json:"key"`
		IV  string `json:"iv"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("fairplay: decode key: %w", err)
	}
	keyBytes, err := decodeB64Flexible(obj.Key)
	if err != nil {
		return nil, fmt.Errorf("fairplay: decode key field: %w", err)
	}
	ivBytes, err := decodeB64Flexible(obj.IV)
	if err != nil {
		return nil, fmt.Errorf("fairplay: decode iv field: %w", err)
	}
	return NewKey(keyBytes, ivBytes)
}

func decodeB64Flexible(s string) ([]byte, error) {
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}
