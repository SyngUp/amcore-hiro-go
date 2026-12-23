package cloudlibrary_test

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
)

func TestSignatureBandsAndDuration(t *testing.T) {
	b := cloudlibrary.BuildMinimalShazamSignature(123456)
	if len(b) != 132 {
		t.Fatalf("got %d bytes", len(b))
	}
	for off, want := range map[int]uint32{20: 72, 40: 5 << 27, 52: 123456*44100/1000 + 11025, 56: 0x7c0000, 64: 72} {
		if got := binary.LittleEndian.Uint32(b[off:]); got != want {
			t.Errorf("offset %d = %#x, want %#x", off, got, want)
		}
	}
	for i := range 4 {
		band := b[68+i*16:]
		if binary.LittleEndian.Uint32(band) != 0x60030040+uint32(i) || binary.LittleEndian.Uint32(band[4:]) != 8 {
			t.Errorf("bad band %d: %x", i, band[:16])
		}
	}
}

func TestStrictPaddingMixedOffsets(t *testing.T) {
	first := mp4Box("mdat", []byte("first"))
	last := mp4Box("mdat", []byte("last"))
	clear(last[:4]) // size=0 extends to EOF
	table := make([]byte, 24)
	binary.BigEndian.PutUint32(table[4:], 2)
	binary.BigEndian.PutUint64(table[8:], 9)
	moov := mp4Box("moov", mp4Box("trak", mp4Box("mdia", mp4Box("minf", mp4Box("stbl", mp4Box("co64", table))))))
	binary.BigEndian.PutUint64(moov[len(moov)-8:], uint64(len(first)+len(moov)+10))
	src := bytes.Join([][]byte{first, moov, last}, nil)
	orig := bytes.Clone(src)
	got, err := cloudlibrary.PadAppleStrictMP4(src, 1, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(src, orig) || !bytes.Contains(got, []byte(" 00000001 00000002 0000000000000003")) {
		t.Fatal("modified input or lost gapless settings")
	}
	i := bytes.Index(got, []byte("co64"))
	if i < 0 || binary.BigEndian.Uint64(got[i+12:]) != 9 || binary.BigEndian.Uint64(got[i+20:]) != uint64(len(got)-2) {
		t.Fatal("co64 must shift only the chunk following moov")
	}
	again, err := cloudlibrary.PadAppleStrictMP4(got, 1, 2, 3)
	if err != nil || !bytes.Equal(again, got) {
		t.Fatalf("padding not idempotent: %v", err)
	}
	if payload, err := cloudlibrary.ExtractMP4MdatPayload(last); err != nil || string(payload) != "last" {
		t.Fatalf("size=0: %q %v", payload, err)
	}
}

func TestMalformedMP4(t *testing.T) {
	bad := buildSyntheticM4A(t, []byte("music"), "mp4a", false)
	binary.BigEndian.PutUint32(bad[bytes.Index(bad, []byte("stco"))+8:], ^uint32(0))
	for _, src := range [][]byte{bad, bad[:len(bad)-1], mp4Box("mdat", nil), []byte("\x00\x00\x00\x01mdat\xff\xff\xff\xff\xff\xff\xff\xff")} {
		if _, err := cloudlibrary.PadAppleStrictMP4(src, 0, 0, 0); err == nil {
			t.Error("accepted malformed MP4")
		}
	}
}

func TestStrictPaddingFFmpegRoundTrip(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-v", "error", "-xerror"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg %v: %s (%v)", args, out, err)
		}
		return out
	}
	read := func(path string) []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, codec := range []string{"aac", "alac"} {
		dir := t.TempDir()
		src := filepath.Join(dir, "source.m4a")
		padded := filepath.Join(dir, "clean.m4a")
		remux := filepath.Join(dir, "remux.m4a")
		run("-f", "lavfi", "-i", "sine=frequency=880:duration=0.25", "-c:a", codec,
			"-metadata", "title=source-title", "-movflags", "+faststart", src)
		original := read(src)
		clean, err := cloudlibrary.PadAppleStrictMP4(original, 1024, 0, 11025)
		if err != nil || !bytes.Contains(original, []byte("source-title")) || bytes.Contains(clean, []byte("source-title")) {
			t.Fatalf("%s tag cleanup: %v", codec, err)
		}
		if err := os.WriteFile(padded, clean, 0600); err != nil {
			t.Fatal(err)
		}
		run("-i", padded, "-c:a", "copy", "-metadata", "title=rewritten", remux)
		mdat, err := cloudlibrary.ExtractMP4MdatPayload(original)
		if err != nil || len(mdat) == 0 {
			t.Fatalf("source mdat: %v", err)
		}
		hash := func(path string) []byte { return run("-i", path, "-f", "hash", "-hash", "sha256", "-") }
		want := hash(src)
		for _, path := range []string{padded, remux} {
			audio, err := cloudlibrary.ExtractMP4MdatPayload(read(path))
			if err != nil || !bytes.Equal(audio, mdat) || !bytes.Equal(hash(path), want) {
				t.Fatalf("%s changed mdat or decoded audio in %s: %v", codec, path, err)
			}
		}
	}
}
