package mp4

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

const (
	maxInterleavedStsdEntries       = 4096
	maxInterleavedDecryptBatchBytes = maxPooledSlabBytes
	maxInterleavedAuxInfoBytes      = maxMetaBoxBytes
)

// stsdDescEnc records per-sample-description-entry encryption parameters
// parsed from an input stsd box before stripping sinf/encv/enca.
type stsdDescEnc struct {
	encrypted          bool
	scheme             string // "cbcs", "cbc1", "cbc2", "cenc"
	perSampleIVSize    byte
	constantIV         []byte
	defaultIsProtected byte
	hasTenc            bool
}

// encryptedRun describes a contiguous range of samples [startSample, endSample)
// sharing one source sample description index and fragment encryption layout.
type encryptedRun struct {
	startSample   int
	endSample     int
	origDescIndex uint32 // 1-based pre-dedup stsd index for KeySource
	encrypted     bool   // false for clear fragments / clear stsd entries
	ivSize        uint8  // 0, 8, or 16 bytes per sample in trackEncryption.ivArena
	ivArenaOff    int    // byte offset into trackEncryption.ivArena (-1 when ivSize == 0)
	constIV       []byte // shared tenc constant IV (used when ivSize == 0)
	subMetaOff    int    // base index into trackEncryption.subOffsets (-1 when no subsamples)
}

// trackEncryption holds compact, pointer-free Pass 1 encryption metadata for
// an encrypted source track so Pass 2 can decrypt chunks in place with minimal
// heap overhead and GC pressure.
type trackEncryption struct {
	descs      []stsdDescEnc // 1-indexed (len = srcStsdEntryCount + 1)
	origToOut  []uint32      // 1-indexed: source stsd index -> deduplicated output stsd index
	runs       []encryptedRun
	ivArena    []byte
	subArena   []mp4ff.SubSamplePattern
	subOffsets []uint32
}

func (e *trackEncryption) mapOutDesc(origDesc uint32) uint32 {
	if e == nil || int(origDesc) >= len(e.origToOut) {
		return origDesc
	}
	return e.origToOut[origDesc]
}

// mp4BoxesTile reports whether data consists of zero or more back-to-back
// valid ISO BMFF boxes with no trailing or truncated bytes.
func mp4BoxesTile(data []byte) bool {
	off := 0
	for off < len(data) {
		_, end, _, err := nextMP4Box(data, off, len(data))
		if err != nil || end <= off || binary.BigEndian.Uint32(data[off:off+4]) == 0 {
			return false
		}
		off = end
	}
	return off == len(data)
}

// sampleEntryChildrenOffset returns the byte offset within a sample entry body
// (after the 8-byte box header) where child boxes begin.
func sampleEntryChildrenOffset(handlerType string, body []byte) (int, error) {
	switch handlerType {
	case "vide":
		if len(body) < 78 {
			return 0, errors.New("visual sample entry too short")
		}
		return 78, nil
	case "soun":
		const isoStart = 28
		if len(body) < isoStart {
			return 0, errors.New("audio sample entry too short")
		}
		qtStart := isoStart
		qtFits := true
		switch binary.BigEndian.Uint16(body[8:10]) {
		case 1:
			qtStart = isoStart + 16 // 44 bytes (QuickTime SoundDescription v1)
		case 2:
			qtStart = isoStart + 36 // 64 bytes (QuickTime SoundDescription v2)
			const markerPos = isoStart + 16
			qtFits = len(body) >= markerPos+4 &&
				binary.BigEndian.Uint32(body[markerPos:markerPos+4]) == 0x7F000000
		}
		if qtFits && len(body) >= qtStart && mp4BoxesTile(body[qtStart:]) {
			return qtStart, nil
		}
		return isoStart, nil
	default:
		return 0, fmt.Errorf("unsupported track handler %q for encrypted stsd", handlerType)
	}
}

func normalizeEncryptedScheme(sinf *mp4ff.SinfBox) (string, error) {
	if sinf == nil || sinf.Schm == nil {
		return "", errors.New("sinf missing schm box")
	}
	scheme := sinf.Schm.SchemeType
	if scheme == "piff" {
		if sinf.Schi == nil || sinf.Schi.Tenc == nil {
			return "", errors.New("piff scheme missing tenc")
		}
		var algID uint32
		for _, c := range sinf.Schi.Children {
			if u, ok := c.(*mp4ff.UUIDBox); ok && u.SubType() == "piff-tenc" && u.PiffTenc != nil {
				algID = u.PiffTenc.AlgorithmID
				break
			}
		}
		switch algID {
		case 1:
			scheme = "cenc"
		case 2:
			scheme = "cbcs"
		default:
			return "", fmt.Errorf("unsupported piff algorithm ID %d", algID)
		}
	}
	switch scheme {
	case "cbcs", "cbc1", "cbc2", "cenc":
		return scheme, nil
	default:
		return "", fmt.Errorf("unsupported encryption scheme %q", scheme)
	}
}

