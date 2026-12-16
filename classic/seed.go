package classic

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sync"
)

const (
	descriptorMetaMask uint64 = 0x3A2623BB4DD32B71
	maxSeedCacheSize          = 1024
)

// AccountMaterial holds direct IC-Info.sids snapshot inputs.
type AccountMaterial struct {
	SIDS      []byte
	AndroidID string
	Mid60     []byte
}

// SeedAccountFields holds decoded (x16, C384, mid60) account fields.
type SeedAccountFields struct {
	X16        []byte
	Context384 []byte
	Mid60      []byte
}

// SeedContextOptions configures NewClassicSeedContext.
type SeedContextOptions struct {
	AccountMaterial *AccountMaterial
	AccountFields   *SeedAccountFields
	FallbackSeed    []byte
}

// ClassicSeedContext holds instance-scoped Classic media seed inputs and a thread-safe cache.
type ClassicSeedContext struct {
	mu            sync.Mutex
	material      *AccountMaterial
	fields        *seedFields
	fallback      []byte
	cache         map[string][]byte
	materialCache map[string]*seedFields
}

type seedFields struct {
	x16   []byte
	c384  []byte
	mid60 []byte
}

func copyBytes(b []byte) []byte { return append([]byte(nil), b...) }

func validateAccountMaterial(sids []byte, androidID string, mid60 []byte) (*AccountMaterial, error) {
	if len(mid60) != 60 {
		return nil, fmt.Errorf("classic: mid60 must be 60 bytes, got %d", len(mid60))
	}
	if err := validateSIDSFraming(sids); err != nil {
		return nil, err
	}
	return &AccountMaterial{SIDS: copyBytes(sids), AndroidID: androidID, Mid60: copyBytes(mid60)}, nil
}

func validateAccountFields(x16, context384, mid60 []byte) (*seedFields, error) {
	if len(x16) != 16 {
		return nil, fmt.Errorf("classic: x16 must be 16 bytes, got %d", len(x16))
	}
	if len(context384) != 384 {
		return nil, fmt.Errorf("classic: context384 must be 384 bytes, got %d", len(context384))
	}
	if len(mid60) != 60 {
		return nil, fmt.Errorf("classic: mid60 must be 60 bytes, got %d", len(mid60))
	}
	return &seedFields{x16: copyBytes(x16), c384: copyBytes(context384), mid60: copyBytes(mid60)}, nil
}

// NewClassicSeedContext constructs an instance-scoped Classic seed context.
func NewClassicSeedContext(opts SeedContextOptions) (*ClassicSeedContext, error) {
	c := &ClassicSeedContext{cache: map[string][]byte{}, materialCache: map[string]*seedFields{}}
	if opts.AccountMaterial != nil {
		m, err := validateAccountMaterial(opts.AccountMaterial.SIDS, opts.AccountMaterial.AndroidID, opts.AccountMaterial.Mid60)
		if err != nil {
			return nil, err
		}
		c.material = m
	}
	if opts.AccountFields != nil {
		f, err := validateAccountFields(opts.AccountFields.X16, opts.AccountFields.Context384, opts.AccountFields.Mid60)
		if err != nil {
			return nil, err
		}
		c.fields = f
	}
	if opts.FallbackSeed != nil {
		raw := copyBytes(opts.FallbackSeed)
		if len(raw) != 384 && len(raw) != 512 {
			return nil, fmt.Errorf("classic: fallback seed must be 384 bytes, got %d", len(raw))
		}
		c.fallback = raw[:384]
	}
	return c, nil
}

// HasAccountMaterial reports whether direct account material or decoded fields are bound.
func (c *ClassicSeedContext) HasAccountMaterial() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.material != nil || c.fields != nil
}

// FallbackSeed returns a copy of the configured fallback seed, if any.
func (c *ClassicSeedContext) FallbackSeed() []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return copyBytes(c.fallback)
}

