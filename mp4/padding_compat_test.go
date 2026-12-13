package mp4

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSampleEntryBoundsAndEncryption(t *testing.T) {
	for _, tc := range []struct {
		typ                string
		size               uint32
		encrypted, invalid bool
	}{
		{"enca", 1, true, false},
		{"encv", 1, true, false},
		{"mp4a", 1, false, false},
		{"mp4a", 0xffffffff, false, true},
		{"mp4a", 0, false, true},
	} {
		entry := binary.BigEndian.AppendUint32(nil, tc.size)
		entry = binary.BigEndian.AppendUint64(append(entry, tc.typ...), 16)
		stsd := makeRawMP4Box("stsd", append(binary.BigEndian.AppendUint32(make([]byte, 4), 1), entry...))
		got, err := containerHasEncryptedStsd(bytes.NewReader(stsd), 0, int64(len(stsd)), "stsd")
		if got != tc.encrypted || (err != nil) != tc.invalid {
			t.Errorf("%s size=%d: encrypted=%t, err=%v", tc.typ, tc.size, got, err)
		}
	}
}

func TestMigrateExtendedMetadataHeaders(t *testing.T) {
	payload := []byte("sample")
	for _, typ := range []string{"udta", "meta", "ilst"} {
		t.Run(typ, func(t *testing.T) {
			tail := buildTestProgressiveFile(t, payload, 0, true)
			for _, name := range []string{"moov", "udta", "meta", "ilst"} {
				at := bytes.Index(tail, []byte(name)) - 4
				size := binary.BigEndian.Uint32(tail[at:]) + 8
				if name == typ {
					binary.BigEndian.PutUint32(tail[at:], 1)
					tail = append(binary.BigEndian.AppendUint64(tail[:at+8:at+8], uint64(size)), tail[at+8:]...)
					break
				}
				binary.BigEndian.PutUint32(tail[at:], size)
			}
			path := filepath.Join(t.TempDir(), "ext.m4a")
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
			if !bytes.HasSuffix(raw, payload) || !bytes.Contains(raw, tail[bytes.Index(tail, []byte("udta"))-4:]) {
				t.Fatal("migration changed extended metadata or media")
			}
			if got := binary.BigEndian.Uint32(raw[bytes.Index(raw, []byte("stco"))+12:]); int(got) != len(raw)-len(payload) {
				t.Fatalf("incorrect stco: %d", got)
			}
		})
	}
}

func TestMDTAOverwritePreservesOtherKeys(t *testing.T) {
	keys := binary.BigEndian.AppendUint32(make([]byte, 4), 2)
	keys = append(keys, makeRawMP4Box("mdta", []byte("title"))...)
	keys = append(keys, makeRawMP4Box("mdta", []byte("special"))...)
	hdlr := buildItunesHdlrBox()
	copy(hdlr[16:], "mdta")
	title := encodeIlstDataAtom("\x00\x00\x00\x01", 1, []byte("Original"))
	other := encodeIlstDataAtom("\x00\x00\x00\x02", 1, []byte("custom"))
	meta := buildMetaBox(hdlr, makeRawMP4Box("keys", keys), makeRawMP4Box("ilst", append(title, other...)))
	moov := makeRawMP4Box("moov", makeRawMP4Box("udta", meta))
	for _, name := range []string{"Changed", "Updated"} {
		var err error
		moov, err = ReplaceMoovMeta(moov, TrackTags{Title: name}, TagWriteOptions{})
		if err != nil || bytes.Contains(moov, title) || !bytes.Contains(moov, other) || !bytes.Contains(moov, []byte(name)) {
			t.Fatalf("mdta replacement lost custom key or duplicated title: %v", err)
		}
	}
}

