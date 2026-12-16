// Package classic implements Classic FairPlay sinf2 pure-algorithm key
// derivation, per-account seed derivation, non-fragmented MP4 decryption, and
// subPlaybackDispatch asset selection.
package classic

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// SinfEntry pairs a numeric sinf track ID with its raw sinf2 bytes.
type SinfEntry struct {
	ID    int
	Sinf2 []byte
}

// TrackKeyMaterial holds the derived AES-128 key and IV for one Classic media track.
type TrackKeyMaterial struct {
	TrackID int    `json:"id"`
	Track   string `json:"track"`
	Key     []byte `json:"-"`
	IV      []byte `json:"-"`
	Steps   int    `json:"steps"`
}

// ChunksInfo describes optional Classic MD5 chunk verification metadata.
type ChunksInfo struct {
	ChunkSize int
	Hashes    []string
}

// ClassicAsset represents a parsed Classic non-fragmented asset from subPlaybackDispatch.
type ClassicAsset struct {
	Flavor        string
	URL           string
	FileSize      int64
	FileExtension string
	Kind          string
	MD5           string
	Sinfs         []SinfEntry
	Chunks        *ChunksInfo
	Metadata      map[string]any
	ArtworkURL    string
}

// ChunkVerificationReport summarizes Classic ciphertext integrity checks.
type ChunkVerificationReport struct {
	OK            bool     `json:"ok"`
	ActualSize    int64    `json:"actual_size"`
	ExpectedSize  int64    `json:"expected_size,omitempty"`
	MD5Checked    bool     `json:"md5_checked"`
	ChunksChecked int      `json:"chunks_checked"`
	Warnings      []string `json:"warnings,omitempty"`
	Errors        []string `json:"errors,omitempty"`
}

// AssetDescription is a summary of a ClassicAsset for variant listing / dry-run output.
type assetDescription struct {
	Protocol      string   `json:"protocol"`
	Flavor        string   `json:"flavor"`
	QualityTier   string   `json:"quality_tier"`
	Resolution    string   `json:"resolution"`
	FileSize      int64    `json:"file_size,omitempty"`
	FileExtension string   `json:"file_extension"`
	Kind          string   `json:"kind"`
	Tracks        []string `json:"tracks"`
	HasChunks     bool     `json:"has_chunks"`
}

var (
	videoQualityAliases = map[string]string{
		"best": "best", "highest": "best", "auto": "best",
		"1080p": "1080p", "1080": "1080p", "fhd": "1080p",
		"720p": "720p", "720": "720p", "hdmv": "720p", "hd": "720p",
		"480p": "480p", "480": "480p",
		"sd": "sd", "sdmv": "sd",
	}
	videoFlavorOrder = map[string][]string{
		"best":  {"1080p", "hdmv", "720p", "480p", "sdmv"},
		"1080p": {"1080p", "hdmv", "720p", "480p", "sdmv"},
		"720p":  {"hdmv", "720p", "1080p", "480p", "sdmv"},
		"480p":  {"480p", "sdmv", "hdmv", "720p", "1080p"},
		"sd":    {"sdmv", "480p", "hdmv", "720p", "1080p"},
	}
	videoFlavorMeta = map[string][2]string{
		"1080p": {"1080p", "1920x1080"},
		"hdmv":  {"720p", "1280x720"},
		"720p":  {"720p", "1280x720"},
		"480p":  {"480p", "720x480"},
		"sdmv":  {"sd", "640x480"},
	}
)

// IsVMAvailable reports whether pure-Go Classic key derivation is available.
func isVMAvailable() bool { return true }

// IsVideo reports whether a carries a video stream (music-video or m4v).
func (a ClassicAsset) IsVideo() bool {
	ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(a.FileExtension)), ".")
	kind := strings.ToLower(strings.TrimSpace(a.Kind))
	flavor := strings.ToLower(strings.TrimSpace(a.Flavor))
	_, knownFlavor := videoFlavorMeta[flavor]
	return ext == "m4v" || strings.Contains(kind, "video") || knownFlavor
}

// NormalizeVideoQuality normalizes a user-supplied video quality string to a canonical tier.
func normalizeVideoQuality(value string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(value))
	if s == "" {
		return "best", nil
	}
	if canonical, ok := videoQualityAliases[s]; ok {
		return canonical, nil
	}
	return "", fmt.Errorf("classic: invalid video quality %q (valid: best, 1080p, 720p, 480p, sd)", value)
}