// stripAndParseEncryptedStsd inspects every entry in stsdRaw, extracts
// per-entry encryption metadata (sinf/frma/schm/tenc), strips sinf and
// restores encv/enca fourCCs verbatim without re-encoding codec/HDR/Dolby
// Vision child boxes, and deduplicates byte-identical stripped entries.
//
// If no sample entry is actually encrypted, it returns enc == nil so the
// caller stays on the unencrypted zero-copy path.
func stripAndParseEncryptedStsd(stsdRaw []byte, stsdHdr int, handlerType string) (
	cleanStsd []byte,
	primaryCodec string,
	outEntryCount uint32,
	srcEntryCount uint32,
	enc *trackEncryption,
	err error,
) {
	cur := stsdHdr + 8 // version/flags(4) + entry_count(4)
	if cur > len(stsdRaw) {
		return nil, "", 0, 0, nil, errors.New("stsd too short")
	}
	count := binary.BigEndian.Uint32(stsdRaw[cur-4 : cur])
	if count == 0 {
		return nil, "", 0, 0, nil, errors.New("stsd has zero entries")
	}
	if count > maxInterleavedStsdEntries {
		return nil, "", 0, 0, nil, fmt.Errorf("stsd entry count %d exceeds limit %d", count, maxInterleavedStsdEntries)
	}

	descs := make([]stsdDescEnc, count+1)
	origToOut := make([]uint32, count+1)
	uniqueEntries := make([][]byte, 0, count)
	anyEncrypted := false

	for idx := uint32(1); idx <= count; idx++ {
		typ, entryEnd, entryHdr, err := nextMP4Box(stsdRaw, cur, len(stsdRaw))
		if err != nil || binary.BigEndian.Uint32(stsdRaw[cur:cur+4]) == 0 {
			return nil, "", 0, 0, nil, errors.New("malformed stsd sample entry")
		}
		isEncType := typ == "encv" || typ == "enca"
		body := stsdRaw[cur+entryHdr : entryEnd]

		childOff, offErr := sampleEntryChildrenOffset(handlerType, body)
		if offErr != nil && isEncType {
			return nil, "", 0, 0, nil, offErr
		}

		var (
			sinfBoxes    []*mp4ff.SinfBox
			keptChildren [][]byte
			childrenOK   = offErr == nil && childOff <= len(body) && mp4BoxesTile(body[childOff:])
		)
		if childrenOK {
			for cOff := childOff; cOff < len(body); {
				cTyp, cEnd, _, cErr := nextMP4Box(body, cOff, len(body))
				if cErr != nil {
					childrenOK = false
					break
				}
				childBytes := body[cOff:cEnd]
				if cTyp == "sinf" {
					box, dErr := mp4ff.DecodeBox(0, bytes.NewReader(childBytes))
					if dErr != nil {
						return nil, "", 0, 0, nil, fmt.Errorf("decode sinf in stsd entry %d: %w", idx, dErr)
					}
					sb, ok := box.(*mp4ff.SinfBox)
					if !ok {
						return nil, "", 0, 0, nil, fmt.Errorf("stsd entry %d sinf decoded as %T", idx, box)
					}
					sinfBoxes = append(sinfBoxes, sb)
				} else {
					keptChildren = append(keptChildren, childBytes)
				}
				cOff = cEnd
			}
		}

		if isEncType && !childrenOK {
			return nil, "", 0, 0, nil, fmt.Errorf("malformed child boxes in encrypted stsd entry %d (%s)", idx, typ)
		}

		var cleanEntry []byte
		if isEncType || len(sinfBoxes) > 0 {
			anyEncrypted = true
			if len(sinfBoxes) == 0 {
				return nil, "", 0, 0, nil, fmt.Errorf("encrypted stsd entry %d (%s) missing sinf box", idx, typ)
			}
			sinf := sinfBoxes[0]
			for _, candidate := range sinfBoxes {
				if candidate.Frma != nil && candidate.Schm != nil {
					sinf = candidate
					break
				}
			}

			outTyp := typ
			if isEncType {
				if sinf.Frma == nil || !isPrintableFourCC(sinf.Frma.DataFormat) {
					return nil, "", 0, 0, nil, fmt.Errorf("encrypted stsd entry %d missing valid sinf/frma", idx)
				}
				if sinf.Frma.DataFormat == "encv" || sinf.Frma.DataFormat == "enca" {
					return nil, "", 0, 0, nil, fmt.Errorf("encrypted stsd entry %d has invalid frma %q", idx, sinf.Frma.DataFormat)
				}
				outTyp = sinf.Frma.DataFormat
			} else if sinf.Frma != nil && isPrintableFourCC(sinf.Frma.DataFormat) &&
				sinf.Frma.DataFormat != "encv" && sinf.Frma.DataFormat != "enca" {
				outTyp = sinf.Frma.DataFormat
			}

			scheme, sErr := normalizeEncryptedScheme(sinf)
			if sErr != nil {
				return nil, "", 0, 0, nil, fmt.Errorf("stsd entry %d: %w", idx, sErr)
			}

			desc := stsdDescEnc{
				encrypted:          true,
				scheme:             scheme,
				defaultIsProtected: 1,
			}
			if sinf.Schi != nil && sinf.Schi.Tenc != nil {
				tenc := sinf.Schi.Tenc
				desc.hasTenc = true
				desc.defaultIsProtected = tenc.DefaultIsProtected
				desc.perSampleIVSize = tenc.DefaultPerSampleIVSize
				if len(tenc.DefaultConstantIV) > 0 {
					desc.constantIV = bytes.Clone(tenc.DefaultConstantIV)
				}
			}
			descs[idx] = desc

			// Reassemble sample entry box with restored fourCC and sinf stripped,
			// preserving fixed header and all codec/HDR/DV child boxes verbatim.
			totalLen := int64(8) + int64(childOff)
			for _, ch := range keptChildren {
				totalLen += int64(len(ch))
			}
			if totalLen > math.MaxUint32 {
				return nil, "", 0, 0, nil, fmt.Errorf("stsd entry %d exceeds 4 GiB", idx)
			}
			cleanEntry = make([]byte, 8, int(totalLen))
			binary.BigEndian.PutUint32(cleanEntry[0:4], uint32(totalLen))
			copy(cleanEntry[4:8], outTyp)
			cleanEntry = append(cleanEntry, body[:childOff]...)
			for _, ch := range keptChildren {
				cleanEntry = append(cleanEntry, ch...)
			}
		} else {
			cleanEntry = bytes.Clone(stsdRaw[cur:entryEnd])
		}

		// Deduplicate byte-identical post-strip sample entries while preserving
		// distinct codec configurations and original 1-based descIndex mapping.
		matchedOut := uint32(0)
		for u, existing := range uniqueEntries {
			if bytes.Equal(existing, cleanEntry) {
				matchedOut = uint32(u + 1)
				break
			}
		}
		if matchedOut == 0 {
			uniqueEntries = append(uniqueEntries, cleanEntry)
			matchedOut = uint32(len(uniqueEntries))
		}
		origToOut[idx] = matchedOut
		cur = entryEnd
	}
	if cur != len(stsdRaw) {
		return nil, "", 0, 0, nil, errors.New("trailing bytes in stsd box")
	}

	if !anyEncrypted {
		codec, entryCount, err := inspectStsdHeader(stsdRaw, stsdHdr)
		if err != nil {
			return nil, "", 0, 0, nil, err
		}
		return bytes.Clone(stsdRaw), codec, entryCount, entryCount, nil, nil
	}

	// Build clean stsd box preserving original version/flags.
	stsdPayloadLen := int64(8)
	for _, e := range uniqueEntries {
		stsdPayloadLen += int64(len(e))
	}
	if 8+stsdPayloadLen > math.MaxUint32 {
		return nil, "", 0, 0, nil, errors.New("rebuilt stsd exceeds 4 GiB")
	}
	out := make([]byte, 16, int(8+stsdPayloadLen))
	binary.BigEndian.PutUint32(out[0:4], uint32(8+stsdPayloadLen))
	copy(out[4:8], "stsd")
	copy(out[8:12], stsdRaw[stsdHdr:stsdHdr+4])
	binary.BigEndian.PutUint32(out[12:16], uint32(len(uniqueEntries)))
	for _, e := range uniqueEntries {
		out = append(out, e...)
	}

	primaryCodec = string(uniqueEntries[0][4:8])
	return out, primaryCodec, uint32(len(uniqueEntries)), count, &trackEncryption{
		descs:     descs,
		origToOut: origToOut,
	}, nil
}