func TestLegacyPaddingMigrationOptIn(t *testing.T) {
	payload := []byte("sample")
	raw := buildTestProgressiveFile(t, payload, 0, true)
	start := bytes.Index(raw, []byte("moov")) - 4
	tagged, err := ReplaceMoovMeta(raw[start:], TrackTags{Title: "legacy"}, TagWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Model a v1 migration with an adjacent top-level free and skip.
	const spare = 4096
	ftyp := raw[:binary.BigEndian.Uint32(raw)]
	tagged, err = remapMoovChunkOffsetsForFaststart(tagged, int64(len(ftyp)), spare,
		[]topLevelMP4Box{{typ: "mdat", start: int64(len(ftyp)), size: int64(start - len(ftyp))}})
	if err != nil {
		t.Fatal(err)
	}
	old := bytes.Join([][]byte{ftyp, tagged, makeRawMP4Box("free", make([]byte, spare-16)), makeRawMP4Box("skip", nil), raw[len(ftyp):start]}, nil)
	path := filepath.Join(t.TempDir(), "legacy.m4a")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if s, err := ProbeFaststart(path); err != nil || !s.Compliant() {
		t.Fatalf("default probe = %+v, %v", s, err)
	}
	opts := FaststartMigrateOptions{PreserveModTime: true, RepackMetadataPadding: true}
	// No gallery/cover reads during a library-wide scan, and no attempt to
	// rewrite an encrypted legacy file or an empty download shell.
	ilst := bytes.Index(tagged, []byte("ilst")) - 4
	reader := &forbiddenRangeReaderAt{
		data: tagged, forbiddenStart: int64(ilst + 8), forbiddenEnd: int64(ilst) + int64(binary.BigEndian.Uint32(tagged[ilst:])),
		forbiddenHitName: "ilst payload", t: t,
	}
	if _, err := findMetadataSlotAt(reader, len(tagged)); err != nil {
		t.Fatal(err)
	}
	if encrypted, err := containerHasEncryptedStsd(reader, 8, int64(len(tagged)), "trak", "mdia", "minf", "stbl", "stsd"); encrypted || err != nil {
		t.Fatalf("sample description scan: %v, %v", encrypted, err)
	}
	protected := bytes.Clone(old)
	copy(protected[bytes.Index(protected, []byte("mp4a")):], "enca")
	// An 8-byte empty top-level free box on a tagged head-moov file (e.g.
	// `ffmpeg -movflags +faststart`) carries zero payload bytes and cannot
	// absorb even 1 byte of ilst growth, so RepackMetadataPadding must treat
	// <= 8B as compliant while still flagging >= 16B (non-zero payload).
	taggedBase, err := ReplaceMoovMeta(raw[start:], TrackTags{Title: "legacy"}, TagWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	taggedZeroPad, err := remapMoovChunkOffsetsForFaststart(taggedBase, int64(len(ftyp)), minMP4FreeBoxBytes,
		[]topLevelMP4Box{{typ: "mdat", start: int64(len(ftyp)), size: int64(start - len(ftyp))}})
	if err != nil {
		t.Fatal(err)
	}
	ffmpegZeroFree := bytes.Join([][]byte{ftyp, taggedZeroPad, makeRawMP4Box("free", nil), raw[len(ftyp):start]}, nil)
	tagged16Pad, err := remapMoovChunkOffsetsForFaststart(taggedBase, int64(len(ftyp)), 16,
		[]topLevelMP4Box{{typ: "mdat", start: int64(len(ftyp)), size: int64(start - len(ftyp))}})
	if err != nil {
		t.Fatal(err)
	}
	nonEmpty16Free := filepath.Join(t.TempDir(), "pad16.m4a")
	if err := os.WriteFile(nonEmpty16Free, bytes.Join([][]byte{ftyp, tagged16Pad, makeRawMP4Box("free", make([]byte, 8)), raw[len(ftyp):start]}, nil), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := ProbeFaststartWithOptions(nonEmpty16Free, opts); err != nil || !s.NeedsMigration() {
		t.Fatalf("16-byte top-level free probe = %+v, %v, want needs_migration", s, err)
	}
	for _, data := range [][]byte{protected, buildTestProgressiveFile(t, payload, spare, false), ffmpegZeroFree} {
		skip := filepath.Join(t.TempDir(), "skip.m4a")
		if err := os.WriteFile(skip, data, 0600); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(data, ffmpegZeroFree) {
			if s, err := ProbeFaststartWithOptions(skip, opts); err != nil || !s.Compliant() {
				t.Fatalf("8-byte top-level free probe = %+v, %v, want compliant", s, err)
			}
		}
		if res, err := MigrateFileToFaststartWithOptions(t.Context(), skip, opts); err != nil || res.Migrated {
			t.Fatalf("unexpected migration: %+v %v", res, err)
		}
	}
	if s, err := ProbeFaststartWithOptions(path, opts); err != nil || !s.NeedsMigration() {
		t.Fatalf("opt-in probe = %+v, %v", s, err)
	}
	for _, want := range []bool{true, false} {
		res, err := MigrateFileToFaststartWithOptions(t.Context(), path, opts)
		if err != nil || res.Migrated != want || !res.Status.Compliant() || res.NewSize != int64(len(old)) {
			t.Fatalf("migration = %+v, %v", res, err)
		}
	}
	if pos, pad := checkTaggedHead(t, path, payload); pos != len(old)-len(payload)-8 || pad != spare {
		t.Fatalf("mdat=%d padding=%d", pos, pad)
	}
	if st, err := os.Stat(path); err != nil || !st.ModTime().Equal(mtime) {
		t.Fatalf("mtime not preserved: %v", err)
	}
}
