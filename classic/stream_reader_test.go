package classic

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingRangeSource struct {
	data     []byte
	maxChunk int // if > 0, simulates short reads
	reqs     atomic.Int64
	bytes    atomic.Int64
}

func (s *countingRangeSource) ReadRange(ctx context.Context, offset, length int64) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if offset < 0 || offset >= int64(len(s.data)) {
		return nil, io.EOF
	}
	end := offset + length
	if end > int64(len(s.data)) {
		end = int64(len(s.data))
	}
	if s.maxChunk > 0 && end-offset > int64(s.maxChunk) {
		end = offset + int64(s.maxChunk)
	}
	s.reqs.Add(1)
	s.bytes.Add(end - offset)
	return append([]byte(nil), s.data[offset:end]...), nil
}

func encryptOneVideoSampleForTest(sample, key, iv []byte) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	type span struct{ pos, n int }
	var chunks []span
	total := 0
	for pos := classicVideoOffset; pos < len(sample); pos += classicVideoStride {
		rem := len(sample) - pos
		if rem > classicVideoChunk {
			rem = classicVideoChunk
		}
		nblk := (rem / aes.BlockSize) * aes.BlockSize
		if nblk > 0 {
			chunks = append(chunks, span{pos, nblk})
			total += nblk
		}
	}
	if total == 0 {
		return
	}
	buf := make([]byte, total)
	cursor := 0
	for _, c := range chunks {
		copy(buf[cursor:cursor+c.n], sample[c.pos:c.pos+c.n])
		cursor += c.n
	}
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(buf, buf)
	cursor = 0
	for _, c := range chunks {
		copy(sample[c.pos:c.pos+c.n], buf[cursor:cursor+c.n])
		cursor += c.n
	}
}

func encryptOneAudioSampleForTest(sample, key, iv []byte) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	nblk := (len(sample) / aes.BlockSize) * aes.BlockSize
	if nblk > 0 {
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(sample[:nblk], sample[:nblk])
	}
}

func buildSyntheticClassicAVContainer(t *testing.T, tailMoov bool, videoKey, videoIV, audioKey, audioIV []byte) (encrypted []byte, clearVideo, clearAudio [][]byte) {
	t.Helper()

	clearVideo = make([][]byte, 8)
	for i := range clearVideo {
		sz := 1200 + i*137
		buf := make([]byte, sz)
		for j := range buf {
			buf[j] = byte((i*31 + j*7 + 3) & 0xff)
		}
		clearVideo[i] = buf
	}
	clearAudio = make([][]byte, 12)
	for i := range clearAudio {
		sz := 160 + i*16
		buf := make([]byte, sz)
		for j := range buf {
			buf[j] = byte((i*53 + j*11 + 9) & 0xff)
		}
		clearAudio[i] = buf
	}

	encVideo := make([][]byte, len(clearVideo))
	for i, s := range clearVideo {
		c := append([]byte(nil), s...)
		encryptOneVideoSampleForTest(c, videoKey, videoIV)
		encVideo[i] = c
	}
	encAudio := make([][]byte, len(clearAudio))
	for i, s := range clearAudio {
		c := append([]byte(nil), s...)
		encryptOneAudioSampleForTest(c, audioKey, audioIV)
		encAudio[i] = c
	}

	// Interleave video and audio samples inside mdat.
	var mdatPayload bytes.Buffer
	vRelOffsets := make([]int, len(encVideo))
	aRelOffsets := make([]int, len(encAudio))
	vSizes := make([]uint32, len(encVideo))
	aSizes := make([]uint32, len(encAudio))
	vi, ai := 0, 0
	for vi < len(encVideo) || ai < len(encAudio) {
		if vi < len(encVideo) {
			vRelOffsets[vi] = mdatPayload.Len()
			vSizes[vi] = uint32(len(encVideo[vi]))
			mdatPayload.Write(encVideo[vi])
			vi++
		}
		for k := 0; k < 2 && ai < len(encAudio); k++ {
			aRelOffsets[ai] = mdatPayload.Len()
			aSizes[ai] = uint32(len(encAudio[ai]))
			mdatPayload.Write(encAudio[ai])
			ai++
		}
	}

	ftyp := makeTestFtyp("M4V ", "M4P ", "mp42", "isom")
	mdat := makeTestBox("mdat", mdatPayload.Bytes())

	// Build moov with placeholder chunk offsets first to learn exact moov size.
	buildMoov := func(mdatDataStart int) []byte {
		vOffsets := make([]uint32, len(vRelOffsets))
		for i, rel := range vRelOffsets {
			vOffsets[i] = uint32(mdatDataStart + rel)
		}
		aOffsets := make([]uint32, len(aRelOffsets))
		for i, rel := range aRelOffsets {
			aOffsets[i] = uint32(mdatDataStart + rel)
		}
		mvhd := makeTestMvhd(90000, 3000*8)
		vTrak := makeTestVideoTrak(1, 1920, 1080, 90000, vSizes, vOffsets, []uint32{1, 5}, []int32{3000, 0, 6000, -3000, 3000, 0, 6000, -3000}, true)
		aTrak := makeTestAudioTrak(2, 48000, aSizes, aOffsets, true)
		return makeTestBox("moov", concatBytes(mvhd, vTrak, aTrak))
	}

	if tailMoov {
		mdatDataStart := len(ftyp) + 8
		moov := buildMoov(mdatDataStart)
		return concatBytes(ftyp, mdat, moov), clearVideo, clearAudio
	}
	moovDummy := buildMoov(0)
	mdatDataStart := len(ftyp) + len(moovDummy) + 8
	moov := buildMoov(mdatDataStart)
	return concatBytes(ftyp, moov, mdat), clearVideo, clearAudio
}