// indexProgressiveEncryption records encryptedRun entries for non-fragmented
// samples indexed directly from moov/stbl.
func indexProgressiveEncryption(track *parsedTrack, stscEntries []stscEntry, numChunks uint32, hasStblEncAux bool) error {
	if track.Enc == nil || len(track.Samples) == 0 {
		return nil
	}
	if hasStblEncAux {
		return errors.New("progressive encrypted track with stbl senc/saiz/saio is not supported")
	}
	sampleIdx := 0
	for i, entry := range stscEntries {
		lastChunk := numChunks
		if i+1 < len(stscEntries) {
			lastChunk = stscEntries[i+1].firstChunk - 1
		}
		origDesc := entry.sampleDescIndex
		desc := track.Enc.descs[origDesc]
		count := int(uint64(lastChunk-entry.firstChunk+1) * uint64(entry.samplesPerChunk))
		runEnd := sampleIdx + count

		encrypted := false
		var constIV []byte
		if desc.encrypted {
			switch desc.scheme {
			case "cenc":
				if len(desc.constantIV) > 0 {
					encrypted = true
					constIV = desc.constantIV
				}
			default:
				if !desc.hasTenc || desc.defaultIsProtected != 0 {
					encrypted = true
					constIV = desc.constantIV
				}
			}
		}
		if encrypted && desc.perSampleIVSize > 0 {
			return fmt.Errorf("progressive encrypted track (desc %d) requires per-sample IVs without fragment senc", origDesc)
		}

		if n := len(track.Enc.runs); n > 0 &&
			track.Enc.runs[n-1].endSample == sampleIdx &&
			track.Enc.runs[n-1].origDescIndex == origDesc &&
			track.Enc.runs[n-1].encrypted == encrypted &&
			track.Enc.runs[n-1].ivSize == 0 &&
			track.Enc.runs[n-1].subMetaOff < 0 {
			track.Enc.runs[n-1].endSample = runEnd
		} else {
			track.Enc.runs = append(track.Enc.runs, encryptedRun{
				startSample:   sampleIdx,
				endSample:     runEnd,
				origDescIndex: origDesc,
				encrypted:     encrypted,
				ivArenaOff:    -1,
				constIV:       constIV,
				subMetaOff:    -1,
			})
		}
		sampleIdx = runEnd
	}
	return nil
}

