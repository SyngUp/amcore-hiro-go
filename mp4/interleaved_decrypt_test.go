package mp4

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

type encryptedEntrySpec struct {
	handlerType string // "vide" or "soun"
	codec       string // original codec, e.g. "avc1", "hvc1", "dvh1", "mp4a", "ec-3"
	width       uint32
	height      uint32
	timescale   uint32
	extraBoxes  [][]byte
	encrypted   bool
	scheme      string // "cbcs", "cbc1", "cenc"
	kid         []byte
	ivSize      byte
	constIV     []byte
	cryptBlocks byte
	skipBlocks  byte
	isProtected byte // default 1 when encrypted
}

func makeSinfBoxBytes(origCodec, scheme string, kid []byte, ivSize byte, constIV []byte, cryptBlocks, skipBlocks, isProtected byte) []byte {
	frma := makeTestBox("frma", []byte(origCodec))

	schmPayload := make([]byte, 12)
	copy(schmPayload[4:8], scheme)
	binary.BigEndian.PutUint32(schmPayload[8:12], 0x00010000)
	schm := makeTestBox("schm", schmPayload)

	var tencPayload []byte
	ver := byte(0)
	if cryptBlocks > 0 || skipBlocks > 0 || len(constIV) > 0 {
		ver = 1
	}
	tencPayload = append(tencPayload, ver, 0, 0, 0)
	tencPayload = append(tencPayload, 0) // reserved
	tencPayload = append(tencPayload, (cryptBlocks<<4)|(skipBlocks&0x0F))
	tencPayload = append(tencPayload, isProtected)
	tencPayload = append(tencPayload, ivSize)
	if len(kid) == 16 {
		tencPayload = append(tencPayload, kid...)
	} else {
		tencPayload = append(tencPayload, make([]byte, 16)...)
	}
	if ivSize == 0 && len(constIV) > 0 {
		tencPayload = append(tencPayload, byte(len(constIV)))
		tencPayload = append(tencPayload, constIV...)
	}
	tenc := makeTestBox("tenc", tencPayload)
	schi := makeTestBox("schi", tenc)

	var sinfBody []byte
	sinfBody = append(sinfBody, frma...)
	sinfBody = append(sinfBody, schm...)
	sinfBody = append(sinfBody, schi...)
	return makeTestBox("sinf", sinfBody)
}

func makeSampleEntryForEncryptTest(spec encryptedEntrySpec) []byte {
	var body []byte
	if spec.handlerType == "vide" {
		body = make([]byte, 78)
		binary.BigEndian.PutUint16(body[6:8], 1)
		binary.BigEndian.PutUint16(body[24:26], uint16(spec.width>>16))
		binary.BigEndian.PutUint16(body[26:28], uint16(spec.height>>16))
		binary.BigEndian.PutUint32(body[28:32], 0x00480000)
		binary.BigEndian.PutUint32(body[32:36], 0x00480000)
		binary.BigEndian.PutUint16(body[40:42], 1)
		binary.BigEndian.PutUint16(body[74:76], 0x0018)
		binary.BigEndian.PutUint16(body[76:78], 0xFFFF)
	} else {
		body = make([]byte, 28)
		binary.BigEndian.PutUint16(body[6:8], 1)
		binary.BigEndian.PutUint16(body[16:18], 2)
		binary.BigEndian.PutUint16(body[18:20], 16)
		binary.BigEndian.PutUint32(body[24:28], spec.timescale<<16)
	}
	for _, extra := range spec.extraBoxes {
		body = append(body, extra...)
	}
	boxType := spec.codec
	if spec.encrypted {
		isProt := spec.isProtected
		if isProt == 0 {
			isProt = 1
		}
		sinf := makeSinfBoxBytes(spec.codec, spec.scheme, spec.kid, spec.ivSize, spec.constIV, spec.cryptBlocks, spec.skipBlocks, isProt)
		body = append(body, sinf...)
		if spec.handlerType == "vide" {
			boxType = "encv"
		} else {
			boxType = "enca"
		}
	}
	return makeTestBox(boxType, body)
}

type encFragmentSpec struct {
	descIndex     uint32 // 1-based stsd index (0 defaults to trex default)
	samples       []syntheticSample
	ivs           [][]byte
	subsamples    [][]mp4ff.SubSamplePattern
	omitSenc      bool
	staleSaioDiff int32 // non-zero adds saiz+saio with stale offset delta
	externalAux   bool  // emit saiz+saio pointing into mdat instead of senc
}

type encTrackBuildSpec struct {
	handlerType    string
	timescale      uint32
	movieTS        uint32
	width          uint32
	height         uint32
	matrix         [36]byte
	entries        []encryptedEntrySpec
	defaultDescIdx uint32 // trex default_sample_description_index (default 1)
	elst           []parsedElstEntry
	addSeigAndRoll bool
	addPssh        bool
	firstTFDT      uint64
	fragments      []encFragmentSpec
}

func encryptSampleCTRForTest(key, iv, plain []byte, subs []mp4ff.SubSamplePattern) []byte {
	out := bytes.Clone(plain)
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	var fullIV [16]byte
	copy(fullIV[:], iv)
	stream := cipher.NewCTR(blk, fullIV[:])
	if len(subs) == 0 {
		stream.XORKeyStream(out, out)
		return out
	}
	at := 0
	for _, sub := range subs {
		at += int(sub.BytesOfClearData)
		end := at + int(sub.BytesOfProtectedData)
		if end > at {
			stream.XORKeyStream(out[at:end], out[at:end])
		}
		at = end
	}
	return out
}

func encryptSampleCBCSForTest(key, iv, plain []byte, cryptBlocks, skipBlocks int, subs []mp4ff.SubSamplePattern) []byte {
	out := bytes.Clone(plain)
	if len(subs) == 0 {
		return encryptCBCSRegionForTest(key, iv, out, cryptBlocks, skipBlocks)
	}
	at := 0
	for _, sub := range subs {
		at += int(sub.BytesOfClearData)
		end := at + int(sub.BytesOfProtectedData)
		if end > at {
			enc := encryptCBCSRegionForTest(key, iv, out[at:end], cryptBlocks, skipBlocks)
			copy(out[at:end], enc)
		}
		at = end
	}
	return out
}

func encryptSampleCBC1ForTest(key, iv, plain []byte, subs []mp4ff.SubSamplePattern) []byte {
	out := bytes.Clone(plain)
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	if len(subs) == 0 {
		aligned := (len(out) / 16) * 16
		if aligned > 0 {
			cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out[:aligned], out[:aligned])
		}
		return out
	}
	var enc []byte
	type pos struct{ start, size int }
	var positions []pos
	cursor := 0
	for _, sub := range subs {
		cursor += int(sub.BytesOfClearData)
		start := cursor
		sz := int(sub.BytesOfProtectedData)
		enc = append(enc, out[start:start+sz]...)
		positions = append(positions, pos{start: start, size: sz})
		cursor += sz
	}
	aligned := (len(enc) / 16) * 16
	if aligned > 0 {
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(enc[:aligned], enc[:aligned])
	}
	off := 0
	for _, p := range positions {
		copy(out[p.start:p.start+p.size], enc[off:off+p.size])
		off += p.size
	}
	return out
}

func buildEncryptedFMP4(t *testing.T, spec encTrackBuildSpec) []byte {
	t.Helper()
	if spec.movieTS == 0 {
		spec.movieTS = 1000
	}
	if spec.defaultDescIdx == 0 {
		spec.defaultDescIdx = 1
	}
	isVideo := spec.handlerType == "vide"

	ftyp := makeTestBox("ftyp", []byte("isom\x00\x00\x00\x00isomiso6mp42"))

	// Build stsd with all entries.
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], uint32(len(spec.entries)))
	for _, e := range spec.entries {
		stsdPayload = append(stsdPayload, makeSampleEntryForEncryptTest(e)...)
	}
	stsd := makeTestBox("stsd", stsdPayload)
	hdlr := makeSyntheticHdlr(spec.handlerType)

	tkhdIn := parsedTkhd{
		TrackID: 1,
		Matrix:  spec.matrix,
		Width:   spec.width,
		Height:  spec.height,
	}
	if !isVideo {
		tkhdIn.Volume = 0x0100
	}
	mvhd := encodeMvhdBox(spec.movieTS, 0, 2)
	tkhd := encodeTkhdBox(tkhdIn, 1, 0, isVideo)
	var edts []byte
	if len(spec.elst) > 0 {
		edts = encodeEdtsBox(spec.elst)
	}
	mdhd := encodeMdhdBox(parsedMdhd{Timescale: spec.timescale}, 0)
	emptyStts := makeTestBox("stts", make([]byte, 8))
	emptyStsc := makeTestBox("stsc", make([]byte, 8))
	emptyStsz := makeTestBox("stsz", make([]byte, 12))
	emptyStco := makeTestBox("stco", make([]byte, 8))

	stblChildren := [][]byte{stsd, emptyStts, emptyStsc, emptyStsz, emptyStco}
	if spec.addSeigAndRoll {
		var seigBuf bytes.Buffer
		_ = (&mp4ff.SgpdBox{Version: 1, GroupingType: "seig"}).Encode(&seigBuf)
		stblChildren = append(stblChildren, seigBuf.Bytes())

		var rollSgpdBuf bytes.Buffer
		_ = (&mp4ff.SgpdBox{
			Version:            1,
			GroupingType:       "roll",
			DefaultLength:      2,
			SampleGroupEntries: []mp4ff.SampleGroupEntry{&mp4ff.RollSampleGroupEntry{RollDistance: -1}},
		}).Encode(&rollSgpdBuf)
		stblChildren = append(stblChildren, rollSgpdBuf.Bytes())
	}

	stbl, _ := encodeContainerBox("stbl", stblChildren...)
	var mediaHdr []byte
	if isVideo {
		mediaHdr = encodeDefaultVmhdBox()
	} else {
		mediaHdr = encodeDefaultSmhdBox()
	}
	minf, _ := encodeContainerBox("minf", mediaHdr, encodeDefaultDinfBox(), stbl)
	mdia, _ := encodeContainerBox("mdia", mdhd, hdlr, minf)
	trakChildren := [][]byte{tkhd}
	if len(edts) > 0 {
		trakChildren = append(trakChildren, edts)
	}
	trakChildren = append(trakChildren, mdia)
	trak, _ := encodeContainerBox("trak", trakChildren...)

	trexPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(trexPayload[4:8], 1)
	binary.BigEndian.PutUint32(trexPayload[8:12], spec.defaultDescIdx)
	mvex, _ := encodeContainerBox("mvex", makeTestBox("trex", trexPayload))

	moovChildren := [][]byte{mvhd, trak, mvex}
	if spec.addPssh {
		psshPayload := make([]byte, 24)
		copy(psshPayload[4:20], bytes.Repeat([]byte{0x9A}, 16))
		moovChildren = append(moovChildren, makeTestBox("pssh", psshPayload))
	}
	moov, _ := encodeContainerBox("moov", moovChildren...)

	var out bytes.Buffer
	out.Write(ftyp)
	out.Write(moov)

	decodeTime := spec.firstTFDT
	for fi, frag := range spec.fragments {
		seqNum := uint32(fi + 1)
		mfhdPayload := make([]byte, 8)
		binary.BigEndian.PutUint32(mfhdPayload[4:8], seqNum)
		mfhd := makeTestBox("mfhd", mfhdPayload)

		// tfhd: default-base-is-moof (0x020000) + optional sample_description_index (0x000002).
		tfhdFlags := uint32(0x020000)
		var tfhdPayload []byte
		if frag.descIndex > 0 {
			tfhdFlags |= 0x000002
			tfhdPayload = make([]byte, 12)
			binary.BigEndian.PutUint32(tfhdPayload[8:12], frag.descIndex)
		} else {
			tfhdPayload = make([]byte, 8)
		}
		tfhdPayload[1] = byte(tfhdFlags >> 16)
		tfhdPayload[2] = byte(tfhdFlags >> 8)
		tfhdPayload[3] = byte(tfhdFlags)
		binary.BigEndian.PutUint32(tfhdPayload[4:8], 1)
		tfhd := makeTestBox("tfhd", tfhdPayload)

		tfdtPayload := make([]byte, 12)
		tfdtPayload[0] = 1
		binary.BigEndian.PutUint64(tfdtPayload[4:12], decodeTime)
		tfdt := makeTestBox("tfdt", tfdtPayload)

		hasAnyCTS := false
		hasNegCTS := false
		for _, s := range frag.samples {
			if s.cts != 0 {
				hasAnyCTS = true
			}
			if s.cts < 0 {
				hasNegCTS = true
			}
		}

		// Build per-sample aux entries (used for senc or external saiz/saio).
		hasSubs := len(frag.subsamples) > 0
		var auxEntries [][]byte
		var auxConcat bytes.Buffer
		if !frag.omitSenc && (len(frag.ivs) > 0 || hasSubs) {
			auxEntries = make([][]byte, len(frag.samples))
			for i := range frag.samples {
				var entry []byte
				if i < len(frag.ivs) {
					entry = append(entry, frag.ivs[i]...)
				}
				if hasSubs {
					subs := frag.subsamples[i]
					entry = binary.BigEndian.AppendUint16(entry, uint16(len(subs)))
					for _, sub := range subs {
						entry = binary.BigEndian.AppendUint16(entry, sub.BytesOfClearData)
						entry = binary.BigEndian.AppendUint32(entry, sub.BytesOfProtectedData)
					}
				}
				auxEntries[i] = entry
				auxConcat.Write(entry)
			}
		}

		var sencBox []byte
		if !frag.omitSenc && !frag.externalAux && len(auxEntries) > 0 {
			var sencFlags uint32
			if hasSubs {
				sencFlags = 0x2
			}
			var sencP []byte
			sencP = binary.BigEndian.AppendUint32(sencP, sencFlags)
			sencP = binary.BigEndian.AppendUint32(sencP, uint32(len(frag.samples)))
			sencP = append(sencP, auxConcat.Bytes()...)
			sencBox = makeTestBox("senc", sencP)
		}

		var saizBox []byte
		if len(auxEntries) > 0 && (frag.staleSaioDiff != 0 || frag.externalAux) {
			saizP := make([]byte, 9+len(auxEntries))
			binary.BigEndian.PutUint32(saizP[5:9], uint32(len(auxEntries)))
			for i, e := range auxEntries {
				saizP[9+i] = byte(len(e))
			}
			saizBox = makeTestBox("saiz", saizP)
		}

		var rollSbgpBytes []byte
		if spec.addSeigAndRoll && len(frag.samples) > 0 {
			var sbgpBuf bytes.Buffer
			_ = (&mp4ff.SbgpBox{
				Version:                 0,
				GroupingType:            "roll",
				SampleCounts:            []uint32{uint32(len(frag.samples))},
				GroupDescriptionIndices: []uint32{1},
			}).Encode(&sbgpBuf)
			rollSbgpBytes = sbgpBuf.Bytes()
		}

		trunFlags := uint32(0x000701)
		perSampleBytes := 12
		if hasAnyCTS {
			trunFlags |= 0x000800
			perSampleBytes = 16
		}
		trunPayload := make([]byte, 12+len(frag.samples)*perSampleBytes)
		if hasNegCTS {
			trunPayload[0] = 1
		}
		trunPayload[1] = byte(trunFlags >> 16)
		trunPayload[2] = byte(trunFlags >> 8)
		trunPayload[3] = byte(trunFlags)
		binary.BigEndian.PutUint32(trunPayload[4:8], uint32(len(frag.samples)))

		buildMoof := func(dataOffset int32, saioOffset int32) []byte {
			binary.BigEndian.PutUint32(trunPayload[8:12], uint32(dataOffset))
			off := 12
			for _, s := range frag.samples {
				binary.BigEndian.PutUint32(trunPayload[off:off+4], s.duration)
				binary.BigEndian.PutUint32(trunPayload[off+4:off+8], uint32(len(s.data)))
				var flags uint32
				if s.isSync {
					flags = 0x02000000
				} else {
					flags = 0x01010000
				}
				binary.BigEndian.PutUint32(trunPayload[off+8:off+12], flags)
				off += 12
				if hasAnyCTS {
					if hasNegCTS {
						binary.BigEndian.PutUint32(trunPayload[off:off+4], uint32(int32(s.cts)))
					} else {
						binary.BigEndian.PutUint32(trunPayload[off:off+4], uint32(s.cts))
					}
					off += 4
				}
			}
			trun := makeTestBox("trun", trunPayload)
			trafChildren := [][]byte{tfhd, tfdt}
			if len(rollSbgpBytes) > 0 {
				trafChildren = append(trafChildren, rollSbgpBytes)
			}
			if len(sencBox) > 0 {
				trafChildren = append(trafChildren, sencBox)
			}
			if len(saizBox) > 0 {
				saioP := make([]byte, 12)
				binary.BigEndian.PutUint32(saioP[4:8], 1)
				binary.BigEndian.PutUint32(saioP[8:12], uint32(saioOffset))
				trafChildren = append(trafChildren, saizBox, makeTestBox("saio", saioP))
			}
			trafChildren = append(trafChildren, trun)
			traf, _ := encodeContainerBox("traf", trafChildren...)
			moof, _ := encodeContainerBox("moof", mfhd, traf)
			return moof
		}

		var mdatPayload bytes.Buffer
		auxPrefixLen := 0
		if frag.externalAux && len(auxEntries) > 0 {
			mdatPayload.Write(auxConcat.Bytes())
			auxPrefixLen = auxConcat.Len()
		}
		for _, s := range frag.samples {
			mdatPayload.Write(s.data)
		}

		moof0 := buildMoof(0, 0)
		moofLen := len(moof0)
		var saioOff int32
		if frag.externalAux {
			saioOff = int32(moofLen + 8) // points to start of mdat payload where auxConcat lives
		} else if frag.staleSaioDiff != 0 {
			sencPos := bytes.Index(moof0, []byte("senc"))
			saioOff = int32(sencPos-4+16) + frag.staleSaioDiff
		}
		moof := buildMoof(int32(moofLen+8+auxPrefixLen), saioOff)
		mdat := makeTestBox("mdat", mdatPayload.Bytes())
		out.Write(moof)
		out.Write(mdat)

		for _, s := range frag.samples {
			decodeTime += uint64(s.duration)
		}
	}

	return out.Bytes()
}