func makeTestFullBox(typ string, version byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	body[0] = version
	body[1] = byte(flags >> 16)
	body[2] = byte(flags >> 8)
	body[3] = byte(flags)
	copy(body[4:], payload)
	return makeTestBox(typ, body)
}

func concatBytes(parts ...[]byte) []byte {
	var buf bytes.Buffer
	for _, p := range parts {
		buf.Write(p)
	}
	return buf.Bytes()
}

func makeTestFtyp(major string, compat ...string) []byte {
	var b bytes.Buffer
	b.WriteString(major)
	var mv [4]byte
	binary.BigEndian.PutUint32(mv[:], 0)
	b.Write(mv[:])
	for _, c := range compat {
		b.WriteString(c)
	}
	return makeTestBox("ftyp", b.Bytes())
}

func makeTestMvhd(timescale, duration uint32) []byte {
	p := make([]byte, 96)
	binary.BigEndian.PutUint32(p[8:12], timescale)
	binary.BigEndian.PutUint32(p[12:16], duration)
	binary.BigEndian.PutUint32(p[16:20], 0x00010000) // rate 1.0
	binary.BigEndian.PutUint16(p[20:22], 0x0100)     // volume 1.0
	// identity matrix at offset 32
	binary.BigEndian.PutUint32(p[32:36], 0x00010000)
	binary.BigEndian.PutUint32(p[48:52], 0x00010000)
	binary.BigEndian.PutUint32(p[64:68], 0x40000000)
	binary.BigEndian.PutUint32(p[92:96], 3) // next_track_ID
	return makeTestFullBox("mvhd", 0, 0, p)
}

func makeTestTkhd(trackID, duration, width, height uint32, isAudio bool) []byte {
	p := make([]byte, 80)
	binary.BigEndian.PutUint32(p[8:12], trackID)
	binary.BigEndian.PutUint32(p[16:20], duration)
	if isAudio {
		binary.BigEndian.PutUint16(p[32:34], 0x0100)
	}
	binary.BigEndian.PutUint32(p[36:40], 0x00010000)
	binary.BigEndian.PutUint32(p[52:56], 0x00010000)
	binary.BigEndian.PutUint32(p[68:72], 0x40000000)
	binary.BigEndian.PutUint32(p[72:76], width<<16)
	binary.BigEndian.PutUint32(p[76:80], height<<16)
	return makeTestFullBox("tkhd", 0, 3, p)
}