func isEncAuxInfo(saiz *mp4ff.SaizBox, scheme string) bool {
	if saiz == nil {
		return false
	}
	if saiz.Flags&1 == 0 {
		return true
	}
	switch saiz.AuxInfoType {
	case "", "cenc", "cbcs", "cbc1", "cbc2", "piff", scheme:
		return true
	default:
		return false
	}
}

func trafSeigOverride(traf *mp4ff.TrafBox, fragCount uint64) (seig *mp4ff.SeigSampleGroupEntry, ok bool) {
	if traf == nil || traf.Sbgp == nil || traf.Sgpd == nil {
		return nil, false
	}
	if traf.Sbgp.GroupingType != "seig" || traf.Sgpd.GroupingType != "seig" {
		return nil, false
	}
	if len(traf.Sbgp.SampleCounts) != 1 || len(traf.Sbgp.GroupDescriptionIndices) != 1 {
		return nil, false
	}
	if uint64(traf.Sbgp.SampleCounts[0]) < fragCount {
		return nil, false
	}
	idx := traf.Sbgp.GroupDescriptionIndices[0]
	if idx <= sbgpFragmentIndexBase {
		return nil, false
	}
	localIdx := int(idx - sbgpFragmentIndexBase - 1)
	if localIdx < 0 || localIdx >= len(traf.Sgpd.SampleGroupEntries) {
		return nil, false
	}
	entry, ok := traf.Sgpd.SampleGroupEntries[localIdx].(*mp4ff.SeigSampleGroupEntry)
	return entry, ok
}

