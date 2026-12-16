package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func buildTestProgressiveFile(t *testing.T, payload []byte, headFreeBytes int, tailMoov bool, extraMoovChildren ...[]byte) []byte {
	t.Helper()
	ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	buildMoov := func(chunkOff uint32) []byte {
		init := mp4ff.CreateEmptyInit()
		trak := init.AddEmptyTrack(48000, "audio", "und")
		entry := mp4ff.NewAudioSampleEntryBox("mp4a")
		entry.ChannelCount = 2
		entry.SampleSize = 16
		entry.SampleRate = 48000
		entry.AddChild(mp4ff.CreateEsdsBox([]byte{0x11, 0x90}))
		stbl := trak.Mdia.Minf.Stbl
		stbl.Stsd.AddChild(entry)
		stbl.Stts.SampleCount = []uint32{1}
		stbl.Stts.SampleTimeDelta = []uint32{1024}
		_ = stbl.Stsc.AddEntry(1, 1, 1)
		stbl.Stsz.SampleNumber = 1
		stbl.Stsz.SampleSize = []uint32{uint32(len(payload))}
		stbl.Stco.ChunkOffset = []uint32{chunkOff}
		init.Moov.AddChild(newMetadataUdtaBox())
		var buf bytes.Buffer
		if err := init.Moov.Encode(&buf); err != nil {
			t.Fatal(err)
		}
		raw := buf.Bytes()
		if len(extraMoovChildren) > 0 {
			for _, ch := range extraMoovChildren {
				raw = append(raw, ch...)
			}
			binary.BigEndian.PutUint32(raw[0:4], uint32(len(raw)))
		}
		return raw
	}

	mdat := makeRawMP4Box("mdat", payload)
	if tailMoov {
		moov := buildMoov(uint32(len(ftyp) + 8))
		var out bytes.Buffer
		out.Write(ftyp)
		out.Write(mdat)
		out.Write(moov)
		return out.Bytes()
	}

	probeMoov := buildMoov(0)
	var freeBox []byte
	if headFreeBytes > 0 {
		freeBox = makeRawMP4Box("free", make([]byte, headFreeBytes-8))
	}
	chunkOff := uint32(len(ftyp) + len(probeMoov) + len(freeBox) + 8)
	moov := buildMoov(chunkOff)
	var out bytes.Buffer
	out.Write(ftyp)
	out.Write(moov)
	out.Write(freeBox)
	out.Write(mdat)
	return out.Bytes()
}