func makeTestMdhd(timescale, duration uint32) []byte {
	p := make([]byte, 20)
	binary.BigEndian.PutUint32(p[8:12], timescale)
	binary.BigEndian.PutUint32(p[12:16], duration)
	binary.BigEndian.PutUint16(p[16:18], 0x55c4) // "und"
	return makeTestFullBox("mdhd", 0, 0, p)
}

func makeTestHdlr(handler string) []byte {
	p := make([]byte, 21)
	copy(p[4:8], handler)
	return makeTestFullBox("hdlr", 0, 0, p)
}

func makeTestDinf() []byte {
	urlBox := makeTestFullBox("url ", 0, 1, nil)
	drefPayload := make([]byte, 4+len(urlBox))
	binary.BigEndian.PutUint32(drefPayload[0:4], 1)
	copy(drefPayload[4:], urlBox)
	return makeTestBox("dinf", makeTestFullBox("dref", 0, 0, drefPayload))
}

func makeTestStts(count, delta uint32) []byte {
	p := make([]byte, 12)
	binary.BigEndian.PutUint32(p[0:4], 1)
	binary.BigEndian.PutUint32(p[4:8], count)
	binary.BigEndian.PutUint32(p[8:12], delta)
	return makeTestFullBox("stts", 0, 0, p)
}

func makeTestCtts(offsets []int32) []byte {
	p := make([]byte, 4+len(offsets)*8)
	binary.BigEndian.PutUint32(p[0:4], uint32(len(offsets)))
	for i, off := range offsets {
		binary.BigEndian.PutUint32(p[4+i*8:8+i*8], 1)
		binary.BigEndian.PutUint32(p[8+i*8:12+i*8], uint32(off))
	}
	return makeTestFullBox("ctts", 1, 0, p)
}

func makeTestStss(syncSamples []uint32) []byte {
	p := make([]byte, 4+len(syncSamples)*4)
	binary.BigEndian.PutUint32(p[0:4], uint32(len(syncSamples)))
	for i, s := range syncSamples {
		binary.BigEndian.PutUint32(p[4+i*4:8+i*4], s)
	}
	return makeTestFullBox("stss", 0, 0, p)
}

func makeTestStscSingleSamplePerChunk() []byte {
	p := make([]byte, 16)
	binary.BigEndian.PutUint32(p[0:4], 1)
	binary.BigEndian.PutUint32(p[4:8], 1)
	binary.BigEndian.PutUint32(p[8:12], 1)
	binary.BigEndian.PutUint32(p[12:16], 1)
	return makeTestFullBox("stsc", 0, 0, p)
}

func makeTestStsz(sizes []uint32) []byte {
	p := make([]byte, 8+len(sizes)*4)
	binary.BigEndian.PutUint32(p[4:8], uint32(len(sizes)))
	for i, sz := range sizes {
		binary.BigEndian.PutUint32(p[8+i*4:12+i*4], sz)
	}
	return makeTestFullBox("stsz", 0, 0, p)
}

func makeTestStco(offsets []uint32) []byte {
	p := make([]byte, 4+len(offsets)*4)
	binary.BigEndian.PutUint32(p[0:4], uint32(len(offsets)))
	for i, off := range offsets {
		binary.BigEndian.PutUint32(p[4+i*4:8+i*4], off)
	}
	return makeTestFullBox("stco", 0, 0, p)
}

func makeTestElst(segDur uint32, mediaTime int32) []byte {
	p := make([]byte, 16)
	binary.BigEndian.PutUint32(p[0:4], 1)
	binary.BigEndian.PutUint32(p[4:8], segDur)
	binary.BigEndian.PutUint32(p[8:12], uint32(mediaTime))
	binary.BigEndian.PutUint16(p[12:14], 1) // media_rate_integer
	return makeTestBox("edts", makeTestFullBox("elst", 0, 0, p))
}