// SetFallbackSeed binds an explicit 384-byte (or 512-byte padded) fallback seed.
func (c *ClassicSeedContext) SetFallbackSeed(seed []byte) error {
	if len(seed) != 384 && len(seed) != 512 {
		return fmt.Errorf("classic: fallback seed must be 384 bytes, got %d", len(seed))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fallback = copyBytes(seed[:384])
	return nil
}

// SetAccountFields binds direct (x16, C384, mid60) account fields derived from h3.
func (c *ClassicSeedContext) SetAccountFields(x16, context384, mid60 []byte) error {
	f, err := validateAccountFields(x16, context384, mid60)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fields = f
	return nil
}

// SetAccountMaterial binds direct IC-Info.sids account material.
func (c *ClassicSeedContext) SetAccountMaterial(sids []byte, androidID string, mid60 []byte) error {
	m, err := validateAccountMaterial(sids, androidID, mid60)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.material = m
	return nil
}

// BindSubKeyBag decrypts subKeyBag and binds its h3 record2 fields; returns whether full.
func (c *ClassicSeedContext) BindSubKeyBag(subkeybag, sbsyncPlain []byte, dsid uint64, mid18 []byte, androidID string, mid60 []byte) (bool, error) {
	result, err := decryptSubKeyBag(subkeybag, sbsyncPlain, dsid, mid18)
	if err != nil {
		return false, err
	}
	fields, err := deriveH3AccountFields(result.H3, androidID)
	if err != nil {
		return false, err
	}
	if fields == nil {
		return false, nil
	}
	if err := c.SetAccountFields(fields.X16, fields.C384, mid60); err != nil {
		return false, err
	}
	return true, nil
}

func seedCacheKey(prefix string, parts ...[]byte) string {
	h := sha256.New()
	h.Write([]byte(prefix))
	var lenBuf [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(p)))
		h.Write(lenBuf[:])
		h.Write(p)
	}
	return string(h.Sum(nil))
}

func seedMetaKey(meta10, meta18 uint64) []byte {
	var b [16]byte
	binary.BigEndian.PutUint64(b[0:8], meta10)
	binary.BigEndian.PutUint64(b[8:16], meta18)
	return b[:]
}

// ResolveSeed returns the 384-byte seed for sinf2, preferring dynamic derivation.
// It returns (nil, nil) when no material or fallback seed is configured.
func (c *ClassicSeedContext) ResolveSeed(sinf2 []byte) ([]byte, error) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	fields := c.fields
	material := c.material
	fallback := c.fallback
	c.mu.Unlock()
	if fields != nil {
		meta10, meta18, err := parseSinf2Metadata(sinf2)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		h.Write(fields.x16)
		h.Write(fields.c384)
		h.Write(fields.mid60)
		key := seedCacheKey("fields", h.Sum(nil), seedMetaKey(meta10, meta18))
		c.mu.Lock()
		cached := c.cache[key]
		c.mu.Unlock()
		if cached != nil {
			return copyBytes(cached), nil
		}
		seed, err := deriveSeed(fields.x16, fields.c384, fields.mid60, meta10, meta18)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.cache == nil || len(c.cache) >= maxSeedCacheSize {
			c.cache = map[string][]byte{}
		}
		c.cache[key] = copyBytes(seed)
		c.mu.Unlock()
		return seed, nil
	}
	if material != nil {
		meta10, meta18, err := parseSinf2Metadata(sinf2)
		if err != nil {
			return nil, err
		}
		mh := sha256.Sum256(material.SIDS)
		mkey := seedCacheKey("material-fields", mh[:], []byte(material.AndroidID))
		c.mu.Lock()
		derived := c.materialCache[mkey]
		c.mu.Unlock()
		if derived == nil {
			x16, c384, err := deriveAccountFields(material.SIDS, material.AndroidID)
			if err != nil {
				return nil, err
			}
			derived = &seedFields{x16: x16, c384: c384}
			c.mu.Lock()
			if c.materialCache == nil {
				c.materialCache = map[string]*seedFields{}
			}
			c.materialCache[mkey] = derived
			c.mu.Unlock()
		}
		key := seedCacheKey("sids", mh[:], []byte(material.AndroidID), sha256Bytes(material.Mid60), seedMetaKey(meta10, meta18))
		c.mu.Lock()
		cached := c.cache[key]
		c.mu.Unlock()
		if cached != nil {
			return copyBytes(cached), nil
		}
		seed, err := deriveSeed(derived.x16, derived.c384, material.Mid60, meta10, meta18)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.cache == nil || len(c.cache) >= maxSeedCacheSize {
			c.cache = map[string][]byte{}
		}
		c.cache[key] = copyBytes(seed)
		c.mu.Unlock()
		return seed, nil
	}
	return copyBytes(fallback), nil
}

