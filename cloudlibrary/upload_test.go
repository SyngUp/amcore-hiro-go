package cloudlibrary_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func plistReply(t *testing.T, doc map[string]any) *http.Response {
	t.Helper()
	b, err := plist.MarshalXML(doc)
	if err != nil {
		t.Fatal(err)
	}
	return cloudHTTPReply(200, b)
}

func TestCloudValidationBeforeNetwork(t *testing.T) {
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	for _, r := range []cloudlibrary.UploadRequest{
		{Metadata: cloudlibrary.UploadMetadata{Title: "empty"}},
		{Audio: []byte("audio")},
		{Audio: []byte("fLaC"), Metadata: cloudlibrary.UploadMetadata{Title: "invalid padding"}, StrictAppleMP4Padding: true},
	} {
		if _, err := c.Upload(t.Context(), r); !errors.Is(err, cloudlibrary.ErrInvalidRequest) {
			t.Errorf("invalid request: %v", err)
		}
	}
	if _, err := c.DeleteTracks(t.Context(), []uint32{1, 0}, cloudlibrary.DeleteEverywhere); !errors.Is(err, cloudlibrary.ErrInvalidRequest) {
		t.Error(err)
	}
	if _, err := c.EditTracks(t.Context(), []cloudlibrary.TrackEdit{{CloudID: 1}, {}}); !errors.Is(err, cloudlibrary.ErrInvalidRequest) {
		t.Error(err)
	}
	if len(store.calls) != 0 {
		t.Fatalf("invalid request made %d store calls", len(store.calls))
	}
}

func TestConcurrentUploadCookiesAndRejection(t *testing.T) {
	srv := newMockCloudServer(t, false)
	c, sess, store := newAcceptanceClient(t, srv)
	var issued, checked atomic.Int32
	both := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Content-Encoding") != "gzip" {
			return srv.server.Client().Transport.RoundTrip(r)
		}
		if r.UserAgent() != cloudlibrary.DefaultDesktopUserAgent || r.Header.Get("X-Apple-Store-Front") != "143462-1,42 t:musicstore1" {
			t.Errorf("wrong desktop identity: %v", r.Header)
		}
		doc, err := plist.UnmarshalXMLDict(gunzipStrict(t, r))
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "requestCloudLibraryUpdate"):
			id := fmt.Sprintf("00Af%d", issued.Add(1))
			res := plistReply(t, map[string]any{"status": 0, "update-id": id, "url": srv.server.URL + "/updateLibrary/" + id, "cuid": "new" + id})
			res.Header.Set("Set-Cookie", "dcloc="+id+"; Path=/")
			return res, nil
		case strings.HasPrefix(r.URL.Path, "/updateLibrary/"):
			if checked.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			tr := doc["tracks"].([]any)[0].(map[string]any)
			if tr["format"] != "flac" || tr["audio-codec"] != int64(cloudlibrary.CodecFLAC) {
				t.Errorf("FLAC metadata: %v", tr)
			}
			return plistReply(t, map[string]any{"status": 0}), nil
		case strings.HasSuffix(r.URL.Path, "checkCloudUpdateStatus"):
			id, _ := doc["update-id"].(string)
			if !strings.HasPrefix(id, "00Af") || r.Header.Get("Cookie") != "dcloc="+id || r.Header.Get("X-Apple-Cuid") != "new"+id {
				t.Errorf("lost isolation for %s: %v", id, r.Header)
			}
			return plistReply(t, map[string]any{"status": 4002}), nil
		}
		return nil, fmt.Errorf("unexpected URL %v", r.URL)
	})}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, err := c.Upload(ctx, cloudlibrary.UploadRequest{Audio: []byte("fLaCdemo"), Metadata: cloudlibrary.UploadMetadata{Title: "test"}})
			var pe *cloudlibrary.ProtocolError
			if !errors.Is(err, cloudlibrary.ErrUploadRejected) || !errors.As(err, &pe) || pe.Code != 4002 || pe.Op != "checkCloudUpdateStatus" {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
	wg.Wait()
	if checked.Load() != 2 || len(sess.Cookies.All()) != 0 {
		t.Errorf("checked %d, caller cookies %v", checked.Load(), sess.Cookies.All())
	}
}

