package mp4

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"

	"github.com/SyngUp/amcore-hiro-go/internal/aescbc"
)

const (
	cbc1StackBufSize     = 4096
	maxCBC1PooledBufSize = 4 << 20
)

var cbc1ScratchPool = sync.Pool{}

func acquireCBC1Scratch(n int) (*[]byte, []byte) {
	if p, ok := cbc1ScratchPool.Get().(*[]byte); ok {
		if cap(*p) >= n {
			return p, (*p)[:n]
		}
		*p = make([]byte, n)
		return p, *p
	}
	b := make([]byte, n)
	return &b, b
}

func releaseCBC1Scratch(p *[]byte) {
	if p != nil && cap(*p) <= maxCBC1PooledBufSize {
		cbc1ScratchPool.Put(p)
	}
}

// CBCSDecrypter decrypts ISO/IEC 23001-7 CBCS (AES-128-CBC with optional
// subsample clear/protected ranges and crypt:skip block patterns such as 1:9
// for FairPlay H.264/HEVC video).
type cbcsDecrypter struct {
	sched           aescbc.DecryptSchedule
	fallbackBlock   cipher.Block // non-nil only for non-16-byte AES keys (AES-192/256)
	defaultIV       [aescbc.IVSize]byte
	hasDefaultIV    bool
	cryptBlocks     int
	skipBlocks      int
	chainSubsamples bool // ISO/IEC 23001-7 §10.2 cbc1 continuous-chain compact-scatter
}

// FastPath reports that CBCSDecrypter uses hardware-accelerated AES-CBC.
func (d *cbcsDecrypter) FastPath() bool { return true }

// NewCBCSDecrypter creates an ISO/IEC 23001-7 §10.4.2 CBCS [SampleDecrypter].
// defaultIV may be empty, 8 bytes (zero-padded to 16), or 16 bytes.
// When cryptByteBlock == 0 or skipByteBlock == 0, full-region CBC is used with
// the IV reset at the start of every protected subsample range.
func NewCBCSDecrypter(key, defaultIV []byte, cryptByteBlock, skipByteBlock byte) (SampleDecrypter, error) {
	return newCBCSDecrypter(key, defaultIV, cryptByteBlock, skipByteBlock)
}

// NewSampleDecrypter constructs the matching ISO/IEC 23001-7 CBCS, CBC1, or
// CENC [SampleDecrypter] from the encryption parameters parsed out of an fMP4
// init segment.
func NewSampleDecrypter(enc InitEncryption, key []byte) (SampleDecrypter, error) {
	return NewSampleDecrypterWithIV(enc, key, nil)
}

// NewSampleDecrypterWithIV behaves like [NewSampleDecrypter], overriding the
// init segment's constant IV with contentIV when contentIV is non-empty (for
// example FairPlay CKC / ExtendedCK keys whose real content IV arrives out of
// band from the license response rather than the init tenc box).
func NewSampleDecrypterWithIV(enc InitEncryption, key, contentIV []byte) (SampleDecrypter, error) {
	defaultIV := enc.DefaultConstantIV
	overrideConstant := false
	if len(contentIV) > 0 {
		defaultIV = contentIV
		overrideConstant = enc.DefaultPerSampleIVSize == 0
	}
	var (
		dec SampleDecrypter
		err error
	)
	switch enc.Scheme {
	case "", "cbcs":
		dec, err = newCBCSDecrypter(key, defaultIV, enc.DefaultCryptByteBlock, enc.DefaultSkipByteBlock)
	case "cbc1":
		dec, err = newCBC1Decrypter(key, defaultIV)
	case "cenc":
		if len(defaultIV) > 0 {
			dec, err = NewCENCDecrypterWithDefaultIV(key, defaultIV)
		} else {
			dec, err = NewCENCDecrypter(key)
		}
	default:
		return nil, fmt.Errorf("mp4: unsupported encryption scheme %q", enc.Scheme)
	}
	if err != nil {
		return nil, err
	}
	if overrideConstant {
		return fixedContentIVDecrypter{dec: dec}, nil
	}
	return dec, nil
}

type fixedContentIVDecrypter struct {
	dec SampleDecrypter
}

