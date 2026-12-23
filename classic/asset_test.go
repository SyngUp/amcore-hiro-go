package classic

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"testing"
)

func TestClassicAssetExtractionSelectionAndChunks(t *testing.T) {
	doc := map[string]any{
		"songList": []any{map[string]any{
			"assets": []any{
				map[string]any{"flavor": "SDMV", "URL": "https://cdn.example/sd.m4v", "file-size": 1000, "metadata": map[string]any{"fileExtension": "m4v", "kind": "music-video"}, "sinfs": []any{map[string]any{"id": 1, "sinf2": []byte{1, 2, 3}}}},
				map[string]any{"flavor": "1080p", "URL": "https://cdn.example/1080.m4v", "file-size": 4000, "metadata": map[string]any{"fileExtension": "m4v", "kind": "music-video"}, "sinfs": []any{map[string]any{"id": 1, "sinf2": []byte{1, 2, 3}}}},
				map[string]any{"flavor": "hdmv", "URL": "https://cdn.example/720.m4v", "file-size": 2500, "metadata": map[string]any{"fileExtension": "m4v", "kind": "music-video"}, "sinfs": []any{map[string]any{"id": 1, "sinf2": []byte{1, 2, 3}}}},
			},
		}},
	}
	assets := ExtractClassicAssets(doc)
	if len(assets) != 3 {
		t.Fatalf("ExtractClassicAssets = %d", len(assets))
	}
	if a, err := selectClassicAsset(assets, "best", true); err != nil || a.Flavor != "1080p" {
		t.Fatalf("best = %+v, %v", a, err)
	}
	if a, err := selectClassicAsset(assets, "720p", true); err != nil || a.Flavor != "hdmv" {
		t.Fatalf("720p = %+v, %v", a, err)
	}
	ordered, err := OrderClassicAssets(assets, "sd", true)
	if err != nil || ordered[0].Flavor != "SDMV" || ordered[1].Flavor != "1080p" {
		t.Fatalf("ordered = %+v, %v", ordered, err)
	}
	desc := DescribeClassicAsset(assets[1])
	if desc.QualityTier != "1080p" || desc.Resolution != "" {
		t.Fatalf("describe without authoritative dims = %+v, want QualityTier=1080p and empty Resolution", desc)
	}
	withDims := assets[1]
	withDims.Metadata = map[string]any{"width": 1920, "height": 1080}
	if descDims := DescribeClassicAsset(withDims); descDims.Resolution != "1920x1080" {
		t.Fatalf("describe with authoritative dims = %+v, want 1920x1080", descDims)
	}
	payload := make([]byte, 200)
	for i := range payload {
		payload[i] = byte(i)
	}
	h0 := md5.Sum(payload[:100])
	h1 := md5.Sum(payload[100:200])
	hAll := md5.Sum(payload)
	rep := VerifyClassicChunks(payload, &ChunksInfo{ChunkSize: 100, Hashes: []string{hex.EncodeToString(h0[:]), hex.EncodeToString(h1[:])}}, hex.EncodeToString(hAll[:]), 200)
	if !rep.OK || rep.ChunksChecked != 2 || !rep.MD5Checked {
		t.Fatalf("report = %+v", rep)
	}
	docID := map[string]any{"songList": []any{map[string]any{"assets": []any{map[string]any{
		"URL": "https://example.invalid/item.m4v", "flavor": "hdmv",
		"sinfs": []any{map[string]any{"id": "1", "sinf2": makeSeedTestSinf2(trackTypeVideo, 6, "avc1", 1)}},
	}}}}}
	extracted := ExtractClassicAssets(docID)
	if len(extracted) != 1 || len(extracted[0].Sinfs) != 1 || extracted[0].Sinfs[0].ID != 1 {
		t.Fatalf("string sinf id not parsed: %+v", extracted)
	}
	if tracks := DescribeClassicAsset(extracted[0]).Tracks; len(tracks) != 1 || tracks[0] != "video" {
		t.Fatalf("string sinf id tracks = %v", tracks)
	}

	// String sinf2 and string/float chunkSize must be ignored (aligned with Hiro).
	docStrict := map[string]any{"songList": []any{map[string]any{"assets": []any{
		map[string]any{"URL": "https://example.invalid/bad.m4v", "sinfs": []any{map[string]any{"id": 1, "sinf2": "raw-string"}}},
		map[string]any{
			"URL":    "https://example.invalid/ok.m4v",
			"sinfs":  []any{map[string]any{"id": 1, "sinf2": []byte{1, 2, 3}}},
			"chunks": map[string]any{"chunkSize": "100", "hashes": []any{"aa"}},
		},
	}}}}
	strictOut := ExtractClassicAssets(docStrict)
	if len(strictOut) != 1 || strictOut[0].URL != "https://example.invalid/ok.m4v" {
		t.Fatalf("string sinf2 was not ignored: %+v", strictOut)
	}
	if strictOut[0].Chunks == nil || strictOut[0].Chunks.ChunkSize != 0 {
		t.Fatalf("string chunkSize should not parse as int: %+v", strictOut[0].Chunks)
	}

	// Trailing bytes uncovered by chunk hashes must warn (and fail if both md5 and file-size are absent).
	partialWarn := VerifyClassicChunks(payload, &ChunksInfo{ChunkSize: 100, Hashes: []string{hex.EncodeToString(h0[:])}}, hex.EncodeToString(hAll[:]), 200)
	if !partialWarn.OK || len(partialWarn.Warnings) == 0 {
		t.Fatalf("expected OK with trailing-bytes warning when md5+size present: %+v", partialWarn)
	}
	partialFail := VerifyClassicChunks(payload, &ChunksInfo{ChunkSize: 100, Hashes: []string{hex.EncodeToString(h0[:])}}, "", 0)
	if partialFail.OK || len(partialFail.Errors) == 0 {
		t.Fatalf("expected failure when trailing bytes uncovered and no md5/size: %+v", partialFail)
	}
}

