package cloudlibrary_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func TestHeldOrphanCleanupRunsEvenWhenCallerContextCanceled(t *testing.T) {
	t.Parallel()

	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	base := srv.server.URL

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "SGCourier/downloadRequests") {
			cancel()
			return nil, context.Canceled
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

	_, err = cl.Upload(ctx, cloudlibrary.UploadRequest{
		Audio: buildSyntheticM4A(t, bytes.Repeat([]byte{0x55}, 128), "mp4a", false),
		Metadata: cloudlibrary.UploadMetadata{
			Title: "Cancel Post Mebs", DurationMS: 10000, SampleRate: 44100, BitRateKbps: 256,
			Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var partial *cloudlibrary.PartialUploadError
	if !errors.As(err, &partial) {
		t.Fatalf("expected *PartialUploadError, got %T: %v", err, err)
	}
	if partial.CloudID != srv.cloudID || partial.AudioUploaded || !partial.CleanedUp || partial.CleanupErr != nil {
		t.Fatalf("PartialUploadError = %+v, want CloudID=%d AudioUploaded=false CleanedUp=true CleanupErr=nil", partial, srv.cloudID)
	}
	srv.mu.Lock()
	delLen := len(srv.lastDeleteDMAP)
	srv.mu.Unlock()
	if delLen == 0 {
		t.Fatal("expected mebr cleanup even when caller context was canceled")
	}
}

func TestHeldOrphanCleanupFailureSurfacesCleanupErrAndPreservesOriginalErr(t *testing.T) {
	t.Parallel()

	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	base := srv.server.URL

	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/WebObjects/MZDaap.woa/daap/databases/1/edit" {
			raw, _ := io.ReadAll(r.Body)
			if bytes.HasPrefix(raw, []byte("mebr")) {
				return cloudHTTPReply(500, nil), nil
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}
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
		Audio: buildSyntheticM4A(t, bytes.Repeat([]byte{0x66}, 128), "mp4a", false),
		Metadata: cloudlibrary.UploadMetadata{
			Title: "Cleanup Fail", DurationMS: 10000, SampleRate: 44100, BitRateKbps: 256,
			Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
		},
	})
	if !errors.Is(err, cloudlibrary.ErrUploadRejected) {
		t.Fatalf("err = %v, want ErrUploadRejected", err)
	}
	var pe *cloudlibrary.ProtocolError
	if !errors.As(err, &pe) || pe.HTTPStatus != 503 {
		t.Fatalf("ProtocolError = %+v, want HTTP 503", pe)
	}
	var partial *cloudlibrary.PartialUploadError
	if !errors.As(err, &partial) {
		t.Fatalf("expected *PartialUploadError, got %T: %v", err, err)
	}
	if partial.CloudID != srv.cloudID || partial.AudioUploaded || partial.CleanedUp || !errors.Is(partial.CleanupErr, cloudlibrary.ErrDAAPError) {
		t.Fatalf("PartialUploadError = %+v, want CleanedUp=false CleanupErr=ErrDAAPError", partial)
	}
}

func TestHeldPreMebsFailureNeverCleansUpOrWrapsPartial(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"check_4002", "mebs_500"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			srv := newMockCloudServer(t, false)
			_, sess, store := newAcceptanceClient(t, srv)
			base := srv.server.URL

			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if mode == "check_4002" && strings.HasSuffix(r.URL.Path, "checkCloudUpdateStatus") {
					b, _ := plist.MarshalXML(map[string]any{"status": int64(4002)})
					return cloudHTTPReply(200, b), nil
				}
				if mode == "mebs_500" && r.URL.Path == "/WebObjects/MZDaap.woa/daap/databases/1/edit" {
					raw, _ := io.ReadAll(r.Body)
					if bytes.HasPrefix(raw, []byte("mebs")) {
						return cloudHTTPReply(500, nil), nil
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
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
				Audio: buildSyntheticM4A(t, bytes.Repeat([]byte{0x77}, 128), "mp4a", false),
				Metadata: cloudlibrary.UploadMetadata{
					Title: "Pre Mebs Fail", DurationMS: 10000, SampleRate: 44100, BitRateKbps: 256,
					Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
				},
			})
			if err == nil {
				t.Fatal("expected error")
			}
			var partial *cloudlibrary.PartialUploadError
			if errors.As(err, &partial) {
				t.Fatalf("pre-mebs failure must not return *PartialUploadError: %+v", partial)
			}
			srv.mu.Lock()
			delLen := len(srv.lastDeleteDMAP)
			srv.mu.Unlock()
			if delLen != 0 {
				t.Fatalf("pre-mebs failure must not invoke mebr delete (got %d bytes)", delLen)
			}
		})
	}
}

