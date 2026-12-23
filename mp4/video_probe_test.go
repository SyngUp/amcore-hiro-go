package mp4

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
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

func buildExtendedProbeTestMP4(t *testing.T, codec string, w, h uint16, paspH, paspV uint32, transfer uint16, dovi, mdcv bool, btrtAvg uint32, frames uint32, timescale uint32, dur uint64, uniformSize uint32, varSizes []uint32) []byte {
	t.Helper()
	vse := mp4ff.NewVisualSampleEntryBox(codec)
	vse.Width = w
	vse.Height = h
	vse.DataReferenceIndex = 1
	vse.FrameCount = 1
	vse.Depth = 0x0018
	if paspH > 0 && paspV > 0 {
		vse.AddChild(&mp4ff.PaspBox{HSpacing: paspH, VSpacing: paspV})
	}
	if transfer > 0 {
		vse.AddChild(&mp4ff.ColrBox{
			ColorType:               "nclx",
			ColorPrimaries:          9,
			TransferCharacteristics: transfer,
			MatrixCoefficients:      9,
		})
	}
	if dovi {
		vse.AddChild(&mp4ff.DoViConfigurationBox{
			DVVersionMajor: 1,
			DVVersionMinor: 0,
			DVProfile:      5,
			DVLevel:        6,
			RPUPresentFlag: true,
			BLPresentFlag:  true,
		})
	}
	if mdcv {
		vse.AddChild(&mp4ff.MdcvBox{})
	}
	if btrtAvg > 0 {
		vse.AddChild(&mp4ff.BtrtBox{BufferSizeDB: 1000, MaxBitrate: btrtAvg * 2, AvgBitrate: btrtAvg})
	}

	stsd := mp4ff.NewStsdBox()
	stsd.AddChild(vse)
	stbl := mp4ff.NewStblBox()
	stbl.AddChild(stsd)
	stbl.AddChild(&mp4ff.SttsBox{})
	stbl.AddChild(&mp4ff.StscBox{})
	if len(varSizes) > 0 {
		stbl.AddChild(&mp4ff.StszBox{SampleNumber: uint32(len(varSizes)), SampleSize: varSizes})
	} else {
		stbl.AddChild(&mp4ff.StszBox{SampleUniformSize: uniformSize, SampleNumber: frames})
	}
	stbl.AddChild(&mp4ff.StcoBox{})

	dinf := &mp4ff.DinfBox{}
	dinf.AddChild(mp4ff.CreateDref())
	minf := mp4ff.NewMinfBox()
	minf.AddChild(mp4ff.CreateVmhd())
	minf.AddChild(dinf)
	minf.AddChild(stbl)

	hdlr, err := mp4ff.CreateHdlr("vide")
	if err != nil {
		t.Fatal(err)
	}
	mdia := mp4ff.NewMdiaBox()
	mdia.AddChild(&mp4ff.MdhdBox{Timescale: timescale, Duration: dur})
	mdia.AddChild(hdlr)
	mdia.AddChild(minf)

	trak := mp4ff.NewTrakBox()
	trak.AddChild(&mp4ff.TkhdBox{Flags: 0x3, TrackID: 1, Width: mp4ff.Fixed32(uint32(w) << 16), Height: mp4ff.Fixed32(uint32(h) << 16)})
	trak.AddChild(mdia)

	moov := mp4ff.NewMoovBox()
	moov.AddChild(&mp4ff.MvhdBox{Timescale: timescale, Duration: dur, Rate: 0x00010000, Volume: 0x0100, NextTrackID: 2})
	moov.AddChild(trak)

	file := mp4ff.NewFile()
	file.AddChild(mp4ff.NewFtyp("mp42", 0, []string{"mp42", "isom"}), 0)
	file.AddChild(moov, 0)
	file.AddChild(&mp4ff.MdatBox{Data: make([]byte, 256)}, 0)

	var buf bytes.Buffer
	if err := file.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProbeVideoInfoExtendedHDRFPSBitrateAndPasp(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		codec       string
		w, h        uint16
		paspH       uint32
		paspV       uint32
		transfer    uint16
		dovi        bool
		mdcv        bool
		btrtAvg     uint32
		frames      uint32
		timescale   uint32
		dur         uint64
		uniformSize uint32
		varSizes    []uint32
		wantRange   string
		wantFPS     float64
		wantDispW   int
		wantBitrate int
	}{
		{
			name: "4k-dv-23.976", codec: "dvh1",
			w: 3832, h: 1608, transfer: 16, dovi: true,
			frames: 240, timescale: 24000, dur: 240240, uniformSize: 120_000,
			wantRange: "DV", wantFPS: 23.976, wantDispW: 3832, wantBitrate: 23_016_983,
		},
		{
			name: "1080p-hdr10-60fps", codec: "hvc1",
			w: 1920, h: 1080, transfer: 16,
			frames: 600, timescale: 60000, dur: 600000, uniformSize: 25_000,
			wantRange: "PQ", wantFPS: 60, wantDispW: 1920, wantBitrate: 12_000_000,
		},
		{
			name: "1080p-hlg-29.97fps-varsz", codec: "hvc1",
			w: 1920, h: 1080, transfer: 18,
			timescale: 30000, dur: 300300,
			varSizes: func() []uint32 {
				s := make([]uint32, 300)
				for i := range s {
					s[i] = 20_000
				}
				return s
			}(),
			wantRange: "HLG", wantFPS: 29.97, wantDispW: 1920, wantBitrate: 4_795_205,
		},
		{
			name: "sd-anamorphic-pasp-25fps", codec: "avc1",
			w: 640, h: 480, paspH: 4, paspV: 3, transfer: 1,
			frames: 250, timescale: 25000, dur: 250000, uniformSize: 10_000,
			wantRange: "SDR", wantFPS: 25, wantDispW: 853, wantBitrate: 2_000_000,
		},
		{
			name: "mdcv-pq-btrt-fallback", codec: "hvc1",
			w: 1920, h: 1080, mdcv: true, btrtAvg: 8_500_000,
			frames: 0, timescale: 90000, dur: 0,
			wantRange: "PQ", wantFPS: 0, wantDispW: 1920, wantBitrate: 8_500_000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := buildExtendedProbeTestMP4(t, tc.codec, tc.w, tc.h, tc.paspH, tc.paspV, tc.transfer, tc.dovi, tc.mdcv, tc.btrtAvg, tc.frames, tc.timescale, tc.dur, tc.uniformSize, tc.varSizes)
			got, err := ProbeVideoInfo(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatalf("ProbeVideoInfo(%s): %v", tc.name, err)
			}
			if got.Codec != tc.codec {
				t.Errorf("Codec = %q, want %q", got.Codec, tc.codec)
			}
			if got.Width != int(tc.w) || got.Height != int(tc.h) {
				t.Errorf("Coded = %dx%d, want %dx%d", got.Width, got.Height, tc.w, tc.h)
			}
			if got.DisplayWidth != tc.wantDispW || got.DisplayHeight != int(tc.h) {
				t.Errorf("Display = %dx%d, want %dx%d", got.DisplayWidth, got.DisplayHeight, tc.wantDispW, tc.h)
			}
			if got.PixelAspectNum != tc.paspH || got.PixelAspectDen != tc.paspV {
				t.Errorf("PixelAspect = %d:%d, want %d:%d", got.PixelAspectNum, got.PixelAspectDen, tc.paspH, tc.paspV)
			}
			if got.VideoRange != tc.wantRange {
				t.Errorf("VideoRange = %q, want %q", got.VideoRange, tc.wantRange)
			}
			if got.FrameRate != tc.wantFPS {
				t.Errorf("FrameRate = %v, want %v", got.FrameRate, tc.wantFPS)
			}
			if got.Bitrate != tc.wantBitrate {
				t.Errorf("Bitrate = %d, want %d", got.Bitrate, tc.wantBitrate)
			}
			if tc.dur > 0 && (got.Duration < 9*time.Second || got.Duration > 11*time.Second) {
				t.Errorf("Duration = %v, want ~10s", got.Duration)
			}
		})
	}
}