func TestOrderClassicAudioAssetsAndVerifyReader(t *testing.T) {
	t.Parallel()
	assets := []ClassicAsset{
		{Flavor: "1080p", URL: "https://cdn.example/v.m4v", FileExtension: "m4v", Kind: "music-video", FileSize: 9000, Sinfs: []SinfEntry{{ID: 1, Sinf2: []byte{1}}}},
		{Flavor: "SLW", URL: "https://cdn.example/slw.m4p", FileExtension: "m4p", Kind: "song", FileSize: 1400, Sinfs: []SinfEntry{{ID: 1, Sinf2: []byte{1}}}, Metadata: map[string]any{"bitRate": 64, "sampleRate": 44100, "duration": 200000, "itemName": "Song A"}},
		{Flavor: "LW", URL: "https://cdn.example/lw.m4p", FileExtension: "m4p", Kind: "song", FileSize: 2800, Sinfs: []SinfEntry{{ID: 1, Sinf2: []byte{1}}}, Metadata: map[string]any{"bitRate": 128, "sampleRate": 44100}},
		{Flavor: "LWHQ", URL: "https://cdn.example/lwhq.m4p", FileExtension: "m4p", Kind: "song", FileSize: 5500, Sinfs: []SinfEntry{{ID: 1, Sinf2: []byte{1}}}, Metadata: map[string]any{"bitRate": 256, "sampleRate": 44100}},
		{Flavor: "HQ", URL: "https://cdn.example/hq.m4p", FileExtension: "m4p", Kind: "song", FileSize: 5600, Sinfs: []SinfEntry{{ID: 1, Sinf2: []byte{1}}}, Metadata: map[string]any{"bitRate": 256, "sampleRate": 44100}},
	}
	ordered, err := OrderClassicAudioAssets(assets, 0)
	if err != nil {
		t.Fatalf("OrderClassicAudioAssets: %v", err)
	}
	if len(ordered) != 4 || ordered[0].Flavor != "HQ" || ordered[1].Flavor != "LWHQ" || ordered[2].Flavor != "LW" || ordered[3].Flavor != "SLW" {
		t.Fatalf("unexpected audio order: %+v", ordered)
	}
	if ordered[0].BitRate() != 256000 || ordered[0].SampleRate() != 44100 || ordered[3].DurationMS() != 200000 || ordered[3].Title() != "Song A" {
		t.Fatalf("unexpected metadata accessors: hq=(%d,%d) slw=(%d,%q)", ordered[0].BitRate(), ordered[0].SampleRate(), ordered[3].DurationMS(), ordered[3].Title())
	}
	capped, err := OrderClassicAudioAssets(assets, 128000)
	if err != nil || len(capped) != 2 || capped[0].Flavor != "LW" || capped[1].Flavor != "SLW" {
		t.Fatalf("capped(128k) = %+v, err=%v", capped, err)
	}
	if _, err := OrderClassicAudioAssets(assets, 32000); !errors.Is(err, ErrBitRateLimit) {
		t.Fatalf("capped(32k) err = %v, want ErrBitRateLimit", err)
	}
	if _, err := OrderClassicAudioAssets(assets[:1], 0); !errors.Is(err, ErrNoAudioAssets) {
		t.Fatalf("video-only err = %v, want ErrNoAudioAssets", err)
	}

	// VerifyClassicReader must match VerifyClassicChunks across clean, mismatch, and trailing-byte cases.
	payload := bytes.Repeat([]byte{0x5A, 0xA5, 0x11, 0x22}, 65) // 260 bytes
	h0 := md5.Sum(payload[:100])
	h1 := md5.Sum(payload[100:200])
	h2 := md5.Sum(payload[200:])
	hAll := md5.Sum(payload)
	chunks := &ChunksInfo{ChunkSize: 100, Hashes: []string{hex.EncodeToString(h0[:]), hex.EncodeToString(h1[:]), hex.EncodeToString(h2[:])}}
	rep, err := VerifyClassicReader(bytes.NewReader(payload), chunks, hex.EncodeToString(hAll[:]), int64(len(payload)))
	if err != nil || !rep.OK || rep.ChunksChecked != 3 || !rep.MD5Checked || rep.ActualSize != 260 {
		t.Fatalf("VerifyClassicReader clean = %+v err=%v", rep, err)
	}
	badPayload := bytes.Clone(payload)
	badPayload[150] ^= 0xFF
	badRep, err := VerifyClassicReader(bytes.NewReader(badPayload), chunks, hex.EncodeToString(hAll[:]), int64(len(payload)))
	if err != nil || badRep.OK || len(badRep.Errors) < 2 {
		t.Fatalf("VerifyClassicReader mismatch = %+v err=%v", badRep, err)
	}
}