func TestTagsEncodeParseRoundTripAndMerge(t *testing.T) {
	t.Parallel()
	jpegData := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02, 0x03, 0x04}
	pngData := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0xaa, 0xbb}

	want := TrackTags{
		Title:           "夜に駆ける",
		Artist:          "YOASOBI",
		Album:           "THE BOOK",
		AlbumArtist:     "YOASOBI",
		Composer:        "Ayase",
		Genre:           "J-Pop",
		Lyrics:          "[00:01.00] 沈むように溶けてゆくように",
		TrackNumber:     3,
		TrackTotal:      9,
		DiscNumber:      1,
		DiscTotal:       2,
		Date:            "2021-01-06T00:00:00Z",
		Copyright:       "℗ 2021 YOASOBI",
		Publisher:       "Sony Music",
		TitleSort:       "夜に駆ける",
		ArtistSort:      "YOASOBI",
		AlbumSort:       "THE BOOK",
		AlbumArtistSort: "YOASOBI",
		ComposerSort:    "Ayase",
		Advisory:        AdvisoryExplicit,
		AlbumID:         int64(math.MaxInt32) + 42, // 64-bit plID
		ArtistID:        1490256993,
		CatalogID:       int64(math.MaxInt32) + 999, // 64-bit cnID
		ComposerID:      123456,
		GenreID:         27,
		StorefrontID:    143462,
		Pictures: []TrackPicture{
			{Format: ImageAuto, Data: jpegData},
			{Format: ImageAuto, Data: pngData},
		},
		Custom: map[string]string{
			"ISRC":        "JPXS81900001",
			"LABEL":       "YOASOBI",
			"PERFORMER":   "YOASOBI",
			"RELEASETIME": "2019-12-15",
			"UPC":         "4547366489123",
		},
		MultiCustom: map[string][]string{
			"ARTISTS":      {"YOASOBI", "ikura", "Ayase"},
			"ALBUMARTISTS": {"YOASOBI", "Ayase"},
		},
	}

	ilst := BuildIlstBox(want)
	got, err := ParseIlstBox(ilst)
	if err != nil {
		t.Fatalf("ParseIlstBox: %v", err)
	}

	if got.Title != want.Title || got.Artist != want.Artist || got.Album != want.Album ||
		got.AlbumArtist != want.AlbumArtist || got.Composer != want.Composer ||
		got.Genre != want.Genre || got.Lyrics != want.Lyrics ||
		got.TrackNumber != want.TrackNumber || got.TrackTotal != want.TrackTotal ||
		got.DiscNumber != want.DiscNumber || got.DiscTotal != want.DiscTotal ||
		got.Date != want.Date || got.Copyright != want.Copyright || got.Publisher != want.Publisher ||
		got.TitleSort != want.TitleSort || got.ArtistSort != want.ArtistSort ||
		got.AlbumSort != want.AlbumSort || got.AlbumArtistSort != want.AlbumArtistSort ||
		got.ComposerSort != want.ComposerSort || got.Advisory != want.Advisory ||
		got.AlbumID != want.AlbumID || got.ArtistID != want.ArtistID ||
		got.CatalogID != want.CatalogID || got.ComposerID != want.ComposerID ||
		got.GenreID != want.GenreID || got.StorefrontID != want.StorefrontID {
		t.Fatalf("scalar round-trip mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if len(got.Pictures) != 2 || got.Pictures[0].Format != ImageJPEG || !bytes.Equal(got.Pictures[0].Data, jpegData) ||
		got.Pictures[1].Format != ImagePNG || !bytes.Equal(got.Pictures[1].Data, pngData) {
		t.Fatalf("Pictures round-trip mismatch: %+v", got.Pictures)
	}
	if !reflect.DeepEqual(got.MultiCustom, want.MultiCustom) {
		t.Fatalf("MultiCustom = %+v, want %+v", got.MultiCustom, want.MultiCustom)
	}
	for k, v := range want.Custom {
		if got.Custom[k] != v {
			t.Fatalf("Custom[%q] = %q, want %q", k, got.Custom[k], v)
		}
	}

	// BuildUdtaMetaBox + ReplaceMoovMeta merge semantics:
	// Seed a moov with udta containing a sibling ludt box + unknown ©cmt atom + full tags.
	ludtSibling := makeRawMP4Box("ludt", []byte{0x01, 0x02, 0x03, 0x04})
	unknownCmt := encodeIlstDataAtom("\xa9cmt", itunesDataTypeUTF8, []byte("keep-me"))
	baseIlst := BuildIlstBox(want)
	// Splice unknownCmt into baseIlst.
	extendedIlst := append(append([]byte(nil), baseIlst...), unknownCmt...)
	binary.BigEndian.PutUint32(extendedIlst[0:4], uint32(len(extendedIlst)))
	seededUdta := makeRawMP4Box("udta", append(ludtSibling, buildMetaBox(buildItunesHdlrBox(), extendedIlst)...))
	moov := makeRawMP4Box("moov", seededUdta)

	// Partial update: replace lyrics + strip ARTISTS via ReplaceCustomKeys, leaving cnID, covr, ©cmt, ludt, ISRC intact.
	updatedMoov, err := ReplaceMoovMeta(moov, TrackTags{
		Lyrics: "updated lyrics",
	}, TagWriteOptions{
		ReplaceCustomKeys: []string{"ARTISTS"},
	})
	if err != nil {
		t.Fatalf("ReplaceMoovMeta: %v", err)
	}
	// Verify sibling ludt survived inside udta.
	udtaS, udtaE, _, ok, err := findMP4ChildBox(updatedMoov, 8, len(updatedMoov), "udta")
	if err != nil || !ok {
		t.Fatalf("udta missing after ReplaceMoovMeta: ok=%v err=%v", ok, err)
	}
	if _, _, _, hasLudt, err := findMP4ChildBox(updatedMoov, udtaS+8, udtaE, "ludt"); err != nil || !hasLudt {
		t.Fatalf("sibling ludt box lost during ReplaceMoovMeta: hasLudt=%v err=%v", hasLudt, err)
	}
	// Verify unknown ©cmt atom survived inside ilst.
	metaS, metaE, _, ok, _ := findMP4ChildBox(updatedMoov, udtaS+8, udtaE, "meta")
	if !ok {
		t.Fatal("meta missing")
	}
	ilstS, ilstE, _, ok, _ := findMP4ChildBox(updatedMoov, metaS+12, metaE, "ilst")
	if !ok {
		t.Fatal("ilst missing")
	}
	if _, _, _, hasCmt, _ := findMP4ChildBox(updatedMoov, ilstS+8, ilstE, "\xa9cmt"); !hasCmt {
		t.Fatal("unknown ©cmt atom was not preserved")
	}
	merged, err := ParseIlstBox(updatedMoov[ilstS:ilstE])
	if err != nil {
		t.Fatal(err)
	}
	if merged.Lyrics != "updated lyrics" || merged.Title != want.Title || merged.CatalogID != want.CatalogID {
		t.Fatalf("merged tags lost preserved fields: %+v", merged)
	}
	if _, stillHas := merged.MultiCustom["ARTISTS"]; stillHas {
		t.Fatal("ReplaceCustomKeys did not strip ARTISTS")
	}
	if merged.Custom["ISRC"] != want.Custom["ISRC"] || len(merged.MultiCustom["ALBUMARTISTS"]) != 2 {
		t.Fatalf("unrelated custom atoms lost: custom=%+v multi=%+v", merged.Custom, merged.MultiCustom)
	}
}

// The test fixtures have a single chunk, starting at the first payload byte.
func checkTaggedHead(t *testing.T, path string, payload []byte) (mdat, padding int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	boxes, err := readTopLevelMP4Boxes(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(boxes) != 3 || boxes[0].typ != "ftyp" || boxes[1].typ != "moov" || boxes[2].typ != "mdat" {
		t.Fatalf("expected ftyp/moov/mdat, got %+v (%v)", boxes, err)
	}
	mdat = int(boxes[2].start)
	if !bytes.Equal(data[mdat+8:], payload) {
		t.Fatal("mdat changed")
	}
	moov := data[boxes[1].start:mdat]
	child := func(parent []byte, start int, name string) []byte {
		t.Helper()
		a, b, _, ok, err := findMP4ChildBox(parent, start, len(parent), name)
		if !ok || err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
		return parent[a:b]
	}
	stbl := moov
	for _, name := range []string{"trak", "mdia", "minf", "stbl", "stco"} {
		stbl = child(stbl, 8, name)
	}
	if got := int(binary.BigEndian.Uint32(stbl[16:])); got != mdat+8 {
		t.Fatalf("stco = %d, want %d", got, mdat+8)
	}
	meta := child(child(moov, 8, "udta"), 8, "meta")
	ilstEnd := -1
	for off := 12; off < len(meta); {
		typ, end, _, err := nextMP4Box(meta, off, len(meta))
		if err != nil {
			t.Fatal(err)
		}
		switch typ {
		case "ilst":
			ilstEnd = end
		case "free", "skip":
			if typ != "free" || off != ilstEnd || padding != 0 || !bytes.Equal(meta[off+8:end], make([]byte, end-off-8)) {
				t.Fatal("expected one zero-filled free immediately after ilst")
			}
			padding = end - off
		}
		off = end
	}
	if ilstEnd < 0 {
		t.Fatal("missing ilst")
	}
	return mdat, padding
}

func TestTagPaddingBoundaries(t *testing.T) {
	payload := []byte("sample")
	tags := TrackTags{Title: "x"}
	growth := len(BuildIlstBox(tags)) - 8
	for _, gap := range []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, maxSingleWriteHeadSlotBytes + 1} {
		path := filepath.Join(t.TempDir(), "old.m4a")
		suffix := makeRawMP4Box("abcd", []byte("after udta"))
		raw := buildTestProgressiveFile(t, payload, growth+gap, false, suffix)
		freeStart := len(raw) - len(payload) - 8 - growth - gap
		copy(raw[freeStart+4:], "skip")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		mode, err := writeTagsWithMode(t.Context(), path, tags, TagWriteOptions{})
		if err != nil {
			t.Fatal(err)
		}
		start, pad := checkTaggedHead(t, path, payload)
		edited, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(edited[start-len(suffix):start], suffix) {
			t.Fatalf("gap %d: damaged moov suffix (%v)", gap, err)
		}
		if gap == 0 || gap >= 8 {
			if mode != tagWriteModeInPlaceHead || pad != gap || start != len(raw)-len(payload)-8 {
				t.Fatalf("gap %d: mode=%v padding=%d mdat=%d", gap, mode, pad, start)
			}
		} else if mode != tagWriteModeStreamFaststart || pad != faststartFreePaddingBytes {
			t.Fatalf("gap %d: mode=%v padding=%d", gap, mode, pad)
		}
	}
}

func TestQuickTimeMetadataPadding(t *testing.T) {
	meta := makeRawMP4Box("meta", bytes.Join([][]byte{
		buildItunesHdlrBox(), BuildIlstBox(TrackTags{Lyrics: "old"}), makeRawMP4Box("free", make([]byte, 256)),
	}, nil))
	moov := makeRawMP4Box("moov", makeRawMP4Box("udta", meta))
	updated, err := ReplaceMoovMeta(moov, TrackTags{Lyrics: "new lyrics"}, TagWriteOptions{})
	if err != nil || len(updated) != len(moov) {
		t.Fatalf("retag: size=%d err=%v", len(updated), err)
	}
	if got, err := ReadLyrics(bytes.NewReader(updated), int64(len(updated))); err != nil || got != "new lyrics" {
		t.Fatalf("ReadLyrics = %q, %v", got, err)
	}
}

func TestMigrationAndRetagKeepOpaqueMetadata(t *testing.T) {
	payload := []byte("sample")
	path := filepath.Join(t.TempDir(), "old.m4a")
	tail := buildTestProgressiveFile(t, payload, 0, true)
	boxes, err := readTopLevelMP4Boxes(bytes.NewReader(tail), int64(len(tail)))
	if err != nil {
		t.Fatal(err)
	}
	moov := tail[boxes[2].start:]
	start, end, _, found, err := findMP4ChildBox(moov, 8, len(moov), "udta")
	if err != nil || !found || end != len(moov) {
		t.Fatal("missing fixture udta")
	}
	opaque := makeRawMP4Box("test", []byte("opaque-ilst-value"))
	sibling := makeRawMP4Box("abcd", []byte("opaque-meta-value"))
	meta := buildMetaBox(buildItunesHdlrBox(), makeRawMP4Box("skip", nil),
		makeRawMP4Box("ilst", opaque), sibling, makeRawMP4Box("free", make([]byte, 128)))
	meta[11] = 2
	moov = makeRawMP4Box("moov", bytes.Join([][]byte{
		moov[8:start], makeRawMP4Box("udta", meta), makeRawMP4Box("more", []byte("suffix")),
	}, nil))
	if err := os.WriteFile(path, append(tail[:boxes[2].start], moov...), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := MigrateFileToFaststart(t.Context(), path); err != nil || !ok {
		t.Fatalf("migration = %t, %v", ok, err)
	}
	pos, pad := checkTaggedHead(t, path, payload)
	if pad != faststartFreePaddingBytes {
		t.Fatalf("migration stacked padding: %d", pad)
	}
	if err := WriteTags(t.Context(), path, TrackTags{Lyrics: "short"}, TagWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, left := checkTaggedHead(t, path, payload); got != pos || left >= pad || left < 8 {
		t.Fatalf("retag mdat=%d padding=%d", got, left)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]byte{opaque, sibling, meta[4:12], []byte("suffix")} {
		if !bytes.Contains(raw, want) {
			t.Fatalf("lost metadata %x", want)
		}
	}
	original := raw[boxes[0].size:pos]
	updated, err := ReplaceMoovMeta(original, TrackTags{Lyrics: "a little longer"}, TagWriteOptions{})
	if err != nil || len(updated) != len(original) || !bytes.Contains(updated, sibling) {
		t.Fatalf("ReplaceMoovMeta lost the slot or a sibling: %v", err)
	}
}

func TestMigrationWithoutIlstKeepsTopLevelSlot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-tags.m4a")
	tail := buildTestProgressiveFile(t, []byte("sample"), 0, true)
	copy(tail[bytes.Index(tail, []byte("ilst")):], "abcd")
	if err := os.WriteFile(path, tail, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := MigrateFileToFaststart(t.Context(), path); err != nil || !ok {
		t.Fatalf("migration = %t, %v", ok, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	boxes, err := readTopLevelMP4Boxes(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(boxes) != 4 || boxes[2].typ != "free" || boxes[2].size != faststartFreePaddingBytes {
		t.Fatalf("untagged layout: %+v (%v)", boxes, err)
	}
	if err := WriteTags(t.Context(), path, TrackTags{Title: "first"}, TagWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if start, _ := checkTaggedHead(t, path, []byte("sample")); int64(start) != boxes[3].start {
		t.Fatal("first tag shifted mdat")
	}
}

func TestWriteTagsInPlaceFastPathAndStreamingFaststart(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("audio-frame-data-"), 4096)

	// 1. Head-slot fast path: single in-place WriteAt, mdat untouched.
	dir := t.TempDir()
	headPath := filepath.Join(dir, "head.m4a")
	headBytes := buildTestProgressiveFile(t, payload, 64<<10, false)
	if err := os.WriteFile(headPath, headBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tags := TrackTags{
		Title:     "In-Place Song",
		Artist:    "Artist",
		Lyrics:    "Hello world",
		CatalogID: 1551234567,
		MultiCustom: map[string][]string{
			"ARTISTS": {"Artist A", "Artist B"},
		},
	}
	mode, err := writeTagsWithMode(context.Background(), headPath, tags, TagWriteOptions{})
	if err != nil {
		t.Fatalf("writeTagsWithMode head failed: %v", err)
	}
	if mode != tagWriteModeInPlaceHead {
		t.Fatalf("mode = %d, want tagWriteModeInPlaceHead", mode)
	}
	afterHead, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterHead) != len(headBytes) {
		t.Fatalf("in-place write changed file size: got %d want %d", len(afterHead), len(headBytes))
	}
	if !bytes.Equal(afterHead[len(afterHead)-len(payload):], payload) {
		t.Fatal("in-place write corrupted mdat payload")
	}
	gotTags, err := ReadTags(bytes.NewReader(afterHead), int64(len(afterHead)))
	if err != nil {
		t.Fatalf("ReadTags: %v", err)
	}
	if gotTags.Title != tags.Title || gotTags.CatalogID != tags.CatalogID || !reflect.DeepEqual(gotTags.MultiCustom, tags.MultiCustom) {
		t.Fatalf("ReadTags mismatch: %+v", gotTags)
	}

	start, pad := checkTaggedHead(t, headPath, payload)
	for _, edit := range []TrackTags{
		{Lyrics: strings.Repeat("line", 200)},
		{Custom: map[string]string{"REPLAYGAIN_TRACK_GAIN": "-4 dB"}},
	} {
		mode, err := writeTagsWithMode(t.Context(), headPath, edit, TagWriteOptions{})
		if err != nil || mode != tagWriteModeInPlaceHead {
			t.Fatalf("repeat edit: mode=%v err=%v", mode, err)
		}
		got, left := checkTaggedHead(t, headPath, payload)
		if got != start || left < 8 || left >= pad {
			t.Fatalf("mdat=%d want=%d padding=%d previous=%d", got, start, left, pad)
		}
		pad = left
	}

	// 2. Tail-moov -> streaming faststart remux with a fresh metadata cushion.
	tailPath := filepath.Join(dir, "tail.m4a")
	if err := os.WriteFile(tailPath, buildTestProgressiveFile(t, payload, 0, true), 0o644); err != nil {
		t.Fatal(err)
	}
	mode, err = writeTagsWithMode(context.Background(), tailPath, tags, TagWriteOptions{})
	if err != nil {
		t.Fatalf("writeTagsWithMode tail failed: %v", err)
	}
	if mode != tagWriteModeStreamFaststart {
		t.Fatalf("tail mode = %d, want tagWriteModeStreamFaststart", mode)
	}
	if _, pad := checkTaggedHead(t, tailPath, payload); pad != faststartFreePaddingBytes {
		t.Fatalf("remux padding = %d", pad)
	}
	fs, err := ProbeFaststart(tailPath)
	if err != nil || !fs.Compliant() || fs.MdatSize != int64(len(payload)) {
		t.Fatalf("ProbeFaststart after WriteTags = (%+v, %v), want compliant with mdat=%d", fs, err, len(payload))
	}
	f, err := os.Open(tailPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	if err := VerifyMP4Layout(context.Background(), f, st.Size()); err != nil {
		t.Fatalf("VerifyMP4Layout after streaming faststart tag write failed: %v", err)
	}
}

type failingWriteAtBuffer struct {
	buf      []byte
	failNext bool
	pos      int64
}

func (f *failingWriteAtBuffer) WriteAt(p []byte, off int64) (int, error) {
	if f.failNext {
		f.failNext = false
		// Simulate partial corruption before error.
		copy(f.buf[off:off+min(int64(len(p)), 12)], bytes.Repeat([]byte{0xee}, 12))
		return 0, errors.New("injected disk I/O error")
	}
	copy(f.buf[off:off+int64(len(p))], p)
	return len(p), nil
}

func (f *failingWriteAtBuffer) Write(p []byte) (int, error) {
	n := copy(f.buf[f.pos:], p)
	f.pos += int64(n)
	return n, nil
}

func (f *failingWriteAtBuffer) Seek(off int64, whence int) (int64, error) {
	f.pos = off
	return f.pos, nil
}

func TestWriteHeadSlotInPlaceRollback(t *testing.T) {
	t.Parallel()
	orig := buildTestProgressiveFile(t, bytes.Repeat([]byte{0x33}, 1024), 4096, false)
	boxes, err := readTopLevelMP4Boxes(bytes.NewReader(orig), int64(len(orig)))
	if err != nil {
		t.Fatal(err)
	}
	layout, err := analyzeProgressiveMP4Layout(boxes)
	if err != nil || !layout.isHeadSlot {
		t.Fatalf("layout = (%+v, %v), want head slot", layout, err)
	}
	origMoov := orig[layout.moov.start : layout.moov.start+layout.moov.size]
	newMoov, err := ReplaceMoovMeta(origMoov, TrackTags{Title: "Will Fail"}, TagWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rem := (layout.headSlotEnd - layout.moov.start) - int64(len(newMoov))
	dst := &failingWriteAtBuffer{buf: append([]byte(nil), orig...), failNext: true}

	if err := writeHeadSlotInPlace(dst, layout, boxes, origMoov, newMoov, rem); err == nil {
		t.Fatal("expected injected error")
	}
	// Rollback must have restored origMoov and adjacent free box header cleanly.
	if !bytes.Equal(dst.buf[layout.moov.start:layout.moov.start+layout.moov.size], origMoov) {
		t.Fatal("origMoov was not restored on WriteAt failure")
	}
	rbBoxes, err := readTopLevelMP4Boxes(bytes.NewReader(dst.buf), int64(len(dst.buf)))
	if err != nil || len(rbBoxes) != len(boxes) {
		t.Fatalf("box layout damaged after rollback: err=%v boxes=%v", err, rbBoxes)
	}
}

func TestRemapMoovChunkOffsets_STCO_CO64_UpgradeAndDowngrade(t *testing.T) {
	t.Parallel()
	// Build a minimal moov containing an stco with 2 chunk offsets near 4 GiB.
	stcoPayload := make([]byte, 8+2*4)
	binary.BigEndian.PutUint32(stcoPayload[4:8], 2)
	binary.BigEndian.PutUint32(stcoPayload[8:12], 0xFFFFF000)
	binary.BigEndian.PutUint32(stcoPayload[12:16], 0xFFFFF800)
	stco := makeRawMP4Box("stco", stcoPayload)
	moov := makeRawMP4Box("moov", makeRawMP4Box("trak", makeRawMP4Box("mdia", makeRawMP4Box("minf", makeRawMP4Box("stbl", stco)))))

	// Shift kept box across 4 GiB boundary -> must upgrade stco -> co64!
	const ftypSize int64 = 32
	const freePad int64 = 16 << 10
	kept := []topLevelMP4Box{{
		typ:   "mdat",
		start: 0xFFFFE000,
		size:  0x10000,
	}}
	// Place a huge non-overlapping preceding kept box so mdat moves past 0xFFFFFFFF.
	bigKept := []topLevelMP4Box{
		{typ: "free", start: 0x1000, size: 0xFFFFC000},
		kept[0],
	}
	upgraded, err := remapMoovChunkOffsetsForFaststart(moov, ftypSize, freePad, bigKept)
	if err != nil {
		t.Fatalf("stco->co64 upgrade failed: %v", err)
	}
	if !bytes.Contains(upgraded, []byte("co64")) || bytes.Contains(upgraded, []byte("stco")) {
		t.Fatal("expected stco to upgrade to co64 when crossing 4 GiB")
	}

	// Now remap the upgraded co64 moov into a small <4 GiB layout -> must downgrade co64 -> stco!
	newMdatStart := ftypSize + int64(len(upgraded)) + freePad + 0xFFFFC000
	keptSmall := []topLevelMP4Box{{
		typ:   "mdat",
		start: newMdatStart,
		size:  0x10000,
	}}
	downgraded, err := remapMoovChunkOffsetsForFaststart(upgraded, ftypSize, freePad, keptSmall)
	if err != nil {
		t.Fatalf("co64->stco downgrade failed: %v", err)
	}
	if !bytes.Contains(downgraded, []byte("stco")) || bytes.Contains(downgraded, []byte("co64")) {
		t.Fatal("expected co64 to downgrade to stco when all offsets fit in 32 bits")
	}
	// Verify exact final offsets in downgraded stco.
	expectedFirst := uint32(ftypSize + int64(len(downgraded)) + freePad + 0x1000)
	expectedSecond := expectedFirst + 0x800
	idx := bytes.Index(downgraded, []byte("stco"))
	got0 := binary.BigEndian.Uint32(downgraded[idx+12 : idx+16])
	got1 := binary.BigEndian.Uint32(downgraded[idx+16 : idx+20])
	if got0 != expectedFirst || got1 != expectedSecond {
		t.Fatalf("downgraded stco offsets = (0x%x, 0x%x), want (0x%x, 0x%x)", got0, got1, expectedFirst, expectedSecond)
	}
}

func TestProbeFaststartAndMigrateFileToFaststart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	payload := bytes.Repeat([]byte("lossless-audio-"), 2048)

	// 1. Tail-moov file -> needs migration -> migrate -> compliant + mtime preserved.
	tailPath := filepath.Join(dir, "tail-migrate.m4a")
	if err := os.WriteFile(tailPath, buildTestProgressiveFile(t, payload, 0, true), 0o644); err != nil {
		t.Fatal(err)
	}
	wantMod := time.Date(2024, 5, 10, 12, 30, 0, 0, time.UTC)
	if err := os.Chtimes(tailPath, wantMod, wantMod); err != nil {
		t.Fatal(err)
	}
	st, err := ProbeFaststart(tailPath)
	if err != nil || !st.NeedsMigration() || st.MdatSize != int64(len(payload)) {
		t.Fatalf("ProbeFaststart tail = (%+v, %v), want needs_migration", st, err)
	}
	migrated, err := MigrateFileToFaststart(context.Background(), tailPath)
	if err != nil || !migrated {
		t.Fatalf("MigrateFileToFaststart = (%v, %v), want (true, nil)", migrated, err)
	}
	if _, pad := checkTaggedHead(t, tailPath, payload); pad != faststartFreePaddingBytes {
		t.Fatalf("migration padding = %d", pad)
	}
	stAfter, err := ProbeFaststart(tailPath)
	if err != nil || !stAfter.Compliant() || stAfter.MdatSize != int64(len(payload)) {
		t.Fatalf("ProbeFaststart after migrate = (%+v, %v), want compliant", stAfter, err)
	}
	info, err := os.Stat(tailPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(wantMod) {
		t.Fatalf("mtime = %v, want %v", info.ModTime(), wantMod)
	}
	// Second migration call is a no-op.
	migrated2, err := MigrateFileToFaststart(context.Background(), tailPath)
	if err != nil || migrated2 {
		t.Fatalf("second MigrateFileToFaststart = (%v, %v), want (false, nil)", migrated2, err)
	}

	// 2. Symlink and non-MP4 are classified unsupported.
	linkPath := filepath.Join(dir, "link.m4a")
	if err := os.Symlink(tailPath, linkPath); err != nil {
		t.Fatal(err)
	}
	linkSt, err := ProbeFaststart(linkPath)
	if err != nil || !linkSt.Unsupported() || linkSt.Reason != "symlink" {
		t.Fatalf("symlink probe = (%+v, %v), want unsupported/symlink", linkSt, err)
	}
	nonMP4 := filepath.Join(dir, "junk.m4a")
	if err := os.WriteFile(nonMP4, []byte("not an mp4 file at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	junkSt, err := ProbeFaststart(nonMP4)
	if err != nil || !junkSt.Unsupported() || junkSt.Reason != "not_mp4" {
		t.Fatalf("non-MP4 probe = (%+v, %v), want unsupported/not_mp4", junkSt, err)
	}
}

type forbiddenRangeReaderAt struct {
	data             []byte
	forbiddenStart   int64
	forbiddenEnd     int64
	forbiddenHitName string
	t                *testing.T
}

func (r *forbiddenRangeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	reqEnd := off + int64(len(p))
	if off < r.forbiddenEnd && reqEnd > r.forbiddenStart {
		r.t.Fatalf("ReadAt([%d, %d)) touched forbidden %s range [%d, %d)",
			off, reqEnd, r.forbiddenHitName, r.forbiddenStart, r.forbiddenEnd)
	}
	if off < 0 || off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestZeroLoadProbes_AudioInfo_Lyrics_CatalogID(t *testing.T) {
	t.Parallel()
	// Build a Hi-Res 24-bit/96kHz ALAC progressive file with a 256 KiB cover
	// image + lyrics + 64-bit cnID + a non-sound video track before audio.
	params := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
		SampleRate:         96000,
	}
	init := mp4ff.CreateEmptyInit()
	// Track 1: video track (must be skipped by ProbeAudioInfo).
	vidTrak := init.AddEmptyTrack(30000, "video", "und")
	vidTrak.Mdia.Minf.Stbl.Stsd.AddChild(mp4ff.NewVisualSampleEntryBox("avc1"))
	// Track 2: Hi-Res ALAC track (sample entry declares 16-bit/1Hz; cookie declares 24-bit/96kHz/2ch).
	audTrak := init.AddEmptyTrack(96000, "audio", "und")
	audTrak.Mdia.Minf.Stbl.Stsd.AddChild(makeALACSampleEntry("alac", params, 96000))

	var moovBuf bytes.Buffer
	if err := init.Moov.Encode(&moovBuf); err != nil {
		t.Fatal(err)
	}
	hugeCover := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{0x77}, 256<<10)...)
	taggedMoov, err := ReplaceMoovMeta(moovBuf.Bytes(), TrackTags{
		Title:     "Hi-Res Track",
		Lyrics:    "Line 1\nLine 2",
		CatalogID: int64(math.MaxInt32) + 12345,
		Pictures:  []TrackPicture{{Format: ImageAuto, Data: hugeCover}},
	}, TagWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}

	ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	mdat := makeRawMP4Box("mdat", bytes.Repeat([]byte{0x99}, 128<<10))
	fileBytes := append(append(append([]byte(nil), ftyp...), taggedMoov...), mdat...)

	// Locate the exact covr payload range inside fileBytes and assert NONE of
	// ProbeAudioInfo, ReadLyrics, or ReadCatalogID ever reads a single byte of covr!
	covrOff := int64(bytes.Index(fileBytes, hugeCover))
	if covrOff < 0 {
		t.Fatal("failed to locate hugeCover in file")
	}
	guarded := &forbiddenRangeReaderAt{
		data:             fileBytes,
		forbiddenStart:   covrOff,
		forbiddenEnd:     covrOff + int64(len(hugeCover)),
		forbiddenHitName: "covr artwork",
		t:                t,
	}

	info, err := ProbeAudioInfo(guarded, int64(len(fileBytes)))
	if err != nil {
		t.Fatalf("ProbeAudioInfo: %v", err)
	}
	if info.Codec != "alac" || info.BitDepth != 24 || info.SampleRate != 96000 || info.Channels != 2 {
		t.Fatalf("ProbeAudioInfo = %+v, want alac 24-bit/96000Hz/2ch", info)
	}

	lyrics, err := ReadLyrics(guarded, int64(len(fileBytes)))
	if err != nil || lyrics != "Line 1\nLine 2" {
		t.Fatalf("ReadLyrics = (%q, %v), want (Line 1\\nLine 2, nil)", lyrics, err)
	}

	catID, ok, err := ReadCatalogID(guarded, int64(len(fileBytes)))
	if err != nil || !ok || catID != int64(math.MaxInt32)+12345 {
		t.Fatalf("ReadCatalogID = (%d, %v, %v), want (%d, true, nil)", catID, ok, err, int64(math.MaxInt32)+12345)
	}

	// Absent lyrics / absent cnID return ("", nil) and (0, false, nil).
	bare := buildTestProgressiveFile(t, []byte("12345678"), 0, false)
	if lyr, err := ReadLyrics(bytes.NewReader(bare), int64(len(bare))); err != nil || lyr != "" {
		t.Fatalf("ReadLyrics on bare file = (%q, %v), want (\"\", nil)", lyr, err)
	}
	if id, found, err := ReadCatalogID(bytes.NewReader(bare), int64(len(bare))); err != nil || found || id != 0 {
		t.Fatalf("ReadCatalogID on bare file = (%d, %v, %v), want (0, false, nil)", id, found, err)
	}
}

func TestWriteTagsMaxFreePaddingBytesRepacksOversizedFreeBox(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("classic-aac-audio"), 256)
	raw := buildTestProgressiveFile(t, payload, 256<<10, false)
	path := filepath.Join(t.TempDir(), "classic.m4a")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	mode, err := writeTagsWithMode(t.Context(), path, TrackTags{Title: "Classic"}, TagWriteOptions{MaxFreePaddingBytes: 24 << 10})
	if err != nil {
		t.Fatalf("writeTagsWithMode: %v", err)
	}
	if mode != tagWriteModeStreamFaststart {
		t.Fatalf("mode = %v, want tagWriteModeStreamFaststart", mode)
	}
	if _, pad := checkTaggedHead(t, path, payload); pad != faststartFreePaddingBytes {
		t.Fatalf("repacked padding = %d, want %d", pad, faststartFreePaddingBytes)
	}
	// Subsequent small edit within the 16 KiB cushion stays in-place.
	mode2, err := writeTagsWithMode(t.Context(), path, TrackTags{Lyrics: "Line 1"}, TagWriteOptions{MaxFreePaddingBytes: 24 << 10})
	if err != nil {
		t.Fatalf("second writeTagsWithMode: %v", err)
	}
	if mode2 != tagWriteModeInPlaceHead {
		t.Fatalf("second mode = %v, want tagWriteModeInPlaceHead", mode2)
	}
}