func TestProbeVideoInfoFFmpegHDRAndSAR(t *testing.T) {
	t.Parallel()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "anamorphic_pq.mp4")
	cmd := exec.Command(ffmpegBin, "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=640x480:r=24000/1001:d=1",
		"-vf", "setsar=4/3,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-movflags", "+faststart+write_colr",
		path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate: %v\n%s", err, out)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ProbeVideoInfo(f, st.Size())
	if err != nil {
		t.Fatalf("ProbeVideoInfo: %v", err)
	}
	if got.Codec != "avc1" || got.Width != 640 || got.Height != 480 {
		t.Fatalf("coded = %+v", got)
	}
	if got.DisplayWidth != 853 || got.DisplayHeight != 480 || got.PixelAspectNum != 4 || got.PixelAspectDen != 3 {
		t.Fatalf("display/pasp = %+v", got)
	}
	if got.VideoRange != "PQ" {
		t.Fatalf("VideoRange = %q, want PQ", got.VideoRange)
	}
	if got.FrameRate != 23.976 {
		t.Fatalf("FrameRate = %v, want 23.976", got.FrameRate)
	}
	if got.Bitrate <= 0 || got.Duration < 900*time.Millisecond || got.Duration > 1100*time.Millisecond {
		t.Fatalf("Bitrate=%d Duration=%v", got.Bitrate, got.Duration)
	}
}