type resolvedSinf struct {
	id    int
	track string
	raw   []byte
}

func resolveSinfTracks(entries []SinfEntry, isVideo bool) []resolvedSinf {
	ordered := make([]SinfEntry, len(entries))
	copy(ordered, entries)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	if !isVideo && len(ordered) == 1 {
		return []resolvedSinf{{id: ordered[0].ID, track: "audio", raw: ordered[0].Sinf2}}
	}
	if len(ordered) > 1 {
		seen := make(map[uint32]bool, len(ordered))
		tts := make([]uint32, len(ordered))
		allKnown := true
		for i, e := range ordered {
			tt, ok := sinf2TrackType(e.Sinf2)
			if !ok || seen[tt] {
				allKnown = false
				break
			}
			seen[tt] = true
			tts[i] = tt
		}
		if allKnown {
			out := make([]resolvedSinf, len(ordered))
			for i, e := range ordered {
				out[i] = resolvedSinf{id: e.ID, track: ttToTrack[tts[i]], raw: e.Sinf2}
			}
			return out
		}
	}

	var fallback []resolvedSinf
	for _, e := range ordered {
		var track string
		switch {
		case e.ID == 1 && isVideo:
			track = "video"
		case e.ID == 2 || (e.ID == 1 && !isVideo):
			track = "audio"
		case e.ID == 3:
			track = "subtitle"
		default:
			continue
		}
		fallback = append(fallback, resolvedSinf{id: e.ID, track: track, raw: e.Sinf2})
	}
	return fallback
}

// DeriveAssetKeys derives AES-128 keys/IVs for every track declared in sinfs.
func deriveAssetKeys(sinfs []SinfEntry, isVideo, includeSubtitles bool) (map[string]TrackKeyMaterial, error) {
	return DeriveAssetKeysWithContext(sinfs, isVideo, includeSubtitles, nil)
}

// DeriveAssetKeysWithContext derives track keys using an optional instance-scoped seed context.
func DeriveAssetKeysWithContext(sinfs []SinfEntry, isVideo, includeSubtitles bool, ctx *ClassicSeedContext) (map[string]TrackKeyMaterial, error) {
	var valid []SinfEntry
	for _, e := range sinfs {
		if len(e.Sinf2) > 0 {
			valid = append(valid, e)
		}
	}
	if len(valid) == 0 {
		return nil, errors.New("classic: asset contains no sinf2 entries")
	}
	results := make(map[string]TrackKeyMaterial, len(valid))
	for _, rs := range resolveSinfTracks(valid, isVideo) {
		if rs.track == "subtitle" && !includeSubtitles {
			continue
		}
		key, iv, steps, err := deriveTrackKeyIVWithContext(rs.raw, rs.track, ctx)
		if err != nil {
			return nil, err
		}
		results[rs.track] = TrackKeyMaterial{
			TrackID: rs.id,
			Track:   rs.track,
			Key:     key,
			IV:      iv,
			Steps:   steps,
		}
	}
	if len(results) == 0 {
		return nil, errors.New("classic: asset had no supported track sinf2 entries")
	}
	return results, nil
}