// indexFragmentEncryption parses per-fragment encryption metadata (senc, PIFF
// UUID senc, or external saiz/saio) for one target traf and appends compact
// entries into track.Enc.
func indexFragmentEncryption(
	src io.ReadSeeker,
	fileSize int64,
	moof *mp4ff.MoofBox,
	moofStart int64,
	traf *mp4ff.TrafBox,
	track *parsedTrack,
	origDesc uint32,
	priorSamples uint64,
	fragCount uint64,
) error {
	if track.Enc == nil || fragCount == 0 {
		return nil
	}
	startIdx := int(priorSamples)
	endIdx := int(priorSamples + fragCount)
	desc := track.Enc.descs[origDesc]

	senc := trafSenc(traf)
	if !desc.encrypted {
		if senc != nil && senc.SampleCount > 0 {
			return fmt.Errorf("mp4: fragment at %d with clear sample description %d contains senc", moofStart, origDesc)
		}
		track.Enc.runs = append(track.Enc.runs, encryptedRun{
			startSample:   startIdx,
			endSample:     endIdx,
			origDescIndex: origDesc,
			encrypted:     false,
			ivArenaOff:    -1,
			subMetaOff:    -1,
		})
		return nil
	}

	ivSize := desc.perSampleIVSize
	constIV := desc.constantIV
	defaultProtected := !desc.hasTenc || desc.defaultIsProtected != 0
	seig, hasSeig := trafSeigOverride(traf, fragCount)
	if hasSeig {
		if seig.IsProtected == 0 {
			defaultProtected = false
		} else {
			defaultProtected = true
			ivSize = seig.PerSampleIVSize
			if len(seig.ConstantIV) > 0 {
				constIV = bytes.Clone(seig.ConstantIV)
			}
		}
	}

	// Case 1: Fragment carries a standard senc or PIFF UUID senc box.
	if senc != nil {
		if ok, parsed := traf.ContainsSencBox(); ok && !parsed {
			skipParse := ivSize == 0 && desc.scheme != "cenc" && senc.Flags&0x2 == 0 && !hasSeig
			if !skipParse && senc.SampleCount > 0 {
				if err := parseTrafSenc(traf, ivSize, moof.StartPos); err != nil {
					return fmt.Errorf("mp4: parse senc at moof %d: %w", moofStart, err)
				}
			}
		}
		n := max(len(senc.IVs), len(senc.SubSamples))
		if n > 0 {
			if uint64(n) != fragCount {
				return fmt.Errorf("mp4: senc at moof %d has %d entries for %d samples", moofStart, n, fragCount)
			}
			return appendSencRun(track, origDesc, startIdx, endIdx, constIV, senc.IVs, senc.SubSamples)
		}
		if desc.scheme == "cenc" {
			return fmt.Errorf("mp4: senc at moof %d has 0 entries for %d samples", moofStart, fragCount)
		}
		// Constant-IV CBCS/CBC1/CBC2 senc with ivSize == 0 and no subsamples
		// falls through to default constant-IV handling below.
	}

	// Case 2: No senc, check external sample auxiliary info (saiz + saio).
	if senc == nil && traf.Saiz != nil && traf.Saio != nil && isEncAuxInfo(traf.Saiz, desc.scheme) {
		parsed, err := indexExternalAuxInfo(src, fileSize, moofStart, traf, track, origDesc, startIdx, endIdx, ivSize, constIV)
		if err != nil {
			return err
		}
		if parsed {
			return nil
		}
	}

	// Case 3: No per-sample senc/aux data — determine whether fragment is
	// constant-IV encrypted or an unencrypted clear fragment.
	encrypted := false
	switch desc.scheme {
	case "cenc":
		if defaultProtected && len(constIV) > 0 {
			encrypted = true
		}
	default:
		encrypted = defaultProtected
	}

	track.Enc.runs = append(track.Enc.runs, encryptedRun{
		startSample:   startIdx,
		endSample:     endIdx,
		origDescIndex: origDesc,
		encrypted:     encrypted,
		ivArenaOff:    -1,
		constIV:       constIV,
		subMetaOff:    -1,
	})
	return nil
}

func appendSencRun(
	track *parsedTrack,
	origDesc uint32,
	startIdx, endIdx int,
	constIV []byte,
	ivs []mp4ff.InitializationVector,
	subs [][]mp4ff.SubSamplePattern,
) error {
	count := endIdx - startIdx
	enc := track.Enc
	run := encryptedRun{
		startSample:   startIdx,
		endSample:     endIdx,
		origDescIndex: origDesc,
		encrypted:     true,
		ivArenaOff:    -1,
		constIV:       constIV,
		subMetaOff:    -1,
	}

	if len(ivs) > 0 {
		if len(ivs) != count {
			return fmt.Errorf("mp4: senc IV count %d != sample count %d", len(ivs), count)
		}
		ivLen := len(ivs[0])
		if ivLen != 0 && ivLen != 8 && ivLen != 16 {
			return fmt.Errorf("mp4: invalid senc IV size %d", ivLen)
		}
		for i := 1; i < len(ivs); i++ {
			if len(ivs[i]) != ivLen {
				return fmt.Errorf("mp4: inconsistent senc IV size %d (expected %d)", len(ivs[i]), ivLen)
			}
		}
		if ivLen > 0 {
			run.ivSize = uint8(ivLen)
			run.ivArenaOff = len(enc.ivArena)
			need := count * ivLen
			if cap(enc.ivArena)-len(enc.ivArena) < need {
				grown := make([]byte, len(enc.ivArena), max(len(enc.ivArena)*2, len(enc.ivArena)+need))
				copy(grown, enc.ivArena)
				enc.ivArena = grown
			}
			for _, iv := range ivs {
				enc.ivArena = append(enc.ivArena, iv...)
			}
		}
	}

	if len(subs) > 0 {
		if len(subs) != count {
			return fmt.Errorf("mp4: senc subsample entry count %d != sample count %d", len(subs), count)
		}
		run.subMetaOff = len(enc.subOffsets)
		for k := range count {
			if len(enc.subArena) > math.MaxUint32 {
				return errors.New("mp4: subsample metadata table overflow")
			}
			enc.subOffsets = append(enc.subOffsets, uint32(len(enc.subArena)))
			sampleSubs := subs[k]
			if len(sampleSubs) > 0 {
				var total uint64
				sampleSize := uint64(track.Samples[startIdx+k].Size)
				for _, sub := range sampleSubs {
					total += uint64(sub.BytesOfClearData) + uint64(sub.BytesOfProtectedData)
					if total > sampleSize {
						return fmt.Errorf("mp4: senc subsample range (%d) exceeds sample %d size (%d)",
							total, startIdx+k, sampleSize)
					}
				}
				if uint64(len(enc.subArena))+uint64(len(sampleSubs)) > math.MaxUint32 {
					return errors.New("mp4: subsample metadata table overflow")
				}
				enc.subArena = append(enc.subArena, sampleSubs...)
			}
		}
		if len(enc.subArena) > math.MaxUint32 {
			return errors.New("mp4: subsample metadata table overflow")
		}
		enc.subOffsets = append(enc.subOffsets, uint32(len(enc.subArena)))
	}

	enc.runs = append(enc.runs, run)
	return nil
}

