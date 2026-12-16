// Package sbsync implements pure-Go 708-byte sbsync packet generation,
// decryption, and subPlaybackDispatch plist helpers.
package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	SyncTypeTrack uint32 = 302
	SyncTypeLease uint32 = 308

	PacketLen             = 708
	PlaintextLen          = 672
	bootstrapPacketLen    = 628
	bootstrapPlaintextLen = 592
	fsiExpiryWindowSecond = 30 * 86400
	provBlobDefaultLen    = 103
)

var (
	Header4B = [4]byte{0x04, 0x02, 0x00, 0x01}

	macKeyMask20B = [20]byte{
		0x29, 0x8b, 0x81, 0xfb, 0xf2, 0x21, 0x8c, 0xfd, 0xf4, 0xda,
		0xfd, 0x4f, 0x09, 0x99, 0x0e, 0xa5, 0xc6, 0x7a, 0x26, 0xc1,
	}
	wb3MasterKey = [16]byte{
		0x7a, 0x95, 0x7c, 0x7b, 0xca, 0x06, 0xe4, 0x62,
		0x2d, 0x6c, 0xea, 0xaa, 0xc9, 0x39, 0xc6, 0x90,
	}
	innerIV16B = [16]byte{
		0x26, 0xec, 0x5a, 0xf1, 0x2f, 0x71, 0xab, 0x6a,
		0xd2, 0x94, 0x3e, 0xae, 0x68, 0x4d, 0xd8, 0xc3,
	}
	tlv2Const42 = [4]byte{0x00, 0x00, 0x00, 0x42}
	tlv3Const0  = [4]byte{0x00, 0x00, 0x00, 0x00}
	tlv4Version = [4]byte{0x01, 0x49, 0x00, 0x00}
	tlv12Const  = [16]byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	tlv13Const  = [12]byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x05, 0x00, 0x00, 0x02}

	bootstrapTLV10 = [17]byte{0x00, 0x00, 0x00, 0x00, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	bootstrapTLV13 = [4]byte{0, 0, 0, 0}
)

type tlvSpec struct {
	name        string
	tag         [8]byte
	paddedLen   int
	defaultVLen int
}

var tlvSpecs = [14]tlvSpec{
	{"sync_type", [8]byte{0x0f, 0xce, 0x65, 0x14, 0xf2, 0xff, 0x48, 0x60}, 16, 4},
	{"dsid", [8]byte{0x8e, 0x33, 0x8e, 0xd8, 0xf2, 0x5c, 0x1c, 0xa1}, 16, 8},
	{"const_42", [8]byte{0x5f, 0xca, 0xc2, 0xce, 0x0b, 0x03, 0xac, 0x4a}, 16, 4},
	{"const_0", [8]byte{0x31, 0xae, 0xc4, 0x9c, 0x4e, 0x24, 0xb1, 0x22}, 16, 4},
	{"version_0149", [8]byte{0x99, 0x1c, 0xf0, 0x4a, 0xdd, 0xdb, 0x79, 0x3e}, 16, 4},
	{"unix_ts", [8]byte{0x19, 0x12, 0x44, 0xa8, 0x20, 0x46, 0x60, 0x3d}, 16, 8},
	{"in_payload_60", [8]byte{0x7c, 0xec, 0x55, 0x8d, 0x74, 0x1c, 0xf3, 0xf5}, 64, 60},
	{"nonce_4b", [8]byte{0x2c, 0x23, 0xca, 0xc3, 0xac, 0x54, 0x1d, 0x05}, 16, 4},
	{"token_48b", [8]byte{0x9c, 0x89, 0xd5, 0x89, 0x22, 0x4c, 0x9b, 0x38}, 64, 48},
	{"field_16b", [8]byte{0x55, 0x81, 0xca, 0xa1, 0xd0, 0xa8, 0x45, 0xb3}, 32, 16},
	{"prov_blob_103", [8]byte{0x8a, 0xe0, 0x76, 0xc3, 0xbc, 0xdf, 0xd5, 0xd8}, 112, 103},
	{"fsi_expiry", [8]byte{0x38, 0xed, 0x59, 0x84, 0xca, 0x76, 0x52, 0x9d}, 16, 8},
	{"const_16b", [8]byte{0xc4, 0x82, 0x73, 0x00, 0x0e, 0x5f, 0x48, 0x95}, 32, 16},
	{"const_12b", [8]byte{0xbd, 0xc3, 0x67, 0x84, 0x3c, 0xf5, 0x68, 0x53}, 16, 12},
}

