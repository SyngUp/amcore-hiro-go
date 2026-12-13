package download

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/mp4"
)

// Even a complete moof/mdat pair at EOF is insufficient when the manifest
// promised another one. A failed save must preserve the previous file.
func TestNativeShortFileAtFragmentBoundary(t *testing.T) {
	init := mp4ff.CreateEmptyInit()
	track := init.AddEmptyTrack(44100, "audio", "und")
	if err := track.SetAACDescriptor(2, 44100); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	if err := init.Encode(&body); err != nil {
		t.Fatal(err)
	}
	header := body.Len()
	for i := range 2 {
		frag, err := mp4ff.CreateFragment(uint32(i+1), track.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.AddFullSample(mp4ff.FullSample{Sample: mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, 8, 0), DecodeTime: uint64(i) * 1024, Data: make([]byte, 8)})
		if err := frag.Encode(&body); err != nil {
			t.Fatal(err)
		}
	}
	size := (body.Len() - header) / 2
	for _, mode := range []string{"complete", "partial", "short", "chunked"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := body.Len()
				if mode != "complete" {
					n -= size
				}
				if mode == "partial" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", n-1, body.Len()))
					w.WriteHeader(http.StatusPartialContent)
				}
				if mode == "chunked" {
					w.(http.Flusher).Flush()
				}
				w.Write(body.Bytes()[:n])
			}))
			defer srv.Close()
			media := hls.MediaPlaylist{MediaURI: srv.URL, MapRange: &hls.ByteRange{Length: int64(header)}}
			for i := range 2 {
				media.Segments = append(media.Segments, hls.Segment{URI: srv.URL, ByteRange: &hls.ByteRange{Offset: int64(header + i*size), HasOffset: true, Length: int64(size)}})
			}
			dst := File{Path: filepath.Join(t.TempDir(), "song.m4a"), Overwrite: true}
			if err := os.WriteFile(dst.Path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := dst.save(t.Context(), func(out *os.File) error {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := openHLSByteStream(ctx, srv.Client(), media, nil)
				defer r.Close()
				return mp4.DecryptStream(ctx, r, out, func(int, bool) (mp4.SampleDecrypter, error) {
					return mp4.SampleDecrypterFunc(func([]byte, mp4.SampleEncryption) error { return nil }), nil
				}, mp4.StreamOptions{Mode: mp4.OutputPassthrough})
			})
			installed, readErr := os.ReadFile(dst.Path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if mode == "complete" {
				if err != nil || len(installed) <= header+size {
					t.Fatalf("full download failed: %d bytes, %v", len(installed), err)
				}
			} else if err == nil || string(installed) != "original" {
				t.Fatalf("committed a short file: %d bytes, %v", len(installed), err)
			}
		})
	}
}

func TestNativeChecksRequestedByteRange(t *testing.T) {
	for _, mode := range []string{"ok", "short", "extra", "invalid-total", "ignored"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=4-7" {
					t.Error("wrong range")
				}
				if mode == "ignored" {
					io.WriteString(w, "0000data")
					return
				}
				total := "8"
				if mode == "invalid-total" {
					total = "7"
				}
				w.Header().Set("Content-Range", "bytes 4-7/"+total)
				w.WriteHeader(206)
				w.(http.Flusher).Flush()
				switch mode {
				case "short":
					io.WriteString(w, "abc")
				case "extra":
					io.WriteString(w, "extra")
				default:
					io.WriteString(w, "data")
				}
			}))
			defer srv.Close()
			media := hls.MediaPlaylist{MediaURI: srv.URL, MapRange: &hls.ByteRange{Length: 4, Offset: 4, HasOffset: true}}
			var b bytes.Buffer
			err := streamHLS(t.Context(), srv.Client(), media, nil, &b)
			if (mode == "ok") != (err == nil) || mode == "ok" && b.String() != "data" {
				t.Fatalf("output=%q, err=%v", b.String(), err)
			}
		})
	}
}