func (d fixedContentIVDecrypter) DecryptSample(sample []byte, enc SampleEncryption) error {
	if len(enc.IV) > 0 {
		enc.IV = nil
	}
	return d.dec.DecryptSample(sample, enc)
}

func (d fixedContentIVDecrypter) FastPath() bool {
	if f, ok := d.dec.(interface{ FastPath() bool }); ok {
		return f.FastPath()
	}
	return false
}

func newCBCSDecrypter(key, defaultIV []byte, cryptByteBlock, skipByteBlock byte) (*cbcsDecrypter, error) {
	if len(defaultIV) != 0 && len(defaultIV) != 8 && len(defaultIV) != 16 {
		return nil, fmt.Errorf("mp4: cbcs default IV must be 0, 8, or 16 bytes, got %d", len(defaultIV))
	}
	d := &cbcsDecrypter{
		cryptBlocks: int(cryptByteBlock),
		skipBlocks:  int(skipByteBlock),
	}
	if len(key) == aescbc.KeySize {
		if err := d.sched.Init(key); err != nil {
			return nil, fmt.Errorf("mp4: cbcs key: %w", err)
		}
	} else {
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("mp4: cbcs key: %w", err)
		}
		d.fallbackBlock = block
	}
	if len(defaultIV) > 0 {
		copy(d.defaultIV[:], defaultIV)
		d.hasDefaultIV = true
	}
	return d, nil
}

// newCBC1Decrypter creates an ISO/IEC 23001-7 §10.2 cbc1 decrypter that chains
// AES-128-CBC continuously across subsample boundaries (compact-scatter).
func newCBC1Decrypter(key, defaultIV []byte) (*cbcsDecrypter, error) {
	d, err := newCBCSDecrypter(key, defaultIV, 0, 0)
	if err != nil {
		return nil, err
	}
	d.chainSubsamples = true
	return d, nil
}

