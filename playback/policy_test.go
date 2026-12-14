package playback

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestStrictAndCappedRequestsNeverReuseAlternativePlans(t *testing.T) {
	var rec captured
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		q := req.URL.Query()
		switch {
		case q.Get("kind") == "aac":
			fmt.Fprint(w, `{"codec":"aac","bitRate":256000}`)
		case q.Get("maxRate") == "48000":
			fmt.Fprint(w, `{"codec":"alac","sampleRate":48000,"bitDepth":16,"bandwidth":720000}`)
		default:
			fmt.Fprint(w, `{"codec":"alac","sampleRate":96000,"bitDepth":24,"bandwidth":3000000}`)
		}
	}, nil)
	defer ts.Close()
	r.NoteAudio("42", []string{"hi-res-lossless"})
	req := Request{ID: "42", Quality: "hires", Policy: QualityPolicy{MaxSampleRate: 48000, MaxBitDepth: 16, MaxBitRate: 900000}}
	st, err := r.Resolve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Selection(); got.RequestedQuality != "hires" || got.ActualQuality != "lossless" || got.FallbackReason != FallbackLimit || !strings.Contains(st.URL, "maxBitRate=900000&maxBits=16&maxRate=48000") {
		t.Fatalf("capped %+v %s", got, st.URL)
	}
	req.Policy.Mode = Strict
	if _, err := r.Resolve(t.Context(), req); !errors.Is(err, ErrQualityUnavailable) {
		t.Fatalf("strict returned %v", err)
	}
	req.Policy = QualityPolicy{Mode: Strict}
	st, err = r.Resolve(t.Context(), req)
	if err != nil || st.Quality != "hires" || st.SampleRate != 96000 || st.FallbackReason != "" {
		t.Fatalf("strict %+v %v", st, err)
	}
	req.Policy = QualityPolicy{Mode: PreferStability}
	st, err = r.Resolve(t.Context(), req)
	if err != nil || st.Quality != "high" || st.FallbackReason != FallbackStability {
		t.Fatalf("stable %+v %v", st, err)
	}
	if len(rec.all()) != 4 {
		t.Fatal(rec.all())
	}
}

func TestMissingOrTransientQualityUsesDifferentDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
		reason FallbackReason
	}{{"noAudio", 404, FallbackUnavailable}, {"noAudio", 502, FallbackTemporary}, {"failed", 502, FallbackTemporary}} {
		t.Run(tc.code, func(t *testing.T) {
			r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Query().Get("kind") == "aac" {
					fmt.Fprint(w, `{"bitRate":256000}`)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":"%s"}`, tc.code)
			}, nil)
			defer ts.Close()
			r.NoteAudio("1", []string{"lossless"})
			st, err := r.Resolve(t.Context(), Request{ID: "1", Quality: "lossless"})
			if err != nil || st.Quality != "high" || st.FallbackReason != tc.reason {
				t.Fatalf("result %+v %v", st, err)
			}
		})
	}
}

func TestStrictIgnoresCatalogNegativeAndNeverSubstitutes(t *testing.T) {
	var rec captured
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"code":"noAudio"}`)
	}, nil)
	defer ts.Close()
	r.NoteAudio("1", nil)
	r.rememberNoAudio("1", "atmos-binaural")
	_, err := r.Resolve(t.Context(), Request{ID: "1", Quality: "hires+headphones", Policy: QualityPolicy{Mode: Strict}})
	if !errors.Is(err, ErrQualityUnavailable) || len(rec.all()) != 1 || !strings.Contains(rec.all()[0], "kind=binaural") {
		t.Fatalf("tried %v: %v", rec.all(), err)
	}
}

func TestFixedAACPolicy(t *testing.T) {
	for _, p := range []QualityPolicy{{Mode: Strict}, {MaxBitRate: 128000}, {Mode: "unknown"}} {
		if _, err := p.FixedAAC("hires", 256000); err == nil {
			t.Fatalf("unexpected success with %+v", p)
		}
	}
	if got, err := (QualityPolicy{}).FixedAAC("hires", 256000); err != nil || got.RequestedQuality != "hires" || got.ActualQuality != "high" || got.FallbackReason != FallbackFixed {
		t.Fatalf("%+v %v", got, err)
	}
}