func makeTestVideoTrak(trackID, width, height, timescale uint32, sizes, offsets, syncSamples []uint32, ctts []int32, encrypted bool) []byte {
	// Minimal valid avcC box: High profile 0x64, compat 0x00, level 4.0 (0x28), 1 minimal SPS + 1 minimal PPS.
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0, 0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc6, 0x58}
	pps := []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
	var avcC bytes.Buffer
	avcC.Write([]byte{1, 0x64, 0x00, 0x28, 0xff, 0xe1})
	var len2 [2]byte
	binary.BigEndian.PutUint16(len2[:], uint16(len(sps)))
	avcC.Write(len2[:])
	avcC.Write(sps)
	avcC.WriteByte(1)
	binary.BigEndian.PutUint16(len2[:], uint16(len(pps)))
	avcC.Write(len2[:])
	avcC.Write(pps)
	avcCBox := makeTestBox("avcC", avcC.Bytes())

	vseHdr := make([]byte, 78)
	binary.BigEndian.PutUint16(vseHdr[6:8], 1) // data_reference_index
	binary.BigEndian.PutUint16(vseHdr[24:26], uint16(width))
	binary.BigEndian.PutUint16(vseHdr[26:28], uint16(height))
	binary.BigEndian.PutUint32(vseHdr[28:32], 0x00480000)
	binary.BigEndian.PutUint32(vseHdr[32:36], 0x00480000)
	binary.BigEndian.PutUint16(vseHdr[40:42], 1)      // frame_count
	binary.BigEndian.PutUint16(vseHdr[74:76], 0x0018) // depth
	binary.BigEndian.PutUint16(vseHdr[76:78], 0xffff) // pre_defined = -1

	entryType := "avc1"
	var extra []byte
	if encrypted {
		entryType = "drmi"
		frma := makeTestBox("frma", []byte("avc1"))
		extra = makeTestBox("sinf", frma)
	}
	entry := makeTestBox(entryType, concatBytes(vseHdr, avcCBox, extra))
	stsdPayload := make([]byte, 4+len(entry))
	binary.BigEndian.PutUint32(stsdPayload[0:4], 1)
	copy(stsdPayload[4:], entry)
	stsd := makeTestFullBox("stsd", 0, 0, stsdPayload)

	stblParts := [][]byte{
		stsd,
		makeTestStts(uint32(len(sizes)), 3000),
	}
	if len(ctts) > 0 {
		stblParts = append(stblParts, makeTestCtts(ctts))
	}
	if len(syncSamples) > 0 {
		stblParts = append(stblParts, makeTestStss(syncSamples))
	}
	stblParts = append(stblParts,
		makeTestStscSingleSamplePerChunk(),
		makeTestStsz(sizes),
		makeTestStco(offsets),
	)
	stbl := makeTestBox("stbl", concatBytes(stblParts...))
	vmhd := makeTestFullBox("vmhd", 0, 1, make([]byte, 8))
	minf := makeTestBox("minf", concatBytes(vmhd, makeTestDinf(), stbl))
	dur := uint32(len(sizes)) * 3000
	mdia := makeTestBox("mdia", concatBytes(makeTestMdhd(timescale, dur), makeTestHdlr("vide"), minf))
	return makeTestBox("trak", concatBytes(
		makeTestTkhd(trackID, dur, width, height, false),
		makeTestElst(dur, 3000),
		mdia,
	))
}