// indexExternalAuxInfo parses ISO/IEC 23001-7 sample auxiliary information
// referenced by traf/saiz + traf/saio when senc is omitted.
func indexExternalAuxInfo(
	src io.ReadSeeker,
	fileSize int64,
	moofStart int64,
	traf *mp4ff.TrafBox,
	track *parsedTrack,
	origDesc uint32,
	startIdx, endIdx int,
	ivSize byte,
	constIV []byte,
) (bool, error) {
	saiz := traf.Saiz
	saio := traf.Saio
	count := endIdx - startIdx
	if uint64(saiz.SampleCount) != uint64(count) {
		return false, fmt.Errorf("mp4: saiz sample count %d != fragment sample count %d", saiz.SampleCount, count)
	}

	getSize := func(i int) (uint32, error) {
		if saiz.DefaultSampleInfoSize > 0 {
			return saiz.DefaultSampleInfoSize, nil
		}
		if i >= len(saiz.SampleInfo) {
			return 0, fmt.Errorf("mp4: saiz truncated at sample %d", i)
		}
		return saiz.SampleInfo[i], nil
	}

	var totalAuxBytes uint64
	hasSubsamples := false
	for i := range count {
		sz, err := getSize(i)
		if err != nil {
			return false, err
		}
		if sz > uint32(ivSize) {
			hasSubsamples = true
		}
		totalAuxBytes += uint64(sz)
		if totalAuxBytes > maxInterleavedAuxInfoBytes {
			return false, fmt.Errorf("mp4: saiz total auxiliary info size exceeds limit %d", maxInterleavedAuxInfoBytes)
		}
	}
	if totalAuxBytes == 0 {
		return false, nil
	}
	if len(saio.Offset) != 1 && len(saio.Offset) != len(traf.Truns) {
		return false, fmt.Errorf("mp4: unsupported saio offset count %d for %d truns", len(saio.Offset), len(traf.Truns))
	}

	// ISO/IEC 14496-12 §8.7.9: inside traf, saio offsets are relative to
	// tfhd.base_data_offset if present, else the enclosing moof start.
	saioBase := moofStart
	if traf.Tfhd != nil && traf.Tfhd.HasBaseDataOffset() {
		if traf.Tfhd.BaseDataOffset > math.MaxInt64 {
			return false, fmt.Errorf("mp4: tfhd base_data_offset %d overflows int64", traf.Tfhd.BaseDataOffset)
		}
		saioBase = int64(traf.Tfhd.BaseDataOffset)
	}

	type auxChunk struct {
		offset     int64
		startLocal int
		endLocal   int
	}
	var chunks []auxChunk
	if len(saio.Offset) == 1 {
		chunks = []auxChunk{{offset: saioBase + saio.Offset[0], startLocal: 0, endLocal: count}}
	} else {
		chunks = make([]auxChunk, 0, len(traf.Truns))
		pos := 0
		for ti, trun := range traf.Truns {
			n := int(trun.SampleCount())
			chunks = append(chunks, auxChunk{
				offset:     saioBase + saio.Offset[ti],
				startLocal: pos,
				endLocal:   pos + n,
			})
			pos += n
		}
	}

	var (
		ivs  []mp4ff.InitializationVector
		subs [][]mp4ff.SubSamplePattern
		buf  []byte
	)
	if ivSize > 0 {
		ivs = make([]mp4ff.InitializationVector, count)
	}
	if hasSubsamples {
		subs = make([][]mp4ff.SubSamplePattern, count)
	}

	for _, ch := range chunks {
		var chunkBytes uint64
		for i := ch.startLocal; i < ch.endLocal; i++ {
			sz, _ := getSize(i)
			chunkBytes += uint64(sz)
		}
		if chunkBytes == 0 {
			continue
		}
		if ch.offset < 0 || chunkBytes > uint64(fileSize) || ch.offset > fileSize-int64(chunkBytes) {
			return false, fmt.Errorf("mp4: saio auxiliary info range [%d..+%d) exceeds source size %d",
				ch.offset, chunkBytes, fileSize)
		}
		if uint64(cap(buf)) < chunkBytes {
			buf = make([]byte, chunkBytes)
		} else {
			buf = buf[:chunkBytes]
		}
		if _, err := src.Seek(ch.offset, io.SeekStart); err != nil {
			return false, fmt.Errorf("mp4: seek saio aux info at %d: %w", ch.offset, err)
		}
		if _, err := io.ReadFull(src, buf); err != nil {
			return false, fmt.Errorf("mp4: read saio aux info at %d: %w", ch.offset, err)
		}

		cur := 0
		for i := ch.startLocal; i < ch.endLocal; i++ {
			sz32, _ := getSize(i)
			sz := int(sz32)
			entry := buf[cur : cur+sz]
			cur += sz
			if sz == 0 {
				if ivSize > 0 {
					return false, fmt.Errorf("mp4: saiz entry %d has zero size with per_sample_iv_size %d", i, ivSize)
				}
				continue
			}
			if sz < int(ivSize) {
				return false, fmt.Errorf("mp4: saiz entry %d size %d smaller than per_sample_iv_size %d", i, sz, ivSize)
			}
			if ivSize > 0 {
				ivs[i] = bytes.Clone(entry[:ivSize])
			}
			rem := entry[ivSize:]
			if len(rem) == 0 {
				continue
			}
			if len(rem) < 2 {
				return false, fmt.Errorf("mp4: truncated saiz subsample count at sample %d", i)
			}
			subCnt := int(binary.BigEndian.Uint16(rem[0:2]))
			if len(rem) < 2+subCnt*6 {
				return false, fmt.Errorf("mp4: truncated saiz subsample table at sample %d", i)
			}
			patterns := make([]mp4ff.SubSamplePattern, subCnt)
			off := 2
			for s := range subCnt {
				patterns[s] = mp4ff.SubSamplePattern{
					BytesOfClearData:     binary.BigEndian.Uint16(rem[off : off+2]),
					BytesOfProtectedData: binary.BigEndian.Uint32(rem[off+2 : off+6]),
				}
				off += 6
			}
			subs[i] = patterns
		}
	}

	if err := appendSencRun(track, origDesc, startIdx, endIdx, constIV, ivs, subs); err != nil {
		return false, err
	}
	return true, nil
}

