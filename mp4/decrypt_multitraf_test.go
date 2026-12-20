package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/Eyevinn/mp4ff/avc"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

type xorByteDecrypter struct{ mask byte }

func (d xorByteDecrypter) DecryptSample(sample []byte, _ SampleEncryption) error {
	for i := range sample {
		sample[i] ^= d.mask
	}
	return nil
}

// TestDecryptStreamAndSegmentPreservesSiblingClcpTrack verifies that fMP4
// fragments carrying both an encrypted primary track (trackID=1, vide) and an
// unencrypted sibling closed-caption track (trackID=2, clcp/c608) decrypt
// track 1 in place while preserving track 2's payload and valid mdat offsets
// (regression for Apple Music HLS CLOSED-CAPTIONS MVs such as Delicate).
func TestDecryptStreamAndSegmentPreservesSiblingClcpTrack(t *testing.T) {
	t.Parallel()

	// Build an init segment with track 1 (encv -> avc1 cbcs) and track 2 (clear clcp/c608).
	init := mp4ff.CreateEmptyInit()
	init.AddEmptyTrack(24000, "vide", "eng")
	init.AddEmptyTrack(30000, "clcp", "eng")

	avcC := &mp4ff.AvcCBox{DecConfRec: avc.DecConfRec{AVCProfileIndication: 100, AVCLevelIndication: 40}}
	encv := mp4ff.CreateVisualSampleEntryBox("encv", 1920, 1080, avcC)
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "avc1"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x10000})
	schi := &mp4ff.SchiBox{}
	schi.AddChild(&mp4ff.TencBox{
		Version:                1,
		DefaultIsProtected:     1,
		DefaultPerSampleIVSize: 0,
		DefaultKID:             bytes.Repeat([]byte{0x11}, 16),
		DefaultConstantIV:      bytes.Repeat([]byte{0x22}, 16),
	})
	sinf.AddChild(schi)
	encv.AddChild(sinf)
	init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AddChild(encv)
	init.Moov.Traks[0].Tkhd.Width = 1920 << 16
	init.Moov.Traks[0].Tkhd.Height = 1080 << 16

	c608Raw := []byte{
		0, 0, 0, 16, 'c', '6', '0', '8',
		0, 0, 0, 0, 0, 0, 0, 1,
	}
	c608Box, err := mp4ff.DecodeBox(0, bytes.NewReader(c608Raw))
	if err != nil {
		t.Fatal(err)
	}
	init.Moov.Traks[1].Mdia.Minf.Stbl.Stsd.AddChild(c608Box)

	plainVideo := bytes.Repeat([]byte{0xAA}, 32)
	encVideo := make([]byte, len(plainVideo))
	for i := range plainVideo {
		encVideo[i] = plainVideo[i] ^ 0x5A
	}
	clearClcp := []byte{0, 0, 0, 12, 'c', 'd', 'a', 't', 0x14, 0x20, 'H', 'i'}

	// Build a multi-traf fragment (moof with traf[0]=track1 + traf[1]=track2, mdat = video + clcp).
	const (
		tfhdDefaultBaseIsMoof = 0x020000
		trunFlags             = 0x000301 // data_offset | sample_duration | sample_size
	)
	moof := &mp4ff.MoofBox{}
	moof.AddChild(mp4ff.CreateMfhd(1))

	traf1 := &mp4ff.TrafBox{}
	tfhd1 := mp4ff.CreateTfhd(1)
	tfhd1.Flags = tfhdDefaultBaseIsMoof
	traf1.AddChild(tfhd1)
	traf1.AddChild(mp4ff.CreateTfdt(0))
	senc := mp4ff.CreateSencBox()
	senc.AddSample(mp4ff.SencSample{})
	traf1.AddChild(senc)
	trun1 := mp4ff.CreateTrun(1)
	trun1.Flags = trunFlags
	trun1.Samples = []mp4ff.Sample{{Dur: 1001, Size: uint32(len(encVideo))}}
	traf1.AddChild(trun1)
	moof.AddChild(traf1)

	traf2 := &mp4ff.TrafBox{}
	tfhd2 := mp4ff.CreateTfhd(2)
	tfhd2.Flags = tfhdDefaultBaseIsMoof
	traf2.AddChild(tfhd2)
	traf2.AddChild(mp4ff.CreateTfdt(0))
	trun2 := mp4ff.CreateTrun(2)
	trun2.Flags = trunFlags
	trun2.Samples = []mp4ff.Sample{{Dur: 1000, Size: uint32(len(clearClcp))}}
	traf2.AddChild(trun2)
	moof.AddChild(traf2)

	moofSize := int32(moof.Size())
	trun1.DataOffset = moofSize + 8
	trun2.DataOffset = moofSize + 8 + int32(len(encVideo))

	var segBuf bytes.Buffer
	if err := moof.Encode(&segBuf); err != nil {
		t.Fatal(err)
	}
	var mdatHdr [8]byte
	binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+len(encVideo)+len(clearClcp)))
	copy(mdatHdr[4:8], "mdat")
	segBuf.Write(mdatHdr[:])
	segBuf.Write(encVideo)
	segBuf.Write(clearClcp)
	segBytes := segBuf.Bytes()

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	encInfo := InspectInitEncryption(init)

	// 1) DecryptSegment (online playback path) must decrypt track 1 only and keep track 2 intact.
	decSeg, err := decryptSegment(segBytes, encInfo, xorByteDecrypter{mask: 0x5A})
	if err != nil {
		t.Fatalf("DecryptSegment(multi-traf): %v", err)
	}
	if !bytes.Contains(decSeg, plainVideo) {
		t.Fatal("DecryptSegment did not decrypt track 1 video payload")
	}
	if !bytes.Contains(decSeg, clearClcp) {
		t.Fatal("DecryptSegment corrupted unencrypted track 2 clcp payload")
	}

	// 2) DecryptStream (download path) must preserve track 2 payload + valid mdat offsets so MuxInterleavedMP4 succeeds.
	var streamOut bytes.Buffer
	fullStream := append(append([]byte(nil), initBuf.Bytes()...), segBytes...)
	if err := DecryptStream(context.Background(), bytes.NewReader(fullStream), &streamOut, func(int, bool) (SampleDecrypter, error) {
		return xorByteDecrypter{mask: 0x5A}, nil
	}, StreamOptions{}); err != nil {
		t.Fatalf("DecryptStream(multi-traf): %v", err)
	}
	outBytes := streamOut.Bytes()
	if !bytes.Contains(outBytes, plainVideo) {
		t.Fatal("DecryptStream did not decrypt track 1 video payload")
	}
	if !bytes.Contains(outBytes, clearClcp) {
		t.Fatal("DecryptStream dropped unencrypted track 2 clcp payload")
	}
	// Verify interleaved muxer reads track 1 cleanly without "outside mdat" error.
	if _, err := readSourceTrack(context.Background(), bytes.NewReader(outBytes), "vide"); err != nil {
		t.Fatalf("readSourceTrack(vide) after DecryptStream(multi-traf) failed: %v", err)
	}
}
