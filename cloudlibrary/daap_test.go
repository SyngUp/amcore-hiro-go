package cloudlibrary_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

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
