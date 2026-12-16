package classic

import (
	"crypto/md5"
	"encoding/hex"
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
	desc := describeClassicAsset(assets[1])
	if desc.QualityTier != "1080p" || desc.Resolution != "1920x1080" {
		t.Fatalf("describe = %+v", desc)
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
	if tracks := describeClassicAsset(extracted[0]).Tracks; len(tracks) != 1 || tracks[0] != "video" {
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