// DecryptSample decrypts sample in place using CBCS subsample and pattern rules.
func (d *cbcsDecrypter) DecryptSample(sample []byte, enc SampleEncryption) error {
	if d.fallbackBlock != nil {
		return d.decryptSampleFallback(sample, enc)
	}
	var fullIV [aescbc.IVSize]byte
	if len(enc.IV) > 0 {
		if len(enc.IV) != 8 && len(enc.IV) != 16 {
			return fmt.Errorf("mp4: cbcs sample IV must be 8 or 16 bytes, got %d", len(enc.IV))
		}
		copy(fullIV[:], enc.IV)
	} else if d.hasDefaultIV {
		fullIV = d.defaultIV
	} else {
		return fmt.Errorf("mp4: cbcs sample IV must be 8 or 16 bytes, got 0")
	}

	if len(enc.SubSamples) == 0 {
		d.decryptRegion(sample, &fullIV)
		return nil
	}
	if d.chainSubsamples && d.cryptBlocks == 0 && d.skipBlocks == 0 && len(enc.SubSamples) > 1 {
		// ISO/IEC 23001-7 §10.2 cbc1: senc subsample ranges may split a 16-byte
		// CBC block across boundaries. Validate bounds first; when no block is
		// split across subsample boundaries, chain in place with zero copies.
		// Otherwise compact into a stack/pooled scratch buffer, decrypt as one
		// CBC chain, and scatter back so all clear regions stay byte-identical.
		cursor := 0
		totalProtected := 0
		hasUnaligned := false
		hasSplitBlock := false
		for _, sub := range enc.SubSamples {
			cursor += int(sub.BytesOfClearData)
			start := cursor
			size := int(sub.BytesOfProtectedData)
			cursor = start + size
			if start < 0 || size < 0 || cursor < start || cursor > len(sample) {
				return fmt.Errorf("mp4: cbcs subsample exceeds sample length (%d > %d)", cursor, len(sample))
			}
			if size > 0 {
				if hasUnaligned {
					hasSplitBlock = true
				} else if size&(aescbc.BlockSize-1) != 0 {
					hasUnaligned = true
				}
				totalProtected += size
			}
		}
		if totalProtected < aescbc.BlockSize {
			return nil
		}
		if !hasSplitBlock {
			chainIV := fullIV
			var nextIV [aescbc.IVSize]byte
			cursor = 0
			for _, sub := range enc.SubSamples {
				cursor += int(sub.BytesOfClearData)
				size := int(sub.BytesOfProtectedData)
				aligned := size &^ (aescbc.BlockSize - 1)
				if aligned > 0 {
					region := sample[cursor : cursor+aligned]
					copy(nextIV[:], region[aligned-aescbc.BlockSize:aligned])
					d.sched.DecryptBlocks(region, &chainIV)
					chainIV = nextIV
				}
				cursor += size
			}
			return nil
		}
		var stackBuf [cbc1StackBufSize]byte
		var pooled *[]byte
		var encrypted []byte
		if totalProtected <= len(stackBuf) {
			encrypted = stackBuf[:totalProtected]
		} else {
			pooled, encrypted = acquireCBC1Scratch(totalProtected)
		}
		off := 0
		cursor = 0
		for _, sub := range enc.SubSamples {
			cursor += int(sub.BytesOfClearData)
			size := int(sub.BytesOfProtectedData)
			if size > 0 {
				copy(encrypted[off:off+size], sample[cursor:cursor+size])
				off += size
			}
			cursor += size
		}
		aligned := totalProtected &^ (aescbc.BlockSize - 1)
		if aligned > 0 {
			d.sched.DecryptBlocks(encrypted[:aligned], &fullIV)
		}
		off = 0
		cursor = 0
		for _, sub := range enc.SubSamples {
			cursor += int(sub.BytesOfClearData)
			size := int(sub.BytesOfProtectedData)
			if size > 0 {
				copy(sample[cursor:cursor+size], encrypted[off:off+size])
				off += size
			}
			cursor += size
		}
		releaseCBC1Scratch(pooled)
		return nil
	}
	cursor := 0
	for _, sub := range enc.SubSamples {
		cursor += int(sub.BytesOfClearData)
		end := cursor + int(sub.BytesOfProtectedData)
		if cursor < 0 || end < cursor || end > len(sample) {
			return fmt.Errorf("mp4: cbcs subsample exceeds sample length (%d > %d)", end, len(sample))
		}
		if end > cursor {
			d.decryptRegion(sample[cursor:end], &fullIV)
		}
		cursor = end
	}
	return nil
}

func (d *cbcsDecrypter) decryptRegion(region []byte, iv *[aescbc.IVSize]byte) {
	if len(region) < aescbc.BlockSize {
		return
	}
	if d.cryptBlocks == 0 || d.skipBlocks == 0 {
		d.sched.DecryptBlocks(region, iv)
		return
	}
	d.sched.DecryptPattern(region, iv, d.cryptBlocks, d.skipBlocks)
}

func (d *cbcsDecrypter) decryptSampleFallback(sample []byte, enc SampleEncryption) error {
	var fullIV [aescbc.IVSize]byte
	if len(enc.IV) > 0 {
		if len(enc.IV) != 8 && len(enc.IV) != 16 {
			return fmt.Errorf("mp4: cbcs sample IV must be 8 or 16 bytes, got %d", len(enc.IV))
		}
		copy(fullIV[:], enc.IV)
	} else if d.hasDefaultIV {
		fullIV = d.defaultIV
	} else {
		return fmt.Errorf("mp4: cbcs sample IV must be 8 or 16 bytes, got 0")
	}

	if len(enc.SubSamples) == 0 {
		d.decryptRegionFallback(sample, fullIV)
		return nil
	}
	if d.chainSubsamples && d.cryptBlocks == 0 && d.skipBlocks == 0 && len(enc.SubSamples) > 1 {
		encrypted := make([]byte, 0, len(sample))
		cursor := 0
		for _, sub := range enc.SubSamples {
			cursor += int(sub.BytesOfClearData)
			start := cursor
			size := int(sub.BytesOfProtectedData)
			cursor = start + size
			if start < 0 || size < 0 || cursor < start || cursor > len(sample) {
				return fmt.Errorf("mp4: cbcs subsample exceeds sample length (%d > %d)", cursor, len(sample))
			}
			encrypted = append(encrypted, sample[start:cursor]...)
		}
		aligned := len(encrypted) &^ (aescbc.BlockSize - 1)
		if aligned > 0 {
			cipher.NewCBCDecrypter(d.fallbackBlock, fullIV[:]).CryptBlocks(encrypted[:aligned], encrypted[:aligned])
		}
		off := 0
		cursor = 0
		for _, sub := range enc.SubSamples {
			cursor += int(sub.BytesOfClearData)
			size := int(sub.BytesOfProtectedData)
			copy(sample[cursor:cursor+size], encrypted[off:off+size])
			off += size
			cursor += size
		}
		return nil
	}
	cursor := 0
	for _, sub := range enc.SubSamples {
		cursor += int(sub.BytesOfClearData)
		end := cursor + int(sub.BytesOfProtectedData)
		if cursor < 0 || end < cursor || end > len(sample) {
			return fmt.Errorf("mp4: cbcs subsample exceeds sample length (%d > %d)", end, len(sample))
		}
		if end > cursor {
			d.decryptRegionFallback(sample[cursor:end], fullIV)
		}
		cursor = end
	}
	return nil
}

