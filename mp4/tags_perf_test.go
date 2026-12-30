package mp4

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func BenchmarkReplaceMoovCover(b *testing.B) {
	meta := buildMetaBox(buildItunesHdlrBox(), BuildIlstBox(TrackTags{Artist: "Artist"}), makeRawMP4Box("free", make([]byte, (2<<20)+(16<<10))))
	moov := makeRawMP4Box("moov", makeRawMP4Box("udta", meta))
	tags := TrackTags{Title: "Track", Pictures: []TrackPicture{{Format: ImageJPEG, Data: make([]byte, 2<<20)}}}
	b.ReportAllocs()
	b.SetBytes(2 << 20)
	for b.Loop() {
		out, err := ReplaceMoovMeta(moov, tags, TagWriteOptions{})
		if err != nil || len(out) != len(moov) {
			b.Fatal(err)
		}
	}
}

func TestTagPlanCoverBytesAndPadding(t *testing.T) {
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	image := bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe0}, 1<<18)
	opaque := makeRawMP4Box("zzzz", []byte("opaque"))
	loudness := makeRawMP4Box("ludt", []byte("preserved"))
	movie := func(ilst, spare []byte) []byte {
		meta := buildMetaBox(buildItunesHdlrBox(), opaque, ilst, spare, opaque)
		return makeRawMP4Box("moov", join(makeRawMP4Box("udta", join(loudness, meta, loudness)), opaque))
	}
	// Construct the wire bytes independently, including the type and zero locale.
	payload := join([]byte{0, 0, 0, 13, 0, 0, 0, 0}, image)
	cover := makeRawMP4Box("covr", makeRawMP4Box("data", payload))
	old := movie(makeRawMP4Box("ilst", opaque), makeRawMP4Box("skip", make([]byte, len(cover)+64)))
	want := movie(makeRawMP4Box("ilst", join(opaque, cover)), makeRawMP4Box("free", make([]byte, 64)))
	tags := TrackTags{Pictures: []TrackPicture{{Data: image}}}
	p, err := planMoovTags(old, tags, TagWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if &p.atoms[len(p.atoms)-1][0] != &image[0] {
		t.Fatal("copied artwork before final encode")
	}
	got, err := ReplaceMoovMeta(old, tags, TagWriteOptions{})
	if err != nil || len(got) != cap(got) || !bytes.Equal(got, want) {
		t.Fatalf("unexpected padded moov (%v)", err)
	}
	clear(image)
	clear(old)
	if !bytes.Equal(got, want) {
		t.Fatal("output aliases an input")
	}
}

func TestTagPlanRemapsTracksAroundUdta(t *testing.T) {
	stco := binary.BigEndian.AppendUint32(make([]byte, 4), 1)
	stco = binary.BigEndian.AppendUint32(stco, 0xfffff000)
	track := makeRawMP4Box("stco", stco)
	for _, typ := range []string{"stbl", "minf", "mdia", "trak"} {
		track = makeRawMP4Box(typ, track)
	}
	moov := makeRawMP4Box("moov", bytes.Join([][]byte{track, BuildUdtaMetaBox(TrackTags{Artist: "Keep"}), track}, nil))
	tags := TrackTags{Pictures: []TrackPicture{{Format: ImageJPEG, Data: make([]byte, 32<<10)}}}
	kept := []topLevelMP4Box{{typ: "free", start: 4096, size: 0xffff8000}, {typ: "mdat", start: 0xffffe000, size: 65536}}
	for _, width := range []string{"co64", "stco"} {
		boxes := kept
		if width == "stco" {
			boxes = []topLevelMP4Box{{typ: "mdat", start: kept[0].size + 32 + int64(len(moov)), size: 65536}}
		}
		p, err := planMoovTags(moov, tags, TagWriteOptions{})
		if err != nil {
			t.Fatal(err)
		}
		compact, _, err := p.encode(0, false)
		if err != nil {
			t.Fatal(err)
		}
		want, err := faststartHead(compact, 32, boxes)
		if err != nil {
			t.Fatal(err)
		}
		got, err := p.faststartHead(32, boxes)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("offset remapping changed tag layout (%v)", err)
		}
		if bytes.Count(got, []byte(width)) != 2 {
			t.Fatalf("expected two %s tables", width)
		}
		moov = got
	}
}
