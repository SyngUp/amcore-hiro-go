package cloudlibrary_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
)

func TestListTracksDeltaParsesTracksAndDeletedIDs(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		seenBodies []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/WebObjects/MZDaap.woa/daap/login":
			var b testDMAPBuf
			b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 5101) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/update":
			var b testDMAPBuf
			b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 20000327) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/items":
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			seenBodies = append(seenBodies, body)
			vals, _ := url.ParseQuery(body)
			var b testDMAPBuf
			if vals.Get("delta") == "20000322" {
				b.container("adbs", func(x *testDMAPBuf) {
					x.u32("mstt", 200)
					x.u8("muty", 1)
					x.container("mlcl", func(y *testDMAPBuf) {
						y.container("mlit", func(z *testDMAPBuf) {
							z.u32("miid", 10042)
							z.str("ulid", "i.DELTA042")
							z.str("minm", "Delta Song")
							z.u8("aeCM", 3)
							z.u8("mavl", 1)
						})
					})
					x.container("mudl", func(y *testDMAPBuf) {
						y.u32("miid", 9001)
						y.u32("miid", 9002)
					})
				})
			} else {
				b.container("adbs", func(x *testDMAPBuf) {
					x.u32("mstt", 200)
					x.u8("muty", 0)
					x.container("mlcl", func(y *testDMAPBuf) {
						y.container("mlit", func(z *testDMAPBuf) {
							z.u32("miid", 10042)
							z.str("ulid", "i.DELTA042")
							z.str("minm", "Delta Song")
							z.u8("aeCM", 3)
							z.u8("mavl", 1)
						})
					})
				})
			}
			_, _ = w.Write(b.bytes())
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
	store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
	cl, err := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{DAAPBase: srv.URL}))
	if err != nil {
		t.Fatal(err)
	}

	delta, err := cl.ListTracksDelta(t.Context(), 20000322)
	if err != nil {
		t.Fatalf("ListTracksDelta(20000322): %v", err)
	}
	if !delta.IsDelta || delta.Revision != 20000327 {
		t.Fatalf("delta meta = (IsDelta=%v, Revision=%d), want (true, 20000327)", delta.IsDelta, delta.Revision)
	}
	if len(delta.Tracks) != 1 || delta.Tracks[0].CloudID != 10042 || delta.Tracks[0].UniversalID != "i.DELTA042" {
		t.Fatalf("delta tracks = %+v", delta.Tracks)
	}
	if !reflect.DeepEqual(delta.DeletedIDs, []uint32{9001, 9002}) {
		t.Fatalf("delta deleted IDs = %v, want [9001 9002]", delta.DeletedIDs)
	}

	full, err := cl.ListTracksDelta(t.Context(), 0)
	if err != nil {
		t.Fatalf("ListTracksDelta(0): %v", err)
	}
	if full.IsDelta || len(full.Tracks) != 1 || len(full.DeletedIDs) != 0 {
		t.Fatalf("full delta = %+v", full)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenBodies) != 2 {
		t.Fatalf("items requests = %d, want 2", len(seenBodies))
	}
	if !strings.Contains(seenBodies[0], "delta=20000322") {
		t.Fatalf("delta request body = %q, want delta=20000322", seenBodies[0])
	}
	if strings.Contains(seenBodies[1], "delta=") {
		t.Fatalf("full request body = %q, must omit delta=", seenBodies[1])
	}
}

func TestUploadUsesDeltaRefreshAndFallsBackToFullList(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		deltaOmitsUpload bool
		wantItemsCalls   int
	}{
		{name: "delta_hit_avoids_full_list", deltaOmitsUpload: false, wantItemsCalls: 1},
		{name: "delta_miss_falls_back_to_full_list", deltaOmitsUpload: true, wantItemsCalls: 2},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newMockCloudServer(t, false)
			_, sess, store := newAcceptanceClient(t, srv)
			base := srv.server.URL

			var (
				mu          sync.Mutex
				itemsBodies []string
			)
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/WebObjects/MZDaap.woa/daap/databases/1/items" {
					return srv.server.Client().Transport.RoundTrip(r)
				}
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				mu.Lock()
				itemsBodies = append(itemsBodies, body)
				mu.Unlock()
				vals, _ := url.ParseQuery(body)
				isDeltaReq := vals.Get("delta") != ""
				var b testDMAPBuf
				b.container("adbs", func(x *testDMAPBuf) {
					x.u32("mstt", 200)
					if isDeltaReq {
						x.u8("muty", 1)
					} else {
						x.u8("muty", 0)
					}
					x.container("mlcl", func(y *testDMAPBuf) {
						if isDeltaReq && tc.deltaOmitsUpload {
							return
						}
						y.container("mlit", func(z *testDMAPBuf) {
							z.u32("miid", srv.cloudID)
							z.str("ulid", srv.ulid)
							z.u8("aeCM", 3)
							z.u8("mavl", 1)
						})
					})
				})
				return cloudHTTPReply(200, b.bytes()), nil
			})}

			cl, err := cloudlibrary.NewClient(store, sess,
				cloudlibrary.WithHTTPClient(srv.server.Client()),
				cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
					EnableURL:      base + "/commerce/music/cloudLibrary/enable",
					UCGovernorBase: base,
					DAAPBase:       base,
				}),
				cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
			)
			if err != nil {
				t.Fatal(err)
			}

			res, err := cl.Upload(t.Context(), cloudlibrary.UploadRequest{
				Audio: buildSyntheticM4A(t, bytes.Repeat([]byte{0x22}, 128), "mp4a", false),
				Metadata: cloudlibrary.UploadMetadata{
					Title: "Delta Upload", DurationMS: 10000, SampleRate: 44100, BitRateKbps: 256,
					Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
				},
			})
			if err != nil {
				t.Fatalf("Upload: %v", err)
			}
			if res.UniversalID != srv.ulid || res.CloudID != srv.cloudID {
				t.Fatalf("result = %+v", res)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(itemsBodies) != tc.wantItemsCalls {
				t.Fatalf("items calls = %d (%v), want %d", len(itemsBodies), itemsBodies, tc.wantItemsCalls)
			}
			if !strings.Contains(itemsBodies[0], "delta=20000100") {
				t.Fatalf("first items call = %q, want delta=20000100 (pre-upload revision)", itemsBodies[0])
			}
			if tc.deltaOmitsUpload && strings.Contains(itemsBodies[1], "delta=") {
				t.Fatalf("fallback items call = %q, must omit delta=", itemsBodies[1])
			}
		})
	}
}