func (d *cbcsDecrypter) decryptRegionFallback(region []byte, iv [aescbc.IVSize]byte) {
	if len(region) < aescbc.BlockSize {
		return
	}
	if d.cryptBlocks == 0 || d.skipBlocks == 0 {
		aligned := len(region) &^ (aescbc.BlockSize - 1)
		if aligned == 0 {
			return
		}
		cipher.NewCBCDecrypter(d.fallbackBlock, iv[:]).CryptBlocks(region[:aligned], region[:aligned])
		return
	}
	cryptBytes := d.cryptBlocks * aescbc.BlockSize
	patternBytes := (d.cryptBlocks + d.skipBlocks) * aescbc.BlockSize
	chainIV := iv
	var nextIV [aescbc.BlockSize]byte
	for idx := 0; idx < len(region); idx += patternBytes {
		cryptEnd := idx + cryptBytes
		if cryptEnd > len(region) {
			cryptEnd = len(region)
		}
		aligned := (cryptEnd - idx) &^ (aescbc.BlockSize - 1)
		if aligned == 0 {
			break
		}
		copy(nextIV[:], region[idx+aligned-aescbc.BlockSize:idx+aligned])
		cipher.NewCBCDecrypter(d.fallbackBlock, chainIV[:]).CryptBlocks(region[idx:idx+aligned], region[idx:idx+aligned])
		chainIV = nextIV
	}
}

