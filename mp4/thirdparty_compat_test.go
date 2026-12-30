package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func TestThirdPartyTagCompatEdgeCases(t *testing.T) {
	t.Parallel()

	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00}
	gif := []byte("GIF89a\x01\x00\x01\x00")
	webp := []byte("RIFF\x10\x00\x00\x00WEBPVP8 ")

	// 1. Compilation (cpil), covr strict format detection, and case-insensitive Custom/MultiCustom dedup.
	ilst := BuildIlstBox(TrackTags{
		Title:       "Song",
		Compilation: true,
		Pictures: []TrackPicture{
			{Format: ImageAuto, Data: jpeg},
			{Format: ImageAuto, Data: png},
			{Format: ImageAuto, Data: gif},
			{Format: ImageAuto, Data: webp}, // unrecognized -> must be omitted, not stamped JPEG
		},
		Custom: map[string]string{
			"artists": "Fallback Artist",
			"ISRC":    "US1234567890",
		},
		MultiCustom: map[string][]string{
			"ARTISTS": {"Artist A", "Artist B"},
		},
	})
	parsed, err := ParseIlstBox(ilst)
	if err != nil {
		t.Fatalf("ParseIlstBox: %v", err)
	}
	if !parsed.Compilation {
		t.Fatal("Compilation = false, want true")
	}
	if len(parsed.Pictures) != 3 {
		t.Fatalf("len(Pictures) = %d, want 3 (WebP omitted)", len(parsed.Pictures))
	}
	if parsed.Pictures[0].Format != ImageJPEG || parsed.Pictures[1].Format != ImagePNG || parsed.Pictures[2].Format != ImageGIF {
		t.Fatalf("picture formats = [%v, %v, %v], want [JPEG, PNG, GIF]",
			parsed.Pictures[0].Format, parsed.Pictures[1].Format, parsed.Pictures[2].Format)
	}
	if !slices.Equal(parsed.MultiCustom["ARTISTS"], []string{"Artist A", "Artist B"}) {
		t.Fatalf("MultiCustom[ARTISTS] = %v, want [Artist A Artist B]", parsed.MultiCustom["ARTISTS"])
	}
	if _, dup := parsed.Custom["artists"]; dup {
		t.Fatalf("lowercase duplicate Custom[artists] leaked alongside MultiCustom[ARTISTS]: %v", parsed.Custom)
	}

	// Unrecognized ImageAuto must not clobber an existing valid covr on merge.
	moovWithCovr := makeRawMP4Box("moov", BuildUdtaMetaBox(TrackTags{
		Title:    "KeepCover",
		Pictures: []TrackPicture{{Format: ImageAuto, Data: jpeg}},
	}))
	mergedMoov, err := ReplaceMoovMeta(moovWithCovr, TrackTags{
		Pictures: []TrackPicture{{Format: ImageAuto, Data: webp}},
	}, TagWriteOptions{})
	if err != nil {
		t.Fatalf("ReplaceMoovMeta: %v", err)
	}
	afterCovr, err := ReadTags(bytes.NewReader(append(makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom")), mergedMoov...)), int64(24+len(mergedMoov)))
	if err != nil {
		t.Fatalf("ReadTags: %v", err)
	}
	if len(afterCovr.Pictures) != 1 || !bytes.Equal(afterCovr.Pictures[0].Data, jpeg) {
		t.Fatalf("existing covr was clobbered by unrecognized image bytes: %+v", afterCovr.Pictures)
	}

	// 2. Sibling ---- atoms, lowercase mean ("com.apple.itunes"), binary ---- atom,
	//    4-byte trkn/disk, and UTF-16BE text atoms.
	utf16Encode := func(s string) []byte {
		units := utf16.Encode([]rune(s))
		out := make([]byte, 2+len(units)*2)
		binary.BigEndian.PutUint16(out[0:2], 0xFEFF)
		for i, u := range units {
			binary.BigEndian.PutUint16(out[2+i*2:], u)
		}
		return out
	}
	var customIlstBody []byte
	customIlstBody = append(customIlstBody, encodeIlstDataAtom("\xa9nam", itunesDataTypeUTF16, utf16Encode("東京ナイト"))...)
	customIlstBody = append(customIlstBody, encodeIlstDataAtom("\xa9lyr", itunesDataTypeUTF16, utf16Encode("第一行\n第二行"))...)
	customIlstBody = append(customIlstBody, encodeIlstDataAtom("trkn", itunesDataTypeImplicit, []byte{0, 0, 0, 7})...)
	customIlstBody = append(customIlstBody, encodeIlstDataAtom("disk", itunesDataTypeImplicit, []byte{0, 0, 0, 2})...)
	customIlstBody = append(customIlstBody, encodeFreeformAtom("com.apple.itunes", "ARTISTS", []string{"One"})...)
	customIlstBody = append(customIlstBody, encodeFreeformAtom("com.apple.iTunes", "artists", []string{"Two"})...)
	// Mutagen-style UTF-8 well-known data types (ISRC=9, URL=15, UPC=25).
	makeTypedFreeform := func(name string, dt uint32, val string) []byte {
		return makeRawMP4Box("----",
			append(append(
				makeRawMP4Box("mean", append([]byte{0, 0, 0, 0}, []byte("com.apple.iTunes")...)),
				makeRawMP4Box("name", append([]byte{0, 0, 0, 0}, []byte(name)...))...,
			), encodeIlstDataAtom("x", dt, []byte(val))[8:]...),
		)
	}
	customIlstBody = append(customIlstBody, makeTypedFreeform("ISRC", itunesDataTypeISRC, "USRC17607839")...)
	customIlstBody = append(customIlstBody, makeTypedFreeform("URL", itunesDataTypeURL, "https://example.com")...)
	customIlstBody = append(customIlstBody, makeTypedFreeform("UPC", itunesDataTypeUPC, "012345678905")...)
	// Binary ---- atom (type=0x15) should not pollute string Custom map, yet stay intact across merge.
	binFreeform := makeRawMP4Box("----",
		append(append(
			makeRawMP4Box("mean", append([]byte{0, 0, 0, 0}, []byte("com.apple.iTunes")...)),
			makeRawMP4Box("name", append([]byte{0, 0, 0, 0}, []byte("BINFLAG")...))...,
		), encodeIlstDataAtom("x", itunesDataTypeSignedBE, []byte{0, 0, 0, 1})[8:]...),
	)
	customIlstBody = append(customIlstBody, binFreeform...)
	customIlst := makeRawMP4Box("ilst", customIlstBody)

	got, err := ParseIlstBox(customIlst)
	if err != nil {
		t.Fatalf("ParseIlstBox custom: %v", err)
	}
	if got.Title != "東京ナイト" || got.Lyrics != "第一行\n第二行" {
		t.Fatalf("UTF-16BE decode got Title=%q Lyrics=%q", got.Title, got.Lyrics)
	}
	if got.TrackNumber != 7 || got.TrackTotal != 0 || got.DiscNumber != 2 || got.DiscTotal != 0 {
		t.Fatalf("4-byte trkn/disk got (%d/%d, %d/%d)", got.TrackNumber, got.TrackTotal, got.DiscNumber, got.DiscTotal)
	}
	if !slices.Equal(got.MultiCustom["ARTISTS"], []string{"One", "Two"}) {
		t.Fatalf("case-folded sibling ---- accumulation got %v, want [One Two]", got.MultiCustom["ARTISTS"])
	}
	if _, leaked := got.Custom["artists"]; leaked {
		t.Fatalf("mixed-case sibling ---- leaked second key: %v", got.Custom)
	}
	if got.Custom["ISRC"] != "USRC17607839" || got.Custom["URL"] != "https://example.com" || got.Custom["UPC"] != "012345678905" {
		t.Fatalf("typed UTF-8 freeform atoms lost: %+v", got.Custom)
	}
	if _, leaked := got.Custom["BINFLAG"]; leaked {
		t.Fatalf("binary ---- atom leaked into string Custom map: %v", got.Custom)
	}

	// Round-tripping full TrackTags must keep both mixed-case sibling ---- values.
	rtIlst := BuildIlstBox(got)
	rtGot, err := ParseIlstBox(rtIlst)
	if err != nil {
		t.Fatalf("ParseIlstBox roundtrip: %v", err)
	}
	if !slices.Equal(rtGot.MultiCustom["ARTISTS"], []string{"One", "Two"}) {
		t.Fatalf("roundtrip MultiCustom[ARTISTS] = %v, want [One Two]", rtGot.MultiCustom["ARTISTS"])
	}

	// ReadLyrics handles UTF-16BE ©lyr and rejects odd-length UTF-16BE payloads.
	ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	moov := makeRawMP4Box("moov", makeRawMP4Box("udta", buildMetaBox(buildItunesHdlrBox(), customIlst)))
	fileBuf := append(append([]byte(nil), ftyp...), moov...)
	lyr, err := ReadLyrics(bytes.NewReader(fileBuf), int64(len(fileBuf)))
	if err != nil || lyr != "第一行\n第二行" {
		t.Fatalf("ReadLyrics UTF-16BE = (%q, %v), want %q", lyr, err, "第一行\n第二行")
	}
	oddIlst := makeRawMP4Box("ilst", encodeIlstDataAtom("\xa9lyr", itunesDataTypeUTF16, []byte{0x00, 'A', 0x00}))
	oddFile := append(append([]byte(nil), ftyp...), makeRawMP4Box("moov", makeRawMP4Box("udta", buildMetaBox(buildItunesHdlrBox(), oddIlst)))...)
	if _, err := ReadLyrics(bytes.NewReader(oddFile), int64(len(oddFile))); err == nil {
		t.Fatal("ReadLyrics accepted odd-length UTF-16BE payload, want error")
	}

	// FFmpeg mdta "compilation" key is suppressed when cpil is replaced/deleted.
	keysBody := append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, makeRawMP4Box("mdta", []byte("compilation"))...)
	mdtaHdlr := makeRawMP4Box("hdlr", append([]byte{0, 0, 0, 0, 0, 0, 0, 0, 'm', 'd', 't', 'a'}, make([]byte, 13)...))
	mdtaIlst := makeRawMP4Box("ilst", encodeIlstDataAtom("\x00\x00\x00\x01", itunesDataTypeSignedBE, []byte{1}))
	mdtaMeta := makeRawMP4Box("meta", append(append(append([]byte{0, 0, 0, 0}, mdtaHdlr...), makeRawMP4Box("keys", keysBody)...), mdtaIlst...))
	mdtaMoov := makeRawMP4Box("moov", makeRawMP4Box("udta", mdtaMeta))
	clearedMdta, err := ReplaceMoovMeta(mdtaMoov, TrackTags{}, TagWriteOptions{DeleteAtoms: []string{"cpil"}})
	if err != nil {
		t.Fatalf("ReplaceMoovMeta(delete cpil on mdta): %v", err)
	}
	if bytes.Contains(clearedMdta, []byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x11, 'd', 'a', 't', 'a'}) {
		t.Fatal("mdta compilation indexed item survived DeleteAtoms:[cpil]")
	}
}