func TestMultipartAndTypedResponseData(t *testing.T) {
	for _, status := range []int{201, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := newMockCloudServer(t, true)
			_, sess, store := newAcceptanceClient(t, srv)
			base := srv.server.URL
			blob := &http.Client{}
			blob.Jar, _ = cookiejar.New(nil)
			u, _ := url.Parse(base)
			blob.Jar.SetCookies(u, []*http.Cookie{{Name: "secret", Value: "private"}})
			var parts []string
			blob.Transport = cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "PUT" || r.Header.Get("Cookie") != "" || r.Header.Get("Date") == "" || r.Header.Get("Content-Type") != "audio/x-m4a" || r.ContentLength != 3 {
					t.Errorf("bad blob request: %s %v length %d", r.Method, r.Header, r.ContentLength)
				}
				data, _ := io.ReadAll(r.Body)
				parts = append(parts, string(data))
				return cloudHTTPReply(status, nil), nil
			})
			respData := map[string]any{"step": int64(2), "isFinal": true, "numeric": "001"}
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if !strings.Contains(r.URL.Path, "SGCourier") {
					return srv.server.Client().Transport.RoundTrip(r)
				}
				if strings.Contains(r.URL.Path, "downloadRequests") {
					return srv.server.Client().Transport.RoundTrip(r)
				}
				doc, err := plist.UnmarshalXMLDict(gunzipStrict(t, r))
				if err != nil {
					return nil, err
				}
				act := doc["payload"].([]any)[0].(map[string]any)["actions"].([]any)[0].(map[string]any)
				if act["action"] == "hash-track" {
					if act["response-data"].(map[string]any)["numProcessed"] != "1" || act["assets"].(map[string]any)["audio"].(map[string]any)["hash-value"] != sha256HexUpper([]byte("abcdef")) {
						t.Errorf("hash action: %v", act)
					}
					var ops []any
					for _, off := range []int{3, 0} {
						ops = append(ops, map[string]any{
							"method": "PUT", "endpoint": base + "/part",
							"content":         map[string]any{"type": "byterange", "length": 3, "offset": off},
							"requiredHeaders": []any{map[string]any{"key": "Date", "clientGenerated": true}, map[string]any{"key": "Content-Type", "value": "audio/x-m4a"}},
						})
					}
					action := map[string]any{"action": "upload-track", "response-data": respData, "assets": map[string]any{"audio": map[string]any{"upload-info": map[string]any{"operations": ops}}}}
					return plistReply(t, map[string]any{"status": 0, "payload": []any{map[string]any{"cloud-id": srv.cloudID, "actions": []any{action}}}}), nil
				}
				if !reflect.DeepEqual(act["response-data"], respData) || act["assets"].(map[string]any)["audio"].(map[string]any)["response-code"] != int64(status) {
					t.Errorf("upload response: %v", act)
				}
				srv.mu.Lock()
				srv.courierStage = 5
				srv.mu.Unlock()
				return plistReply(t, map[string]any{"status": 0}), nil
			})}
			c, err := cloudlibrary.NewClient(store, sess, cloudlibrary.WithHTTPClient(blob),
				cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{EnableURL: base + "/commerce/music/cloudLibrary/enable", DAAPBase: base, UCGovernorBase: base}),
				cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }))
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{Audio: []byte("abcdef"), Metadata: cloudlibrary.UploadMetadata{Title: "song"}})
			if status == 503 {
				var pe *cloudlibrary.ProtocolError
				if !errors.As(err, &pe) || pe.HTTPStatus != 503 || len(parts) != 1 {
					t.Fatalf("failed PUT: %v %v", err, parts)
				}
			} else if err != nil || res.UploadedBytes != 6 || strings.Join(parts, ",") != "def,abc" {
				t.Fatalf("multipart: %+v %v parts=%v", res, err, parts)
			}
		})
	}
}