func TestMuxInterleavedMP4_StreamingDecrypt_ByteIdenticalToDecryptStream(t *testing.T) {
	vKey := bytes.Repeat([]byte{0x13}, 16)
	vIV := bytes.Repeat([]byte{0x27}, 16)
	aKey := bytes.Repeat([]byte{0x45}, 16)
	aIV := bytes.Repeat([]byte{0x69}, 16)
	kidV := bytes.Repeat([]byte{0xA1}, 16)
	kidA := bytes.Repeat([]byte{0xB2}, 16)

	// Valid 23-byte HEVCDecoderConfigurationRecord (lengthSizeMinusOne=3, numOfArrays=0)
	// and valid 24-byte Dolby Vision DOVIDecoderConfigurationRecord (total box size 32).
	hvcCBox := makeTestBox("hvcC", []byte{1, 0x02, 0x20, 0, 0, 0, 0x90, 0, 0, 0, 0, 0, 0x99, 0xF0, 0, 0xFC, 0xFD, 0xFA, 0xFA, 0, 0, 0x0F, 0})
	dvcCBox := makeTestBox("dvcC", []byte{
		0x01, 0x00, 0x0A, 0x0E, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
	})
	colrBox := makeTestBox("colr", []byte{'n', 'c', 'l', 'x', 0, 9, 0, 16, 0, 9, 0})
	paspBox := makeTestBox("pasp", []byte{0, 0, 0, 1, 0, 0, 0, 1})
	btrtBox := makeTestBox("btrt", []byte{0, 1, 0, 0, 0, 0x80, 0, 0, 0, 0x40, 0, 0})
	esdsBox := makeTestBox("esds", []byte{0, 0, 0, 0, 0x03, 0x19, 0, 0, 0, 0x04, 0x11, 0x40, 0x15, 0, 0, 0, 0, 0x01, 0xF4, 0, 0, 0x01, 0xF4, 0, 0x05, 0x02, 0x11, 0x90, 0x06, 0x01, 0x02})

	vPlainSamples := makeDeterministicSamples(60, 260, 3000, 0x11, []int64{6000, 3000, 0, 3000}, 15)
	aPlainSamples := makeDeterministicSamples(94, 96, 1024, 0x77, nil, 1)

	makeCBCS19VideoFrags := func(perSampleIV bool, staleSaio int32) []encFragmentSpec {
		var frags []encFragmentSpec
		for start := 0; start < len(vPlainSamples); start += 15 {
			end := min(start+15, len(vPlainSamples))
			chunk := vPlainSamples[start:end]
			encSamples := make([]syntheticSample, len(chunk))
			subs := make([][]mp4ff.SubSamplePattern, len(chunk))
			var ivs [][]byte
			if perSampleIV {
				ivs = make([][]byte, len(chunk))
			}
			for i, s := range chunk {
				iv := vIV
				if perSampleIV {
					iv = make([]byte, 16)
					copy(iv, vIV)
					binary.BigEndian.PutUint32(iv[12:16], uint32(start+i+1))
					ivs[i] = iv
				}
				clearN := uint16(6)
				protN := uint32(len(s.data) - int(clearN))
				pattern := []mp4ff.SubSamplePattern{{BytesOfClearData: clearN, BytesOfProtectedData: protN}}
				subs[i] = pattern
				encSamples[i] = syntheticSample{
					data:     encryptSampleCBCSForTest(vKey, iv, s.data, 1, 9, pattern),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			frags = append(frags, encFragmentSpec{
				samples:       encSamples,
				ivs:           ivs,
				subsamples:    subs,
				staleSaioDiff: staleSaio,
			})
		}
		return frags
	}

	makeCBCSAudioFrags := func() []encFragmentSpec {
		var frags []encFragmentSpec
		for start := 0; start < len(aPlainSamples); start += 24 {
			end := min(start+24, len(aPlainSamples))
			chunk := aPlainSamples[start:end]
			encSamples := make([]syntheticSample, len(chunk))
			for i, s := range chunk {
				encSamples[i] = syntheticSample{
					data:     encryptSampleCBCSForTest(aKey, aIV, s.data, 0, 0, nil),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			frags = append(frags, encFragmentSpec{
				samples:  encSamples,
				omitSenc: true, // constant IV, no senc
			})
		}
		return frags
	}

	makeCENCAudioFrags := func(ivSize int, withSubs bool) []encFragmentSpec {
		var frags []encFragmentSpec
		for start := 0; start < len(aPlainSamples); start += 24 {
			end := min(start+24, len(aPlainSamples))
			chunk := aPlainSamples[start:end]
			encSamples := make([]syntheticSample, len(chunk))
			ivs := make([][]byte, len(chunk))
			var subs [][]mp4ff.SubSamplePattern
			if withSubs {
				subs = make([][]mp4ff.SubSamplePattern, len(chunk))
			}
			for i, s := range chunk {
				iv := make([]byte, ivSize)
				binary.BigEndian.PutUint64(iv[:8], uint64(0x1000+start+i))
				ivs[i] = iv
				var pattern []mp4ff.SubSamplePattern
				if withSubs {
					pattern = []mp4ff.SubSamplePattern{
						{BytesOfClearData: 8, BytesOfProtectedData: uint32(len(s.data) - 8)},
					}
					subs[i] = pattern
				}
				encSamples[i] = syntheticSample{
					data:     encryptSampleCTRForTest(aKey, iv, s.data, pattern),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			frags = append(frags, encFragmentSpec{
				samples:    encSamples,
				ivs:        ivs,
				subsamples: subs,
			})
		}
		return frags
	}

	makeCBC1VideoFrags := func() []encFragmentSpec {
		var frags []encFragmentSpec
		for start := 0; start < len(vPlainSamples); start += 15 {
			end := min(start+15, len(vPlainSamples))
			chunk := vPlainSamples[start:end]
			encSamples := make([]syntheticSample, len(chunk))
			subs := make([][]mp4ff.SubSamplePattern, len(chunk))
			for i, s := range chunk {
				// Split protected bytes across two subsamples (not 16-byte aligned!) to test cbc1 chaining.
				p1 := uint32(8)
				c2 := uint16(4)
				p2 := uint32(len(s.data) - 4 - int(p1) - int(c2))
				pattern := []mp4ff.SubSamplePattern{
					{BytesOfClearData: 4, BytesOfProtectedData: p1},
					{BytesOfClearData: c2, BytesOfProtectedData: p2},
				}
				subs[i] = pattern
				encSamples[i] = syntheticSample{
					data:     encryptSampleCBC1ForTest(vKey, vIV, s.data, pattern),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			frags = append(frags, encFragmentSpec{
				samples:    encSamples,
				subsamples: subs,
			})
		}
		return frags
	}

	t.Run("CBCS19_ConstIV_Video_And_CBCS_ConstIV_Audio_ByteIdentical", func(t *testing.T) {
		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       3840 << 16,
			height:      2160 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{{
				handlerType: "vide",
				codec:       "dvh1",
				width:       3840 << 16,
				height:      2160 << 16,
				extraBoxes:  [][]byte{hvcCBox, dvcCBox, colrBox, paspBox, btrtBox},
				encrypted:   true,
				scheme:      "cbcs",
				kid:         kidV,
				ivSize:      0,
				constIV:     vIV,
				cryptBlocks: 1,
				skipBlocks:  9,
			}},
			addSeigAndRoll: true,
			addPssh:        true,
			fragments:      makeCBCS19VideoFrags(false, 0),
		})
		aEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "soun",
			timescale:   48000,
			elst:        []parsedElstEntry{{SegmentDuration: 0, MediaTime: 2112, MediaRateInteger: 1}},
			entries: []encryptedEntrySpec{{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   48000,
				extraBoxes:  [][]byte{esdsBox},
				encrypted:   true,
				scheme:      "cbcs",
				kid:         kidA,
				ivSize:      0,
				constIV:     aIV,
			}},
			addSeigAndRoll: true,
			addPssh:        true,
			fragments:      makeCBCSAudioFrags(),
		})

		vDec, err := NewCBCSDecrypter(vKey, vIV, 1, 9)
		if err != nil {
			t.Fatal(err)
		}
		aDec, err := NewCBCSDecrypter(aKey, aIV, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		vKeyOf := func(desc int, fresh bool) (SampleDecrypter, error) { return vDec, nil }
		aKeyOf := func(desc int, fresh bool) (SampleDecrypter, error) { return aDec, nil }

		// Pipeline A: DecryptStream -> MuxInterleavedMP4
		var decVBuf, decABuf bytes.Buffer
		if err := DecryptStream(context.Background(), bytes.NewReader(vEnc), &decVBuf, vKeyOf, StreamOptions{}); err != nil {
			t.Fatalf("DecryptStream(video): %v", err)
		}
		if err := DecryptStream(context.Background(), bytes.NewReader(aEnc), &decABuf, aKeyOf, StreamOptions{}); err != nil {
			t.Fatalf("DecryptStream(audio): %v", err)
		}
		var legacyOut bytes.Buffer
		legacyRes, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(decVBuf.Bytes()), bytes.NewReader(decABuf.Bytes()), &legacyOut, InterleavedMuxOptions{
			MajorBrand:  "M4V ",
			HeadPadding: 1024,
		})
		if err != nil {
			t.Fatalf("legacy MuxInterleavedMP4: %v", err)
		}

		// Pipeline B: single-step streaming decrypt+mux (test both 1 worker and 4 workers)
		for _, workers := range []int{1, 4} {
			var streamOut bytes.Buffer
			streamRes, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aEnc), &streamOut, InterleavedMuxOptions{
				MajorBrand:     "M4V ",
				HeadPadding:    1024,
				VideoDecrypt:   &InterleavedTrackDecrypt{KeyOf: vKeyOf},
				AudioDecrypt:   &InterleavedTrackDecrypt{KeyOf: aKeyOf},
				DecryptWorkers: workers,
			})
			if err != nil {
				t.Fatalf("streaming MuxInterleavedMP4(workers=%d): %v", workers, err)
			}
			if !reflect.DeepEqual(streamRes, legacyRes) {
				t.Fatalf("result summary mismatch (workers=%d): got %+v want %+v", workers, streamRes, legacyRes)
			}
			if !bytes.Equal(streamOut.Bytes(), legacyOut.Bytes()) {
				t.Fatalf("streaming output (workers=%d) is not byte-identical to DecryptStream + MuxInterleavedMP4 (len %d vs %d)",
					workers, streamOut.Len(), legacyOut.Len())
			}
		}

		// Verify clean container, preserved DV/HDR boxes, no encryption residue, and exact payloads.
		muxed := legacyOut.Bytes()
		if err := VerifyMP4Layout(context.Background(), bytes.NewReader(muxed), int64(len(muxed))); err != nil {
			t.Fatalf("VerifyMP4Layout: %v", err)
		}
		for _, forbidden := range [][]byte{[]byte("encv"), []byte("enca"), []byte("sinf"), []byte("pssh"), []byte("seig"), []byte("seam"), []byte("senc")} {
			if bytes.Contains(muxed, forbidden) {
				t.Fatalf("muxed output unexpectedly contains %q", string(forbidden))
			}
		}
		for _, wantBox := range [][]byte{hvcCBox, dvcCBox, colrBox, paspBox, btrtBox, esdsBox} {
			if !bytes.Contains(muxed, wantBox) {
				t.Fatalf("muxed output missing verbatim box %q", string(wantBox[4:8]))
			}
		}
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatalf("read back video: %v", err)
		}
		outA, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "soun")
		if err != nil {
			t.Fatalf("read back audio: %v", err)
		}
		for i, got := range outV.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlainSamples[i].data) {
				t.Fatalf("video sample %d decrypted payload mismatch", i)
			}
		}
		for i, got := range outA.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], aPlainSamples[i].data) {
				t.Fatalf("audio sample %d decrypted payload mismatch", i)
			}
		}
	})

	t.Run("CBCS19_PerSampleIV_StaleSaio_Video_And_CENC_Subsamples_Audio_ByteIdentical", func(t *testing.T) {
		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       1920 << 16,
			height:      1080 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{{
				handlerType: "vide",
				codec:       "hvc1",
				width:       1920 << 16,
				height:      1080 << 16,
				extraBoxes:  [][]byte{hvcCBox, colrBox},
				encrypted:   true,
				scheme:      "cbcs",
				kid:         kidV,
				ivSize:      16,
				cryptBlocks: 1,
				skipBlocks:  9,
			}},
			fragments: makeCBCS19VideoFrags(true, -4), // stale Apple saio offset lagging by 4 bytes
		})
		aEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "soun",
			timescale:   48000,
			entries: []encryptedEntrySpec{{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   48000,
				extraBoxes:  [][]byte{esdsBox},
				encrypted:   true,
				scheme:      "cenc",
				kid:         kidA,
				ivSize:      8,
			}},
			fragments: makeCENCAudioFrags(8, true),
		})

		vDec, err := NewCBCSDecrypter(vKey, nil, 1, 9)
		if err != nil {
			t.Fatal(err)
		}
		aDec, err := NewCENCDecrypter(aKey)
		if err != nil {
			t.Fatal(err)
		}
		vKeyOf := func(int, bool) (SampleDecrypter, error) { return vDec, nil }
		aKeyOf := func(int, bool) (SampleDecrypter, error) { return aDec, nil }

		var decV, decA, legacyOut, streamOut bytes.Buffer
		if err := DecryptStream(context.Background(), bytes.NewReader(vEnc), &decV, vKeyOf, StreamOptions{}); err != nil {
			t.Fatalf("DecryptStream(video): %v", err)
		}
		if err := DecryptStream(context.Background(), bytes.NewReader(aEnc), &decA, aKeyOf, StreamOptions{}); err != nil {
			t.Fatalf("DecryptStream(audio): %v", err)
		}
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(decV.Bytes()), bytes.NewReader(decA.Bytes()), &legacyOut, InterleavedMuxOptions{}); err != nil {
			t.Fatalf("legacy MuxInterleavedMP4: %v", err)
		}
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aEnc), &streamOut, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: vKeyOf},
			AudioDecrypt: &InterleavedTrackDecrypt{KeyOf: aKeyOf},
		}); err != nil {
			t.Fatalf("streaming MuxInterleavedMP4: %v", err)
		}
		if !bytes.Equal(streamOut.Bytes(), legacyOut.Bytes()) {
			t.Fatalf("streaming output differs from DecryptStream + MuxInterleavedMP4")
		}
	})

	t.Run("CBC1_Video_And_CENC16_Audio", func(t *testing.T) {
		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       1920 << 16,
			height:      1080 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{{
				handlerType: "vide",
				codec:       "hvc1",
				width:       1920 << 16,
				height:      1080 << 16,
				extraBoxes:  [][]byte{hvcCBox},
				encrypted:   true,
				scheme:      "cbc1",
				kid:         kidV,
				ivSize:      0,
				constIV:     vIV,
			}},
			fragments: makeCBC1VideoFrags(),
		})
		aEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "soun",
			timescale:   48000,
			entries: []encryptedEntrySpec{{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   48000,
				extraBoxes:  [][]byte{esdsBox},
				encrypted:   true,
				scheme:      "cenc",
				kid:         kidA,
				ivSize:      16,
			}},
			fragments: makeCENCAudioFrags(16, false),
		})

		vDec, err := NewSampleDecrypter(InitEncryption{Scheme: "cbc1", DefaultConstantIV: vIV}, vKey)
		if err != nil {
			t.Fatal(err)
		}
		aDec, err := NewCENCDecrypter(aKey)
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aEnc), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return vDec, nil }},
			AudioDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return aDec, nil }},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(cbc1+cenc): %v", err)
		}
		muxed := out.Bytes()
		if err := VerifyMP4Layout(context.Background(), bytes.NewReader(muxed), int64(len(muxed))); err != nil {
			t.Fatalf("VerifyMP4Layout: %v", err)
		}
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		outA, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "soun")
		if err != nil {
			t.Fatal(err)
		}
		for i, got := range outV.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlainSamples[i].data) {
				t.Fatalf("cbc1 video sample %d mismatch", i)
			}
		}
		for i, got := range outA.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], aPlainSamples[i].data) {
				t.Fatalf("cenc audio sample %d mismatch", i)
			}
		}
	})

	t.Run("ClearTrackPassthroughWhenDecryptConfigured", func(t *testing.T) {
		vClear := buildSyntheticTrackMP4(t, syntheticTrackSpec{
			handlerType: "vide",
			codec:       "avc1",
			timescale:   30000,
			width:       1280 << 16,
			height:      720 << 16,
			matrix:      identityMatrix36,
			extraBoxes:  [][]byte{makeTestBox("avcC", []byte{1, 0x64, 0, 0x1F, 0xFF})},
			fragmented:  true,
			fragSize:    10,
			samples:     makeDeterministicSamples(30, 120, 1000, 0x33, nil, 10),
		})
		aEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "soun",
			timescale:   48000,
			entries: []encryptedEntrySpec{{
				handlerType: "soun",
				codec:       "mp4a",
				timescale:   48000,
				extraBoxes:  [][]byte{esdsBox},
				encrypted:   true,
				scheme:      "cbcs",
				kid:         kidA,
				ivSize:      0,
				constIV:     aIV,
			}},
			fragments: makeCBCSAudioFrags(),
		})

		var videoKeyCalls atomic.Int32
		aDec, err := NewCBCSDecrypter(aKey, aIV, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vClear), bytes.NewReader(aEnc), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(int, bool) (SampleDecrypter, error) {
					videoKeyCalls.Add(1)
					return nil, errors.New("should not be called for clear video")
				},
			},
			AudioDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(int, bool) (SampleDecrypter, error) { return aDec, nil },
			},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(clear video + enc audio): %v", err)
		}
		if videoKeyCalls.Load() != 0 {
			t.Fatalf("KeyOf called %d times on unencrypted video track", videoKeyCalls.Load())
		}
		if err := VerifyMP4Layout(context.Background(), bytes.NewReader(out.Bytes()), int64(out.Len())); err != nil {
			t.Fatalf("VerifyMP4Layout: %v", err)
		}
	})
}

