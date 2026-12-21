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

	// Segment 0 arrives with exact origin 10s (segStart=0, fragOrigin=10s) and cue at [11s, 13s] -> [1s, 3s].
	// Notice segment 1 is NOT seen, so segment 0 and segment 2 are decoded as separate contiguous runs!
	col.ObserveOrigin(0, 0, 10*time.Second)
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
	// Run 0 flushed at lastPTS+3s = 7s (not bleeding until 12s!).
	if cues[1].Text != "Hi" || cues[1].Start != 4*time.Second || cues[1].End != 7*time.Second {
		t.Fatalf("cue[1] = %+v, want Hi [4s, 7s]", cues[1])
	}
	if cues[2].Text != "Line Two" || cues[2].Start != 12*time.Second || cues[2].End != 14*time.Second {
		t.Fatalf("cue[2] = %+v, want Line Two [12s, 14s]", cues[2])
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
