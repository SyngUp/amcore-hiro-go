package fairplay

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

var (
	extAuthKey = [16]byte{
		0xf7, 0x15, 0xc8, 0xfe, 0xbb, 0x21, 0x24, 0x3c, 0x64, 0xc4, 0x56, 0x13, 0xcf, 0x92, 0x42, 0xd5,
	}
	extAuthIV = [16]byte{
		0x3a, 0x27, 0xb2, 0x0f, 0xcb, 0x62, 0x67, 0x5a, 0xf4, 0x9a, 0x43, 0xa8, 0x79, 0x17, 0x8f, 0x67,
	}
	extAuthConst8 = [8]byte{0x0a, 0x0e, 0x00, 0x00, 0x00, 0x00, 0x00, 0x06}
)

// BuildExtDeviceAuthBody builds the 80-byte encrypted ExtDeviceAuthBlock[8:88] body.
func BuildExtDeviceAuthBody(certDER []byte, nonce16, tail32 []byte, rng io.Reader) ([]byte, error) {
	leaf, err := SelectLeafCert(certDER)
	if err != nil {
		return nil, err
	}
	if nonce16 == nil {
		if nonce16, err = fillRandom(rng, 16); err != nil {
			return nil, err
		}
	}
	if tail32 == nil {
		if tail32, err = fillRandom(rng, 32); err != nil {
			return nil, err
		}
	}
	if len(nonce16) != 16 {
		return nil, fmt.Errorf("kotone: nonce16 must be 16 bytes, got %d", len(nonce16))
	}
	if len(tail32) != 32 {
		return nil, fmt.Errorf("kotone: tail32 must be 32 bytes, got %d", len(tail32))
	}

	var pt80 [80]byte
	copy(pt80[0:16], nonce16)
	copy(pt80[16:24], extAuthConst8[:])
	copy(pt80[24:44], leaf.SHA1[:])
	binary.BigEndian.PutUint32(pt80[44:48], 32)
	copy(pt80[48:80], tail32)
	return aesCBCEncrypt(extAuthKey[:], extAuthIV[:], pt80[:])
}

// VerifyExtDeviceAuthBody decrypts and validates an 80-byte ExtDeviceAuthBlock body.
func VerifyExtDeviceAuthBody(body80 []byte, expectedCertDER []byte) error {
	if len(body80) != 80 {
		return fmt.Errorf("kotone: ExtDeviceAuthBlock body must be 80 bytes, got %d", len(body80))
	}
	pt80, err := aesCBCDecrypt(extAuthKey[:], extAuthIV[:], body80)
	if err != nil {
		return err
	}
	if !bytes.Equal(pt80[16:24], extAuthConst8[:]) {
		return fmt.Errorf("kotone: ExtDeviceAuthBlock const8 mismatch")
	}
	if binary.BigEndian.Uint32(pt80[44:48]) != 32 {
		return fmt.Errorf("kotone: ExtDeviceAuthBlock tail_len != 32")
	}
	if len(expectedCertDER) > 0 {
		leaf, err := SelectLeafCert(expectedCertDER)
		if err != nil {
			return err
		}
		if !bytes.Equal(pt80[24:44], leaf.SHA1[:]) {
			return fmt.Errorf("kotone: ExtDeviceAuthBlock certHash mismatch")
		}
	}
	return nil
}

func randByte(r io.Reader) (byte, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func sampleSemanticPadLen(vlen int, r io.Reader) (int, error) {
	b, err := randByte(r)
	if err != nil {
		return 0, err
	}
	extraBlocks := int(b % 12)
	basePad := 16 - (vlen % 16)
	return basePad + 16*extraBlocks, nil
}

func sampleGapDecoys(r io.Reader) ([]PaddingBlockSpec, error) {
	b, err := randByte(r)
	if err != nil {
		return nil, err
	}
	budgetBlocks := int(b % 25)
	if budgetBlocks < 2 {
		return nil, nil
	}
	remByte, err := randByte(r)
	if err != nil {
		return nil, err
	}
	rem := int(remByte % 16)
	remBlocks := budgetBlocks
	var out []PaddingBlockSpec
	for remBlocks >= 2 {
		maxBody := remBlocks - 1
		var totalBlocks int
		if remBlocks <= 3 {
			totalBlocks = maxBody
		} else {
			rb, err := randByte(r)
			if err != nil {
				return nil, err
			}
			k := 1 + int(rb)%maxBody
			if remBlocks-(1+k) == 1 {
				k = maxBody
			}
			totalBlocks = k
		}
		vb, err := randByte(r)
		if err != nil {
			return nil, err
		}
		vlenBlocks := int(vb) % totalBlocks
		out = append(out, PaddingBlockSpec{
			Total: totalBlocks * 16,
			VLen:  vlenBlocks*16 + rem,
		})
		remBlocks -= 1 + totalBlocks
	}
	return out, nil
}

// SampleDefaultLayout builds a realistic StreamLayout for all 19 semantic TLLVs + 20 gaps.
func SampleDefaultLayout(keyURILen int, r io.Reader) (*StreamLayout, error) {
	semVLens := [19]int{
		20, keyURILen, 0, // overwritten below
	}
	semVLens = [19]int{
		20,        // 00 SecurityLevelReport
		16,        // 01 AntiReplaySeed
		keyURILen, // 02 AssetID
		8,         // 03 TransactionID
		4,         // 04 ProtocolVersionUsed
		4,         // 05 ProtocolVersionsSupported
		16,        // 06 ExtClientVersion
		88,        // 07 ExtDeviceAuthBlock
		64,        // 08 ReturnRequest (3 fixed + 5 decoys)
		8,         // 09 StreamingIndicator
		8,         // 10 ExtBuildCapability
		16,        // 11 MediaPlaybackState
		8,         // 12 ExtSessionNonce
		40,        // 13 OfflineSync
		16,        // 14 ClientCapabilities
		16,        // 15 DeviceInfo
		16,        // 16 SessionKeyR1Integrity
		112,       // 17 SessionKeyR1
		21,        // 18 R2
	}
	semanticTotals := make(map[uint64]int, 19)
	gapsBefore := make([][]PaddingBlockSpec, 19)
	var tailGap []PaddingBlockSpec
	padsBeforeRR := 0

	for idx, tag := range AllSemanticTags {
		vl := semVLens[idx]
		padLen, err := sampleSemanticPadLen(vl, r)
		if err != nil {
			return nil, err
		}
		semanticTotals[tag] = vl + padLen
		gapPads, err := sampleGapDecoys(r)
		if err != nil {
			return nil, err
		}
		if idx == 7 {
			for padsBeforeRR+len(gapPads) < 5 {
				more, err := sampleGapDecoys(r)
				if err != nil {
					return nil, err
				}
				if len(more) == 0 {
					rb, err := randByte(r)
					if err != nil {
						return nil, err
					}
					more = []PaddingBlockSpec{{Total: 32, VLen: int(rb % 16)}}
				}
				gapPads = append(gapPads, more...)
			}
		}
		if idx < 18 {
			gapsBefore[idx+1] = gapPads
		} else {
			tailGap = gapPads
		}
		if idx < 8 {
			padsBeforeRR += len(gapPads)
		}
	}
	return &StreamLayout{
		SemanticTotals:          semanticTotals,
		GapsBefore:              gapsBefore,
		TailGap:                 tailGap,
		ReturnRequestDecoyCount: 5,
	}, nil
}