func TestProbeVideoInfoOverflowGuards(t *testing.T) {
	t.Parallel()
	// 1) v1 mvhd with duration near MaxUint64 (timescale=1) would overflow time.Duration
	// to negative if unchecked; must report 0 (unknown).
	hdlrPayload := make([]byte, 16)
	copy(hdlrPayload[8:12], "vide")
	hdlr := buildTestBox("hdlr", hdlrPayload)

	entryPayload := make([]byte, 78)
	binary.BigEndian.PutUint16(entryPayload[24:26], 65535)
	binary.BigEndian.PutUint16(entryPayload[26:28], 1080)
	// Huge pasp (0xFFFFFFFF:1) on width=65535 overflows 32-bit int (GOARCH=386) if unchecked.
	paspPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(paspPayload[0:4], 0xFFFFFFFF)
	binary.BigEndian.PutUint32(paspPayload[4:8], 1)
	entryPayload = append(entryPayload, buildTestBox("pasp", paspPayload)...)
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, buildTestBox("avc1", entryPayload)...)

	// Huge uniform stsz (0xFFFFFFFF * 0xFFFFFFFF bytes) with 1ms mdhd duration overflows int bitrate.
	stszPayload := make([]byte, 12)
	binary.BigEndian.PutUint32(stszPayload[4:8], 0xFFFFFFFF)
	binary.BigEndian.PutUint32(stszPayload[8:12], 0xFFFFFFFF)

	stbl := buildTestBox("stbl", append(buildTestBox("stsd", stsdPayload), buildTestBox("stsz", stszPayload)...))
	minf := buildTestBox("minf", stbl)

	mdhdV0 := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdV0[12:16], 1000) // timescale = 1000
	binary.BigEndian.PutUint32(mdhdV0[16:20], 1)    // duration = 1ms
	mdia := buildTestBox("mdia", bytes.Join([][]byte{buildTestBox("mdhd", mdhdV0), hdlr, minf}, nil))
	trak := buildTestBox("trak", mdia)

	mvhdV1 := make([]byte, 32)
	mvhdV1[0] = 1                                    // version 1
	binary.BigEndian.PutUint32(mvhdV1[20:24], 1)     // timescale = 1
	binary.BigEndian.PutUint64(mvhdV1[24:32], 1<<62) // ~4.6e18 seconds (> MaxInt64 ns)
	moov := buildTestBox("moov", append(buildTestBox("mvhd", mvhdV1), trak...))
	ftyp := buildTestBox("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))
	mdat := buildTestBox("mdat", []byte("payload"))
	data := bytes.Join([][]byte{ftyp, moov, mdat}, nil)

	got, err := ProbeVideoInfo(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("ProbeVideoInfo(overflow): %v", err)
	}
	if got.Duration != 0 {
		t.Fatalf("Duration = %v, want 0 on v1 overflow", got.Duration)
	}
	if got.Bitrate != 0 {
		t.Fatalf("Bitrate = %d, want 0 on stsz bitrate overflow", got.Bitrate)
	}
	if got.DisplayWidth <= 0 || got.DisplayHeight <= 0 {
		t.Fatalf("DisplayWidth/DisplayHeight overflowed: %dx%d", got.DisplayWidth, got.DisplayHeight)
	}
	if ^uint(0)>>32 == 0 && got.DisplayWidth != 65535 {
		t.Fatalf("32-bit DisplayWidth = %d, want coded fallback 65535 on pasp overflow", got.DisplayWidth)
	}
}

func TestProbeVideoInfoSupportsCompactStz2(t *testing.T) {
	t.Parallel()
	hdlrPayload := make([]byte, 16)
	copy(hdlrPayload[8:12], "vide")
	hdlr := buildTestBox("hdlr", hdlrPayload)

	entryPayload := make([]byte, 78)
	binary.BigEndian.PutUint16(entryPayload[24:26], 1920)
	binary.BigEndian.PutUint16(entryPayload[26:28], 1080)
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, buildTestBox("avc1", entryPayload)...)

	// 30 frames in 1s, each 1000 bytes -> FPS=30, Bitrate=240000 bps.
	const frames = 30
	stz2Payload := make([]byte, 12+frames*2)
	stz2Payload[7] = 16
	binary.BigEndian.PutUint32(stz2Payload[8:12], frames)
	for i := range frames {
		binary.BigEndian.PutUint16(stz2Payload[12+i*2:14+i*2], 1000)
	}
	stbl := buildTestBox("stbl", append(buildTestBox("stsd", stsdPayload), buildTestBox("stz2", stz2Payload)...))
	minf := buildTestBox("minf", stbl)

	mdhdV0 := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdV0[12:16], 1000)
	binary.BigEndian.PutUint32(mdhdV0[16:20], 1000) // 1s
	mdia := buildTestBox("mdia", bytes.Join([][]byte{buildTestBox("mdhd", mdhdV0), hdlr, minf}, nil))
	trak := buildTestBox("trak", mdia)

	mvhdV0 := make([]byte, 24)
	binary.BigEndian.PutUint32(mvhdV0[12:16], 1000)
	binary.BigEndian.PutUint32(mvhdV0[16:20], 1000)
	moov := buildTestBox("moov", append(buildTestBox("mvhd", mvhdV0), trak...))
	ftyp := buildTestBox("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))
	mdat := buildTestBox("mdat", make([]byte, 100_000)) // larger than videoBytes to prove stz2 sum is used
	data := bytes.Join([][]byte{ftyp, moov, mdat}, nil)

	got, err := ProbeVideoInfo(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("ProbeVideoInfo(stz2): %v", err)
	}
	if got.FrameRate != 30 {
		t.Fatalf("FrameRate = %v, want 30", got.FrameRate)
	}
	if got.Bitrate != 240000 {
		t.Fatalf("Bitrate = %d, want 240000", got.Bitrate)
	}
}
