package cloudlibrary_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

type coldDAAPStore struct {
	*mockStoreRequester
	ready bool
}

func (s *coldDAAPStore) EnsureSAP(context.Context) (*account.SAPSession, error) {
	s.ready = true
	return nil, nil
}

func TestColdDAAPRequiresSAP(t *testing.T) {
	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	cold := &coldDAAPStore{mockStoreRequester: store}
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if !cold.ready {
			t.Errorf("missing SAP before %s", r.URL.Path)
		}
		cold.ready = false // require readiness again for the next request
		return srv.server.Client().Transport.RoundTrip(r)
	})}
	c, err := cloudlibrary.NewClient(cold, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{DAAPBase: srv.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ListTracks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EditTracks(t.Context(), []cloudlibrary.TrackEdit{{CloudID: 42, Title: new("song")}}); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareTrackStringBitRate(t *testing.T) {
	srv := newMockCloudServer(t, true)
	c, _, store := newAcceptanceClient(t, srv)
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := srv.server.Client().Transport.RoundTrip(r)
		if err != nil || !strings.Contains(r.URL.Path, "uploadResponses") {
			return resp, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		// Use a distinct value so the unmodified integer fixture cannot pass.
		body = bytes.Replace(body, []byte("<integer>256</integer>"), []byte("<string>192</string>"), 1)
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		return resp, nil
	})}
	var hookRate int
	res, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{
		Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "bitrate"},
		Transcode: func(_ context.Context, req cloudlibrary.TranscodeRequest) ([]byte, error) {
			hookRate = req.BitRateKbps
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ServerTargetBR != 192 || hookRate != 192 {
		t.Fatalf("result rate %d, transcode rate %d; want 192", res.ServerTargetBR, hookRate)
	}
}

func TestCloudGzipResponses(t *testing.T) {
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("%s does not advertise gzip", r.URL.Path)
		}
		resp, err := srv.server.Client().Transport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		z := gzip.NewWriter(&buf)
		if _, err := io.Copy(z, resp.Body); err != nil {
			return nil, err
		}
		if err := z.Close(); err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(&buf)
		resp.ContentLength = int64(buf.Len())
		// Some responses have only the gzip signature, without a header.
		if !strings.HasSuffix(r.URL.Path, "/login") && !strings.Contains(r.URL.Path, "SGCourier") {
			resp.Header.Set("Content-Encoding", "gzip")
		}
		return resp, nil
	})}
	res, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "gzip"}})
	if err != nil || res.UniversalID != srv.ulid {
		t.Fatalf("compressed flow: %+v %v", res, err)
	}
}

func TestCloudGzipRejectsInvalidEncoding(t *testing.T) {
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := srv.server.Client().Transport.RoundTrip(r)
		if err == nil {
			// A plain body with a gzip header must not silently pass through.
			resp.Header.Set("Content-Encoding", "GZip")
		}
		return resp, err
	})}
	if _, err := c.Bootstrap(t.Context()); !errors.Is(err, cloudlibrary.ErrProtocolError) {
		t.Errorf("enable: %v", err)
	}
	if _, err := c.DAAPSession(t.Context()); !errors.Is(err, cloudlibrary.ErrDAAPError) {
		t.Errorf("DAAP: %v", err)
	}
}

func TestCloudBagCheckRoute(t *testing.T) {
	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	base := srv.server.URL
	path := base + "/WebObjects/UCGovernor.woa/wa/"
	store.bag["cloud-library-update-request"] = path + "requestCloudLibraryUpdate"
	store.bag["cloud-library-update-check"] = path + "checkCloudUpdateStatus?from=bag"
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != srv.server.Listener.Addr().String() {
			return nil, fmt.Errorf("unexpected host %q", r.URL.Host)
		}
		if strings.HasSuffix(r.URL.Path, "checkCloudUpdateStatus") && r.URL.Query().Get("from") != "bag" {
			t.Error("ignored check bag URL")
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}
	c, err := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{EnableURL: base + "/commerce/music/cloudLibrary/enable", DAAPBase: base}),
		cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Upload(t.Context(), cloudlibrary.UploadRequest{Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "route"}})
	if err != nil || srv.checkAttempts != 2 {
		t.Fatalf("polling: %d attempts, %v", srv.checkAttempts, err)
	}
}