// DecryptSegment decrypts all sequential (moof, mdat) fragments inside a single
// fMP4 media segment (supporting multi-moof CMAF/HLS segments) and returns the
// decrypted segment bytes with non-mdat boxes preserved intact.
func decryptSegment(segment []byte, encInfo InitEncryption, dec SampleDecrypter) ([]byte, error) {
	if dec == nil {
		return nil, errors.New("mp4: nil SampleDecrypter")
	}
	out := bytes.Clone(segment)
	var (
		offset    uint64
		moof      *mp4ff.MoofBox
		moofStart uint64
		fragCount int
		encsBuf   []SampleEncryption
		sampleBuf [][]byte
	)
	for int(offset) < len(out) {
		br := bytes.NewReader(out[offset:])
		hdr, err := mp4ff.DecodeHeader(br)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("mp4: decode segment box header at %d: %w", offset, err)
		}
		if hdr.Size < uint64(hdr.Hdrlen) || hdr.Size > uint64(len(out))-offset {
			return nil, fmt.Errorf("mp4: invalid segment box %s size %d at %d", hdr.Name, hdr.Size, offset)
		}
		boxEnd := offset + hdr.Size
		switch hdr.Name {
		case "moof":
			if moof != nil {
				return nil, fmt.Errorf("mp4: moof at %d missing matching mdat before next moof at %d", moofStart, offset)
			}
			box, err := mp4ff.DecodeBox(offset, bytes.NewReader(out[offset:boxEnd]))
			if err != nil {
				return nil, fmt.Errorf("mp4: decode moof at %d: %w", offset, err)
			}
			m, ok := box.(*mp4ff.MoofBox)
			if !ok {
				return nil, fmt.Errorf("mp4: expected moof box, got %T", box)
			}
			moof = m
			moofStart = offset
		case "mdat":
			if moof == nil {
				offset = boxEnd
				continue
			}
			fragCount++
			if err := parseCBCSMoofSenc(moof, encInfo); err != nil {
				return nil, err
			}
			mdatPayloadStart := int64(offset + uint64(hdr.Hdrlen))
			mdatPayload := out[offset+uint64(hdr.Hdrlen) : boxEnd]
			sampleBuf = sampleBuf[:0]
			var prevTrafEnd int64
			for trafIdx, traf := range moof.Trafs {
				isTargetTraf := encInfo.TrackID == 0 || traf.Tfhd == nil || traf.Tfhd.TrackID == 0 || traf.Tfhd.TrackID == encInfo.TrackID
				var defaultSampleSize uint32
				hasDefaultSampleSize := false
				hasBaseDataOffset := false
				defaultBaseIsMoof := false
				var baseDataOffset uint64
				if traf.Tfhd != nil {
					if traf.Tfhd.HasDefaultSampleSize() {
						defaultSampleSize = traf.Tfhd.DefaultSampleSize
						hasDefaultSampleSize = true
					}
					hasBaseDataOffset = traf.Tfhd.HasBaseDataOffset()
					if hasBaseDataOffset {
						baseDataOffset = traf.Tfhd.BaseDataOffset
					}
					defaultBaseIsMoof = traf.Tfhd.Flags&0x020000 != 0
				}
				if isTargetTraf && !hasDefaultSampleSize && encInfo.DefaultSampleSize > 0 {
					defaultSampleSize = encInfo.DefaultSampleSize
					hasDefaultSampleSize = true
				}
				var baseAbs int64
				var cursor int64
				switch {
				case hasBaseDataOffset:
					if baseDataOffset > uint64(len(out)) {
						return nil, fmt.Errorf("mp4: tfhd base data offset out of range (%d)", baseDataOffset)
					}
					baseAbs = int64(baseDataOffset)
					cursor = baseAbs - mdatPayloadStart
				case defaultBaseIsMoof:
					baseAbs = int64(moofStart)
					cursor = prevTrafEnd
				case trafIdx == 0:
					baseAbs = int64(moofStart)
					cursor = 0
				default:
					baseAbs = mdatPayloadStart + prevTrafEnd
					cursor = prevTrafEnd
				}
				for _, trun := range traf.Truns {
					if trun.HasDataOffset() {
						absOff := baseAbs + int64(trun.DataOffset)
						cursor = absOff - mdatPayloadStart
					}
					if cursor < 0 || cursor > int64(len(mdatPayload)) {
						return nil, fmt.Errorf("mp4: trun data offset outside mdat payload (%d)", cursor)
					}
					hasSampleSize := trun.HasSampleSize()
					if !hasSampleSize && !hasDefaultSampleSize && len(trun.Samples) > 0 {
						if !isTargetTraf {
							break
						}
						return nil, errors.New("mp4: trun missing sample size with no tfhd or trex default sample size")
					}
					for _, s := range trun.Samples {
						var sz uint32
						if hasSampleSize {
							sz = s.Size
						} else {
							sz = defaultSampleSize
						}
						end := cursor + int64(sz)
						if end < cursor || end > int64(len(mdatPayload)) {
							return nil, fmt.Errorf("mp4: sample overrun in mdat (%d > %d)", end, len(mdatPayload))
						}
						if isTargetTraf {
							sampleBuf = append(sampleBuf, mdatPayload[cursor:end])
						}
						cursor = end
					}
				}
				prevTrafEnd = cursor
			}
			encs, encrypted, err := extractCBCSFragmentEncryption(moof, len(sampleBuf), encInfo, encsBuf)
			if err != nil {
				return nil, err
			}
			encsBuf = encs
			if encrypted {
				for i, sample := range sampleBuf {
					var enc SampleEncryption
					if i < len(encs) {
						enc = encs[i]
					}
					if err := dec.DecryptSample(sample, enc); err != nil {
						return nil, err
					}
				}
			}
			moof = nil
		}
		offset = boxEnd
	}
	if moof != nil {
		return nil, fmt.Errorf("mp4: trailing moof at %d missing matching mdat", moofStart)
	}
	if fragCount == 0 {
		return nil, errors.New("mp4: segment needs both moof and mdat")
	}
	return out, nil
}