func sha256Bytes(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func bigIntLow64(v *big.Int) uint64 {
	if v == nil || v.Sign() == 0 {
		return 0
	}
	raw := v.Bytes()
	if len(raw) > 8 {
		raw = raw[len(raw)-8:]
	}
	var pad [8]byte
	copy(pad[8-len(raw):], raw)
	return binary.BigEndian.Uint64(pad[:])
}

// ParseSinf2Metadata returns (meta10_raw, meta18_raw) from a Classic sinf2 payload.
func parseSinf2Metadata(sinf2 []byte) (uint64, uint64, error) {
	data := sinf2
	pos, _, _ := findSinfBlock(data)
	if pos < 0 {
		pos = bytes.Index(data, sinfBlockTag)
	}
	if pos < 0 || pos+16 > len(data) {
		return 0, 0, errors.New("classic: sinf2 does not contain the 04 82 01 5c block")
	}
	keyID := binary.BigEndian.Uint32(data[pos+12 : pos+16])
	isPKCS7, _, userID, _ := parseSinf2DERMetadata(data)
	var uid uint64
	if isPKCS7 {
		if userID == nil {
			return 0, 0, errors.New("classic: sinf2 PKCS#7 metadata is missing the user id integer")
		}
		uid = bigIntLow64(userID)
	} else {
		if userID != nil {
			uid = bigIntLow64(userID)
		} else {
			values := map[uint64]bool{}
			fourccs := [][]byte{[]byte("avc1"), []byte("mp4a"), []byte("c608"), []byte("tx3g")}
			for i := 0; i+6 <= len(data); i++ {
				for _, fc := range fourccs {
					if !bytes.HasPrefix(data[i:], fc) || i+4 >= len(data) || data[i+4] != 0x02 {
						continue
					}
					n := int(data[i+5])
					if n < 1 || n > 8 || i+6+n > len(data) {
						continue
					}
					var pad [8]byte
					copy(pad[8-n:], data[i+6:i+6+n])
					values[binary.BigEndian.Uint64(pad[:])] = true
					break
				}
			}
			if len(values) != 1 {
				return 0, 0, fmt.Errorf("classic: sinf2 must carry one track metadata user id integer, found %d distinct values", len(values))
			}
			for v := range values {
				uid = v
			}
		}
	}
	return uint64(keyID) ^ descriptorMetaMask, uid ^ descriptorMetaMask, nil
}

// DeriveSeedForAccountFields derives the 384-byte seed from decoded account fields.
func deriveSeedForAccountFields(x16, context384, mid60, sinf2 []byte) ([]byte, error) {
	f, err := validateAccountFields(x16, context384, mid60)
	if err != nil {
		return nil, err
	}
	meta10, meta18, err := parseSinf2Metadata(sinf2)
	if err != nil {
		return nil, err
	}
	return deriveSeed(f.x16, f.c384, f.mid60, meta10, meta18)
}

// DeriveSeedForSinf2 derives the 384-byte seed from an IC-Info.sids snapshot and sinf2 bytes.
func deriveSeedForSinf2(sids []byte, androidID string, mid60, sinf2 []byte) ([]byte, error) {
	if len(mid60) != 60 {
		return nil, fmt.Errorf("classic: mid60 must be 60 bytes, got %d", len(mid60))
	}
	x16, c384, err := deriveAccountFields(sids, androidID)
	if err != nil {
		return nil, err
	}
	return deriveSeedForAccountFields(x16, c384, mid60, sinf2)
}

// ReadMediaD80File reads and validates a 384-byte seed file.
func ReadMediaD80File(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) != 384 && len(raw) != 512 {
		return nil, fmt.Errorf("classic: media d80 seed must be 384 bytes, got %d", len(raw))
	}
	return copyBytes(raw[:384]), nil
}