// MachineID18FromGUID extracts the 18-byte machine ID from the 36-hex first segment of a GUID.
func MachineID18FromGUID(guid string) ([]byte, error) {
	trimmed := strings.TrimSpace(guid)
	if trimmed == "" {
		return nil, errors.New("sbsync: guid must be non-empty")
	}
	first, _, _ := strings.Cut(trimmed, ".")
	if len(first) != 36 {
		return nil, fmt.Errorf("sbsync: guid first segment must be 36 hex chars, got %d", len(first))
	}
	raw, err := hex.DecodeString(first)
	if err != nil {
		return nil, fmt.Errorf("sbsync: invalid hex in guid first segment: %w", err)
	}
	if len(raw) != 18 {
		return nil, fmt.Errorf("sbsync: machine_id18 must be 18 bytes, got %d", len(raw))
	}
	return raw, nil
}

// DeriveKeys computes H20, MAC key (20B), and AES-128 session key (16B).
func deriveSBSyncKeys(context12 []byte, dsid uint64, machineID18 []byte) (h20 [20]byte, macKey [20]byte, rawK16 [16]byte, err error) {
	if len(context12) != 12 || len(machineID18) != 18 {
		return h20, macKey, rawK16, errors.New("sbsync: context must be 12B and machineID18 must be 18B")
	}
	var msg42 [42]byte
	copy(msg42[0:4], Header4B[:])
	copy(msg42[4:22], machineID18)
	binary.BigEndian.PutUint64(msg42[22:30], dsid)
	copy(msg42[30:42], context12)

	h20 = sha1.Sum(msg42[:])
	for i := 0; i < 20; i++ {
		macKey[i] = h20[i] ^ macKeyMask20B[i]
	}
	blk, err := aes.NewCipher(wb3MasterKey[:])
	if err != nil {
		return h20, macKey, rawK16, err
	}
	blk.Encrypt(rawK16[:], h20[:16])
	return h20, macKey, rawK16, nil
}

// Options holds optional overrides for deterministic Generate calls.
type SBSyncOptions struct {
	Context   []byte
	Timestamp int64 // 0 -> time.Now().Unix()
	Nonce4    []byte
	TLV8      []byte
	TLV9      []byte
	TLV10     []byte
	TLV11     []byte
	TLV12     []byte
	TLV13     []byte
	TLVPads   [][]byte
	Rand      io.Reader
	Bootstrap bool
}