// parseCBCSMoofSenc parses unread senc boxes for CBCS video/segment decryption,
// including constant-IV CBCS tracks whose senc carries per-sample subsamples
// with ivSize == 0.
func parseCBCSMoofSenc(moof *mp4ff.MoofBox, encInfo InitEncryption) error {
	if moof == nil {
		return nil
	}
	for _, traf := range moof.Trafs {
		if ok, parsed := traf.ContainsSencBox(); ok && !parsed {
			desc := encInfo.DefaultSampleDescIndex
			if traf.Tfhd != nil && traf.Tfhd.HasSampleDescriptionIndex() {
				desc = int(traf.Tfhd.SampleDescriptionIndex)
			}
			if err := parseTrafSenc(traf, encInfo.perSampleIVSizeFor(desc), moof.StartPos); err != nil {
				return fmt.Errorf("mp4: parse senc: %w", err)
			}
		}
	}
	return nil
}

func extractCBCSFragmentEncryption(moof *mp4ff.MoofBox, sampleCount int, encInfo InitEncryption, dst []SampleEncryption) ([]SampleEncryption, bool, error) {
	if moof == nil || sampleCount == 0 {
		return nil, false, nil
	}
	encs := dst[:0]
	sawSenc := false
	for _, traf := range moof.Trafs {
		senc := trafSenc(traf)
		if senc == nil {
			continue
		}
		n := len(senc.IVs)
		if len(senc.SubSamples) > n {
			n = len(senc.SubSamples)
		}
		if n == 0 && encInfo.Scheme != "cenc" {
			continue
		}
		desc := encInfo.DefaultSampleDescIndex
		if traf.Tfhd != nil && traf.Tfhd.HasSampleDescriptionIndex() {
			desc = int(traf.Tfhd.SampleDescriptionIndex)
		}
		constIV := encInfo.constantIVFor(desc)
		sawSenc = true
		for i := 0; i < n; i++ {
			var e SampleEncryption
			if i < len(senc.IVs) {
				e.IV = senc.IVs[i]
			}
			if len(e.IV) == 0 && len(constIV) > 0 {
				e.IV = constIV
			}
			if i < len(senc.SubSamples) {
				e.SubSamples = senc.SubSamples[i]
			}
			encs = append(encs, e)
		}
	}
	if sawSenc {
		if len(encs) != sampleCount {
			return nil, false, fmt.Errorf("senc has %d entries for %d samples", len(encs), sampleCount)
		}
		return encs, true, nil
	}
	if encInfo.Scheme == "cenc" {
		desc := encInfo.DefaultSampleDescIndex
		if len(moof.Trafs) > 0 && moof.Trafs[0].Tfhd != nil && moof.Trafs[0].Tfhd.HasSampleDescriptionIndex() {
			desc = int(moof.Trafs[0].Tfhd.SampleDescriptionIndex)
		}
		if constIV := encInfo.constantIVFor(desc); len(constIV) > 0 {
			for range sampleCount {
				encs = append(encs, SampleEncryption{IV: constIV})
			}
			return encs, true, nil
		}
		return nil, false, nil
	}
	return nil, true, nil
}