func TestPreDerivedTrackKeysEdgeCases(t *testing.T) {
	t.Parallel()

	k := TrackKey{Key: bytes.Repeat([]byte{0x01}, 16), IV: bytes.Repeat([]byte{0x02}, 16)}

	// Empty TrackKeys map is not key material.
	emptyMap := ClassicAsset{
		Flavor:        "hq",
		URL:           "https://cdn.example/empty.m4p",
		FileExtension: "m4p",
		TrackKeys:     map[string]TrackKey{},
	}
	if emptyMap.HasKeyMaterial() {
		t.Fatal("empty TrackKeys map reported HasKeyMaterial() = true")
	}

	// DescribeClassicAsset prefers Sinfs when both Sinfs and TrackKeys are present.
	both := ClassicAsset{
		Flavor:        "hq",
		URL:           "https://cdn.example/both.m4p",
		FileExtension: "m4p",
		Sinfs:         []SinfEntry{{ID: 1, Sinf2: makeSeedTestSinf2(trackTypeAudio, 6, "mp4a", 1)}},
		TrackKeys:     map[string]TrackKey{"video": k, "audio": k},
	}
	descBoth := DescribeClassicAsset(both)
	if len(descBoth.Tracks) != 1 || descBoth.Tracks[0] != "audio" {
		t.Fatalf("DescribeClassicAsset with Sinfs+TrackKeys = %v, want [audio]", descBoth.Tracks)
	}

	// OrderClassicAudioAssets enforces maxBitRate on pre-derived audio assets.
	hi := ClassicAsset{
		Flavor:        "hq",
		URL:           "https://cdn.example/hi.m4p",
		FileExtension: "m4p",
		Metadata:      map[string]any{"bitRate": 256},
		TrackKeys:     map[string]TrackKey{"audio": k},
	}
	if _, err := OrderClassicAudioAssets([]ClassicAsset{hi}, 128000); !errors.Is(err, ErrBitRateLimit) {
		t.Fatalf("OrderClassicAudioAssets(128k) err = %v, want ErrBitRateLimit", err)
	}
}