// interleavedDecryptBuf holds reusable pooled scratch buffers for Pass 2
// chunk-level read + in-place decryption + sequential write.
type interleavedDecryptBuf struct {
	slab    []byte
	samples [][]byte
	encs    []SampleEncryption
}

func (b *interleavedDecryptBuf) acquireSlab(need int) ([]byte, error) {
	if need <= 0 {
		return nil, nil
	}
	if uint64(need) > defaultMaxFragmentMdatBytes {
		return nil, fmt.Errorf("mp4: chunk decrypt batch size %d exceeds limit %d", need, defaultMaxFragmentMdatBytes)
	}
	if cap(b.slab) < need {
		releasePayloadSlab(b.slab)
		if need <= maxPooledSlabBytes {
			b.slab = acquirePayloadSlab(need, maxPooledSlabBytes)
		} else {
			b.slab = make([]byte, need)
		}
	} else {
		b.slab = b.slab[:need]
	}
	return b.slab, nil
}

func (b *interleavedDecryptBuf) release() {
	releasePayloadSlab(b.slab)
	b.slab = nil
	b.samples = nil
	b.encs = nil
}

func writeChunkedWithContext(ctx context.Context, bw *bufio.Writer, p []byte) error {
	for len(p) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		step := min(len(p), interleavedCopyBufSize)
		if _, err := bw.Write(p[:step]); err != nil {
			return err
		}
		p = p[step:]
	}
	return nil
}