func TestTranscodeBeforeStrictPadding(t *testing.T) {
	srv := newMockCloudServer(t, true)
	c, _, _ := newAcceptanceClient(t, srv)
	audio := buildSyntheticM4A(t, []byte("original"), "alac", true)
	final := buildSyntheticM4A(t, []byte("encoded"), "mp4a", true)
	_, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{
		Audio: audio, StrictAppleMP4Padding: true, Metadata: cloudlibrary.UploadMetadata{Title: "test", DurationMS: 1000},
		Transcode: func(_ context.Context, req cloudlibrary.TranscodeRequest) ([]byte, error) {
			if req.Metadata.AudioCodec != cloudlibrary.CodecALAC || !bytes.Equal(req.Source, audio) {
				t.Errorf("transcode received wrong input")
			}
			return final, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := cloudlibrary.PadAppleStrictMP4(final, 1024, 0, 44100)
	if err != nil || !bytes.Equal(srv.uploadedAudio, want) {
		t.Fatalf("wrong padded payload: %v", err)
	}
}

func TestUploadBoundsAndCancellation(t *testing.T) {
	for _, scenario := range []string{"poll limit", "cancel wait", "round limit", "complete error"} {
		t.Run(scenario, func(t *testing.T) {
			srv := newMockCloudServer(t, false)
			_, sess, store := newAcceptanceClient(t, srv)
			base := srv.server.URL
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var sleeps []time.Duration
			var rounds int
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "SGCourier") {
					rounds++
					if scenario == "complete error" {
						action := map[string]any{"action": "complete", "error": 4020}
						return plistReply(t, map[string]any{"status": 0, "payload": []any{map[string]any{"cloud-id": srv.cloudID, "actions": []any{action}}}}), nil
					}
					return plistReply(t, map[string]any{"status": 0, "retry-in-ms": 7}), nil
				}
				return srv.server.Client().Transport.RoundTrip(r)
			})}
			opts := []cloudlibrary.Option{
				cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{EnableURL: base + "/commerce/music/cloudLibrary/enable", DAAPBase: base, UCGovernorBase: base}),
				cloudlibrary.WithMaxCourierRounds(2),
				cloudlibrary.WithSleepFunc(func(ctx context.Context, d time.Duration) error {
					sleeps = append(sleeps, d)
					if scenario == "cancel wait" {
						cancel()
					}
					return ctx.Err()
				}),
			}
			if scenario == "poll limit" {
				opts = append(opts, cloudlibrary.WithMaxPollAttempts(1))
			}
			c, err := cloudlibrary.NewClient(store, sess, opts...)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Upload(ctx, cloudlibrary.UploadRequest{Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "test"}})
			switch scenario {
			case "poll limit":
				if !errors.Is(err, cloudlibrary.ErrProtocolError) || srv.checkAttempts != 1 || rounds != 0 || len(sleeps) != 1 {
					t.Errorf("poll: %v, waits %v", err, sleeps)
				}
			case "cancel wait":
				if !errors.Is(err, context.Canceled) || srv.checkAttempts != 0 {
					t.Errorf("cancel: %v, polls %d", err, srv.checkAttempts)
				}
			case "round limit":
				if !errors.Is(err, cloudlibrary.ErrProtocolError) || rounds != 2 || !reflect.DeepEqual(sleeps, []time.Duration{50 * time.Millisecond, 25 * time.Millisecond, 7 * time.Millisecond}) {
					t.Errorf("rounds %d: %v, waits %v", rounds, err, sleeps)
				}
			case "complete error":
				var pe *cloudlibrary.ProtocolError
				if !errors.Is(err, cloudlibrary.ErrUploadRejected) || !errors.As(err, &pe) || pe.Code != 4020 || rounds != 1 {
					t.Errorf("complete: %v, rounds %d", err, rounds)
				}
			}
			var partial *cloudlibrary.PartialUploadError
			if rounds == 0 {
				if errors.As(err, &partial) || len(srv.lastDeleteDMAP) > 0 {
					t.Fatalf("cleanup before metadata commit: %v", err)
				}
			} else if !errors.As(err, &partial) || partial.AudioUploaded || !partial.CleanedUp || len(srv.lastDeleteDMAP) == 0 {
				t.Fatalf("missing cleanup on courier failure: %v", err)
			}
		})
	}
}

func TestUploadCompletionPreventsCleanupOnCourierError(t *testing.T) {
	t.Parallel()
	for name, reply := range map[string]map[string]any{
		"status": {"status": 4020, "all-work-completed": true},
		"action": {
			"status": 0, "all-work-completed": true,
			"payload": []any{map[string]any{"actions": []any{map[string]any{"action": "complete", "error": 4020}}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newMockCloudServer(t, false)
			c, _, store := newAcceptanceClient(t, srv)
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "SGCourier") {
					return plistReply(t, reply), nil
				}
				return srv.server.Client().Transport.RoundTrip(r)
			})}
			_, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "test"}})
			var partial *cloudlibrary.PartialUploadError
			if !errors.Is(err, cloudlibrary.ErrUploadRejected) || !errors.As(err, &partial) || !partial.AudioUploaded || len(srv.lastDeleteDMAP) != 0 {
				t.Fatalf("expected rejection without cleanup, got %v", err)
			}
		})
	}
}