func randBytes(r io.Reader, n int) ([]byte, error) {
	if r == nil {
		r = rand.Reader
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

// GenerateSBSync creates a 708-byte sbsync packet (or a 628-byte bootstrap
// packet when opts.Bootstrap is set) bound to dsid, syncType, 60-byte profile
// data (in60), and 18-byte machine ID.
func GenerateSBSync(dsid uint64, syncType uint32, in60, machineID18 []byte, opts *SBSyncOptions) ([]byte, error) {
	if len(in60) != 60 {
		return nil, fmt.Errorf("sbsync: in60 must be 60 bytes, got %d", len(in60))
	}
	if len(machineID18) != 18 {
		return nil, fmt.Errorf("sbsync: machineID18 must be 18 bytes, got %d", len(machineID18))
	}
	var o SBSyncOptions
	if opts != nil {
		o = *opts
	}
	r := o.Rand
	if r == nil {
		r = rand.Reader
	}

	ctx := o.Context
	var err error
	if ctx == nil {
		if ctx, err = randBytes(r, 12); err != nil {
			return nil, err
		}
	}
	if len(ctx) != 12 {
		return nil, fmt.Errorf("sbsync: context must be 12 bytes, got %d", len(ctx))
	}

	ts := o.Timestamp
	if ts == 0 {
		ts = time.Now().Unix()
	}
	n4 := o.Nonce4
	if n4 == nil {
		if n4, err = randBytes(r, 4); err != nil {
			return nil, err
		}
	}
	t8 := o.TLV8
	if t8 == nil {
		if t8, err = randBytes(r, 48); err != nil {
			return nil, err
		}
	}
	var t9, t10, t11, t12, t13 []byte
	if o.Bootstrap {
		t9 = make([]byte, 16)
		t10 = bootstrapTLV10[:]
		t11 = make([]byte, 8)
		t12 = tlv12Const[:]
		t13 = bootstrapTLV13[:]
	} else {
		t9 = o.TLV9
		if t9 == nil {
			t9 = make([]byte, 16)
			binary.BigEndian.PutUint64(t9[8:16], uint64(ts))
		}
		t10 = o.TLV10
		if t10 == nil {
			if t10, err = randBytes(r, provBlobDefaultLen); err != nil {
				return nil, err
			}
		}
		t11 = o.TLV11
		if t11 == nil {
			exp := ts + fsiExpiryWindowSecond
			if syncType == 303 {
				exp = ts
			}
			t11 = make([]byte, 8)
			binary.BigEndian.PutUint64(t11, uint64(exp))
		}
		t12 = o.TLV12
		if t12 == nil {
			t12 = tlv12Const[:]
		}
		t13 = o.TLV13
		if t13 == nil {
			t13 = tlv13Const[:]
		}
	}
	if len(n4) != 4 || len(t8) != 48 || len(t9) != 16 || len(t10) == 0 || len(t10) > 112 || len(t11) != 8 || len(t12) != 16 || len(t13) < 1 || len(t13) > 16 {
		return nil, errors.New("sbsync: invalid TLV field lengths")
	}

	var syncBuf [4]byte
	binary.BigEndian.PutUint32(syncBuf[:], syncType)
	var dsidBuf [8]byte
	binary.BigEndian.PutUint64(dsidBuf[:], dsid)
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(ts))

	values := [14][]byte{
		syncBuf[:],
		dsidBuf[:],
		tlv2Const42[:],
		tlv3Const0[:],
		tlv4Version[:],
		tsBuf[:],
		in60,
		n4,
		t8,
		t9,
		t10,
		t11,
		t12,
		t13,
	}
	if o.TLVPads != nil && len(o.TLVPads) != 14 {
		return nil, fmt.Errorf("sbsync: TLVPads must have 14 entries, got %d", len(o.TLVPads))
	}

	plainCap := PlaintextLen
	if o.Bootstrap {
		plainCap = bootstrapPlaintextLen
	}
	plain := make([]byte, 0, plainCap)
	for i, spec := range tlvSpecs {
		val := values[i]
		paddedLen := spec.paddedLen
		if o.Bootstrap && i == 10 {
			paddedLen = 32
		}
		padLen := paddedLen - len(val)
		if padLen < 0 {
			return nil, fmt.Errorf("sbsync: TLV #%d value len %d exceeds padded len %d", i, len(val), paddedLen)
		}
		var pad []byte
		if o.TLVPads != nil {
			pad = o.TLVPads[i]
			if len(pad) != padLen {
				return nil, fmt.Errorf("sbsync: TLV #%d pad len %d != %d", i, len(pad), padLen)
			}
		} else if padLen > 0 {
			if pad, err = randBytes(r, padLen); err != nil {
				return nil, err
			}
		}
		var hdr [16]byte
		copy(hdr[0:8], spec.tag[:])
		binary.BigEndian.PutUint32(hdr[8:12], uint32(paddedLen))
		binary.BigEndian.PutUint32(hdr[12:16], uint32(len(val)))
		plain = append(plain, hdr[:]...)
		plain = append(plain, val...)
		plain = append(plain, pad...)
	}
	if len(plain) != plainCap {
		return nil, fmt.Errorf("sbsync: internal plaintext length %d != %d", len(plain), plainCap)
	}

	_, macKey, rawK16, err := deriveSBSyncKeys(ctx, dsid, machineID18)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(rawK16[:])
	if err != nil {
		return nil, err
	}
	ct := make([]byte, len(plain))
	cipher.NewCBCEncrypter(blk, innerIV16B[:]).CryptBlocks(ct, plain)

	pktLen := 4 + 12 + len(plain) + 20
	pkt := make([]byte, pktLen)
	copy(pkt[0:4], Header4B[:])
	copy(pkt[4:16], ctx)
	copy(pkt[16:16+len(ct)], ct)
	mac := hmac.New(sha1.New, macKey[:])
	mac.Write(pkt[:pktLen-20])
	copy(pkt[pktLen-20:], mac.Sum(nil))
	return pkt, nil
}

// DecodedTLV is one parsed TLV entry from a decrypted sbsync plaintext.
type decodedSBSyncTLV struct {
	Index         int
	Name          string
	TagOK         bool
	PlenOK        bool
	VlenDefaultOK bool
	Value         []byte
	Pad           []byte
}

// DecodedSBSyncPacket holds the result of sbsync decryption.
type DecodedSBSyncPacket struct {
	HeaderOK  bool
	MACOK     bool
	Bootstrap bool
	Context   []byte
	H20       [20]byte
	MACKey    [20]byte
	RawK16    [16]byte
	Plain672  []byte
	Plaintext []byte
	TLVs      []decodedSBSyncTLV
}

// DecryptSBSync verifies the HMAC-SHA1 and decrypts a 628-byte bootstrap or
// 708-byte sbsync packet.
func DecryptSBSync(pkt []byte, dsid uint64, machineID18 []byte) (*DecodedSBSyncPacket, error) {
	var plainLen, pktLen int
	var bootstrap bool
	switch len(pkt) {
	case bootstrapPacketLen:
		plainLen, bootstrap = bootstrapPlaintextLen, true
	case PacketLen:
		plainLen = PlaintextLen
	default:
		return nil, fmt.Errorf("sbsync: packet must be 628 or 708 bytes, got %d", len(pkt))
	}
	pktLen = len(pkt)
	ctx := append([]byte(nil), pkt[4:16]...)
	h20, macKey, rawK16, err := deriveSBSyncKeys(ctx, dsid, machineID18)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha1.New, macKey[:])
	mac.Write(pkt[:pktLen-20])
	macOK := hmac.Equal(mac.Sum(nil), pkt[pktLen-20:])

	blk, err := aes.NewCipher(rawK16[:])
	if err != nil {
		return nil, err
	}
	plain := make([]byte, plainLen)
	cipher.NewCBCDecrypter(blk, innerIV16B[:]).CryptBlocks(plain, pkt[16:16+plainLen])

	tlvs, err := parsePlaintext(plain, bootstrap)
	if err != nil && macOK {
		return nil, err
	}
	return &DecodedSBSyncPacket{
		HeaderOK:  bytes.Equal(pkt[:4], Header4B[:]),
		MACOK:     macOK,
		Bootstrap: bootstrap,
		Context:   ctx,
		H20:       h20,
		MACKey:    macKey,
		RawK16:    rawK16,
		Plain672:  plain,
		Plaintext: plain,
		TLVs:      tlvs,
	}, nil
}