func TestQuickTimeUdtaTrailingNullTerminator(t *testing.T) {
	t.Parallel()

	// Build a minimal progressive M4A whose moov/udta contains a non-meta box
	// followed by QuickTime's legal 4-byte zero terminator (00 00 00 00).
	ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	cprtBox := makeRawMP4Box("cprt", []byte{0, 0, 0, 0, 0x15, 0xc7, 'o', 'k', 0})
	udtaWithNull := makeRawMP4Box("udta", append(cprtBox, 0, 0, 0, 0))
	moov := makeRawMP4Box("moov", udtaWithNull)
	mdat := makeRawMP4Box("mdat", []byte{1, 2, 3, 4, 5, 6, 7, 8})
	raw := append(append(append([]byte(nil), ftyp...), moov...), mdat...)

	// ReadTags & ReadLyrics must succeed (not fail with errInvalidTopLevelMP4).
	if tags, err := ReadTags(bytes.NewReader(raw), int64(len(raw))); err != nil || tags.Title != "" {
		t.Fatalf("ReadTags on QT null-terminated udta = (%+v, %v)", tags, err)
	}
	if lyr, err := ReadLyrics(bytes.NewReader(raw), int64(len(raw))); err != nil || lyr != "" {
		t.Fatalf("ReadLyrics on QT null-terminated udta = (%q, %v)", lyr, err)
	}

	// ReplaceMoovMeta must splice meta cleanly before the 4-byte null terminator.
	updatedMoov, err := ReplaceMoovMeta(moov, TrackTags{Title: "QT Song", Lyrics: "Hello"}, TagWriteOptions{})
	if err != nil {
		t.Fatalf("ReplaceMoovMeta on QT null-terminated udta: %v", err)
	}
	updatedFile := append(append(append([]byte(nil), ftyp...), updatedMoov...), mdat...)
	got, err := ReadTags(bytes.NewReader(updatedFile), int64(len(updatedFile)))
	if err != nil {
		t.Fatalf("ReadTags after splice: %v", err)
	}
	if got.Title != "QT Song" || got.Lyrics != "Hello" {
		t.Fatalf("after splice got Title=%q Lyrics=%q", got.Title, got.Lyrics)
	}
}

