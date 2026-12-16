package amcore

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func TestDispatchTrackClassicExplicitRefusalClassification(t *testing.T) {
	for _, tc := range []struct {
		code string
		is   error
	}{
		{"2042", ErrSessionExpired},
		{"3076", ErrRegionalUnavailable},
		{"3058", ErrDeviceLimitReached},
	} {
		asset := map[string]any{"URL": "https://example.invalid/x.m4v", "sinfs": []any{map[string]any{"id": 1, "sinf2": []byte{1}}}}
		doc := map[string]any{"songList": []any{map[string]any{"assets": []any{asset}}}, "failureType": tc.code, "m-allowed": false}
		body, err := plist.MarshalXML(doc)
		if err != nil {
			t.Fatal(err)
		}
		for _, boot := range []bool{false, true} {
			cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				reqBody, _ := io.ReadAll(r.Body)
				reqDoc, _ := plist.UnmarshalXMLDict(reqBody)
				pkt, _ := base64.StdEncoding.DecodeString(reqDoc["sbsync"].(string))
				wantLen := 708
				if boot {
					wantLen = 628
				}
				if len(pkt) != wantLen {
					t.Fatalf("unexpected sbsync packet length %d, want %d", len(pkt), wantLen)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			}))
			res, err := cl.DispatchTrack(t.Context(), "123", DispatchOptions{Bootstrap: boot})
			if err == nil || !errors.Is(err, tc.is) {
				t.Fatalf("code %s bootstrap=%v: res=%+v err=%v, want errors.Is(%v)", tc.code, boot, res, err, tc.is)
			}
		}
	}
}

func TestDispatchTrackAcceptsValidHLSURLWithDiagnosticFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{"customerMessage", map[string]any{"customerMessage": "notice"}},
		{"status-nonzero", map[string]any{"status": 1}},
		{"m-allowed-false", map[string]any{"m-allowed": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := map[string]any{
				"songList": []any{map[string]any{
					"hls-playlist-url": "https://cdn.example/master.m3u8",
				}},
			}
			for k, v := range tc.extra {
				doc[k] = v
			}
			body, err := plist.MarshalXML(doc)
			if err != nil {
				t.Fatal(err)
			}
			cl := newDispatchTestClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			}))
			res, err := cl.DispatchTrack(t.Context(), "123", DispatchOptions{})
			if err != nil {
				t.Fatalf("DispatchTrack rejected valid HLS URL (%s): %v", tc.name, err)
			}
			if res.MasterURL != "https://cdn.example/master.m3u8" {
				t.Fatalf("MasterURL = %q, want https://cdn.example/master.m3u8", res.MasterURL)
			}
		})
	}
}
