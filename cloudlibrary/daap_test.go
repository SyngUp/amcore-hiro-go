package cloudlibrary_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

type cloudTestTransport func(*http.Request) (*http.Response, error)

func (f cloudTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func cloudHTTPReply(code int, b []byte) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b))}
}

func TestConcurrentBootstrapSnapshot(t *testing.T) {
	srv := newMockCloudServer(t, false)
	_, sess, store := newAcceptanceClient(t, srv)
	base := srv.server.URL
	sess.Cookies.UpdateFromHeaders(base, http.Header{"Set-Cookie": {"seed=before; Path=/"}})
	store.bag["cloud-add-computer"] = base + "/enable"
	store.profile = &account.DeviceProfile{GUID: "fallback"}
	enable, _ := plist.MarshalXML(map[string]any{
		"cloud-info": map[string]any{"cuid": "id", "troveid": "trove"},
		"cookies":    map[string]any{"frombody": map[string]any{"value": "yes"}},
	})
	var calls atomic.Int32
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/enable" {
			calls.Add(1)
			b, _ := io.ReadAll(r.Body)
			doc, err := plist.UnmarshalXMLDict(b)
			if err != nil || doc["guid"] != "fallback" || r.Header.Get("Cookie") != "seed=before" || r.Header.Get("X-Apple-ActionSignature") != "" {
				t.Errorf("enable: %v %v %v", doc, r.Header, err)
			}
			return cloudHTTPReply(200, enable), nil
		}
		if !strings.Contains(r.Header.Get("Cookie"), "frombody=yes") || r.Header.Get("X-Apple-Cuid") != "id" || r.Header.Get("X-Apple-Store-Front") != "143462-1,31" {
			t.Errorf("DAAP did not use bootstrapped session: %v", r.Header)
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}
	c, err := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{DAAPBase: base}))
	if err != nil {
		t.Fatal(err)
	}
	sess.Storefront = "changed"
	sess.Cookies.UpdateFromHeaders(base, http.Header{"Set-Cookie": {"seed=after; Path=/"}})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if id, err := c.Bootstrap(t.Context()); err != nil || id.TroveID != "trove" {
				t.Errorf("bootstrap: %v %v", id, err)
			}
		})
	}
	wg.Wait()
	if _, err := c.DAAPSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || sess.Cookies.HeaderFor(base) != "seed=after" {
		t.Fatalf("calls=%d cookies=%v", calls.Load(), sess.Cookies.All())
	}
}

func TestConcurrentDAAPRevisions(t *testing.T) {
	srv := newMockCloudServer(t, false)
	want := srv.daapRev
	c, _, store := newAcceptanceClient(t, srv)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				_, err = c.DeleteTracks(t.Context(), []uint32{42}, cloudlibrary.DeleteHonorUserSetting)
			} else {
				_, err = c.EditTracks(t.Context(), []cloudlibrary.TrackEdit{{CloudID: 42, Compilation: new(bool), Rating: new(uint8), Title: new(string)}})
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, call := range store.calls {
		if !strings.HasSuffix(call.URL, "/edit") {
			continue
		}
		nodes, err := parseTestDMAP(call.Body)
		if err != nil || len(nodes) != 1 || nodes[0].find("musr").u32() != want {
			t.Fatalf("want revision %d: %+v %v", want, nodes, err)
		}
		want++
		if nodes[0].Tag == "mebs" {
			item := nodes[0].find("mlcl").find("mlit")
			if len(item.Children) != 4 || item.find("minm") == nil || item.find("asco") == nil || item.find("asur") == nil {
				t.Fatalf("explicit clears lost: %+v", item)
			}
		} else if nodes[0].find("ajDM").u32() != 1 {
			t.Error("wrong delete mode")
		}
	}
	if want != srv.daapRev {
		t.Fatalf("revision %d != server %d", want, srv.daapRev)
	}
}

func TestDAAPRejectsIncompleteOrFailedResponse(t *testing.T) {
	var partial, serverError, missing testDMAPBuf
	missing.container("mebp", func(b *testDMAPBuf) {
		b.u32("mstt", 200)
		b.u32("musr", 20000200)
		b.container("mlcl", func(l *testDMAPBuf) {
			l.container("mlit", func(item *testDMAPBuf) { item.u32("miid", 1); item.u32("mstt", 200) })
		})
	})
	partial.container("mebp", func(b *testDMAPBuf) {
		b.u32("mstt", 200)
		b.u32("musr", 20000200)
		b.container("mlcl", func(l *testDMAPBuf) {
			for i, code := range []uint32{200, 404} {
				l.container("mlit", func(item *testDMAPBuf) { item.u32("miid", uint32(i+1)); item.u32("mstt", code) })
			}
		})
	})
	serverError.container("merr", func(b *testDMAPBuf) { b.u32("mstt", 403) })
	for _, tc := range []struct {
		status int
		data   []byte
		code   int64
	}{
		{500, nil, 0}, {200, partial.bytes(), 404}, {200, serverError.bytes(), 403}, {200, partial.bytes()[:13], 0},
		{200, missing.bytes(), 0},
	} {
		srv := newMockCloudServer(t, false)
		c, _, store := newAcceptanceClient(t, srv)
		store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/edit") {
				return cloudHTTPReply(tc.status, tc.data), nil
			}
			return srv.server.Client().Transport.RoundTrip(r)
		})}
		_, err := c.DeleteTracks(t.Context(), []uint32{1, 2}, cloudlibrary.DeleteEverywhere)
		var pe *cloudlibrary.ProtocolError
		if !errors.Is(err, cloudlibrary.ErrDAAPError) || !errors.As(err, &pe) || pe.Code != tc.code {
			t.Errorf("status %d code %d: %v", tc.status, tc.code, err)
		}
	}
}

