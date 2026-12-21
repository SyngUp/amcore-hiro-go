package subtitles

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/hls"
)

func makePopOnPackets(start, end time.Duration, text string) []CEA608Packet {
	var pkts []CEA608Packet
	seq := 0
	add := func(pts time.Duration, b1, b2 byte) {
		pkts = append(pkts, CEA608Packet{PTS: pts, Seq: seq, B1: b1, B2: b2})
		seq++
	}
	// RCL (0x14 0x20), ENM (0x14 0x2E), PAC row 15 col 0 (0x14 0x60)
	add(start-200*time.Millisecond, 0x14, 0x20)
	add(start-150*time.Millisecond, 0x14, 0x2E)
	add(start-100*time.Millisecond, 0x14, 0x60)
	for i := 0; i < len(text); i += 2 {
		b1 := text[i]
		var b2 byte
		if i+1 < len(text) {
			b2 = text[i+1]
		}
		add(start-50*time.Millisecond, b1, b2)
	}
	// EOC (0x14 0x2F) displays buffer at start, EDM (0x14 0x2C) clears at end.
	add(start, 0x14, 0x2F)
	add(end, 0x14, 0x2C)
	return pkts
}

func TestCC1CollectorOutOfOrderOriginRebaseAndSeekGapIsolation(t *testing.T) {
	t.Parallel()
	var col CC1Collector

	// Stream has 10s tfdt presentation origin.
	// Segment 0 arrives AFTER segment 2 (seek / prefetch order).
	seg2Pkts := makePopOnPackets(22*time.Second, 24*time.Second, "Line Two")
	// Add seg 2 first without origin yet.
	cues := col.Add(2, seg2Pkts)
	if len(cues) != 1 || cues[0].Start != 22*time.Second || cues[0].Text != "Line Two" {
		t.Fatalf("pre-origin cues = %+v", cues)
	}

	// Observe estimated origin from seg 2 (segStart=10s, fragOrigin=20s => origin=10s).
	cues = col.ObserveOrigin(2, 10*time.Second, 20*time.Second)
	if orig, ok := col.Origin(); !ok || orig != 10*time.Second {
		t.Fatalf("Origin = (%v, %v), want (10s, true)", orig, ok)
	}
	if len(cues) != 1 || cues[0].Start != 12*time.Second || cues[0].End != 14*time.Second {
		t.Fatalf("rebased seg2 cues = %+v, want [12s, 14s]", cues)
	}

	// Segment 0 arrives with exact origin 10s (segStart=0, segDur=5s, fragOrigin=10s) and cue at [11s, 13s] -> [1s, 3s].
	// Notice segment 1 is NOT seen, so segment 0 and segment 2 are decoded as separate contiguous runs!
	col.ObserveOriginWithDuration(0, 0, 5*time.Second, 10*time.Second)
	seg0Pkts := makePopOnPackets(11*time.Second, 13*time.Second, "Line Zero")
	// Append an unclosed EOC at 14s in seg0 to verify gap isolation doesn't let seg0 bleed into seg2's state.
	seg0Pkts = append(seg0Pkts,
		CEA608Packet{PTS: 13500 * time.Millisecond, Seq: 90, B1: 0x14, B2: 0x20},
		CEA608Packet{PTS: 13600 * time.Millisecond, Seq: 91, B1: 0x14, B2: 0x60},
		CEA608Packet{PTS: 13700 * time.Millisecond, Seq: 92, B1: 'H', B2: 'i'},
		CEA608Packet{PTS: 14 * time.Second, Seq: 93, B1: 0x14, B2: 0x2F},
	)
	cues = col.Add(0, seg0Pkts)
	if len(cues) != 3 {
		t.Fatalf("merged cues len = %d, want 3: %+v", len(cues), cues)
	}
	if cues[0].Text != "Line Zero" || cues[0].Start != 1*time.Second || cues[0].End != 3*time.Second {
		t.Fatalf("cue[0] = %+v", cues[0])
	}
	// Run 0 unclosed caption at 4s must truncate at the known segment-0 boundary
	// (5s, derived from seg0=0s and seg2=10s) rather than extending +3s to 7s across the gap.
	if cues[1].Text != "Hi" || cues[1].Start != 4*time.Second || cues[1].End != 5*time.Second {
		t.Fatalf("cue[1] = %+v, want Hi [4s, 5s]", cues[1])
	}
	if cues[2].Text != "Line Two" || cues[2].Start != 12*time.Second || cues[2].End != 14*time.Second {
		t.Fatalf("cue[2] = %+v, want Line Two [12s, 14s]", cues[2])
	}

	// Without ObserveOrigin, an unclosed cue before a gap still truncates at the
	// next run's earliest PTS (5s) instead of extending +3s to 7s into the next run.
	var colNoOrigin CC1Collector
	colNoOrigin.Add(0, []CEA608Packet{
		{PTS: 3500 * time.Millisecond, Seq: 1, B1: 0x14, B2: 0x20},
		{PTS: 3600 * time.Millisecond, Seq: 2, B1: 0x14, B2: 0x60},
		{PTS: 3700 * time.Millisecond, Seq: 3, B1: 'G', B2: 'o'},
		{PTS: 4 * time.Second, Seq: 4, B1: 0x14, B2: 0x2F},
	})
	cuesGap := colNoOrigin.Add(2, makePopOnPackets(5500*time.Millisecond, 7*time.Second, "Next"))
	if len(cuesGap) != 2 || cuesGap[0].Text != "Go" || cuesGap[0].End > 5500*time.Millisecond {
		t.Fatalf("unclosed cue crossed seek gap into next run: %+v", cuesGap)
	}
}