func TestUploadRejectedMetadataIsNotDeleted(t *testing.T) {
	t.Parallel()
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	var edits int
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/edit") {
			edits++
			return cloudHTTPReply(403, nil), nil
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}
	_, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "test"}})
	var partial *cloudlibrary.PartialUploadError
	if edits != 1 || !errors.Is(err, cloudlibrary.ErrDAAPError) || errors.As(err, &partial) {
		t.Fatalf("edits=%d, error=%T %v", edits, err, err)
	}
}

func TestUploadCleanupAfterPrepareFailure(t *testing.T) {
	t.Parallel()
	transcodeErr := errors.New("transcode failed")
	for _, tc := range []struct {
		name        string
		cause       error
		failCleanup bool
	}{
		{"canceled", context.Canceled, false},
		{"transcode and cleanup failed", transcodeErr, true},
		{"invalid transcoded MP4", cloudlibrary.ErrInvalidRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newMockCloudServer(t, true)
			c, _, store := newAcceptanceClient(t, srv)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var edits int
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/edit") {
					edits++
					if edits == 2 {
						if _, ok := r.Context().Deadline(); !ok || r.Context().Err() != nil {
							t.Error("cleanup needs its own live, bounded context")
						}
						if !strings.Contains(r.Header.Get("Cookie"), "dcloc=MR22") {
							t.Error("cleanup lost the upload's routing cookie")
						}
						if tc.failCleanup {
							return cloudHTTPReply(503, nil), nil
						}
					}
				}
				return srv.server.Client().Transport.RoundTrip(r)
			})}
			_, err := c.Upload(ctx, cloudlibrary.UploadRequest{
				Audio:    buildSyntheticM4A(t, []byte("original"), "alac", true),
				Metadata: cloudlibrary.UploadMetadata{Title: "test"}, StrictAppleMP4Padding: true,
				Transcode: func(ctx context.Context, _ cloudlibrary.TranscodeRequest) ([]byte, error) {
					switch tc.cause {
					case context.Canceled:
						cancel()
						return nil, ctx.Err()
					case transcodeErr:
						return nil, transcodeErr
					default:
						return []byte("invalid"), nil
					}
				},
			})
			var partial *cloudlibrary.PartialUploadError
			if !errors.As(err, &partial) || !errors.Is(err, tc.cause) || edits != 2 || partial.CloudID != srv.cloudID || partial.AudioUploaded {
				t.Fatalf("edits=%d, error=%T %v", edits, err, err)
			}
			if tc.failCleanup {
				if partial.CleanedUp || !errors.Is(partial.CleanupErr, cloudlibrary.ErrDAAPError) || errors.Is(err, cloudlibrary.ErrDAAPError) {
					t.Fatalf("cleanup error must be separate from upload cause: %v", partial)
				}
			} else if !partial.CleanedUp || partial.CleanupErr != nil {
				t.Fatalf("cleanup failed: %v", partial)
			}
		})
	}
}

func TestUploadMissingAfterCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		muty      uint8
		wantReads int
	}{
		{"server sent full list", 0, 1},
		{"delta then one fallback", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newMockCloudServer(t, false)
			c, _, store := newAcceptanceClient(t, srv)
			var reads int
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/items") {
					reads++
					if reads > tc.wantReads {
						return cloudHTTPReply(500, nil), nil
					}
					var body testDMAPBuf
					body.container("adbs", func(b *testDMAPBuf) {
						b.u32("mstt", 200)
						b.u8("muty", tc.muty)
					})
					return cloudHTTPReply(200, body.bytes()), nil
				}
				return srv.server.Client().Transport.RoundTrip(r)
			})}
			_, err := c.Upload(t.Context(), cloudlibrary.UploadRequest{Audio: []byte("ID3"), Metadata: cloudlibrary.UploadMetadata{Title: "test"}})
			var partial *cloudlibrary.PartialUploadError
			if !errors.As(err, &partial) || !errors.Is(err, cloudlibrary.ErrProtocolError) || !partial.AudioUploaded || partial.CleanedUp || partial.CleanupErr != nil {
				t.Fatalf("error=%T %v", err, err)
			}
			if reads != tc.wantReads || len(srv.lastDeleteDMAP) != 0 {
				t.Fatalf("reads=%d, delete=%x", reads, srv.lastDeleteDMAP)
			}
		})
	}
}
