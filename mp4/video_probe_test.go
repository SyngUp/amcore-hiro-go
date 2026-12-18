package mp4

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func buildTestBox(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func makeTestVideoMP4(entryType, origFrma string, width, height uint16) []byte {
	hdlrPayload := make([]byte, 16)
	copy(hdlrPayload[8:12], "vide")
	hdlr := buildTestBox("hdlr", hdlrPayload)

	entryPayload := make([]byte, 78)
	binary.BigEndian.PutUint16(entryPayload[24:26], width)
	binary.BigEndian.PutUint16(entryPayload[26:28], height)
	if origFrma != "" {
		sinf := buildTestBox("sinf", buildTestBox("frma", []byte(origFrma)))
		entryPayload = append(entryPayload, sinf...)
	}
	entry := buildTestBox(entryType, entryPayload)

	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, entry...)
	stsd := buildTestBox("stsd", stsdPayload)

	stbl := buildTestBox("stbl", stsd)
	minf := buildTestBox("minf", stbl)
	mdia := buildTestBox("mdia", append(hdlr, minf...))
	trak := buildTestBox("trak", mdia)
	moov := buildTestBox("moov", trak)
	ftyp := buildTestBox("ftyp", []byte("M4V \x00\x00\x00\x00M4V mp42isom"))
	mdat := buildTestBox("mdat", []byte("payload"))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

func TestProbeVideoInfoClearAndEncrypted(t *testing.T) {
	t.Parallel()

	clearData := makeTestVideoMP4("avc1", "", 1920, 1080)
	info, err := ProbeVideoInfo(bytes.NewReader(clearData), int64(len(clearData)))
	if err != nil {
		t.Fatalf("ProbeVideoInfo(clear): %v", err)
	}
	if info.Codec != "avc1" || info.Width != 1920 || info.Height != 1080 || info.Encrypted {
		t.Fatalf("clear info = %+v", info)
	}

	encData := makeTestVideoMP4("drmi", "hvc1", 1280, 720)
	encInfo, err := ProbeVideoInfo(bytes.NewReader(encData), int64(len(encData)))
	if err != nil {
		t.Fatalf("ProbeVideoInfo(encrypted): %v", err)
	}
	if encInfo.Codec != "hvc1" || encInfo.Width != 1280 || encInfo.Height != 720 || !encInfo.Encrypted {
		t.Fatalf("enc info = %+v", encInfo)
	}
}

func TestTrackTagsMediaTypeRoundTrip(t *testing.T) {
	t.Parallel()

	want := TrackTags{
		Title:     "Test Music Video",
		Artist:    "Test Artist",
		MediaType: MediaTypeMusicVideo,
		CatalogID: 1558533900,
	}
	ilst := BuildIlstBox(want)
	got, err := ParseIlstBox(ilst)
	if err != nil {
		t.Fatalf("ParseIlstBox: %v", err)
	}
	if got.MediaType != MediaTypeMusicVideo {
		t.Fatalf("MediaType = %d, want %d", got.MediaType, MediaTypeMusicVideo)
	}
	if got.Title != want.Title || got.CatalogID != want.CatalogID {
		t.Fatalf("got = %+v, want %+v", got, want)
	}
}

func TestMusicVideoTagsAndProbeFFmpegBidirectional(t *testing.T) {
	t.Parallel()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "sample.m4v")
	// Direction 1: ffmpeg creates a real H.264 + AAC .m4v with media_type=6 (stik=6)
	// and an unknown custom tag we must preserve.
	cmd := exec.Command(ffmpegBin, "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=320x180:d=0.2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=0.2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "128k",
		"-movflags", "+faststart",
		"-metadata", "title=FFmpeg Title",
		"-metadata", "media_type=6",
		"-metadata", "comment=keep-me",
		"-f", "ipod", srcPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate sample.m4v: %v\n%s", err, out)
	}

	// Verify amcore ReadTags + ProbeVideoInfo read ffmpeg's file accurately.
	f, err := os.Open(srcPath)
	if err != nil {
		t.Fatalf("open sample.m4v: %v", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		t.Fatalf("stat sample.m4v: %v", err)
	}
	vinfo, err := ProbeVideoInfo(f, st.Size())
	if err != nil {
		_ = f.Close()
		t.Fatalf("ProbeVideoInfo(ffmpeg m4v): %v", err)
	}
	if vinfo.Codec != "avc1" || vinfo.Width != 320 || vinfo.Height != 180 || vinfo.Encrypted {
		_ = f.Close()
		t.Fatalf("ProbeVideoInfo = %+v, want avc1 320x180 clear", vinfo)
	}
	initialTags, err := ReadTags(f, st.Size())
	_ = f.Close()
	if err != nil {
		t.Fatalf("ReadTags(ffmpeg m4v): %v", err)
	}
	if initialTags.MediaType != MediaTypeMusicVideo {
		t.Fatalf("ReadTags(ffmpeg m4v).MediaType = %d, want %d", initialTags.MediaType, MediaTypeMusicVideo)
	}

	// Direction 2: amcore WriteTags writes updated Title + stik=6 + CatalogID,
	// preserving unknown atoms ("comment") and keeping full ffmpeg decode integrity.
	if err := WriteTags(t.Context(), srcPath, TrackTags{
		Title:     "AMDL Video",
		Artist:    "AMDL Artist",
		MediaType: MediaTypeMusicVideo,
		CatalogID: 1558533900,
	}, TagWriteOptions{}); err != nil {
		t.Fatalf("WriteTags: %v", err)
	}

	// Verify ffprobe reads back our written tags & preserved comment cleanly.
	probeOut, err := exec.Command(ffprobeBin, "-v", "error", "-show_format", "-print_format", "json", srcPath).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, probeOut)
	}
	var parsed struct {
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probeOut, &parsed); err != nil {
		t.Fatalf("unmarshal ffprobe: %v", err)
	}
	if parsed.Format.Tags["title"] != "AMDL Video" || parsed.Format.Tags["artist"] != "AMDL Artist" ||
		parsed.Format.Tags["media_type"] != "6" || parsed.Format.Tags["comment"] != "keep-me" {
		t.Fatalf("ffprobe tags = %+v", parsed.Format.Tags)
	}

	// Verify full clean decode by ffmpeg after tagging.
	if decOut, err := exec.Command(ffmpegBin, "-v", "error", "-i", srcPath, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg decode after WriteTags failed: %v\n%s", err, decOut)
	}
}