// RebaseFragmentTimestamps subtracts baseDecodeTime from all moof/traf/tfdt
// baseMediaDecodeTime values and top-level sidx earliestPresentationTime values
// inside a single-track segment (clamping at 0). When baseDecodeTime is nil,
// the first tfdt timestamp encountered becomes the resolved base and is returned.
// Segments carrying multiple distinct track IDs are rejected because tracks may
// use different timescales.
func rebaseFragmentTimestamps(segment []byte, baseDecodeTime *uint64) ([]byte, *uint64, error) {
	buf := bytes.Clone(segment)
	trackIDs := make(map[uint32]struct{})
	walkRawBoxes(buf, 0, len(buf), func(boxType string, _, payload, end int) {
		if boxType != "moof" {
			return
		}
		walkRawBoxes(buf, payload, end, func(childType string, _, cPayload, cEnd int) {
			if childType != "traf" {
				return
			}
			walkRawBoxes(buf, cPayload, cEnd, func(tType string, _, tPayload, tEnd int) {
				if tType == "tfhd" && tEnd-tPayload >= 8 {
					trackIDs[binary.BigEndian.Uint32(buf[tPayload+4:tPayload+8])] = struct{}{}
				}
			})
		})
	})
	if len(trackIDs) > 1 {
		return nil, nil, fmt.Errorf("mp4: RebaseFragmentTimestamps requires single-track fragments (found %d tracks)", len(trackIDs))
	}
	var resolved *uint64
	if baseDecodeTime != nil {
		v := *baseDecodeTime
		resolved = &v
	}

	// Pass 1: walk top-level moof -> traf -> tfdt boxes.
	walkRawBoxes(buf, 0, len(buf), func(boxType string, start, payload, end int) {
		if boxType != "moof" {
			return
		}
		walkRawBoxes(buf, payload, end, func(childType string, _, cPayload, cEnd int) {
			if childType != "traf" {
				return
			}
			walkRawBoxes(buf, cPayload, cEnd, func(tType string, _, tPayload, tEnd int) {
				if tType != "tfdt" || tEnd-tPayload < 8 {
					return
				}
				ver := buf[tPayload]
				if ver == 1 && tEnd-tPayload >= 12 {
					orig := binary.BigEndian.Uint64(buf[tPayload+4 : tPayload+12])
					if resolved == nil {
						v := orig
						resolved = &v
					}
					var rebased uint64
					if orig > *resolved {
						rebased = orig - *resolved
					}
					binary.BigEndian.PutUint64(buf[tPayload+4:tPayload+12], rebased)
				} else if ver == 0 && tEnd-tPayload >= 8 {
					orig := uint64(binary.BigEndian.Uint32(buf[tPayload+4 : tPayload+8]))
					if resolved == nil {
						v := orig
						resolved = &v
					}
					var rebased uint64
					if orig > *resolved {
						rebased = orig - *resolved
					}
					binary.BigEndian.PutUint32(buf[tPayload+4:tPayload+8], uint32(rebased))
				}
			})
		})
	})

	// Pass 2: rebase top-level sidx boxes if a base timestamp was resolved.
	if resolved != nil {
		walkRawBoxes(buf, 0, len(buf), func(boxType string, _, payload, end int) {
			if boxType != "sidx" || end-payload < 16 {
				return
			}
			ver := buf[payload]
			eptOff := payload + 12
			if ver == 1 && end-payload >= 20 {
				orig := binary.BigEndian.Uint64(buf[eptOff : eptOff+8])
				var rebased uint64
				if orig > *resolved {
					rebased = orig - *resolved
				}
				binary.BigEndian.PutUint64(buf[eptOff:eptOff+8], rebased)
			} else if ver == 0 && end-payload >= 16 {
				orig := uint64(binary.BigEndian.Uint32(buf[eptOff : eptOff+4]))
				var rebased uint64
				if orig > *resolved {
					rebased = orig - *resolved
				}
				binary.BigEndian.PutUint32(buf[eptOff:eptOff+4], uint32(rebased))
			}
		})
	}

	return buf, resolved, nil
}

func walkRawBoxes(data []byte, start, end int, fn func(boxType string, start, payload, end int)) {
	off := start
	for off+8 <= end {
		sz := uint64(binary.BigEndian.Uint32(data[off : off+4]))
		hdr := 8
		if sz == 1 {
			if off+16 > end {
				return
			}
			sz = binary.BigEndian.Uint64(data[off+8 : off+16])
			hdr = 16
		} else if sz == 0 {
			sz = uint64(end - off)
		}
		if sz < uint64(hdr) || sz > uint64(end-off) {
			return
		}
		boxType := string(data[off+4 : off+8])
		fn(boxType, off, off+hdr, off+int(sz))
		off += int(sz)
	}
}