// streamDecryptedChunkSamples reads [startIdx, endIdx) from src, decrypts
// encrypted runs in place in bounded pooled slabs via streamDecryptState
// (supporting per-desc KeySource, Check retry, and multi-worker DecryptSamples),
// passes clear runs through zero-copy, and writes the exact chunk payload to bw.
func streamDecryptedChunkSamples(
	ctx context.Context,
	src io.ReadSeeker,
	bw *bufio.Writer,
	track *parsedTrack,
	startIdx, endIdx int,
	runCursor *int,
	decState *streamDecryptState,
	decBuf *interleavedDecryptBuf,
	copyBuf *[]byte,
) (uint64, error) {
	enc := track.Enc
	runs := enc.runs
	var totalWritten uint64

	for cur := startIdx; cur < endIdx; {
		if err := ctx.Err(); err != nil {
			return totalWritten, err
		}
		for *runCursor < len(runs) && runs[*runCursor].endSample <= cur {
			*runCursor++
		}
		if *runCursor >= len(runs) || runs[*runCursor].startSample > cur {
			return totalWritten, fmt.Errorf("mp4: missing encryption run metadata for sample %d", cur)
		}
		run := &runs[*runCursor]
		subEnd := min(endIdx, run.endSample)

		if !run.encrypted {
			if len(*copyBuf) == 0 {
				*copyBuf = make([]byte, interleavedCopyBufSize)
			}
			if err := streamChunkSamples(ctx, src, bw, track.Samples[cur:subEnd], *copyBuf); err != nil {
				return totalWritten, err
			}
			for i := cur; i < subEnd; i++ {
				totalWritten += uint64(track.Samples[i].Size)
			}
			cur = subEnd
			continue
		}

		// Process encrypted sub-run in bounded pooled slabs (typically 1 slab
		// per 500ms chunk; splits cleanly if InterleaveWindow is unusually large).
		for batchStart := cur; batchStart < subEnd; {
			if err := ctx.Err(); err != nil {
				return totalWritten, err
			}
			batchEnd := batchStart
			var batchBytes uint64
			for batchEnd < subEnd {
				sz := uint64(track.Samples[batchEnd].Size)
				if batchEnd > batchStart && batchBytes+sz > maxInterleavedDecryptBatchBytes {
					break
				}
				if sz > defaultMaxFragmentMdatBytes-batchBytes {
					return totalWritten, fmt.Errorf("mp4: sample %d size %d exceeds decrypt limit", batchEnd, sz)
				}
				batchBytes += sz
				batchEnd++
			}

			if batchBytes == 0 {
				batchStart = batchEnd
				continue
			}

			slab, err := decBuf.acquireSlab(int(batchBytes))
			if err != nil {
				return totalWritten, err
			}

			// Read samples into slab, coalescing adjacent source ranges into
			// single Seek + ReadFull calls while validating sample bounds.
			decBuf.samples = decBuf.samples[:0]
			slabOff := 0
			for i := batchStart; i < batchEnd; {
				s := &track.Samples[i]
				if s.Size == 0 {
					decBuf.samples = append(decBuf.samples, slab[slabOff:slabOff])
					i++
					continue
				}
				if s.Offset < 0 || int64(s.Size) > track.SourceFileSize-s.Offset {
					return totalWritten, fmt.Errorf("mp4: sample %d (offset=%d size=%d) out of source bounds (%d)",
						i, s.Offset, s.Size, track.SourceFileSize)
				}
				readStart := s.Offset
				readEnd := readStart + int64(s.Size)
				readSlabStart := slabOff
				decBuf.samples = append(decBuf.samples, slab[slabOff:slabOff+int(s.Size)])
				slabOff += int(s.Size)
				j := i + 1
				for j < batchEnd {
					sj := &track.Samples[j]
					if sj.Size == 0 {
						decBuf.samples = append(decBuf.samples, slab[slabOff:slabOff])
						j++
						continue
					}
					if sj.Offset != readEnd {
						break
					}
					if sj.Offset < 0 || int64(sj.Size) > track.SourceFileSize-sj.Offset {
						return totalWritten, fmt.Errorf("mp4: sample %d (offset=%d size=%d) out of source bounds (%d)",
							j, sj.Offset, sj.Size, track.SourceFileSize)
					}
					readEnd += int64(sj.Size)
					decBuf.samples = append(decBuf.samples, slab[slabOff:slabOff+int(sj.Size)])
					slabOff += int(sj.Size)
					j++
				}
				if _, err := src.Seek(readStart, io.SeekStart); err != nil {
					return totalWritten, err
				}
				if _, err := io.ReadFull(src, slab[readSlabStart:slabOff]); err != nil {
					return totalWritten, err
				}
				i = j
			}

			// Build per-sample SampleEncryption slice reusing decBuf.encs.
			var encs []SampleEncryption
			needEncs := run.ivSize > 0 || run.subMetaOff >= 0 || len(run.constIV) > 0
			if needEncs {
				decBuf.encs = decBuf.encs[:0]
				ivW := int(run.ivSize)
				for i := batchStart; i < batchEnd; i++ {
					localIdx := i - run.startSample
					var se SampleEncryption
					if ivW > 0 {
						off := run.ivArenaOff + localIdx*ivW
						se.IV = enc.ivArena[off : off+ivW]
					} else if len(run.constIV) > 0 {
						se.IV = run.constIV
					}
					if run.subMetaOff >= 0 {
						subStart := enc.subOffsets[run.subMetaOff+localIdx]
						subEndOff := enc.subOffsets[run.subMetaOff+localIdx+1]
						if subEndOff > subStart {
							se.SubSamples = enc.subArena[subStart:subEndOff]
						}
					}
					decBuf.encs = append(decBuf.encs, se)
				}
				encs = decBuf.encs
			}

			if err := decState.decryptBatch(int(run.origDescIndex), decBuf.samples, encs); err != nil {
				return totalWritten, err
			}
			if err := writeChunkedWithContext(ctx, bw, slab); err != nil {
				return totalWritten, err
			}
			totalWritten += batchBytes
			batchStart = batchEnd
		}
		cur = subEnd
	}
	return totalWritten, nil
}