func TestFaststartRejectsTopLevelMetaIloc(t *testing.T) {
	t.Parallel()

	// Construct a tail-moov file with a top-level ISO BMFF meta/iloc box.
	ftyp := makeRawMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	iloc := makeRawMP4Box("iloc", make([]byte, 12))
	topMeta := makeRawMP4Box("meta", append([]byte{0, 0, 0, 0}, iloc...))
	mdat := makeRawMP4Box("mdat", bytes.Repeat([]byte{0x42}, 64))
	moov := makeRawMP4Box("moov", BuildUdtaMetaBox(TrackTags{Title: "Item"}))

	path := filepath.Join(t.TempDir(), "with-iloc.m4a")
	orig := append(append(append(append([]byte(nil), ftyp...), topMeta...), mdat...), moov...)
	if err := os.WriteFile(path, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := ProbeFaststart(path)
	if err != nil {
		t.Fatalf("ProbeFaststart: %v", err)
	}
	if !st.Unsupported() || st.Reason != "meta_iloc" {
		t.Fatalf("ProbeFaststart = %+v, want unsupported (meta_iloc)", st)
	}
	migrated, err := MigrateFileToFaststart(context.Background(), path)
	if err != nil || migrated {
		t.Fatalf("MigrateFileToFaststart = (%v, %v), want (false, nil)", migrated, err)
	}
	err = WriteTags(context.Background(), path, TrackTags{Title: "Changed"}, TagWriteOptions{})
	if !errors.Is(err, errUnsupportedMP4TagLayout) {
		t.Fatalf("WriteTags err = %v, want errUnsupportedMP4TagLayout", err)
	}
}

func TestProgressiveMuxFtypDolbyAndCttsV1ForNegativeOffset(t *testing.T) {
	t.Parallel()

	// Verify ec-3 gets dby1+mp42 compatible brands and negative CTO promotes ctts to v1.
	init := mp4ff.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = 48000
	trak := init.AddEmptyTrack(48000, "audio", "und")
	ec3Entry := mp4ff.NewAudioSampleEntryBox("ec-3")
	ec3Entry.ChannelCount = 2
	ec3Entry.SampleRate = 48000
	dec3, err := mp4ff.DecodeBox(0, bytes.NewReader(makeRawMP4Box("dec3", []byte{0x00, 0x00, 0x00, 0x00, 0x00})))
	if err != nil {
		t.Fatal(err)
	}
	ec3Entry.AddChild(dec3)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(ec3Entry)

	var inBuf bytes.Buffer
	if err := init.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	frag.Moof.Traf.Trun.Version = 1
	ec3Sample := makeValidEAC3Frame(8, 1)
	frag.AddFullSample(mp4ff.FullSample{
		Sample: mp4ff.Sample{
			Flags:                 0x02000000,
			Dur:                   1536,
			Size:                  uint32(len(ec3Sample)),
			CompositionTimeOffset: -256,
		},
		DecodeTime: 0,
		Data:       ec3Sample,
	})
	if err := frag.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}

	var out memWriteSeeker
	noopKey := func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}
	if _, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(inBuf.Bytes()), &out, noopKey, ProgressiveDecryptOptions{}); err != nil {
		t.Fatalf("DecryptToProgressiveM4A: %v", err)
	}
	parsed, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	if !slices.Contains(parsed.Ftyp.CompatibleBrands(), "dby1") || !slices.Contains(parsed.Ftyp.CompatibleBrands(), "mp42") {
		t.Fatalf("ec-3 compatible brands = %v, want dby1 and mp42", parsed.Ftyp.CompatibleBrands())
	}
	stbl := parsed.Moov.Trak.Mdia.Minf.Stbl
	if stbl.Ctts == nil || stbl.Ctts.Version != 1 {
		t.Fatalf("negative CTO expected ctts v1, got %v", stbl.Ctts)
	}
}