func decryptSBSync(pkt []byte, dsid uint64, machineID18 []byte) (*DecodedSBSyncPacket, error) {
	return DecryptSBSync(pkt, dsid, machineID18)
}

func parsePlaintext(plain []byte, bootstrap bool) ([]decodedSBSyncTLV, error) {
	wantLen := PlaintextLen
	if bootstrap {
		wantLen = bootstrapPlaintextLen
	}
	if len(plain) != wantLen {
		return nil, fmt.Errorf("sbsync: plaintext must be %d bytes", wantLen)
	}
	out := make([]decodedSBSyncTLV, 0, len(tlvSpecs))
	off := 0
	for i, spec := range tlvSpecs {
		if off+16 > wantLen {
			return nil, fmt.Errorf("sbsync: TLV #%d truncated", i)
		}
		tag := plain[off : off+8]
		plen := int(binary.BigEndian.Uint32(plain[off+8 : off+12]))
		vlen := int(binary.BigEndian.Uint32(plain[off+12 : off+16]))
		if vlen > plen || off+16+plen > wantLen {
			return nil, fmt.Errorf("sbsync: TLV #%d invalid plen=%d vlen=%d", i, plen, vlen)
		}
		expPlen := spec.paddedLen
		if bootstrap && i == 10 {
			expPlen = 32
		}
		expVlen := spec.defaultVLen
		if bootstrap {
			if i == 10 {
				expVlen = len(bootstrapTLV10)
			} else if i == 13 {
				expVlen = len(bootstrapTLV13)
			}
		}
		out = append(out, decodedSBSyncTLV{
			Index:         i,
			Name:          spec.name,
			TagOK:         bytes.Equal(tag, spec.tag[:]),
			PlenOK:        plen == expPlen,
			VlenDefaultOK: vlen == expVlen,
			Value:         append([]byte(nil), plain[off+16:off+16+vlen]...),
			Pad:           append([]byte(nil), plain[off+16+vlen:off+16+plen]...),
		})
		off += 16 + plen
	}
	if off != wantLen {
		return nil, fmt.Errorf("sbsync: trailing bytes at offset %d", off)
	}
	return out, nil
}

func parsePlaintext672(plain []byte) ([]decodedSBSyncTLV, error) {
	return parsePlaintext(plain, false)
}