func TestUploadOrphanCleanupOnMidUploadFailure(t *testing.T) {
	t.Parallel()

	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	base := srv.server.URL

	blob := &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		_, _ = io.ReadAll(r.Body)
		return cloudHTTPReply(503, nil), nil
	})}
	cl, err := cloudlibrary.NewClient(store, sess,
		cloudlibrary.WithHTTPClient(blob),
		cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
			EnableURL:      base + "/commerce/music/cloudLibrary/enable",
			UCGovernorBase: base,
			DAAPBase:       base,
		}),
		cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = cl.Upload(t.Context(), cloudlibrary.UploadRequest{
		Audio: buildSyntheticM4A(t, bytes.Repeat([]byte{0x33}, 128), "mp4a", false),
		Metadata: cloudlibrary.UploadMetadata{
			Title: "Fail Mid Upload", DurationMS: 10000, SampleRate: 44100, BitRateKbps: 256,
			Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
		},
	})
	if err == nil {
		t.Fatal("Upload succeeded, want error")
	}
	if !errors.Is(err, cloudlibrary.ErrUploadRejected) {
		t.Fatalf("err = %v, want ErrUploadRejected via Unwrap", err)
	}
	var pe *cloudlibrary.ProtocolError
	if !errors.As(err, &pe) || pe.HTTPStatus != 503 {
		t.Fatalf("ProtocolError = %+v, want HTTP 503", pe)
	}
	var partial *cloudlibrary.PartialUploadError
	if !errors.As(err, &partial) {
		t.Fatalf("expected *PartialUploadError, got %T: %v", err, err)
	}
	if partial.CloudID != srv.cloudID || partial.AudioUploaded || !partial.CleanedUp || partial.CleanupErr != nil {
		t.Fatalf("PartialUploadError = %+v, want CloudID=%d AudioUploaded=false CleanedUp=true CleanupErr=nil", partial, srv.cloudID)
	}

	srv.mu.Lock()
	delRaw := append([]byte(nil), srv.lastDeleteDMAP...)
	srv.mu.Unlock()
	if len(delRaw) == 0 {
		t.Fatal("expected automatic mebr delete after post-mebs upload failure")
	}
	nodes, err := parseTestDMAP(delRaw)
	if err != nil || len(nodes) != 1 || nodes[0].Tag != "mebr" {
		t.Fatalf("delete DMAP = %+v err=%v", nodes, err)
	}
	if ajDM := nodes[0].find("ajDM"); ajDM == nil || ajDM.u32() != 0 {
		t.Fatalf("expected DeleteEverywhere (ajDM=0), got %+v", ajDM)
	}
	mida := nodes[0].find("mida")
	if mida == nil || len(mida.Children) != 1 || mida.Children[0].u32() != srv.cloudID {
		t.Fatalf("expected cleanup of cloudID=%d, got %+v", srv.cloudID, mida)
	}
}

func TestUploadPreservesTrackWhenPostCompleteRefreshFails(t *testing.T) {
	t.Parallel()

	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	base := srv.server.URL

	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/WebObjects/MZDaap.woa/daap/databases/1/items" {
			return cloudHTTPReply(502, nil), nil
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}

	cl, err := cloudlibrary.NewClient(store, sess,
		cloudlibrary.WithHTTPClient(srv.server.Client()),
		cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
			EnableURL:      base + "/commerce/music/cloudLibrary/enable",
			UCGovernorBase: base,
			DAAPBase:       base,
		}),
		cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = cl.Upload(t.Context(), cloudlibrary.UploadRequest{
		Audio: buildSyntheticM4A(t, bytes.Repeat([]byte{0x44}, 128), "mp4a", false),
		Metadata: cloudlibrary.UploadMetadata{
			Title: "Post Complete Refresh Fail", DurationMS: 10000, SampleRate: 44100, BitRateKbps: 256,
			Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
		},
	})
	if !errors.Is(err, cloudlibrary.ErrDAAPError) {
		t.Fatalf("err = %v, want ErrDAAPError", err)
	}
	var partial *cloudlibrary.PartialUploadError
	if !errors.As(err, &partial) {
		t.Fatalf("expected *PartialUploadError, got %T: %v", err, err)
	}
	if partial.CloudID != srv.cloudID || !partial.AudioUploaded || partial.CleanedUp {
		t.Fatalf("PartialUploadError = %+v, want CloudID=%d AudioUploaded=true CleanedUp=false", partial, srv.cloudID)
	}

	srv.mu.Lock()
	delLen := len(srv.lastDeleteDMAP)
	srv.mu.Unlock()
	if delLen != 0 {
		t.Fatalf("must NOT delete uploaded track when failure occurs after SGCourier all-work-completed (delete bytes=%d)", delLen)
	}
}