func TestThirdPartyFFmpegRoundtrip(t *testing.T) {
	t.Parallel()

	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	// Build a valid ALAC progressive M4A via ProgressiveMuxer.
	init := mp4ff.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = 44100
	trak := init.AddEmptyTrack(44100, "audio", "und")
	params := ALACParams{MaxSamplesPerFrame: 64, SampleSize: 16, Channels: 2}
	alacEntry := makeALACSampleEntry("alac", params, 44100)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(alacEntry)

	var inBuf bytes.Buffer
	if err := init.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	lWave, rWave := makeSmoothWave(64, 16, 0)
	pkt := buildTestEscapePacket(t, 16, 2, lWave, rWave, nil)
	for i := range 8 {
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.Sample{Flags: 0x02000000, Dur: 64, Size: uint32(len(pkt))},
			DecodeTime: uint64(i * 64),
			Data:       pkt,
		})
	}
	if err := frag.Encode(&inBuf); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "interop.m4a")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	noopKey := func(int, bool) (SampleDecrypter, error) {
		return SampleDecrypterFunc(func([]byte, SampleEncryption) error { return nil }), nil
	}
	if _, err := DecryptToProgressiveM4A(context.Background(), bytes.NewReader(inBuf.Bytes()), f, noopKey, ProgressiveDecryptOptions{
		HeadReserve: 32 << 10,
	}); err != nil {
		_ = f.Close()
		t.Fatalf("DecryptToProgressiveM4A: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Write tags with our writer (includes cpil, lyrics, custom freeform).
	if err := WriteTags(context.Background(), path, TrackTags{
		Title:       "Interop Track",
		Artist:      "Test Artist",
		Album:       "Test Album",
		Lyrics:      "[00:00.00]Hello world",
		Compilation: true,
		Custom:      map[string]string{"ISRC": "USRC17607839"},
	}, TagWriteOptions{}); err != nil {
		t.Fatalf("WriteTags: %v", err)
	}

	// Verify FFmpeg decodes with 0 errors.
	if out, err := exec.Command(ffmpegBin, "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("ffmpeg decode failed: err=%v output=%s", err, out)
	}

	// Verify ffprobe reads all tags accurately.
	probeOut, err := exec.Command(ffprobeBin, "-v", "error", "-show_entries", "format_tags", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe failed: %v", err)
	}
	var parsed struct {
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probeOut, &parsed); err != nil {
		t.Fatalf("ffprobe json: %v", err)
	}
	if parsed.Format.Tags["title"] != "Interop Track" ||
		parsed.Format.Tags["artist"] != "Test Artist" ||
		parsed.Format.Tags["compilation"] != "1" ||
		parsed.Format.Tags["ISRC"] != "USRC17607839" {
		t.Fatalf("ffprobe tags mismatch: %+v", parsed.Format.Tags)
	}

	// Third-party rewrite via FFmpeg (adds a comment), then our WriteTags updates lyrics:
	// verify FFmpeg's ©cmt tag is preserved and file still decodes cleanly.
	ffPath := filepath.Join(dir, "ffmpeg-retagged.m4a")
	if out, err := exec.Command(ffmpegBin, "-v", "error", "-y", "-i", path, "-c", "copy", "-metadata", "comment=from-ffmpeg", "-movflags", "+faststart", ffPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg retag failed: %v (%s)", err, out)
	}
	if err := WriteTags(context.Background(), ffPath, TrackTags{
		Lyrics: "[00:00.00]Updated lyrics",
	}, TagWriteOptions{}); err != nil {
		t.Fatalf("WriteTags after ffmpeg: %v", err)
	}
	probeOut2, err := exec.Command(ffprobeBin, "-v", "error", "-show_entries", "format_tags", "-of", "json", ffPath).Output()
	if err != nil {
		t.Fatalf("ffprobe after roundtrip: %v", err)
	}
	if !strings.Contains(string(probeOut2), "from-ffmpeg") || !strings.Contains(string(probeOut2), "Updated lyrics") {
		t.Fatalf("roundtrip lost third-party tag or updated lyrics: %s", probeOut2)
	}
}

func TestThirdPartyCoverRoundtrip(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "cover.m4a")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=44100", "-t", "0.1", "-c:a", "alac", "-metadata", "comment=from-ffmpeg", path).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	tags := TrackTags{Pictures: []TrackPicture{{Data: pic.Bytes()}}}
	if mode, err := writeTagsWithMode(t.Context(), path, tags, TagWriteOptions{}); err != nil || mode != tagWriteModeStreamFaststart {
		t.Fatalf("remux: %v, %v", mode, err)
	}
	read := func() ([]byte, int64) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		boxes, err := readTopLevelMP4Boxes(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		for _, box := range boxes {
			if box.typ == "mdat" {
				return raw, box.start
			}
		}
		t.Fatal("missing mdat")
		return nil, 0
	}
	before, offset := read()
	tags.Title = "Edited"
	if mode, err := writeTagsWithMode(t.Context(), path, tags, TagWriteOptions{}); err != nil || mode != tagWriteModeInPlaceHead {
		t.Fatalf("in-place edit: %v, %v", mode, err)
	}
	after, newOffset := read()
	if offset != newOffset || !bytes.Equal(before[offset:], after[newOffset:]) || !bytes.Contains(after, []byte("from-ffmpeg")) {
		t.Fatal("moved mdat, changed media or lost FFmpeg comment")
	}
	got, err := exec.Command(ffmpeg, "-v", "error", "-i", path, "-map", "0:v:0", "-c", "copy", "-f", "image2pipe", "-").Output()
	if err != nil || !bytes.Equal(got, pic.Bytes()) {
		t.Fatalf("ffmpeg cover: %v, %d bytes", err, len(got))
	}
	if out, err := exec.Command(ffmpeg, "-v", "error", "-i", path, "-map", "0", "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("ffmpeg decode: %v %s", err, out)
	}
}