// ExtractClassicAssets extracts Classic downloadable assets (URL + sinfs) from a
// decoded subPlaybackDispatch plist/JSON document.
func ExtractClassicAssets(doc map[string]any) []ClassicAsset {
	if doc == nil {
		return nil
	}
	songList, _ := doc["songList"].([]any)
	if len(songList) == 0 {
		return nil
	}
	first, _ := songList[0].(map[string]any)
	if first == nil {
		return nil
	}
	rawAssets, _ := first["assets"].([]any)
	if len(rawAssets) == 0 {
		return nil
	}
	var out []ClassicAsset
	for _, rawItem := range rawAssets {
		item, _ := rawItem.(map[string]any)
		if item == nil {
			continue
		}
		urlStr, _ := item["URL"].(string)
		urlStr = strings.TrimSpace(urlStr)
		if urlStr == "" {
			continue
		}
		rawSinfs, _ := item["sinfs"].([]any)
		if len(rawSinfs) == 0 {
			continue
		}
		var sinfs []SinfEntry
		for _, rs := range rawSinfs {
			sm, _ := rs.(map[string]any)
			if sm == nil {
				continue
			}
			payload, ok := sm["sinf2"].([]byte)
			if !ok || len(payload) == 0 {
				continue
			}
			sinfs = append(sinfs, SinfEntry{
				ID:    int(anyToInt64(sm["id"])),
				Sinf2: append([]byte(nil), payload...),
			})
		}
		if len(sinfs) == 0 {
			continue
		}
		meta, _ := item["metadata"].(map[string]any)
		metaCopy := make(map[string]any, len(meta))
		for k, v := range meta {
			metaCopy[k] = v
		}
		var chunks *ChunksInfo
		if cm, ok := item["chunks"].(map[string]any); ok {
			cs := int(anyToStrictInt64(cm["chunkSize"]))
			var hashes []string
			if rawH, ok := cm["hashes"].([]any); ok {
				for _, h := range rawH {
					if hs, ok := h.(string); ok {
						hashes = append(hashes, hs)
					}
				}
			} else if strH, ok := cm["hashes"].([]string); ok {
				hashes = append(hashes, strH...)
			}
			chunks = &ChunksInfo{ChunkSize: cs, Hashes: hashes}
		}
		flavor, _ := item["flavor"].(string)
		ext, _ := meta["fileExtension"].(string)
		kind, _ := meta["kind"].(string)
		md5Str, _ := item["md5"].(string)
		artURL, _ := item["artworkURL"].(string)
		out = append(out, ClassicAsset{
			Flavor:        flavor,
			URL:           urlStr,
			FileSize:      anyToInt64(item["file-size"]),
			FileExtension: ext,
			Kind:          kind,
			MD5:           strings.ToLower(strings.TrimSpace(md5Str)),
			Sinfs:         sinfs,
			Chunks:        chunks,
			Metadata:      metaCopy,
			ArtworkURL:    artURL,
		})
	}
	return out
}

// SelectClassicAsset chooses the best matching Classic asset for videoQuality.
func selectClassicAsset(assets []ClassicAsset, videoQuality string, preferVideo bool) (ClassicAsset, error) {
	if len(assets) == 0 {
		return ClassicAsset{}, errors.New("classic: dispatch response contains no Classic assets")
	}
	if preferVideo {
		var videos []ClassicAsset
		for _, a := range assets {
			if a.IsVideo() {
				videos = append(videos, a)
			}
		}
		if len(videos) > 0 {
			tier, err := normalizeVideoQuality(videoQuality)
			if err != nil {
				return ClassicAsset{}, err
			}
			byFlavor := make(map[string]ClassicAsset, len(videos))
			for _, a := range videos {
				byFlavor[strings.ToLower(a.Flavor)] = a
			}
			for _, want := range videoFlavorOrder[tier] {
				if a, ok := byFlavor[want]; ok {
					return a, nil
				}
			}
			best := videos[0]
			for _, a := range videos[1:] {
				if a.FileSize > best.FileSize {
					best = a
				}
			}
			return best, nil
		}
	}
	byFlavor := make(map[string]ClassicAsset, len(assets))
	for _, a := range assets {
		byFlavor[strings.ToLower(a.Flavor)] = a
	}
	for _, want := range []string{"hq", "plus", "aac", "lq"} {
		if a, ok := byFlavor[want]; ok {
			return a, nil
		}
	}
	best := assets[0]
	for _, a := range assets[1:] {
		if a.FileSize > best.FileSize {
			best = a
		}
	}
	return best, nil
}

// OrderClassicAssets returns assets in key-derivation fallback order (primary first).
func OrderClassicAssets(assets []ClassicAsset, videoQuality string, preferVideo bool) ([]ClassicAsset, error) {
	if len(assets) == 0 {
		return nil, nil
	}
	primary, err := selectClassicAsset(assets, videoQuality, preferVideo)
	if err != nil {
		return nil, err
	}
	rest := make([]ClassicAsset, 0, len(assets)-1)
	skipped := false
	for _, a := range assets {
		if !skipped && a.Flavor == primary.Flavor && a.URL == primary.URL {
			skipped = true
			continue
		}
		rest = append(rest, a)
	}
	sort.SliceStable(rest, func(i, j int) bool { return rest[i].FileSize > rest[j].FileSize })
	return append([]ClassicAsset{primary}, rest...), nil
}