func TestHeldListTracksDeltaMalformedMudlErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		mudl func(b *testDMAPBuf)
	}{
		{name: "wrong_child_tag", mudl: func(b *testDMAPBuf) { b.u32("xxxx", 123) }},
		{name: "bad_miid_len", mudl: func(b *testDMAPBuf) { b.tag("miid", []byte{1, 2}) }},
		{name: "truncated_child", mudl: func(b *testDMAPBuf) { b.b.Write([]byte("miid\x00\x00\x00\x04\x01")) }},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/WebObjects/MZDaap.woa/daap/login":
					var b testDMAPBuf
					b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 1) })
					_, _ = w.Write(b.bytes())
				case "/WebObjects/MZDaap.woa/daap/update":
					var b testDMAPBuf
					b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 10) })
					_, _ = w.Write(b.bytes())
				case "/WebObjects/MZDaap.woa/daap/databases/1/items":
					var b testDMAPBuf
					b.container("adbs", func(x *testDMAPBuf) {
						x.u32("mstt", 200)
						x.u8("muty", 1)
						x.container("mudl", tc.mudl)
					})
					_, _ = w.Write(b.bytes())
				}
			}))
			defer srv.Close()

			sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
			store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
			cl, _ := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{DAAPBase: srv.URL}))
			if _, err := cl.ListTracksDelta(t.Context(), 5); !errors.Is(err, cloudlibrary.ErrDAAPError) {
				t.Fatalf("malformed mudl(%s) err = %v, want ErrDAAPError", tc.name, err)
			}
		})
	}
}

func TestHeldConcurrentDeltaAndDeleteRace(t *testing.T) {
	t.Parallel()

	var rev atomic.Uint32
	rev.Store(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/WebObjects/MZDaap.woa/daap/login":
			var b testDMAPBuf
			b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 77) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/update":
			var b testDMAPBuf
			b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", rev.Load()) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/items":
			var b testDMAPBuf
			b.container("adbs", func(x *testDMAPBuf) {
				x.u32("mstt", 200)
				x.u8("muty", 1)
				x.container("mudl", func(y *testDMAPBuf) { y.u32("miid", 500) })
			})
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/edit":
			nr := rev.Add(1)
			var b testDMAPBuf
			b.container("mebp", func(x *testDMAPBuf) {
				x.u32("mstt", 200)
				x.u32("musr", nr)
				x.container("mlcl", func(y *testDMAPBuf) {
					y.container("mlit", func(z *testDMAPBuf) {
						z.u32("miid", 500)
						z.u32("mstt", 200)
					})
				})
			})
			_, _ = w.Write(b.bytes())
		}
	}))
	defer srv.Close()

	sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
	store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
	cl, err := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{DAAPBase: srv.URL}))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			d, err := cl.ListTracksDelta(t.Context(), 99)
			if err != nil {
				errs <- err
				return
			}
			if !d.IsDelta || len(d.DeletedIDs) != 1 || d.DeletedIDs[0] != 500 {
				errs <- errors.New("unexpected delta payload")
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := cl.DeleteTracks(t.Context(), []uint32{500}, cloudlibrary.DeleteEverywhere); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