func TestCC1CollectorVariableDurationGaps(t *testing.T) {
	t.Parallel()

	// Case 1: 6s + 2s variable segments (seg 0 = [0s,6s], seg 1 = [6s,8s] skipped, seg 2 = [8s,12s]).
	// Unclosed caption starts at 5s in seg 0.
	// Without duration: must NOT guess 4s average and drop the 5s caption; clamps only to next run start (8s).
	var colNoDur CC1Collector
	colNoDur.ObserveOrigin(0, 0, 0)
	colNoDur.ObserveOrigin(2, 8*time.Second, 8*time.Second)
	colNoDur.Add(2, makePopOnPackets(9*time.Second, 11*time.Second, "After"))
	cuesNoDur := colNoDur.Add(0, []CEA608Packet{
		{PTS: 4800 * time.Millisecond, Seq: 1, B1: 0x14, B2: 0x20},
		{PTS: 4900 * time.Millisecond, Seq: 2, B1: 0x14, B2: 0x60},
		{PTS: 4950 * time.Millisecond, Seq: 3, B1: 'O', B2: 'K'},
		{PTS: 5 * time.Second, Seq: 4, B1: 0x14, B2: 0x2F},
	})
	if len(cuesNoDur) != 2 || cuesNoDur[0].Text != "OK" || cuesNoDur[0].Start != 5*time.Second || cuesNoDur[0].End > 8*time.Second {
		t.Fatalf("6s+2s without duration dropped or overflowed cue: %+v", cuesNoDur)
	}

	// With explicit seg 0 duration 6s: truncates accurately at 6s!
	cuesExact6 := colNoDur.ObserveSegmentDuration(0, 6*time.Second)
	if len(cuesExact6) != 2 || cuesExact6[0].Text != "OK" || cuesExact6[0].Start != 5*time.Second || cuesExact6[0].End != 6*time.Second {
		t.Fatalf("6s+2s with duration=6s got %+v, want OK [5s, 6s]", cuesExact6)
	}

	// Case 2: 2s + 6s variable segments (seg 0 = [0s,2s], seg 1 = [2s,8s] skipped, seg 2 = [8s,12s]).
	// With explicit seg 0 duration 2s: unclosed caption at 1s truncates cleanly at 2s (no bleed into [2s,8s]).
	var col26 CC1Collector
	col26.ObserveOriginWithDuration(0, 0, 2*time.Second, 0)
	col26.ObserveOrigin(2, 8*time.Second, 8*time.Second)
	col26.Add(2, makePopOnPackets(9*time.Second, 11*time.Second, "Later"))
	cues26 := col26.Add(0, []CEA608Packet{
		{PTS: 800 * time.Millisecond, Seq: 1, B1: 0x14, B2: 0x20},
		{PTS: 900 * time.Millisecond, Seq: 2, B1: 0x14, B2: 0x60},
		{PTS: 950 * time.Millisecond, Seq: 3, B1: 'H', B2: 'i'},
		{PTS: 1 * time.Second, Seq: 4, B1: 0x14, B2: 0x2F},
	})
	if len(cues26) != 2 || cues26[0].Text != "Hi" || cues26[0].Start != 1*time.Second || cues26[0].End != 2*time.Second {
		t.Fatalf("2s+6s with duration=2s got %+v, want Hi [1s, 2s]", cues26)
	}
}