func makeTestAudioTrak(trackID, sampleRate uint32, sizes, offsets []uint32, encrypted bool) []byte {
	// Minimal valid esds for AAC-LC 48kHz stereo: ASC = 0x11 0x90 (objectType=2, freqIdx=3, ch=2).
	esdsPayload := []byte{
		0x03, 0x19, 0x00, 0x02, 0x00,
		0x04, 0x11, 0x40, 0x15, 0x00, 0x00, 0x00, 0x00, 0x03, 0xe8, 0x00, 0x00, 0x03, 0xe8, 0x00,
		0x05, 0x02, 0x11, 0x90,
		0x06, 0x01, 0x02,
	}
	esdsBox := makeTestFullBox("esds", 0, 0, esdsPayload)

	aseHdr := make([]byte, 28)
	binary.BigEndian.PutUint16(aseHdr[6:8], 1)   // data_reference_index
	binary.BigEndian.PutUint16(aseHdr[16:18], 2) // channels
	binary.BigEndian.PutUint16(aseHdr[18:20], 16)
	binary.BigEndian.PutUint32(aseHdr[24:28], sampleRate<<16)

	entryType := "mp4a"
	var extra []byte
	if encrypted {
		entryType = "drms"
		frma := makeTestBox("frma", []byte("mp4a"))
		extra = makeTestBox("sinf", frma)
	}
	entry := makeTestBox(entryType, concatBytes(aseHdr, esdsBox, extra))
	stsdPayload := make([]byte, 4+len(entry))
	binary.BigEndian.PutUint32(stsdPayload[0:4], 1)
	copy(stsdPayload[4:], entry)
	stsd := makeTestFullBox("stsd", 0, 0, stsdPayload)

	stbl := makeTestBox("stbl", concatBytes(
		stsd,
		makeTestStts(uint32(len(sizes)), 1024),
		makeTestStscSingleSamplePerChunk(),
		makeTestStsz(sizes),
		makeTestStco(offsets),
	))
	smhd := makeTestFullBox("smhd", 0, 0, make([]byte, 4))
	minf := makeTestBox("minf", concatBytes(smhd, makeTestDinf(), stbl))
	dur := uint32(len(sizes)) * 1024
	mdia := makeTestBox("mdia", concatBytes(makeTestMdhd(sampleRate, dur), makeTestHdlr("soun"), minf))
	return makeTestBox("trak", concatBytes(
		makeTestTkhd(trackID, dur, 0, 0, true),
		mdia,
	))
}

func TestRandomAccessReaderMatchesDecryptMP4(t *testing.T) {
	t.Parallel()

	vKey := bytes.Repeat([]byte{0x11}, 16)
	vIV := bytes.Repeat([]byte{0x22}, 16)
	aKey := bytes.Repeat([]byte{0x33}, 16)
	aIV := bytes.Repeat([]byte{0x44}, 16)
	keys := map[string]TrackKey{
		"video": {Key: vKey, IV: vIV},
		"audio": {Key: aKey, IV: aIV},
	}

	for _, tc := range []struct {
		name     string
		tailMoov bool
		maxChunk int
	}{
		{name: "head_faststart", tailMoov: false},
		{name: "head_faststart_short_reads", tailMoov: false, maxChunk: 313},
		{name: "tail_moov", tailMoov: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			enc, _, _ := buildSyntheticClassicAVContainer(t, tc.tailMoov, vKey, vIV, aKey, aIV)
			want, _, err := DecryptMP4(enc, keys, true)
			if err != nil {
				t.Fatalf("DecryptMP4: %v", err)
			}

			src := &countingRangeSource{data: enc, maxChunk: tc.maxChunk}
			rar, err := OpenRandomAccess(context.Background(), src, int64(len(enc)), keys, RandomAccessOptions{
				InitialProbeBytes: 512,
				BlockSize:         1024,
				MaxCachedBlocks:   4,
			})
			if err != nil {
				t.Fatalf("OpenRandomAccess: %v", err)
			}
			if rar.Size() != int64(len(want)) {
				t.Fatalf("Size() = %d, want %d", rar.Size(), len(want))
			}
			if rar.HeadFaststart() != !tc.tailMoov {
				t.Fatalf("HeadFaststart() = %v, want %v", rar.HeadFaststart(), !tc.tailMoov)
			}

			// Verify patched ftyp header read hits memory with zero additional upstream requests.
			reqsAfterOpen := src.reqs.Load()
			hdrBuf := make([]byte, 28)
			n, err := rar.ReadAt(hdrBuf, 0)
			if err != nil || n != 28 {
				t.Fatalf("ReadAt header = (%d, %v)", n, err)
			}
			if !bytes.Equal(hdrBuf, want[:28]) {
				t.Fatalf("header mismatch")
			}
			if src.reqs.Load() != reqsAfterOpen {
				t.Fatalf("header read triggered %d extra upstream requests", src.reqs.Load()-reqsAfterOpen)
			}

			// Read full container across awkward chunk sizes and verify exact byte identity.
			for _, chunkSize := range []int{7, 257, 1500} {
				rs := rar.NewReadSeeker(context.Background())
				var got bytes.Buffer
				buf := make([]byte, chunkSize)
				for {
					rn, rerr := rs.Read(buf)
					if rn > 0 {
						got.Write(buf[:rn])
					}
					if errors.Is(rerr, io.EOF) {
						break
					}
					if rerr != nil {
						t.Fatalf("Read(chunk=%d): %v", chunkSize, rerr)
					}
				}
				if !bytes.Equal(got.Bytes(), want) {
					t.Fatalf("full read (chunk=%d) mismatch: got %d bytes, want %d", chunkSize, got.Len(), len(want))
				}
			}

			// Verify http.ServeContent returns 206 Partial Content matching cleartext slice.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "test.mp4", time.Time{}, rar.NewReadSeeker(r.Context()))
			}))
			defer srv.Close()

			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
			req.Header.Set("Range", "bytes=100-2999")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("ServeContent Range GET: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent {
				t.Fatalf("status = %d, want 206", resp.StatusCode)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read Range body: %v", err)
			}
			if !bytes.Equal(body, want[100:3000]) {
				t.Fatalf("ServeContent Range body mismatch")
			}
		})
	}
}