func TestTrackDeltaDeletionList(t *testing.T) {
	t.Parallel()
	for name, tail := range map[string]string{
		"valid":         "",
		"short header":  "mii",
		"short payload": "miid\x00\x00\x00\x04\x00",
		"wrong tag":     "mlid\x00\x00\x00\x04\x00\x00\x00\x01",
		"wrong size":    "miid\x00\x00\x00\x02\x00\x01",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newMockCloudServer(t, false)
			c, _, store := newAcceptanceClient(t, srv)
			var body testDMAPBuf
			body.container("adbs", func(b *testDMAPBuf) {
				b.u32("mstt", 200)
				b.u8("muty", 2)
				b.container("mlcl", func(l *testDMAPBuf) {
					l.container("mlit", func(i *testDMAPBuf) { i.u32("miid", 7) })
				})
				b.container("mudl", func(l *testDMAPBuf) {
					l.u32("miid", 0xfedcba98)
					l.u32("miid", 42)
					l.u32("miid", 42)
					l.b.WriteString(tail)
				})
			})
			store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/items") {
					return cloudHTTPReply(200, body.bytes()), nil
				}
				return srv.server.Client().Transport.RoundTrip(r)
			})}
			delta, err := c.ListTracksDelta(t.Context(), 0)
			if tail == "" {
				if err != nil || delta.IsDelta || !slices.Equal(delta.DeletedIDs, []uint32{0xfedcba98, 42, 42}) {
					t.Fatalf("full response: %+v, %v", delta, err)
				}
			} else if !errors.Is(err, cloudlibrary.ErrDAAPError) || delta.Revision != 0 || len(delta.Tracks)+len(delta.DeletedIDs) != 0 {
				t.Fatalf("malformed deletion list: %+v, %v", delta, err)
			}
			// Legacy ListTracks only consumes mlcl.
			tracks, rev, err := c.ListTracks(t.Context())
			if err != nil || rev != srv.daapRev || len(tracks) != 1 || tracks[0].CloudID != 7 {
				t.Fatalf("ListTracks: %+v, revision %d, %v", tracks, rev, err)
			}
		})
	}
}

func TestDeleteDeadlineWhileListInFlight(t *testing.T) {
	t.Parallel()
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	started, release := make(chan struct{}), make(chan struct{})
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/items") {
			close(started)
			select {
			case <-release:
			case <-time.After(2 * time.Second):
				t.Error("delete waited for the in-flight list despite its deadline")
			}
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}
	done := make(chan error, 1)
	go func() {
		_, _, err := c.ListTracks(t.Context())
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("list did not reach items: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err := c.DeleteTracks(ctx, []uint32{7}, cloudlibrary.DeleteEverywhere)
	close(release)
	if listErr := <-done; listErr != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("list=%v, delete=%v", listErr, err)
	}
}

func TestListTracksParsesEditableMetadataFields(t *testing.T) {
	t.Parallel()
	srv := newMockCloudServer(t, false)
	c, _, store := newAcceptanceClient(t, srv)
	var body testDMAPBuf
	body.container("adbs", func(b *testDMAPBuf) {
		b.u32("mstt", 200)
		b.u8("muty", 2)
		b.container("mlcl", func(l *testDMAPBuf) {
			l.container("mlit", func(i *testDMAPBuf) {
				i.u32("miid", 99)
				i.str("ulid", "i.TEST99")
				i.str("minm", "Sweet Escape")
				i.str("asar", "sumimi")
				i.str("asal", "Here, the world!")
				i.str("asaa", "sumimi")
				i.str("asgn", "Anime")
				i.str("ascp", "Deguchi Ryo")
				i.str("ascm", "Live verified comment")
				i.u16("asyr", 2025)
				i.u16("astn", 2)
				i.u16("astc", 4)
				i.u16("asdn", 1)
				i.u16("asdc", 2)
				i.u8("asco", 1)
				i.u8("asur", 80)
			})
		})
	})
	store.hc = &http.Client{Transport: cloudTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/items") {
			return cloudHTTPReply(200, body.bytes()), nil
		}
		return srv.server.Client().Transport.RoundTrip(r)
	})}
	tracks, _, err := c.ListTracks(t.Context())
	if err != nil {
		t.Fatalf("ListTracks: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("len(tracks) = %d, want 1", len(tracks))
	}
	got := tracks[0]
	want := cloudlibrary.TrackItem{
		CloudID:     99,
		UniversalID: "i.TEST99",
		Title:       "Sweet Escape",
		Artist:      "sumimi",
		Album:       "Here, the world!",
		AlbumArtist: "sumimi",
		Genre:       "Anime",
		Composer:    "Deguchi Ryo",
		Comment:     "Live verified comment",
		Year:        2025,
		TrackNumber: 2,
		TrackCount:  4,
		DiscNumber:  1,
		DiscCount:   2,
		Compilation: true,
		Rating:      80,
	}
	if got != want {
		t.Fatalf("TrackItem = %+v, want %+v", got, want)
	}
}