func TestFetchHLSWebVTTDirectAndSegmentedWithOriginAndSignedQuery(t *testing.T) {
	t.Parallel()
	seg1 := "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:00:01.000 --> 00:00:03.000\nFirst line\n"
	seg2 := "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:00:04.000 --> 00:00:06.000\nSecond line\n"
	combined := seg1 + seg2

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/direct.vtt":
			_, _ = w.Write([]byte(seg1))
		case "/subs.m3u8":
			if r.URL.Query().Get("accessKey") != "sig1" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:5.0,\n#EXT-X-BYTERANGE:" + strconv.Itoa(len(seg1)) + "@0\ncombined.vtt\n#EXTINF:5.0,\n#EXT-X-BYTERANGE:" + strconv.Itoa(len(seg2)) + "@" + strconv.Itoa(len(seg1)) + "\ncombined.vtt\n#EXT-X-ENDLIST\n"))
		case "/combined.vtt":
			if r.URL.Query().Get("accessKey") != "sig1" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			rng := r.Header.Get("Range")
			spec := strings.TrimPrefix(rng, "bytes=")
			sStr, eStr, _ := strings.Cut(spec, "-")
			s, _ := strconv.Atoi(sStr)
			e, _ := strconv.Atoi(eStr)
			part := combined[s : e+1]
			w.Header().Set("Content-Range", "bytes "+sStr+"-"+eStr+"/"+strconv.Itoa(len(combined)))
			w.Header().Set("Content-Length", strconv.Itoa(len(part)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(part))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) Direct .vtt URL with 10s media origin (900000 ticks -> 0s offset).
	origin := 10 * time.Second
	directCues, err := FetchHLSWebVTTWithOrigin(t.Context(), srv.Client(), srv.URL+"/direct.vtt", &origin)
	if err != nil || len(directCues) != 1 || directCues[0].Start != 1*time.Second || directCues[0].Text != "First line" {
		t.Fatalf("directCues = %+v, err=%v", directCues, err)
	}

	// 2) Segmented HLS WebVTT with signed query passthrough and Range validation.
	segCues, err := FetchHLSWebVTTWithOrigin(t.Context(), srv.Client(), srv.URL+"/subs.m3u8?accessKey=sig1", &origin)
	if err != nil || len(segCues) != 2 || segCues[0].Text != "First line" || segCues[1].Text != "Second line" {
		t.Fatalf("segCues = %+v, err=%v", segCues, err)
	}

	// 3) AnnotateClosedCaptionTracks enriches language/name/forced.
	master := &hls.MasterPlaylist{
		Media: []hls.MediaRendition{
			{Type: "CLOSED-CAPTIONS", GroupID: "cc1", Language: "en", Name: "English", Forced: false},
		},
	}
	annotated := AnnotateClosedCaptionTracks([]Track{{Kind: KindCC, Cues: segCues}}, master, "cc1")
	if len(annotated) != 1 || annotated[0].Language != "en" || annotated[0].Name != "English" {
		t.Fatalf("annotated = %+v", annotated)
	}
}