func TestMuxInterleavedMP4_StreamingDecrypt_MultiStsdAndMixedFragments(t *testing.T) {
	avcCA := makeTestBox("avcC", []byte{1, 0x64, 0, 0x28, 0xFF, 0xE1, 0, 2, 0x67, 0x64})
	avcCB := makeTestBox("avcC", []byte{1, 0x4D, 0, 0x1F, 0xFF, 0xE1, 0, 2, 0x67, 0x4D})
	esdsBox := makeTestBox("esds", []byte{0, 0, 0, 0, 3, 2, 0, 0})

	key2 := bytes.Repeat([]byte{0x22}, 16)
	iv2 := bytes.Repeat([]byte{0x2A}, 16)
	key3 := bytes.Repeat([]byte{0x33}, 16)
	iv3 := bytes.Repeat([]byte{0x3B}, 16)

	vPlain := makeDeterministicSamples(45, 160, 3000, 0x55, nil, 15)
	aPlain := makeDeterministicSamples(60, 64, 1024, 0x88, nil, 1)
	aClear := buildSyntheticTrackMP4(t, syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{esdsBox},
		fragmented:  true,
		fragSize:    20,
		samples:     aPlain,
	})

	t.Run("MultiStsd_ClearPlusTwoKeys_DeduplicatedOutputStsd", func(t *testing.T) {
		// Entry 1: clear avc1; Entry 2: encv (key2, iv2); Entry 3: encv (key3, iv3).
		// All share identical avcCA -> output stsd deduplicates to 1 entry while
		// Pass 2 calls KeyOf(2) and KeyOf(3) and never calls KeyOf(1).
		encFrag := func(src []syntheticSample, descIdx uint32, key, iv []byte) encFragmentSpec {
			samples := make([]syntheticSample, len(src))
			subs := make([][]mp4ff.SubSamplePattern, len(src))
			for i, s := range src {
				if key == nil {
					samples[i] = s
					continue
				}
				pat := []mp4ff.SubSamplePattern{{BytesOfClearData: 5, BytesOfProtectedData: uint32(len(s.data) - 5)}}
				subs[i] = pat
				samples[i] = syntheticSample{
					data:     encryptSampleCBCSForTest(key, iv, s.data, 1, 9, pat),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			return encFragmentSpec{
				descIndex:  descIdx,
				samples:    samples,
				subsamples: subs,
				omitSenc:   key == nil,
			}
		}

		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       1920 << 16,
			height:      1080 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{
				{handlerType: "vide", codec: "avc1", width: 1920 << 16, height: 1080 << 16, extraBoxes: [][]byte{avcCA}, encrypted: false},
				{handlerType: "vide", codec: "avc1", width: 1920 << 16, height: 1080 << 16, extraBoxes: [][]byte{avcCA}, encrypted: true, scheme: "cbcs", ivSize: 0, constIV: iv2, cryptBlocks: 1, skipBlocks: 9},
				{handlerType: "vide", codec: "avc1", width: 1920 << 16, height: 1080 << 16, extraBoxes: [][]byte{avcCA}, encrypted: true, scheme: "cbcs", ivSize: 0, constIV: iv3, cryptBlocks: 1, skipBlocks: 9},
			},
			fragments: []encFragmentSpec{
				encFrag(vPlain[0:15], 1, nil, nil),
				encFrag(vPlain[15:30], 2, key2, iv2),
				encFrag(vPlain[30:45], 3, key3, iv3),
			},
		})

		// Intentionally pass nil defaultIV to NewCBCSDecrypter to confirm Pass 2
		// feeds each entry's distinct tenc DefaultConstantIV into SampleEncryption.IV.
		dec2, err := NewCBCSDecrypter(key2, nil, 1, 9)
		if err != nil {
			t.Fatal(err)
		}
		dec3, err := NewCBCSDecrypter(key3, nil, 1, 9)
		if err != nil {
			t.Fatal(err)
		}
		seenDescs := make(map[int]int)
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			InterleaveWindow: 700 * time.Millisecond, // crosses fragment boundaries inside chunks
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(desc int, fresh bool) (SampleDecrypter, error) {
					seenDescs[desc]++
					switch desc {
					case 2:
						return dec2, nil
					case 3:
						return dec3, nil
					default:
						return nil, fmt.Errorf("unexpected KeyOf(%d)", desc)
					}
				},
			},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(multi-stsd): %v", err)
		}
		if seenDescs[1] != 0 || seenDescs[2] != 1 || seenDescs[3] != 1 {
			t.Fatalf("unexpected KeyOf call counts: %+v", seenDescs)
		}
		muxed := out.Bytes()
		if err := VerifyMP4Layout(context.Background(), bytes.NewReader(muxed), int64(len(muxed))); err != nil {
			t.Fatalf("VerifyMP4Layout: %v", err)
		}
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		if outV.StsdEntryCount != 1 {
			t.Fatalf("expected deduplicated output stsd entry_count=1, got %d", outV.StsdEntryCount)
		}
		for i, got := range outV.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlain[i].data) {
				t.Fatalf("sample %d payload mismatch", i)
			}
		}
	})

	t.Run("MultiStsd_DistinctCodecConfigsPreserved", func(t *testing.T) {
		mkFrag := func(src []syntheticSample, descIdx uint32, key, iv []byte) encFragmentSpec {
			samples := make([]syntheticSample, len(src))
			for i, s := range src {
				samples[i] = syntheticSample{
					data:     encryptSampleCBCSForTest(key, iv, s.data, 0, 0, nil),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			return encFragmentSpec{descIndex: descIdx, samples: samples, omitSenc: true}
		}
		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       1920 << 16,
			height:      1080 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{
				{handlerType: "vide", codec: "avc1", width: 1920 << 16, height: 1080 << 16, extraBoxes: [][]byte{avcCA}, encrypted: true, scheme: "cbcs", ivSize: 0, constIV: iv2},
				{handlerType: "vide", codec: "avc1", width: 1280 << 16, height: 720 << 16, extraBoxes: [][]byte{avcCB}, encrypted: true, scheme: "cbcs", ivSize: 0, constIV: iv3},
			},
			fragments: []encFragmentSpec{
				mkFrag(vPlain[0:20], 1, key2, iv2),
				mkFrag(vPlain[20:45], 2, key3, iv3),
			},
		})
		dec1, _ := NewCBCSDecrypter(key2, iv2, 0, 0)
		dec2, _ := NewCBCSDecrypter(key3, iv3, 0, 0)
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(desc int, fresh bool) (SampleDecrypter, error) {
					if desc == 1 {
						return dec1, nil
					}
					return dec2, nil
				},
			},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(distinct stsd): %v", err)
		}
		muxed := out.Bytes()
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		if outV.StsdEntryCount != 2 {
			t.Fatalf("expected 2 distinct output stsd entries, got %d", outV.StsdEntryCount)
		}
		if !bytes.Contains(outV.StsdRaw, avcCA) || !bytes.Contains(outV.StsdRaw, avcCB) {
			t.Fatal("expected both avcCA and avcCB preserved in output stsd")
		}
		for i, got := range outV.Samples {
			wantDesc := uint32(1)
			if i >= 20 {
				wantDesc = 2
			}
			if got.DescIndex != wantDesc {
				t.Fatalf("sample %d out descIndex=%d, want %d", i, got.DescIndex, wantDesc)
			}
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlain[i].data) {
				t.Fatalf("sample %d payload mismatch", i)
			}
		}
	})

	t.Run("CENC_ClearLeadPlusEncryptedAndExternalSaizSaio", func(t *testing.T) {
		// Fragment 0: clear lead (no senc, no constIV)
		// Fragment 1: standard senc CENC (8B IV + subsamples)
		// Fragment 2: external saiz+saio pointing into mdat (no senc box)
		mkCencFrag := func(src []syntheticSample, baseIV uint64, externalAux bool) encFragmentSpec {
			samples := make([]syntheticSample, len(src))
			ivs := make([][]byte, len(src))
			subs := make([][]mp4ff.SubSamplePattern, len(src))
			for i, s := range src {
				iv := make([]byte, 8)
				binary.BigEndian.PutUint64(iv, baseIV+uint64(i))
				ivs[i] = iv
				pat := []mp4ff.SubSamplePattern{{BytesOfClearData: 6, BytesOfProtectedData: uint32(len(s.data) - 6)}}
				subs[i] = pat
				samples[i] = syntheticSample{
					data:     encryptSampleCTRForTest(key2, iv, s.data, pat),
					duration: s.duration,
					cts:      s.cts,
					isSync:   s.isSync,
				}
			}
			return encFragmentSpec{samples: samples, ivs: ivs, subsamples: subs, externalAux: externalAux}
		}
		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       1920 << 16,
			height:      1080 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{{
				handlerType: "vide",
				codec:       "avc1",
				width:       1920 << 16,
				height:      1080 << 16,
				extraBoxes:  [][]byte{avcCA},
				encrypted:   true,
				scheme:      "cenc",
				ivSize:      8,
			}},
			fragments: []encFragmentSpec{
				{samples: vPlain[0:15], omitSenc: true},
				mkCencFrag(vPlain[15:30], 0x100, false),
				mkCencFrag(vPlain[30:45], 0x200, true),
			},
		})
		dec, err := NewCENCDecrypter(key2)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(clear lead + external saiz/saio): %v", err)
		}
		muxed := out.Bytes()
		if err := VerifyMP4Layout(context.Background(), bytes.NewReader(muxed), int64(len(muxed))); err != nil {
			t.Fatalf("VerifyMP4Layout: %v", err)
		}
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		for i, got := range outV.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlain[i].data) {
				t.Fatalf("sample %d payload mismatch", i)
			}
		}
	})
}