func TestRandomAccessReaderConcurrentAndCancel(t *testing.T) {
	t.Parallel()

	vKey := bytes.Repeat([]byte{0x55}, 16)
	vIV := bytes.Repeat([]byte{0x66}, 16)
	aKey := bytes.Repeat([]byte{0x77}, 16)
	aIV := bytes.Repeat([]byte{0x88}, 16)
	keys := map[string]TrackKey{
		"video": {Key: vKey, IV: vIV},
		"audio": {Key: aKey, IV: aIV},
	}

	enc, _, _ := buildSyntheticClassicAVContainer(t, false, vKey, vIV, aKey, aIV)
	want, _, err := DecryptMP4(enc, keys, true)
	if err != nil {
		t.Fatalf("DecryptMP4: %v", err)
	}

	rar, err := OpenRandomAccess(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, RandomAccessOptions{
		BlockSize:       512,
		MaxCachedBlocks: 2,
	})
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 0; step < 16; step++ {
				off := int64((id*531 + step*733) % (len(want) - 64))
				buf := make([]byte, 300)
				n, rerr := rar.ReadAt(buf, off)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					t.Errorf("ReadAt(%d): %v", off, rerr)
					return
				}
				if !bytes.Equal(buf[:n], want[off:off+int64(n)]) {
					t.Errorf("concurrent ReadAt(%d) mismatch", off)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	// Read an uncached region at the tail of the file with a canceled context.
	tailBuf := make([]byte, 128)
	if _, err := rar.ReadAtContext(canceledCtx, tailBuf, int64(len(want)-128)); !errors.Is(err, context.Canceled) {
		// If tail block happened to be cached, open fresh reader to guarantee network hit.
		rarFresh, ferr := OpenRandomAccess(context.Background(), ReaderAtSource(bytes.NewReader(enc)), int64(len(enc)), keys, RandomAccessOptions{BlockSize: 512})
		if ferr != nil {
			t.Fatalf("OpenRandomAccess fresh: %v", ferr)
		}
		if _, err2 := rarFresh.ReadAtContext(canceledCtx, tailBuf, int64(len(want)-128)); !errors.Is(err2, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err2)
		}
	}
}