func TestFetchHLSWebVTTWithExtXMapCommonHeader(t *testing.T) {
	t.Parallel()
	const mapHeader = "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n"
	const segA = "00:00:02.000 --> 00:00:04.000\nMapped line A\n"
	const segB = "00:00:05.000 --> 00:00:07.000\nMapped line B\n"

	var mapFetches int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mapped.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"header.vtt\"\n#EXTINF:5.0,\nsegA.vtt\n#EXTINF:5.0,\nsegB.vtt\n#EXT-X-ENDLIST\n"))
		case "/header.vtt":
			mapFetches++
			_, _ = w.Write([]byte(mapHeader))
		case "/segA.vtt":
			_, _ = w.Write([]byte(segA))
		case "/segB.vtt":
			_, _ = w.Write([]byte(segB))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Media origin is 10s (900000 ticks), so X-TIMESTAMP-MAP from EXT-X-MAP rebases 2s->2s and 5s->5s.
	origin := 10 * time.Second
	cues, err := FetchHLSWebVTTWithOrigin(t.Context(), srv.Client(), srv.URL+"/mapped.m3u8", &origin)
	if err != nil {
		t.Fatalf("FetchHLSWebVTTWithOrigin(EXT-X-MAP): %v", err)
	}
	if mapFetches != 1 {
		t.Fatalf("EXT-X-MAP fetched %d times, want 1", mapFetches)
	}
	if len(cues) != 2 || cues[0].Text != "Mapped line A" || cues[0].Start != 2*time.Second || cues[1].Text != "Mapped line B" || cues[1].Start != 5*time.Second {
		t.Fatalf("EXT-X-MAP cues = %+v", cues)
	}
	// Rebase against 11s origin (990000 ticks) shifts cues by -1s, proving X-TIMESTAMP-MAP from EXT-X-MAP took effect.
	origin11 := 11 * time.Second
	cues11, err := FetchHLSWebVTTWithOrigin(t.Context(), srv.Client(), srv.URL+"/mapped.m3u8", &origin11)
	if err != nil {
		t.Fatalf("FetchHLSWebVTTWithOrigin(origin=11s): %v", err)
	}
	if len(cues11) != 2 || cues11[0].Start != 1*time.Second || cues11[1].Start != 4*time.Second {
		t.Fatalf("origin=11s rebased cues = %+v, want starts 1s and 4s", cues11)
	}
}

func TestFetchHLSWebVTTExtXMapNotRetroactiveAndEmptySegment(t *testing.T) {
	t.Parallel()
	// seg0 appears BEFORE EXT-X-MAP (carries its own 0-offset WEBVTT without X-TIMESTAMP-MAP).
	// seg1 appears AFTER EXT-X-MAP and returns 0 bytes (valid cue-less segment per RFC 8216 §3.5).
	// seg2 appears AFTER EXT-X-MAP and inherits X-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000.
	const seg0 = "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nBefore Map\n"
	const mapHeader = "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n"
	const seg2 = "00:00:05.000 --> 00:00:07.000\nAfter Map\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mixed.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXTINF:4.0,\nseg0.vtt\n#EXT-X-MAP:URI=\"header.vtt\"\n#EXTINF:4.0,\nseg1_empty.vtt\n#EXTINF:4.0,\nseg2.vtt\n#EXT-X-ENDLIST\n"))
		case "/seg0.vtt":
			_, _ = w.Write([]byte(seg0))
		case "/header.vtt":
			_, _ = w.Write([]byte(mapHeader))
		case "/seg1_empty.vtt":
			w.WriteHeader(http.StatusOK) // 0-byte empty body
		case "/seg2.vtt":
			_, _ = w.Write([]byte(seg2))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Origin=11s (990000 ticks):
	// - seg0 has NO EXT-X-MAP (not retroactively affected) -> stays at [1s, 2s]!
	// - seg1 is 0 bytes under valid EXT-X-MAP -> skipped cleanly!
	// - seg2 inherits EXT-X-MAP (900000 ticks) -> rebased by -1s to [4s, 6s]!
	origin := 11 * time.Second
	cues, err := FetchHLSWebVTTWithOrigin(t.Context(), srv.Client(), srv.URL+"/mixed.m3u8", &origin)
	if err != nil {
		t.Fatalf("FetchHLSWebVTTWithOrigin(mixed): %v", err)
	}
	if len(cues) != 2 {
		t.Fatalf("cues len = %d, want 2: %+v", len(cues), cues)
	}
	if cues[0].Text != "Before Map" || cues[0].Start != 1*time.Second || cues[0].End != 2*time.Second {
		t.Fatalf("seg0 retroactively altered by later EXT-X-MAP: %+v", cues[0])
	}
	if cues[1].Text != "After Map" || cues[1].Start != 4*time.Second || cues[1].End != 6*time.Second {
		t.Fatalf("seg2 did not apply EXT-X-MAP: %+v", cues[1])
	}
}
