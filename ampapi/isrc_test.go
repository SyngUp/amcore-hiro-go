package ampapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSongsByISRCBatchChunksDeduplicatesAndPartitions(t *testing.T) {
	t.Parallel()

	var (
		mu           sync.Mutex
		chunkSizes   []int
		requestCount atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/catalog/us/songs" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("include") != "albums,artists" || q.Get("extend") != "extendedAssetUrls" {
			t.Errorf("unexpected query params: %s", r.URL.RawQuery)
		}
		rawCodes := strings.Split(q.Get("filter[isrc]"), ",")
		if len(rawCodes) > maxISRCBatchSize {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"code":"40005","status":"400"}]}`))
			return
		}
		requestCount.Add(1)
		mu.Lock()
		chunkSizes = append(chunkSizes, len(rawCodes))
		mu.Unlock()

		var data []map[string]any
		metaFilters := make(map[string][]map[string]string, len(rawCodes))
		for _, code := range rawCodes {
			// Every 5th code is intentionally absent in target storefront.
			if strings.HasSuffix(code, "00") || strings.HasSuffix(code, "05") {
				metaFilters[code] = []map[string]string{}
				continue
			}
			compID := "comp-" + code
			primID := "prim-" + code
			// Return compilation BEFORE primary to verify stable partitioning.
			data = append(data,
				map[string]any{
					"id":   compID,
					"type": "songs",
					"attributes": map[string]any{
						"name":             "Song " + code + " (Comp)",
						"isrc":             code,
						"durationInMillis": 210000,
						"extendedAssetUrls": map[string]any{
							"enhancedHls": "https://cdn.example/" + compID + ".m3u8",
						},
					},
					"relationships": map[string]any{
						"albums": map[string]any{
							"data": []map[string]any{{"id": "alb-c", "type": "albums", "attributes": map[string]any{"isCompilation": true}}},
						},
					},
				},
				map[string]any{
					"id":   primID,
					"type": "songs",
					"attributes": map[string]any{
						"name":             "Song " + code,
						"isrc":             code,
						"durationInMillis": 210000,
						"extendedAssetUrls": map[string]any{
							"enhancedHls": "https://cdn.example/" + primID + ".m3u8",
						},
					},
					"relationships": map[string]any{
						"albums": map[string]any{
							"data": []map[string]any{{"id": "alb-p", "type": "albums", "attributes": map[string]any{"isCompilation": false}}},
						},
					},
				},
			)
			metaFilters[code] = []map[string]string{
				{"id": compID, "type": "songs"},
				{"id": primID, "type": "songs"},
				{"id": primID, "type": "songs"}, // duplicate ref must dedupe
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": data,
			"meta": map[string]any{
				"filters": map[string]any{"isrc": metaFilters},
			},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)

	// 52 unique valid ISRCs plus duplicates, hyphens, lowercase, and blanks -> 3 chunks (25 + 25 + 2).
	var inputs []string
	for i := 1; i <= 52; i++ {
		code := fmt.Sprintf("USABC24%05d", i)
		inputs = append(inputs, code)
	}
	inputs = append(inputs, "", "  ", "us-abc-24-00001", "USABC2400052")

	got, err := c.SongsByISRCBatch(context.Background(), "us", inputs)
	if err != nil {
		t.Fatalf("SongsByISRCBatch: %v", err)
	}
	if len(got) != 52 {
		t.Fatalf("len(got) = %d, want 52", len(got))
	}
	if requestCount.Load() != 3 {
		t.Fatalf("requestCount = %d, want 3 chunks (25+25+2)", requestCount.Load())
	}

	// Verify chunk sizes never exceeded 25 and summed to 52.
	totalSent := 0
	for _, sz := range chunkSizes {
		if sz <= 0 || sz > maxISRCBatchSize {
			t.Fatalf("invalid chunk size %d (all=%v)", sz, chunkSizes)
		}
		totalSent += sz
	}
	if totalSent != 52 {
		t.Fatalf("totalSent = %d, want 52 (chunks=%v)", totalSent, chunkSizes)
	}

	// Missing ISRCs must still be present as keys with empty slices.
	if songs, ok := got["USABC2400005"]; !ok || len(songs) != 0 {
		t.Fatalf("missing ISRC entry = (%v, %v), want present empty slice", songs, ok)
	}

	// Matched ISRCs must rank non-compilation ahead of compilation and resolve extendedAssetUrls.
	songs := got["USABC2400001"]
	if len(songs) != 2 || songs[0].ID != "prim-USABC2400001" || songs[1].ID != "comp-USABC2400001" || !songs[0].ExtendedAssetURLsResolved {
		t.Fatalf("USABC2400001 songs = %+v", songs)
	}
}

func TestSongsByISRCBatchPaginationAndNoMetaFallback(t *testing.T) {
	t.Parallel()

	var nextQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/catalog/jp/songs" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("offset") == "1" {
			nextQueries = append(nextQueries, r.URL.RawQuery)
			_, _ = w.Write([]byte(`{"data":[{"id":"s2","type":"songs","attributes":{"name":"Two","isrc":"JPU902400002","durationInMillis":180000,"extendedAssetUrls":{"enhancedHls":"https://cdn.example/2.m3u8"}}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"s1","type":"songs","attributes":{"name":"One","isrc":"JPU902400001","durationInMillis":180000,"extendedAssetUrls":{"enhancedHls":"https://cdn.example/1.m3u8"}}}],"next":"/v1/catalog/jp/songs?filter%5Bisrc%5D=JPU902400001,JPU902400002&offset=1"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	got, err := c.SongsByISRCBatch(context.Background(), "jp", []string{"JPU902400001", "JPU902400002"})
	if err != nil {
		t.Fatalf("SongsByISRCBatch: %v", err)
	}
	if len(got["JPU902400001"]) != 1 || got["JPU902400001"][0].ID != "s1" || len(got["JPU902400002"]) != 1 || got["JPU902400002"][0].ID != "s2" {
		t.Fatalf("unexpected paged result: %+v", got)
	}
	if len(nextQueries) != 1 || !strings.Contains(nextQueries[0], "include=albums") || !strings.Contains(nextQueries[0], "extend=extendedAssetUrls") {
		t.Fatalf("next page query did not preserve include/extend: %v", nextQueries)
	}
}

func TestSongsByISRCBatchValidationEmptyAndRepeatedPage(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"data":[],"next":"/v1/catalog/us/songs?offset=1"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)

	empty, err := c.SongsByISRCBatch(context.Background(), "us", []string{"", "   "})
	if err != nil || len(empty) != 0 || calls.Load() != 0 {
		t.Fatalf("empty input = (%v, %v, calls=%d)", empty, err, calls.Load())
	}

	if _, err := c.SongsByISRCBatch(context.Background(), "us", []string{"USABC2400001", "NOT-AN-ISRC"}); err == nil || calls.Load() != 0 {
		t.Fatalf("invalid ISRC should fail before HTTP: err=%v calls=%d", err, calls.Load())
	}

	if _, err := c.SongsByISRCBatch(context.Background(), "us", []string{"USABC2400001"}); !errors.Is(err, ErrRepeatedPage) {
		t.Fatalf("repeated page err = %v, want ErrRepeatedPage", err)
	}
}