func TestMuxInterleavedMP4_StreamingDecrypt_CheckRetryAndErrors(t *testing.T) {
	goodKey := bytes.Repeat([]byte{0x5A}, 16)
	badKey := bytes.Repeat([]byte{0xEE}, 16)
	iv := bytes.Repeat([]byte{0x7C}, 16)
	avcC := makeTestBox("avcC", []byte{1, 0x64, 0, 0x28, 0xFF})
	esds := makeTestBox("esds", []byte{0, 0, 0, 0, 0x03, 0x19, 0, 0, 0, 0x04, 0x11, 0x40, 0x15, 0, 0, 0, 0, 0x01, 0xF4, 0, 0, 0x01, 0xF4, 0, 0x05, 0x02, 0x11, 0x90, 0x06, 0x01, 0x02})

	// Plaintext samples carry a known magic prefix so Check can deterministically verify decryption.
	vPlain := makeDeterministicSamples(30, 128, 3000, 0x10, nil, 15)
	for i := range vPlain {
		copy(vPlain[i].data[:4], []byte{0x00, 0x00, 0x00, 0x7C})
		vPlain[i].data[4] = 0x65
	}
	vEncSamples := make([]syntheticSample, len(vPlain))
	for i, s := range vPlain {
		vEncSamples[i] = syntheticSample{
			data:     encryptSampleCBCSForTest(goodKey, iv, s.data, 0, 0, nil),
			duration: s.duration,
			isSync:   s.isSync,
		}
	}
	vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
		handlerType: "vide",
		timescale:   90000,
		width:       1280 << 16,
		height:      720 << 16,
		matrix:      identityMatrix36,
		entries: []encryptedEntrySpec{{
			handlerType: "vide",
			codec:       "avc1",
			width:       1280 << 16,
			height:      720 << 16,
			extraBoxes:  [][]byte{avcC},
			encrypted:   true,
			scheme:      "cbcs",
			ivSize:      0,
			constIV:     iv,
		}},
		fragments: []encFragmentSpec{
			{samples: vEncSamples[0:15], omitSenc: true},
			{samples: vEncSamples[15:30], omitSenc: true},
		},
	})
	aClear := buildSyntheticTrackMP4(t, syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{esds},
		fragmented:  true,
		fragSize:    15,
		samples:     makeDeterministicSamples(45, 48, 1024, 0x40, nil, 1),
	})

	checkMagic := func(samples [][]byte) bool {
		if len(samples) == 0 || len(samples[0]) < 5 {
			return false
		}
		return bytes.Equal(samples[0][:5], []byte{0x00, 0x00, 0x00, 0x7C, 0x65})
	}

	goodDec, _ := NewCBCSDecrypter(goodKey, iv, 0, 0)
	badDec, _ := NewCBCSDecrypter(badKey, iv, 0, 0)

	t.Run("CheckFailureTriggersFreshKeyRetry", func(t *testing.T) {
		var calls []bool
		var out bytes.Buffer
		_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(desc int, fresh bool) (SampleDecrypter, error) {
					calls = append(calls, fresh)
					if !fresh {
						return badDec, nil
					}
					return goodDec, nil
				},
				Check: checkMagic,
			},
		})
		if err != nil {
			t.Fatalf("expected fresh-key retry to succeed, got: %v", err)
		}
		if len(calls) != 2 || calls[0] != false || calls[1] != true {
			t.Fatalf("expected KeyOf calls [false, true], got %v", calls)
		}
		muxed := out.Bytes()
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		for i, got := range outV.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlain[i].data) {
				t.Fatalf("sample %d mismatch after key refresh retry", i)
			}
		}
	})

	t.Run("CheckFailsAfterRefreshReturnsErrPlausibilityFailed", func(t *testing.T) {
		dir := t.TempDir()
		vPath := filepath.Join(dir, "v.mp4")
		aPath := filepath.Join(dir, "a.mp4")
		outPath := filepath.Join(dir, "out.mp4")
		_ = os.WriteFile(vPath, vEnc, 0o600)
		_ = os.WriteFile(aPath, aClear, 0o600)

		_, err := MuxInterleavedMP4File(context.Background(), vPath, aPath, outPath, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(desc int, fresh bool) (SampleDecrypter, error) { return badDec, nil },
				Check: checkMagic,
			},
		})
		if !errors.Is(err, ErrPlausibilityFailed) {
			t.Fatalf("expected ErrPlausibilityFailed, got %v", err)
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 2 {
			t.Fatalf("expected failed MuxInterleavedMP4File to clean up temp/output files, found %d entries", len(entries))
		}
	})

	t.Run("MissingKeyOfPreservesOriginalError", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  *InterleavedTrackDecrypt
		}{
			{name: "NilDecrypt", cfg: nil},
			{name: "NilKeyOf", cfg: &InterleavedTrackDecrypt{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var out bytes.Buffer
				_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
					VideoDecrypt: tc.cfg,
				})
				if err == nil || !strings.Contains(err.Error(), "encrypted sample entry (enca/encv/sinf) is not supported; decrypt input first") {
					t.Fatalf("expected original encrypted-input error, got: %v", err)
				}
			})
		}
	})

	t.Run("KeyOfErrorPropagates", func(t *testing.T) {
		sentinel := errors.New("license server rejected")
		var out bytes.Buffer
		_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(int, bool) (SampleDecrypter, error) { return nil, sentinel },
			},
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
	})

	t.Run("CorruptSencSubsampleExceedingSampleSizeRejectedInPass1", func(t *testing.T) {
		badSubVideo := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       640 << 16,
			height:      360 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{{
				handlerType: "vide",
				codec:       "avc1",
				width:       640 << 16,
				height:      360 << 16,
				extraBoxes:  [][]byte{avcC},
				encrypted:   true,
				scheme:      "cbcs",
				ivSize:      0,
				constIV:     iv,
				cryptBlocks: 1,
				skipBlocks:  9,
			}},
			fragments: []encFragmentSpec{{
				samples: vEncSamples[0:1],
				subsamples: [][]mp4ff.SubSamplePattern{{
					{BytesOfClearData: 10, BytesOfProtectedData: uint32(len(vEncSamples[0].data) + 64)},
				}},
			}},
		})
		var keyCalled atomic.Int32
		var out bytes.Buffer
		_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(badSubVideo), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(int, bool) (SampleDecrypter, error) {
					keyCalled.Add(1)
					return goodDec, nil
				},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "subsample range") {
			t.Fatalf("expected subsample bounds error, got: %v", err)
		}
		if keyCalled.Load() != 0 || out.Len() != 0 {
			t.Fatalf("corrupt senc should fail in Pass 1 before Pass 2 writes (keyCalled=%d outLen=%d)", keyCalled.Load(), out.Len())
		}
	})

	t.Run("ContextCancellationAbortsCleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var out bytes.Buffer
		_, err := MuxInterleavedMP4(ctx, bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{
				KeyOf: func(int, bool) (SampleDecrypter, error) {
					cancel()
					return goodDec, nil
				},
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

// encryptRealFMP4File takes a real ffmpeg-generated fragmented MP4 (single track)
// and encrypts every fragment in place as CBCS 1:9 (video with NAL clear prefix),
// CBCS full-sample constant IV (audio), or CENC 8B per-sample IV (audio).
func encryptRealFMP4File(t *testing.T, raw []byte, handlerType, scheme string, key, constIV []byte, cryptBlocks, skipBlocks byte) []byte {
	t.Helper()
	var (
		initSeg *mp4ff.InitSegment
		off     uint64
		err     error
	)
	r := bytes.NewReader(raw)
	initSeg, off, err = ReadInitSegment(r, 0)
	if err != nil {
		t.Fatalf("ReadInitSegment: %v", err)
	}
	trak := initSeg.Moov.Traks[0]
	stsd := trak.Mdia.Minf.Stbl.Stsd
	var origCodec string
	ivSize := byte(0)
	if scheme == "cenc" {
		ivSize = 8
	}
	kid := bytes.Repeat([]byte{0xD1}, 16)
	sinfRaw := makeSinfBoxBytes(stsd.Children[0].Type(), scheme, kid, ivSize, constIV, cryptBlocks, skipBlocks, 1)
	sinfBox, err := mp4ff.DecodeBox(0, bytes.NewReader(sinfRaw))
	if err != nil {
		t.Fatalf("decode sinf: %v", err)
	}
	switch entry := stsd.Children[0].(type) {
	case *mp4ff.VisualSampleEntryBox:
		origCodec = entry.Type()
		entry.SetType("encv")
		entry.AddChild(sinfBox)
	case *mp4ff.AudioSampleEntryBox:
		origCodec = entry.Type()
		entry.SetType("enca")
		entry.AddChild(sinfBox)
	default:
		t.Fatalf("unexpected stsd entry type %T", entry)
	}
	_ = origCodec

	var out bytes.Buffer
	if err := initSeg.Encode(&out); err != nil {
		t.Fatalf("encode encrypted init: %v", err)
	}
	trex := trackTrex(initSeg.Moov, trak.Tkhd.TrackID)
	sampleCounter := uint64(1)

	for {
		frag, nextOff, err := ReadNextFragment(r, off)
		if err != nil {
			t.Fatalf("ReadNextFragment: %v", err)
		}
		off = nextOff
		if frag == nil {
			break
		}
		fullSamples, err := frag.GetFullSamples(trex)
		if err != nil {
			t.Fatalf("GetFullSamples: %v", err)
		}
		encParts := make([][]byte, len(fullSamples))
		var (
			ivs  []mp4ff.InitializationVector
			subs [][]mp4ff.SubSamplePattern
		)
		useSubsamples := handlerType == "vide" && scheme == "cbcs"
		for i, fs := range fullSamples {
			var encSample []byte
			switch scheme {
			case "cbcs":
				if useSubsamples {
					clearN := uint16(min(16, len(fs.Data)))
					protN := uint32(len(fs.Data) - int(clearN))
					pat := []mp4ff.SubSamplePattern{{BytesOfClearData: clearN, BytesOfProtectedData: protN}}
					subs = append(subs, pat)
					encSample = encryptSampleCBCSForTest(key, constIV, fs.Data, int(cryptBlocks), int(skipBlocks), pat)
				} else {
					encSample = encryptSampleCBCSForTest(key, constIV, fs.Data, int(cryptBlocks), int(skipBlocks), nil)
				}
			case "cenc":
				iv := make([]byte, 8)
				binary.BigEndian.PutUint64(iv, sampleCounter)
				sampleCounter++
				ivs = append(ivs, iv)
				encSample = encryptSampleCTRForTest(key, iv, fs.Data, nil)
			default:
				t.Fatalf("unsupported test scheme %q", scheme)
			}
			encParts[i] = encSample
		}

		// Attach senc when needed (CBCS with subsamples or CENC per-sample IVs)
		// and adjust trun.DataOffset by senc size.
		var addedBytes uint64
		if len(ivs) > 0 || len(subs) > 0 {
			var sencFlags uint32
			if len(subs) > 0 {
				sencFlags = 0x2
			}
			var sencP []byte
			sencP = binary.BigEndian.AppendUint32(sencP, sencFlags)
			sencP = binary.BigEndian.AppendUint32(sencP, uint32(len(fullSamples)))
			for i := range fullSamples {
				if i < len(ivs) {
					sencP = append(sencP, ivs[i]...)
				}
				if i < len(subs) {
					sencP = binary.BigEndian.AppendUint16(sencP, uint16(len(subs[i])))
					for _, sub := range subs[i] {
						sencP = binary.BigEndian.AppendUint16(sencP, sub.BytesOfClearData)
						sencP = binary.BigEndian.AppendUint32(sencP, sub.BytesOfProtectedData)
					}
				}
			}
			sencRaw := makeTestBox("senc", sencP)
			sencBox, err := mp4ff.DecodeBox(0, bytes.NewReader(sencRaw))
			if err != nil {
				t.Fatalf("decode senc: %v", err)
			}
			frag.Moof.Traf.AddChild(sencBox)
			addedBytes = sencBox.Size()
		}
		for _, trun := range frag.Moof.Traf.Truns {
			if trun.HasDataOffset() {
				trun.DataOffset += int32(addedBytes)
			}
		}
		frag.Mdat.Data = nil
		frag.Mdat.DataParts = encParts
		if err := frag.Encode(&out); err != nil {
			t.Fatalf("encode encrypted fragment: %v", err)
		}
	}
	return out.Bytes()
}

func TestMuxInterleavedMP4_StreamingDecrypt_FFmpegRealInterop(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found in PATH")
	}

	dir := t.TempDir()
	clearVPath := filepath.Join(dir, "clear_v.mp4")
	clearAPath := filepath.Join(dir, "clear_a.mp4")

	// Generate real H.264 (with B-frames!) fMP4 + AAC fMP4 via ffmpeg.
	cmdV := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", "30",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof", clearVPath)
	if out, err := cmdV.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate video: %v\n%s", err, string(out))
	}
	cmdA := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-c:a", "aac", "-b:a", "128k",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof", clearAPath)
	if out, err := cmdA.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate audio: %v\n%s", err, string(out))
	}

	clearVBytes, err := os.ReadFile(clearVPath)
	if err != nil {
		t.Fatal(err)
	}
	clearABytes, err := os.ReadFile(clearAPath)
	if err != nil {
		t.Fatal(err)
	}

	vKey := bytes.Repeat([]byte{0x19}, 16)
	vIV := bytes.Repeat([]byte{0x2B}, 16)
	aKey := bytes.Repeat([]byte{0x3C}, 16)
	aIV := bytes.Repeat([]byte{0x4D}, 16)

	for _, audioScheme := range []string{"cbcs", "cenc"} {
		t.Run("CBCS19_Video_And_"+strings.ToUpper(audioScheme)+"_Audio", func(t *testing.T) {
			subDir := filepath.Join(dir, audioScheme)
			if err := os.MkdirAll(subDir, 0o700); err != nil {
				t.Fatal(err)
			}
			encVPath := filepath.Join(subDir, "enc_v.mp4")
			encAPath := filepath.Join(subDir, "enc_a.mp4")
			encVBytes := encryptRealFMP4File(t, clearVBytes, "vide", "cbcs", vKey, vIV, 1, 9)
			encABytes := encryptRealFMP4File(t, clearABytes, "soun", audioScheme, aKey, aIV, 0, 0)
			if err := os.WriteFile(encVPath, encVBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(encAPath, encABytes, 0o600); err != nil {
				t.Fatal(err)
			}

			vDec, err := NewCBCSDecrypter(vKey, vIV, 1, 9)
			if err != nil {
				t.Fatal(err)
			}
			var aDec SampleDecrypter
			if audioScheme == "cbcs" {
				aDec, err = NewCBCSDecrypter(aKey, aIV, 0, 0)
			} else {
				aDec, err = NewCENCDecrypter(aKey)
			}
			if err != nil {
				t.Fatal(err)
			}
			vKeyOf := func(int, bool) (SampleDecrypter, error) { return vDec, nil }
			aKeyOf := func(int, bool) (SampleDecrypter, error) { return aDec, nil }

			// 1. Streaming single-step decrypt + mux directly into subDir.
			streamOutPath := filepath.Join(subDir, "muxed.mp4")
			if _, err := MuxInterleavedMP4File(context.Background(), encVPath, encAPath, streamOutPath, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: vKeyOf},
				AudioDecrypt: &InterleavedTrackDecrypt{KeyOf: aKeyOf},
			}); err != nil {
				t.Fatalf("MuxInterleavedMP4File(streaming): %v", err)
			}

			// Confirm zero stray intermediate files in subDir (only enc_v, enc_a, muxed).
			entries, err := os.ReadDir(subDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 3 {
				t.Fatalf("expected exactly 3 files (enc_v, enc_a, muxed), got %d", len(entries))
			}

			// 2. Legacy 2-step DecryptStream + MuxInterleavedMP4File into separate dir.
			legacyDir := filepath.Join(dir, audioScheme+"_legacy")
			if err := os.MkdirAll(legacyDir, 0o700); err != nil {
				t.Fatal(err)
			}
			decVPath := filepath.Join(legacyDir, "dec_v.mp4")
			decAPath := filepath.Join(legacyDir, "dec_a.mp4")
			legacyOutPath := filepath.Join(legacyDir, "muxed.mp4")
			var decVBuf, decABuf bytes.Buffer
			if err := DecryptStream(context.Background(), bytes.NewReader(encVBytes), &decVBuf, vKeyOf, StreamOptions{}); err != nil {
				t.Fatalf("DecryptStream(video): %v", err)
			}
			if err := DecryptStream(context.Background(), bytes.NewReader(encABytes), &decABuf, aKeyOf, StreamOptions{}); err != nil {
				t.Fatalf("DecryptStream(audio): %v", err)
			}
			if err := os.WriteFile(decVPath, decVBuf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(decAPath, decABuf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := MuxInterleavedMP4File(context.Background(), decVPath, decAPath, legacyOutPath, InterleavedMuxOptions{}); err != nil {
				t.Fatalf("MuxInterleavedMP4File(legacy): %v", err)
			}

			streamBytes, _ := os.ReadFile(streamOutPath)
			legacyBytes, _ := os.ReadFile(legacyOutPath)
			if !bytes.Equal(streamBytes, legacyBytes) {
				t.Fatalf("real ffmpeg %s streaming output (%d B) != legacy 2-step output (%d B)",
					audioScheme, len(streamBytes), len(legacyBytes))
			}

			// 3. Real ffmpeg null decode + ffprobe interleaved packet verification.
			verifyFFmpegNullDecode(t, streamOutPath)
			verifyFFprobeInterleavedPackets(t, streamOutPath)
		})
	}
}

func buildLargeEncryptedPairForBench(tb testing.TB, videoFrags, samplesPerVFrag, sampleSize int) (vEnc, aEnc []byte, vDec, aDec SampleDecrypter) {
	tb.Helper()
	vKey := bytes.Repeat([]byte{0x41}, 16)
	vIV := bytes.Repeat([]byte{0x42}, 16)
	aKey := bytes.Repeat([]byte{0x43}, 16)
	aIV := bytes.Repeat([]byte{0x44}, 16)

	hvcC := makeTestBox("hvcC", []byte{1, 0x02, 0x20, 0, 0, 0, 0x90, 0, 0, 0, 0, 0, 0x99, 0xF0, 0, 0xFC, 0xFD, 0xFA, 0xFA, 0, 0, 0x0F, 0})
	esds := makeTestBox("esds", []byte{0, 0, 0, 0, 0x03, 0x19, 0, 0, 0, 0x04, 0x11, 0x40, 0x15, 0, 0, 0, 0, 0x01, 0xF4, 0, 0, 0x01, 0xF4, 0, 0x05, 0x02, 0x11, 0x90, 0x06, 0x01, 0x02})

	// Build reusable encrypted video sample payload once so fixture setup stays fast.
	plainSample := make([]byte, sampleSize)
	for i := range plainSample {
		plainSample[i] = byte(i * 31)
	}
	vPat := []mp4ff.SubSamplePattern{{BytesOfClearData: 16, BytesOfProtectedData: uint32(sampleSize - 16)}}
	encVSample := encryptSampleCBCSForTest(vKey, vIV, plainSample, 1, 9, vPat)

	vFrags := make([]encFragmentSpec, videoFrags)
	for f := range videoFrags {
		smps := make([]syntheticSample, samplesPerVFrag)
		subs := make([][]mp4ff.SubSamplePattern, samplesPerVFrag)
		for i := range samplesPerVFrag {
			smps[i] = syntheticSample{
				data:     encVSample,
				duration: 3000, // 30fps @ 90kHz
				isSync:   i == 0,
			}
			subs[i] = vPat
		}
		vFrags[f] = encFragmentSpec{samples: smps, subsamples: subs}
	}

	// Audio covering same duration (~videoFrags * samplesPerVFrag / 30 seconds).
	totalSec := float64(videoFrags*samplesPerVFrag) / 30.0
	audioSamples := int(totalSec * 48000 / 1024)
	if audioSamples < 24 {
		audioSamples = 24
	}
	plainAudio := make([]byte, 512)
	for i := range plainAudio {
		plainAudio[i] = byte(i + 7)
	}
	encASample := encryptSampleCBCSForTest(aKey, aIV, plainAudio, 0, 0, nil)
	var aFrags []encFragmentSpec
	for rem := audioSamples; rem > 0; {
		n := min(rem, 48)
		smps := make([]syntheticSample, n)
		for i := range n {
			smps[i] = syntheticSample{data: encASample, duration: 1024, isSync: true}
		}
		aFrags = append(aFrags, encFragmentSpec{samples: smps, omitSenc: true})
		rem -= n
	}

	vEnc = buildEncryptedFMP4(&testing.T{}, encTrackBuildSpec{
		handlerType: "vide",
		timescale:   90000,
		width:       3840 << 16,
		height:      2160 << 16,
		matrix:      identityMatrix36,
		entries: []encryptedEntrySpec{{
			handlerType: "vide",
			codec:       "hvc1",
			width:       3840 << 16,
			height:      2160 << 16,
			extraBoxes:  [][]byte{hvcC},
			encrypted:   true,
			scheme:      "cbcs",
			ivSize:      0,
			constIV:     vIV,
			cryptBlocks: 1,
			skipBlocks:  9,
		}},
		fragments: vFrags,
	})
	aEnc = buildEncryptedFMP4(&testing.T{}, encTrackBuildSpec{
		handlerType: "soun",
		timescale:   48000,
		entries: []encryptedEntrySpec{{
			handlerType: "soun",
			codec:       "mp4a",
			timescale:   48000,
			extraBoxes:  [][]byte{esds},
			encrypted:   true,
			scheme:      "cbcs",
			ivSize:      0,
			constIV:     aIV,
		}},
		fragments: aFrags,
	})

	var err error
	vDec, err = NewCBCSDecrypter(vKey, vIV, 1, 9)
	if err != nil {
		tb.Fatal(err)
	}
	aDec, err = NewCBCSDecrypter(aKey, aIV, 0, 0)
	if err != nil {
		tb.Fatal(err)
	}
	return vEnc, aEnc, vDec, aDec
}

func TestMuxInterleavedMP4_StreamingDecrypt_WriteAmplificationAndMemory(t *testing.T) {
	// ~16 MiB video (64 frags * 15 frames * 16 KiB) + audio.
	vEnc, aEnc, vDec, aDec := buildLargeEncryptedPairForBench(t, 64, 15, 16<<10)
	vKeyOf := func(int, bool) (SampleDecrypter, error) { return vDec, nil }
	aKeyOf := func(int, bool) (SampleDecrypter, error) { return aDec, nil }

	dir := t.TempDir()
	encVPath := filepath.Join(dir, "resume-video.mp4")
	encAPath := filepath.Join(dir, "resume-audio.mp4")
	if err := os.WriteFile(encVPath, vEnc, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(encAPath, aEnc, 0o600); err != nil {
		t.Fatal(err)
	}
	downloadBytes := uint64(len(vEnc) + len(aEnc))

	// Measure legacy 2-step writes (DecryptStream -> temp files -> MuxInterleavedMP4File).
	legacyDir := filepath.Join(dir, "legacy")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	decVF, err := os.Create(filepath.Join(legacyDir, "video.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := DecryptStream(context.Background(), bytes.NewReader(vEnc), decVF, vKeyOf, StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	decVInfo, _ := decVF.Stat()
	_ = decVF.Close()

	decAF, err := os.Create(filepath.Join(legacyDir, "audio.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := DecryptStream(context.Background(), bytes.NewReader(aEnc), decAF, aKeyOf, StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	decAInfo, _ := decAF.Stat()
	_ = decAF.Close()

	legacyOutPath := filepath.Join(legacyDir, "muxed.mp4")
	legacyRes, err := MuxInterleavedMP4File(context.Background(),
		filepath.Join(legacyDir, "video.mp4"),
		filepath.Join(legacyDir, "audio.mp4"),
		legacyOutPath, InterleavedMuxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	legacyTotalDiskWrites := downloadBytes + uint64(decVInfo.Size()) + uint64(decAInfo.Size()) + legacyRes.TotalBytes

	// Measure 1-step streaming decrypt+mux writes and heap retention.
	streamDir := filepath.Join(dir, "stream")
	if err := os.MkdirAll(streamDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	streamOutPath := filepath.Join(streamDir, "muxed.mp4")
	streamRes, err := MuxInterleavedMP4File(context.Background(), encVPath, encAPath, streamOutPath, InterleavedMuxOptions{
		VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: vKeyOf},
		AudioDecrypt: &InterleavedTrackDecrypt{KeyOf: aKeyOf},
	})
	if err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	entries, err := os.ReadDir(streamDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "muxed.mp4" {
		t.Fatalf("expected only muxed.mp4 in streamDir (0 intermediate files), got %v", entries)
	}
	if streamRes.TotalBytes != legacyRes.TotalBytes {
		t.Fatalf("output size mismatch: stream=%d legacy=%d", streamRes.TotalBytes, legacyRes.TotalBytes)
	}

	streamTotalDiskWrites := downloadBytes + streamRes.TotalBytes
	legacyAmp := float64(legacyTotalDiskWrites) / float64(streamRes.TotalBytes)
	streamAmp := float64(streamTotalDiskWrites) / float64(streamRes.TotalBytes)
	t.Logf("Write amplification: legacy=%.2fx (%d B) -> streaming=%.2fx (%d B), saved=%.1f%%, liveHeapDelta=%d KiB",
		legacyAmp, legacyTotalDiskWrites, streamAmp, streamTotalDiskWrites,
		(1-streamAmp/legacyAmp)*100,
		int64(memAfter.HeapAlloc-memBefore.HeapAlloc)/1024)

	if streamAmp > 2.05 || legacyAmp < 2.95 {
		t.Fatalf("unexpected write amplification: legacy=%.2fx stream=%.2fx", legacyAmp, streamAmp)
	}
}

func BenchmarkMuxInterleavedMP4_StreamingDecrypt_VsTwoStep(b *testing.B) {
	// ~32 MiB video (64 frags * 15 frames * 32 KiB) + ~1.5 MiB audio.
	vEnc, aEnc, vDec, aDec := buildLargeEncryptedPairForBench(b, 64, 15, 32<<10)
	vKeyOf := func(int, bool) (SampleDecrypter, error) { return vDec, nil }
	aKeyOf := func(int, bool) (SampleDecrypter, error) { return aDec, nil }

	dir := b.TempDir()
	encVPath := filepath.Join(dir, "enc_v.mp4")
	encAPath := filepath.Join(dir, "enc_a.mp4")
	if err := os.WriteFile(encVPath, vEnc, 0o600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(encAPath, aEnc, 0o600); err != nil {
		b.Fatal(err)
	}
	totalMediaBytes := int64(len(vEnc) + len(aEnc))

	b.Run("TwoStep_DecryptStream_Then_MuxFile", func(b *testing.B) {
		decVPath := filepath.Join(dir, "dec_v.mp4")
		decAPath := filepath.Join(dir, "dec_a.mp4")
		outPath := filepath.Join(dir, "two_step_muxed.mp4")
		b.SetBytes(totalMediaBytes)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			vf, err := os.Open(encVPath)
			if err != nil {
				b.Fatal(err)
			}
			dvf, err := os.Create(decVPath)
			if err != nil {
				_ = vf.Close()
				b.Fatal(err)
			}
			if err := DecryptStream(context.Background(), vf, dvf, vKeyOf, StreamOptions{}); err != nil {
				b.Fatal(err)
			}
			_ = vf.Close()
			_ = dvf.Close()

			af, err := os.Open(encAPath)
			if err != nil {
				b.Fatal(err)
			}
			daf, err := os.Create(decAPath)
			if err != nil {
				_ = af.Close()
				b.Fatal(err)
			}
			if err := DecryptStream(context.Background(), af, daf, aKeyOf, StreamOptions{}); err != nil {
				b.Fatal(err)
			}
			_ = af.Close()
			_ = daf.Close()

			if _, err := MuxInterleavedMP4File(context.Background(), decVPath, decAPath, outPath, InterleavedMuxOptions{}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("OneStep_StreamingDecryptMuxFile", func(b *testing.B) {
		outPath := filepath.Join(dir, "one_step_muxed.mp4")
		b.SetBytes(totalMediaBytes)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := MuxInterleavedMP4File(context.Background(), encVPath, encAPath, outPath, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: vKeyOf},
				AudioDecrypt: &InterleavedTrackDecrypt{KeyOf: aKeyOf},
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// sparseReadSeeker simulates a huge MP4 file in memory without allocating
// multi-megabyte mdat payloads (returns zero bytes beyond prefix).
type sparseReadSeeker struct {
	prefix []byte
	total  int64
	pos    int64
}

func (s *sparseReadSeeker) Read(p []byte) (int, error) {
	if s.pos >= s.total {
		return 0, io.EOF
	}
	rem := s.total - s.pos
	n := int64(len(p))
	if n > rem {
		n = rem
	}
	for i := int64(0); i < n; i++ {
		off := s.pos + i
		if off < int64(len(s.prefix)) {
			p[i] = s.prefix[off]
		} else {
			p[i] = 0
		}
	}
	s.pos += n
	return int(n), nil
}

func (s *sparseReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = s.pos + offset
	case io.SeekEnd:
		next = s.total + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek position")
	}
	s.pos = next
	return next, nil
}

// encodeBoxBytes encodes an mp4ff.Box into raw bytes for test assembly.
func encodeBoxBytes(t *testing.T, b mp4ff.Box) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := b.Encode(&buf); err != nil {
		t.Fatalf("encode %s: %v", b.Type(), err)
	}
	return buf.Bytes()
}

// buildCustomEncryptedSingleTrackFMP4 creates a single-track fMP4 with full
// control over stbl extra boxes (e.g., init seig sgpd) and per-fragment extra
// traf boxes (seig/roll/saiz/saio/senc) plus optional raw mdat prefix bytes.
type customFragInput struct {
	samples         []syntheticSample
	extraTrafBoxes  [][]byte // inserted between tfdt and trun
	mdatPrefix      []byte   // bytes placed at start of mdat before sample data
	saioFixupBoxIdx []int    // indices in extraTrafBoxes that are saio boxes needing offset = moofLen + 8
}

func buildCustomEncryptedSingleTrackFMP4(
	t *testing.T,
	handlerType string,
	timescale uint32,
	entry encryptedEntrySpec,
	extraStblBoxes [][]byte,
	frags []customFragInput,
) []byte {
	t.Helper()
	isVideo := handlerType == "vide"
	ftyp := makeTestBox("ftyp", []byte("isom\x00\x00\x00\x00isomiso6mp42"))

	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, makeSampleEntryForEncryptTest(entry)...)
	stsd := makeTestBox("stsd", stsdPayload)
	hdlr := makeSyntheticHdlr(handlerType)

	tkhdIn := parsedTkhd{
		TrackID: 1,
		Matrix:  identityMatrix36,
		Width:   entry.width,
		Height:  entry.height,
	}
	if !isVideo {
		tkhdIn.Volume = 0x0100
	}
	mvhd := encodeMvhdBox(1000, 0, 2)
	tkhd := encodeTkhdBox(tkhdIn, 1, 0, isVideo)
	mdhd := encodeMdhdBox(parsedMdhd{Timescale: timescale}, 0)

	stblChildren := [][]byte{
		stsd,
		makeTestBox("stts", make([]byte, 8)),
		makeTestBox("stsc", make([]byte, 8)),
		makeTestBox("stsz", make([]byte, 12)),
		makeTestBox("stco", make([]byte, 8)),
	}
	stblChildren = append(stblChildren, extraStblBoxes...)
	stbl, _ := encodeContainerBox("stbl", stblChildren...)
	var mediaHdr []byte
	if isVideo {
		mediaHdr = encodeDefaultVmhdBox()
	} else {
		mediaHdr = encodeDefaultSmhdBox()
	}
	minf, _ := encodeContainerBox("minf", mediaHdr, encodeDefaultDinfBox(), stbl)
	mdia, _ := encodeContainerBox("mdia", mdhd, hdlr, minf)
	trak, _ := encodeContainerBox("trak", tkhd, mdia)

	trexPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(trexPayload[4:8], 1)
	binary.BigEndian.PutUint32(trexPayload[8:12], 1)
	mvex, _ := encodeContainerBox("mvex", makeTestBox("trex", trexPayload))
	moov, _ := encodeContainerBox("moov", mvhd, trak, mvex)

	var out bytes.Buffer
	out.Write(ftyp)
	out.Write(moov)

	var decodeTime uint64
	for fi, frag := range frags {
		mfhdPayload := make([]byte, 8)
		binary.BigEndian.PutUint32(mfhdPayload[4:8], uint32(fi+1))
		mfhd := makeTestBox("mfhd", mfhdPayload)

		tfhdPayload := make([]byte, 8)
		tfhdPayload[1] = 0x02 // default-base-is-moof
		binary.BigEndian.PutUint32(tfhdPayload[4:8], 1)
		tfhd := makeTestBox("tfhd", tfhdPayload)

		tfdtPayload := make([]byte, 12)
		tfdtPayload[0] = 1
		binary.BigEndian.PutUint64(tfdtPayload[4:12], decodeTime)
		tfdt := makeTestBox("tfdt", tfdtPayload)

		trunPayload := make([]byte, 12+len(frag.samples)*12)
		trunFlags := uint32(0x000701)
		trunPayload[1] = byte(trunFlags >> 16)
		trunPayload[2] = byte(trunFlags >> 8)
		trunPayload[3] = byte(trunFlags)
		binary.BigEndian.PutUint32(trunPayload[4:8], uint32(len(frag.samples)))

		buildMoof := func(dataOff int32, saioOff uint32) []byte {
			binary.BigEndian.PutUint32(trunPayload[8:12], uint32(dataOff))
			off := 12
			for _, s := range frag.samples {
				binary.BigEndian.PutUint32(trunPayload[off:off+4], s.duration)
				binary.BigEndian.PutUint32(trunPayload[off+4:off+8], uint32(len(s.data)))
				binary.BigEndian.PutUint32(trunPayload[off+8:off+12], 0x02000000)
				off += 12
			}
			trun := makeTestBox("trun", trunPayload)
			children := make([][]byte, 0, 3+len(frag.extraTrafBoxes))
			children = append(children, tfhd, tfdt)
			for idx, box := range frag.extraTrafBoxes {
				cp := bytes.Clone(box)
				for _, fixIdx := range frag.saioFixupBoxIdx {
					if idx == fixIdx && len(cp) >= 4 {
						binary.BigEndian.PutUint32(cp[len(cp)-4:], saioOff)
					}
				}
				children = append(children, cp)
			}
			children = append(children, trun)
			traf, _ := encodeContainerBox("traf", children...)
			moof, _ := encodeContainerBox("moof", mfhd, traf)
			return moof
		}

		moof0 := buildMoof(0, 0)
		moof := buildMoof(int32(len(moof0)+8+len(frag.mdatPrefix)), uint32(len(moof0)+8))
		var mdatBody bytes.Buffer
		mdatBody.Write(frag.mdatPrefix)
		for _, s := range frag.samples {
			mdatBody.Write(s.data)
			decodeTime += uint64(s.duration)
		}
		out.Write(moof)
		out.Write(makeTestBox("mdat", mdatBody.Bytes()))
	}
	return out.Bytes()
}

func makeTypedSaizBox(auxType string, auxParam uint32, sizes []byte) []byte {
	var p []byte
	if auxType != "" {
		p = append(p, 0, 0, 0, 1) // flags = 1
		p = append(p, []byte(auxType)...)
		p = binary.BigEndian.AppendUint32(p, auxParam)
	} else {
		p = append(p, 0, 0, 0, 0)
	}
	p = append(p, 0) // default_sample_info_size = 0
	p = binary.BigEndian.AppendUint32(p, uint32(len(sizes)))
	p = append(p, sizes...)
	return makeTestBox("saiz", p)
}

func makeTypedSaioBox(auxType string, auxParam uint32, offset uint32) []byte {
	var p []byte
	if auxType != "" {
		p = append(p, 0, 0, 0, 1) // flags = 1
		p = append(p, []byte(auxType)...)
		p = binary.BigEndian.AppendUint32(p, auxParam)
	} else {
		p = append(p, 0, 0, 0, 0)
	}
	p = binary.BigEndian.AppendUint32(p, 1) // entry_count = 1
	p = binary.BigEndian.AppendUint32(p, offset)
	return makeTestBox("saio", p)
}

func TestMuxInterleavedMP4_StreamingDecrypt_CodexReviewRegressions(t *testing.T) {
	avcC := makeTestBox("avcC", []byte{1, 0x64, 0, 0x28, 0xFF, 0xE1, 0, 2, 0x67, 0x64})
	esds := makeTestBox("esds", []byte{0, 0, 0, 0, 0x03, 0x19, 0, 0, 0, 0x04, 0x11, 0x40, 0x15, 0, 0, 0, 0, 0x01, 0xF4, 0, 0, 0x01, 0xF4, 0, 0x05, 0x02, 0x11, 0x90, 0x06, 0x01, 0x02})

	aClear := buildSyntheticTrackMP4(t, syntheticTrackSpec{
		handlerType: "soun",
		codec:       "mp4a",
		timescale:   48000,
		extraBoxes:  [][]byte{esds},
		fragmented:  true,
		fragSize:    16,
		samples:     makeDeterministicSamples(32, 48, 1024, 0x22, nil, 1),
	})

	key1 := bytes.Repeat([]byte{0x11}, 16)
	iv1 := bytes.Repeat([]byte{0x21}, 16)
	kid1 := bytes.Repeat([]byte{0xA1}, 16)
	kid2 := bytes.Repeat([]byte{0xB2}, 16)

	// Blocker 1: Pass 2 must cap sample, IV, and SubSamples slices to cap==len
	// so concurrent custom SampleDecrypters calling append on 8B IV / sample /
	// subsamples cannot corrupt adjacent entries or race under -race.
	t.Run("B1_ThreeIndexSliceCapIsolation_NoDataRaceWithAppendDecrypter", func(t *testing.T) {
		vPlain := makeDeterministicSamples(32, 128, 3000, 0x31, nil, 8)
		vPlain[3].data = nil // include a zero-length sample as well
		encSamples := make([]syntheticSample, len(vPlain))
		ivs := make([][]byte, len(vPlain))
		subs := make([][]mp4ff.SubSamplePattern, len(vPlain))
		for i, s := range vPlain {
			iv := make([]byte, 8)
			binary.BigEndian.PutUint64(iv, uint64(0x9000+i))
			ivs[i] = iv
			var pat []mp4ff.SubSamplePattern
			if len(s.data) > 8 {
				pat = []mp4ff.SubSamplePattern{{BytesOfClearData: 8, BytesOfProtectedData: uint32(len(s.data) - 8)}}
			}
			subs[i] = pat
			encSamples[i] = syntheticSample{
				data:     encryptSampleCTRForTest(key1, iv, s.data, pat),
				duration: s.duration,
				isSync:   s.isSync,
			}
		}
		vEnc := buildEncryptedFMP4(t, encTrackBuildSpec{
			handlerType: "vide",
			timescale:   90000,
			width:       640 << 16,
			height:      360 << 16,
			matrix:      identityMatrix36,
			entries: []encryptedEntrySpec{{
				handlerType: "vide",
				codec:       "avc1",
				width:       640 << 16,
				height:      360 << 16,
				extraBoxes:  [][]byte{avcC},
				encrypted:   true,
				scheme:      "cenc",
				kid:         kid1,
				ivSize:      8,
			}},
			fragments: []encFragmentSpec{{
				samples:    encSamples,
				ivs:        ivs,
				subsamples: subs,
			}},
		})

		baseDec, err := NewCENCDecrypter(key1)
		if err != nil {
			t.Fatal(err)
		}
		// Custom decrypter intentionally calls append on enc.IV, sample, and
		// enc.SubSamples under DecryptWorkers=2 to catch any leaked slice capacity.
		appendDec := SampleDecrypterFunc(func(sample []byte, enc SampleEncryption) error {
			if cap(sample) != len(sample) {
				return fmt.Errorf("sample cap %d != len %d", cap(sample), len(sample))
			}
			if cap(enc.IV) != len(enc.IV) {
				return fmt.Errorf("IV cap %d != len %d", cap(enc.IV), len(enc.IV))
			}
			if cap(enc.SubSamples) != len(enc.SubSamples) {
				return fmt.Errorf("SubSamples cap %d != len %d", cap(enc.SubSamples), len(enc.SubSamples))
			}
			paddedIV := append(enc.IV, 0, 0, 0, 0, 0, 0, 0, 0)
			_ = append(sample, 0xFE)
			_ = append(enc.SubSamples, mp4ff.SubSamplePattern{BytesOfClearData: 1, BytesOfProtectedData: 1})
			return baseDec.DecryptSample(sample, SampleEncryption{IV: paddedIV[:16], SubSamples: enc.SubSamples})
		})

		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			InterleaveWindow: 2 * time.Second, // put all 32 samples in one chunk to guarantee worker fan-out
			DecryptWorkers:   2,
			VideoDecrypt:     &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return appendDec, nil }},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(appendDec): %v", err)
		}
		muxed := out.Bytes()
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		for i, got := range outV.Samples {
			gotBytes := muxed[got.Offset : got.Offset+int64(got.Size)]
			if !bytes.Equal(gotBytes, vPlain[i].data) {
				t.Fatalf("sample %d payload mismatch after concurrent append decrypter", i)
			}
		}
	})

	// Blocker 2: seig followed by roll must not be shadowed by mp4ff's TrafBox.Sbgp/Sgpd
	// shortcuts; partial clear/encrypted seig, index 65538, and init stbl seig indices
	// must all resolve accurately.
	t.Run("B2_SeigShadowedByRoll_PartialClear_Index65538_And_InitSeig", func(t *testing.T) {
		vPlain := makeDeterministicSamples(8, 128, 3000, 0x41, nil, 4)
		// Fragment 0: sample 0 clear (idx 65538), samples 1..3 encrypted (idx 65537).
		// Fragment 1: all 4 samples clear via init stbl seig entry 1.
		// Both fragments append roll sgpd+sbgp AFTER seig so mp4ff shortcuts point to roll.
		frag0Samples := make([]syntheticSample, 4)
		frag0Samples[0] = vPlain[0] // clear!
		for i := 1; i < 4; i++ {
			frag0Samples[i] = syntheticSample{
				data:     encryptSampleCBCSForTest(key1, iv1, vPlain[i].data, 0, 0, nil),
				duration: vPlain[i].duration,
				isSync:   vPlain[i].isSync,
			}
		}
		frag1Samples := append([]syntheticSample(nil), vPlain[4:8]...) // all clear!

		initSeigSgpd := encodeBoxBytes(t, &mp4ff.SgpdBox{
			Version:       1,
			GroupingType:  "seig",
			DefaultLength: 20,
			SampleGroupEntries: []mp4ff.SampleGroupEntry{
				&mp4ff.SeigSampleGroupEntry{IsProtected: 0, KID: make([]byte, 16)},
			},
		})
		frag0SeigSgpd := encodeBoxBytes(t, &mp4ff.SgpdBox{
			Version:      1,
			GroupingType: "seig",
			SampleGroupEntries: []mp4ff.SampleGroupEntry{
				// 65537: protected matching tenc
				&mp4ff.SeigSampleGroupEntry{IsProtected: 1, PerSampleIVSize: 0, KID: kid1, ConstantIV: iv1},
				// 65538: clear
				&mp4ff.SeigSampleGroupEntry{IsProtected: 0, KID: make([]byte, 16)},
			},
			DescriptionLengths: []uint32{37, 20},
		})
		frag0SeigSbgp := encodeBoxBytes(t, &mp4ff.SbgpBox{
			GroupingType:            "seig",
			SampleCounts:            []uint32{1, 3},
			GroupDescriptionIndices: []uint32{sbgpFragmentIndexBase + 2, sbgpFragmentIndexBase + 1}, // 65538, 65537
		})
		frag1SeigSbgp := encodeBoxBytes(t, &mp4ff.SbgpBox{
			GroupingType:            "seig",
			SampleCounts:            []uint32{4},
			GroupDescriptionIndices: []uint32{1}, // references init stbl seig entry 1 (clear)
		})
		rollSgpd := encodeBoxBytes(t, &mp4ff.SgpdBox{
			Version:            1,
			GroupingType:       "roll",
			DefaultLength:      2,
			SampleGroupEntries: []mp4ff.SampleGroupEntry{&mp4ff.RollSampleGroupEntry{RollDistance: -1}},
		})
		rollSbgp := encodeBoxBytes(t, &mp4ff.SbgpBox{
			GroupingType:            "roll",
			SampleCounts:            []uint32{4},
			GroupDescriptionIndices: []uint32{sbgpFragmentIndexBase + 1},
		})

		vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, encryptedEntrySpec{
			handlerType: "vide",
			codec:       "avc1",
			width:       640 << 16,
			height:      360 << 16,
			extraBoxes:  [][]byte{avcC},
			encrypted:   true,
			scheme:      "cbcs",
			kid:         kid1,
			ivSize:      0,
			constIV:     iv1,
		}, [][]byte{initSeigSgpd}, []customFragInput{
			{samples: frag0Samples, extraTrafBoxes: [][]byte{frag0SeigSgpd, frag0SeigSbgp, rollSgpd, rollSbgp}},
			{samples: frag1Samples, extraTrafBoxes: [][]byte{frag1SeigSbgp, rollSgpd, rollSbgp}},
		})

		dec, err := NewCBCSDecrypter(key1, iv1, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
			VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
		}); err != nil {
			t.Fatalf("MuxInterleavedMP4(seig+roll): %v", err)
		}
		muxed := out.Bytes()
		if bytes.Contains(muxed, []byte("seig")) {
			t.Fatal("output moov still contains seig")
		}
		if !bytes.Contains(muxed, []byte("roll")) {
			t.Fatal("output moov lost non-encryption roll sample group")
		}
		outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
		if err != nil {
			t.Fatal(err)
		}
		for i, got := range outV.Samples {
			if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlain[i].data) {
				t.Fatalf("sample %d payload mismatch (clear sample mis-decrypted or encrypted sample missed)", i)
			}
		}
	})

	// Blocker 3: seig changing KID, encryption pattern, or per_sample_iv_size
	// under the same descIndex must be explicitly rejected in Pass 1.
	t.Run("B3_SeigKeyPatternOrIVSizeChangeRejected", func(t *testing.T) {
		vSamples := makeDeterministicSamples(4, 128, 3000, 0x51, nil, 4)
		cases := []struct {
			name    string
			tenc    encryptedEntrySpec
			seig    *mp4ff.SeigSampleGroupEntry
			wantErr string
		}{
			{
				name:    "KIDChange",
				tenc:    encryptedEntrySpec{handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16, extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cbcs", kid: kid1, ivSize: 0, constIV: iv1, cryptBlocks: 1, skipBlocks: 9},
				seig:    &mp4ff.SeigSampleGroupEntry{IsProtected: 1, CryptByteBlock: 1, SkipByteBlock: 9, PerSampleIVSize: 0, KID: kid2, ConstantIV: iv1},
				wantErr: "seig changes KID",
			},
			{
				name:    "PatternChange",
				tenc:    encryptedEntrySpec{handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16, extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cbcs", kid: kid1, ivSize: 0, constIV: iv1, cryptBlocks: 1, skipBlocks: 9},
				seig:    &mp4ff.SeigSampleGroupEntry{IsProtected: 1, CryptByteBlock: 0, SkipByteBlock: 0, PerSampleIVSize: 0, KID: kid1, ConstantIV: iv1},
				wantErr: "seig changes encryption pattern",
			},
			{
				name:    "IVSizeChange",
				tenc:    encryptedEntrySpec{handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16, extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cenc", kid: kid1, ivSize: 8},
				seig:    &mp4ff.SeigSampleGroupEntry{IsProtected: 1, PerSampleIVSize: 16, KID: kid1},
				wantErr: "seig changes per_sample_iv_size",
			},
		}
		dec, _ := NewCBCSDecrypter(key1, iv1, 1, 9)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				seigSgpd := encodeBoxBytes(t, &mp4ff.SgpdBox{
					Version:            1,
					GroupingType:       "seig",
					DefaultLength:      uint32(tc.seig.Size()),
					SampleGroupEntries: []mp4ff.SampleGroupEntry{tc.seig},
				})
				seigSbgp := encodeBoxBytes(t, &mp4ff.SbgpBox{
					GroupingType:            "seig",
					SampleCounts:            []uint32{uint32(len(vSamples))},
					GroupDescriptionIndices: []uint32{sbgpFragmentIndexBase + 1},
				})
				vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, tc.tenc, nil, []customFragInput{
					{samples: vSamples, extraTrafBoxes: [][]byte{seigSgpd, seigSbgp}},
				})
				var out bytes.Buffer
				_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
					VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
				})
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
				}
			})
		}
	})

	// Blocker 4: Multi-group saiz/saio must pair strictly by (aux_info_type, param)
	// across traf.Children, and orphan/mismatched encryption saiz/saio must fail
	// loudly instead of copying CENC ciphertext into plaintext output.
	t.Run("B4_MultiGroupAndIncompleteSaizSaio", func(t *testing.T) {
		vPlain := makeDeterministicSamples(4, 128, 3000, 0x61, nil, 4)
		encSamples := make([]syntheticSample, len(vPlain))
		var auxData bytes.Buffer
		sizes := make([]byte, len(vPlain))
		for i, s := range vPlain {
			iv := make([]byte, 8)
			binary.BigEndian.PutUint64(iv, uint64(0x5000+i))
			auxData.Write(iv)
			sizes[i] = 8
			encSamples[i] = syntheticSample{
				data:     encryptSampleCTRForTest(key1, iv, s.data, nil),
				duration: s.duration,
				isSync:   s.isSync,
			}
		}
		cencEntry := encryptedEntrySpec{
			handlerType: "vide",
			codec:       "avc1",
			width:       640 << 16,
			height:      360 << 16,
			extraBoxes:  [][]byte{avcC},
			encrypted:   true,
			scheme:      "cenc",
			kid:         kid1,
			ivSize:      8,
		}
		dec, _ := NewCENCDecrypter(key1)

		t.Run("CencAuxFollowedByOtherAuxTypeDecrypts", func(t *testing.T) {
			cencSaiz := makeTypedSaizBox("cenc", 0, sizes)
			cencSaio := makeTypedSaioBox("cenc", 0, 0)
			otherSaiz := makeTypedSaizBox("abcd", 0, []byte{4, 4, 4, 4})
			otherSaio := makeTypedSaioBox("abcd", 0, 0)
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, cencEntry, nil, []customFragInput{{
				samples:         encSamples,
				extraTrafBoxes:  [][]byte{cencSaiz, cencSaio, otherSaiz, otherSaio},
				mdatPrefix:      auxData.Bytes(),
				saioFixupBoxIdx: []int{1},
			}})
			var out bytes.Buffer
			if _, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
			}); err != nil {
				t.Fatalf("MuxInterleavedMP4(multi-group saiz/saio): %v", err)
			}
			muxed := out.Bytes()
			outV, err := readSourceTrack(context.Background(), bytes.NewReader(muxed), "vide")
			if err != nil {
				t.Fatal(err)
			}
			for i, got := range outV.Samples {
				if !bytes.Equal(muxed[got.Offset:got.Offset+int64(got.Size)], vPlain[i].data) {
					t.Fatalf("sample %d payload mismatch (CENC ciphertext leaked as clear!)", i)
				}
			}
		})

		t.Run("OrphanSaizWithoutSaioRejected", func(t *testing.T) {
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, cencEntry, nil, []customFragInput{{
				samples:        encSamples,
				extraTrafBoxes: [][]byte{makeTypedSaizBox("cenc", 0, sizes)},
			}})
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
			})
			if err == nil || !strings.Contains(err.Error(), "incomplete encryption auxiliary info") {
				t.Fatalf("expected incomplete aux info error, got: %v", err)
			}
		})

		t.Run("OrphanSaioWithoutSaizRejected", func(t *testing.T) {
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, cencEntry, nil, []customFragInput{{
				samples:         encSamples,
				extraTrafBoxes:  [][]byte{makeTypedSaioBox("cenc", 0, 0)},
				mdatPrefix:      auxData.Bytes(),
				saioFixupBoxIdx: []int{0},
			}})
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
			})
			if err == nil || !strings.Contains(err.Error(), "incomplete encryption auxiliary info") {
				t.Fatalf("expected incomplete aux info error, got: %v", err)
			}
		})

		t.Run("MismatchedAuxParamRejected", func(t *testing.T) {
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, cencEntry, nil, []customFragInput{{
				samples:         encSamples,
				extraTrafBoxes:  [][]byte{makeTypedSaizBox("cenc", 1, sizes), makeTypedSaioBox("cenc", 2, 0)},
				mdatPrefix:      auxData.Bytes(),
				saioFixupBoxIdx: []int{1},
			}})
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
			})
			if err == nil || !strings.Contains(err.Error(), "mismatched encryption saiz/saio key") {
				t.Fatalf("expected mismatched aux key error, got: %v", err)
			}
		})
	})

	// Real Bug 6: Non-subsample senc with mismatched IV width (e.g. tenc=8B, senc=16B)
	// and external saiz/saio with unparsed trailing bytes must be rejected.
	t.Run("RB6_ExactSencAndExternalAuxLengthValidation", func(t *testing.T) {
		vSamples := makeDeterministicSamples(4, 128, 3000, 0x71, nil, 4)
		dec, _ := NewCENCDecrypter(key1)

		t.Run("SencNonSubsampleIVWidthMismatchRejected", func(t *testing.T) {
			// tenc says 8-byte IV, but senc carries 16-byte IVs (64 bytes for 4 samples).
			var sencP []byte
			sencP = binary.BigEndian.AppendUint32(sencP, 0) // flags = 0 (no subsamples)
			sencP = binary.BigEndian.AppendUint32(sencP, uint32(len(vSamples)))
			sencP = append(sencP, make([]byte, len(vSamples)*16)...)
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, encryptedEntrySpec{
				handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16,
				extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cenc", kid: kid1, ivSize: 8,
			}, nil, []customFragInput{{
				samples:        vSamples,
				extraTrafBoxes: [][]byte{makeTestBox("senc", sencP)},
			}})
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
			})
			if err == nil || !strings.Contains(err.Error(), "payload length") {
				t.Fatalf("expected senc payload length mismatch error, got: %v", err)
			}
		})

		t.Run("SencZeroIVWithTrailingBytesRejected", func(t *testing.T) {
			var sencP []byte
			sencP = binary.BigEndian.AppendUint32(sencP, 0) // flags = 0
			sencP = binary.BigEndian.AppendUint32(sencP, uint32(len(vSamples)))
			sencP = append(sencP, make([]byte, len(vSamples)*8)...) // unexpected bytes with ivSize=0
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, encryptedEntrySpec{
				handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16,
				extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cbcs", kid: kid1, ivSize: 0, constIV: iv1,
			}, nil, []customFragInput{{
				samples:        vSamples,
				extraTrafBoxes: [][]byte{makeTestBox("senc", sencP)},
			}})
			cbcsDec, _ := NewCBCSDecrypter(key1, iv1, 0, 0)
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return cbcsDec, nil }},
			})
			if err == nil || !strings.Contains(err.Error(), "payload length") {
				t.Fatalf("expected senc payload length mismatch error for ivSize=0, got: %v", err)
			}
		})

		t.Run("ExternalSaizTrailingBytesRejected", func(t *testing.T) {
			// Each entry: 8B IV + 2B subsample_count(1) + 6B pattern + 4B extra trailing garbage = 20B.
			var aux bytes.Buffer
			sizes := make([]byte, len(vSamples))
			for i, s := range vSamples {
				aux.Write(make([]byte, 8))
				entry := binary.BigEndian.AppendUint16(nil, 1)
				entry = binary.BigEndian.AppendUint16(entry, 4)
				entry = binary.BigEndian.AppendUint32(entry, uint32(len(s.data)-4))
				entry = append(entry, 0xDE, 0xAD, 0xBE, 0xEF) // trailing unparsed bytes
				aux.Write(entry)
				sizes[i] = byte(8 + len(entry))
			}
			vEnc := buildCustomEncryptedSingleTrackFMP4(t, "vide", 90000, encryptedEntrySpec{
				handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16,
				extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cenc", kid: kid1, ivSize: 8,
			}, nil, []customFragInput{{
				samples:         vSamples,
				extraTrafBoxes:  [][]byte{makeTypedSaizBox("cenc", 0, sizes), makeTypedSaioBox("cenc", 0, 0)},
				mdatPrefix:      aux.Bytes(),
				saioFixupBoxIdx: []int{1},
			}})
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), bytes.NewReader(vEnc), bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{KeyOf: func(int, bool) (SampleDecrypter, error) { return dec, nil }},
			})
			if err == nil || !strings.Contains(err.Error(), "trailing unparsed auxiliary bytes") {
				t.Fatalf("expected trailing unparsed auxiliary bytes error, got: %v", err)
			}
		})
	})

	// Real Bug 7: Single encrypted sample > 64 MiB must be rejected in Pass 1,
	// and single samples in (16 MiB, 64 MiB] must use an ephemeral buffer that
	// is never retained on interleavedDecryptBuf.slab.
	t.Run("RB7_OversizedEncryptedSampleCapAndEphemeralSlab", func(t *testing.T) {
		t.Run("Pass1RejectsSampleOver64MiB", func(t *testing.T) {
			oversized := uint32(maxInterleavedDecryptSampleBytes + 1)
			ftyp := makeTestBox("ftyp", []byte("isom\x00\x00\x00\x00isomiso6mp42"))
			stsdP := make([]byte, 8)
			binary.BigEndian.PutUint32(stsdP[4:8], 1)
			stsdP = append(stsdP, makeSampleEntryForEncryptTest(encryptedEntrySpec{
				handlerType: "vide", codec: "avc1", width: 640 << 16, height: 360 << 16,
				extraBoxes: [][]byte{avcC}, encrypted: true, scheme: "cbcs", kid: kid1, ivSize: 0, constIV: iv1,
			})...)
			stbl, _ := encodeContainerBox("stbl",
				makeTestBox("stsd", stsdP),
				makeTestBox("stts", make([]byte, 8)),
				makeTestBox("stsc", make([]byte, 8)),
				makeTestBox("stsz", make([]byte, 12)),
				makeTestBox("stco", make([]byte, 8)),
			)
			minf, _ := encodeContainerBox("minf", encodeDefaultVmhdBox(), encodeDefaultDinfBox(), stbl)
			mdia, _ := encodeContainerBox("mdia", encodeMdhdBox(parsedMdhd{Timescale: 90000}, 0), makeSyntheticHdlr("vide"), minf)
			trak, _ := encodeContainerBox("trak", encodeTkhdBox(parsedTkhd{TrackID: 1, Matrix: identityMatrix36, Width: 640 << 16, Height: 360 << 16}, 1, 0, true), mdia)
			trexP := make([]byte, 24)
			binary.BigEndian.PutUint32(trexP[4:8], 1)
			binary.BigEndian.PutUint32(trexP[8:12], 1)
			mvex, _ := encodeContainerBox("mvex", makeTestBox("trex", trexP))
			moov, _ := encodeContainerBox("moov", encodeMvhdBox(1000, 0, 2), trak, mvex)

			mfhdP := make([]byte, 8)
			binary.BigEndian.PutUint32(mfhdP[4:8], 1)
			tfhdP := make([]byte, 8)
			tfhdP[1] = 0x02
			binary.BigEndian.PutUint32(tfhdP[4:8], 1)
			trunP := make([]byte, 24)
			trunP[2] = 0x07
			trunP[3] = 0x01
			binary.BigEndian.PutUint32(trunP[4:8], 1)
			binary.BigEndian.PutUint32(trunP[12:16], 3000)
			binary.BigEndian.PutUint32(trunP[16:20], oversized)
			binary.BigEndian.PutUint32(trunP[20:24], 0x02000000)
			moof0, _ := encodeContainerBox("moof", makeTestBox("mfhd", mfhdP), func() []byte {
				b, _ := encodeContainerBox("traf", makeTestBox("tfhd", tfhdP), makeTestBox("trun", trunP))
				return b
			}())
			binary.BigEndian.PutUint32(trunP[8:12], uint32(len(moof0)+8))
			moof, _ := encodeContainerBox("moof", makeTestBox("mfhd", mfhdP), func() []byte {
				b, _ := encodeContainerBox("traf", makeTestBox("tfhd", tfhdP), makeTestBox("trun", trunP))
				return b
			}())

			var prefix bytes.Buffer
			prefix.Write(ftyp)
			prefix.Write(moov)
			prefix.Write(moof)
			var mdatHdr [8]byte
			binary.BigEndian.PutUint32(mdatHdr[0:4], 8+oversized)
			copy(mdatHdr[4:8], "mdat")
			prefix.Write(mdatHdr[:])

			sparseVideo := &sparseReadSeeker{
				prefix: prefix.Bytes(),
				total:  int64(prefix.Len()) + int64(oversized),
			}
			cbcsDec, _ := NewCBCSDecrypter(key1, iv1, 0, 0)
			var keyCalls atomic.Int32
			var out bytes.Buffer
			_, err := MuxInterleavedMP4(context.Background(), sparseVideo, bytes.NewReader(aClear), &out, InterleavedMuxOptions{
				VideoDecrypt: &InterleavedTrackDecrypt{
					KeyOf: func(int, bool) (SampleDecrypter, error) {
						keyCalls.Add(1)
						return cbcsDec, nil
					},
				},
			})
			if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
				t.Fatalf("expected oversized encrypted sample error, got: %v", err)
			}
			if keyCalls.Load() != 0 || out.Len() != 0 {
				t.Fatalf("oversized sample must fail in Pass 1 (keyCalls=%d outLen=%d)", keyCalls.Load(), out.Len())
			}
		})

		t.Run("EphemeralSlabNotRetainedOver16MiB", func(t *testing.T) {
			var buf interleavedDecryptBuf
			defer buf.release()

			normal, err := buf.acquireSlab(1 << 20)
			if err != nil || len(normal) != 1<<20 {
				t.Fatalf("acquireSlab(1MiB): len=%d err=%v", len(normal), err)
			}
			origCap := cap(buf.slab)

			bigNeed := maxPooledSlabBytes + 4096
			ephemeral, err := buf.acquireSlab(bigNeed)
			if err != nil || len(ephemeral) != bigNeed {
				t.Fatalf("acquireSlab(>16MiB): len=%d err=%v", len(ephemeral), err)
			}
			if cap(buf.slab) != origCap {
				t.Fatalf("oversized ephemeral slab was retained on buf.slab (cap %d != %d)", cap(buf.slab), origCap)
			}
			if _, err := buf.acquireSlab(maxInterleavedDecryptSampleBytes + 1); err == nil {
				t.Fatal("expected acquireSlab(>64MiB) to fail")
			}
		})
	})
}