// VerifyClassicChunks verifies downloaded Classic ciphertext against expected
// file size, whole-file MD5, and per-chunk MD5 hashes.
func VerifyClassicChunks(data []byte, chunks *ChunksInfo, expectedMD5 string, expectedSize int64) ChunkVerificationReport {
	report := ChunkVerificationReport{ActualSize: int64(len(data)), ExpectedSize: expectedSize}
	if expectedSize > 0 && int64(len(data)) != expectedSize {
		report.Errors = append(report.Errors, fmt.Sprintf("file size mismatch: expected %d bytes, got %d", expectedSize, len(data)))
	}
	cleanMD5 := strings.ToLower(strings.TrimSpace(expectedMD5))
	if cleanMD5 != "" {
		sum := md5.Sum(data)
		actual := hex.EncodeToString(sum[:])
		report.MD5Checked = true
		if actual != cleanMD5 {
			report.Errors = append(report.Errors, fmt.Sprintf("MD5 mismatch: expected %s, got %s", cleanMD5, actual))
		}
	}
	if chunks != nil {
		if chunks.ChunkSize > 0 && len(chunks.Hashes) > 0 {
			for idx, expectedHash := range chunks.Hashes {
				start := idx * chunks.ChunkSize
				if start >= len(data) {
					report.Errors = append(report.Errors, fmt.Sprintf("missing chunk %d at offset %d", idx, start))
					break
				}
				end := min(start+chunks.ChunkSize, len(data))
				sum := md5.Sum(data[start:end])
				actual := hex.EncodeToString(sum[:])
				want := strings.ToLower(strings.TrimSpace(expectedHash))
				if actual != want {
					report.Errors = append(report.Errors, fmt.Sprintf("chunk %d MD5 mismatch: expected %s, got %s", idx, want, actual))
					break
				}
				report.ChunksChecked++
			}
			covered := int64(len(chunks.Hashes)) * int64(chunks.ChunkSize)
			if covered > 0 && int64(len(data)) > covered {
				msg := fmt.Sprintf("chunks metadata covers %d of %d bytes (%d trailing bytes unverified by chunk hashes)", covered, len(data), int64(len(data))-covered)
				report.Warnings = append(report.Warnings, msg)
				if cleanMD5 == "" && expectedSize <= 0 {
					report.Errors = append(report.Errors, msg)
				}
			}
		} else {
			report.Warnings = append(report.Warnings, "chunks metadata incomplete; skipped chunk hash check")
		}
	}
	report.OK = len(report.Errors) == 0
	return report
}

// DescribeClassicAsset returns a structured summary of asset.
func describeClassicAsset(asset ClassicAsset) assetDescription {
	tier := asset.Flavor
	if tier == "" {
		tier = "classic"
	}
	res := ""
	if meta, ok := videoFlavorMeta[strings.ToLower(asset.Flavor)]; ok {
		tier, res = meta[0], meta[1]
	}
	resolved := resolveSinfTracks(asset.Sinfs, asset.IsVideo())
	rank := map[string]int{"video": 0, "audio": 1, "subtitle": 2}
	sort.SliceStable(resolved, func(i, j int) bool {
		ri, ok := rank[resolved[i].track]
		if !ok {
			ri = 99
		}
		rj, ok := rank[resolved[j].track]
		if !ok {
			rj = 99
		}
		return ri < rj
	})
	tracks := make([]string, len(resolved))
	for i, r := range resolved {
		tracks[i] = r.track
	}
	ext := asset.FileExtension
	if ext == "" {
		if asset.IsVideo() {
			ext = "m4v"
		} else {
			ext = "m4a"
		}
	}
	return assetDescription{
		Protocol: "classic", Flavor: asset.Flavor, QualityTier: tier, Resolution: res,
		FileSize: asset.FileSize, FileExtension: ext, Kind: asset.Kind,
		Tracks: tracks, HasChunks: asset.Chunks != nil,
	}
}

func anyToStrictInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	}
	return 0
}

func anyToInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err == nil {
			return n
		}
	}
	return 0
}