func TestCloudDesktopWire(t *testing.T) {
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	_, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{
		Audio: []byte("ID3"), Artwork: []byte("PNG"),
		Metadata: cloudlibrary.UploadMetadata{
			Title: "song title", Artist: "artist", Album: "album", AlbumArtist: "album artist", Genre: "pop",
			GaplessDelay: 2112, GaplessDrain: 960, GaplessDuration: 1 << 33, GaplessHeuristic: 7, NormalizedVol: 8,
			SampleRate: 44100, BitRateKbps: 320,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var downloads, responses int
	var sawUpdate, sawAdditional bool
	for _, call := range store.calls {
		if call.Headers["Content-Encoding"] != "gzip" {
			continue
		}
		r := httptest.NewRequest("POST", call.URL, bytes.NewReader(call.Body))
		r.Header.Set("Content-Encoding", "gzip")
		doc, err := plist.UnmarshalXMLDict(gunzipStrict(t, r))
		if err != nil {
			t.Fatal(err)
		}
		switch r.URL.Path {
		case "/updateLibrary/":
			sawUpdate = true
			track := doc["tracks"].([]any)[0].(map[string]any)
			for k, want := range map[string]any{
				"item-name": "song title", "artist-name": "artist", "playlist-name": "album", "playlist-artist-name": "album artist",
				"genre-name": "pop", "size": int64(3), "kind": "song", "gapless-encoding-delay": int64(2112),
				"gapless-encoding-drain": int64(960), "gappless-encoding-drain": int64(960), "gapless-duration": int64(1 << 33),
				"gapless-heuristic": int64(7), "normalized-volume": int64(8), "item-checked": true, "valid-fields": int64(255),
				"album-rating-status": int64(32), "is-ams-video": false, "is-playlist-only": false, "bookmarkable": false,
				"use-work-name-as-display-name": false, "show-composer-as-artist": false, "part-of-gapless-album": false,
				"cddb-track-number": int64(1), "parent-dir": "album", "grandparent-dir": "album artist",
			} {
				if track[k] != want {
					t.Errorf("%s = %v, want %v", k, track[k], want)
				}
			}
			for _, k := range []string{"name", "artist", "album", "album-artist", "genre", "file-size", "media-kind", "gapless-delay", "gapless-drain", "album-id"} {
				if _, ok := track[k]; ok {
					t.Errorf("unexpected track key %s", k)
				}
			}
		case "/getLibraryUpdateResponse/":
			sawAdditional = true
			if doc["update-id"] != nil || doc["session-id"] != nil || doc["cuid"] != srv.cuid {
				t.Errorf("unexpected additional-fields request: %v", doc)
			}
		case "/SGCourier/downloadRequests/":
			if downloads >= 2 || doc["work-in-progress"] != false || doc["sequence-id"] != int64(downloads) || doc["match-state"] != []int64{12, 5}[downloads] {
				t.Errorf("download %d: %v", downloads, doc)
			}
			downloads++
		case "/SGCourier/uploadResponses/":
			act := doc["payload"].([]any)[0].(map[string]any)["actions"].([]any)[0].(map[string]any)
			name := act["action"].(string)
			state := int64(13)
			if name == "prepare-track" || name == "upload-track" {
				state = 5
			}
			if doc["match-state"] != state || doc["work-in-progress"] != false || doc["sequence-id"] != nil {
				t.Errorf("%s: wrong state, WIP or sequence", name)
			}
			if name != "get-fingerprint" && name != "prepare-fingerprint" && act["status"] != nil {
				t.Errorf("%s: unexpected top-level status", name)
			}
			if name == "prepare-fingerprint" && act["status"] != int64(0) {
				t.Error("missing prepare-fingerprint status")
			}
			if name == "upload-fingerprint" && act["upload-seconds"] != int64(1) {
				t.Errorf("fingerprint seconds: %v", act)
			}
			if name == "upload-track" {
				for _, raw := range act["assets"].(map[string]any) {
					asset := raw.(map[string]any)
					if len(asset) != 2 || asset["upload-seconds"] != int64(1) || asset["response-code"] != int64(200) {
						t.Errorf("bad upload asset: %v", asset)
					}
				}
			}
			responses++
		}
	}
	if !sawUpdate || !sawAdditional {
		t.Fatalf("missing update (%t) or additional fields (%t) request", sawUpdate, sawAdditional)
	}
	if downloads != 2 || responses != 6 {
		t.Fatalf("unexpected courier flow: %d/%d", downloads, responses)
	}
	nodes, err := parseTestDMAP(srv.lastEditDMAP)
	if err != nil {
		t.Fatal(err)
	}
	item := nodes[0].find("mlcl").find("mlit")
	for tag, want := range map[string][]byte{
		"aeGH": binary.BigEndian.AppendUint32(nil, 7), "aeGD": binary.BigEndian.AppendUint32(nil, 960),
		"aeGU": binary.BigEndian.AppendUint64(nil, 1<<33), "aeGR": make([]byte, 8), "aeGE": binary.BigEndian.AppendUint32(nil, 2112),
	} {
		if got := item.find(tag); got == nil || !bytes.Equal(got.Raw, want) {
			t.Errorf("%s = %v, want %x", tag, got, want)
		}
	}
	if item.find("asbr") != nil || item.find("assr") != nil {
		t.Error("mebs sent read-only bitrate/sample rate")
	}
}

func TestCloudNoOpRevision(t *testing.T) {
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	rev := srv.daapRev
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/edit") {
			return srv.server.Client().Transport.RoundTrip(r)
		}
		var resp testDMAPBuf
		resp.container("mebp", func(b *testDMAPBuf) {
			b.u32("mstt", 200)
			b.u32("musr", rev)
			b.container("mlcl", func(l *testDMAPBuf) {
				l.container("mlit", func(i *testDMAPBuf) { i.u32("miid", 42); i.u32("mstt", 200) })
			})
		})
		return cloudHTTPReply(200, resp.bytes()), nil
	})}
	edits := []cloudlibrary.TrackEdit{{CloudID: 42, Title: new("unchanged")}}
	if got, err := c.EditTracks(t.Context(), edits); err != nil || got != rev {
		t.Errorf("no-op: %d %v", got, err)
	}
	rev--
	if _, err := c.EditTracks(t.Context(), edits); !errors.Is(err, cloudlibrary.ErrDAAPError) {
		t.Errorf("stale revision: %v", err)
	}
}
