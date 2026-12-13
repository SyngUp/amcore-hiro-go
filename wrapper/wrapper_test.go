package wrapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWrappedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	wrapped := &struct{ http.RoundTripper }{original}
	http.DefaultTransport = wrapped
	client, err := NewClient(Config{Address: "https://example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.http.Transport.(tokenTransport).next != wrapped {
		t.Fatal("lost host transport")
	}
}

func TestSplitAndRedactAddress(t *testing.T) {
	t.Parallel()
	clean, tok := SplitAddressToken("https://my_secret_key@wrapper.example.com/")
	if clean != "https://wrapper.example.com" {
		t.Fatalf("clean = %q, want https://wrapper.example.com", clean)
	}
	if tok != "my_secret_key" {
		t.Fatalf("tok = %q, want my_secret_key", tok)
	}
	if red := RedactAddress("https://my_secret_key@wrapper.example.com/path"); red != "https://wrapper.example.com/path" {
		t.Fatalf("redacted = %q, want https://wrapper.example.com/path", red)
	}
	if norm := NormalizeAddress("wrapper.lan:12340/"); norm != "http://wrapper.lan:12340" {
		t.Fatalf("normalized = %q, want http://wrapper.lan:12340", norm)
	}
}

func TestWMRelayProtocolAndUserinfoAuth(t *testing.T) {
	t.Parallel()
	const wantKey = "secret-wm-key"
	golden, err := os.ReadFile(filepath.Join("..", "fairplay", "testdata", "track_1720704575_s1.json"))
	if err != nil {
		t.Fatalf("read golden template: %v", err)
	}
	var goldenObj map[string]any
	if err := json.Unmarshal(golden, &goldenObj); err != nil {
		t.Fatal(err)
	}
	// Include Rinha additive fields on /key as well.
	goldenObj["device_id"] = "deadbeefcafebabe"
	goldenObj["contentKey"] = base64.StdEncoding.EncodeToString(make([]byte, 468))
	goldenEnriched, _ := json.Marshal(goldenObj)

	var keyAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantKey {
			w.Header().Set("WWW-Authenticate", `Bearer realm="wrapper-manager-relay"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":-1,"msg":"invalid or missing API key","data":null}`))
			return
		}
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"clientCount":28,"degraded":5,"ready":true,"regions":["us","jp","gb"],"status":true}}`))
		case "/token":
			http.NotFound(w, r)
		case "/m3u8":
			// Rinha-updated SyngUp/wrapper includes additive assets[].sinfs[]
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"adamId":"1720704575","m3u8":"https://cdn.example/master.m3u8","assets":[{"url":"https://cdn.example/a.m4a","sinfs":[{"id":1,"sinf2Len":4,"sinf2":"AAAA"}]}]}}`))
		case "/key":
			if keyAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`upstream 502`))
				return
			}
			if r.URL.Query().Get("format") != "" {
				t.Errorf("unexpected format query %q for plain wrapper-lite", r.URL.Query().Get("format"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(goldenEnriched) + `}`))
		case "/lyrics":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"lyrics":"<tt/>"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Unauthenticated client must receive ErrUnauthorized (non-retryable).
	unauth, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer unauth.Close()
	if _, err := unauth.Status(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth Status err = %v, want ErrUnauthorized", err)
	}

	// Embedded userinfo URL ("http://<key>@host") must be split into Bearer auth.
	addrWithKey := strings.Replace(srv.URL, "http://", "http://"+wantKey+"@", 1)
	c, err := NewClient(Config{Address: addrWithKey}, WithRetryDelays([]time.Duration{time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if strings.Contains(c.Address(), wantKey) {
		t.Fatalf("Address() leaked secret: %q", c.Address())
	}

	st, err := c.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Ready || !st.LoggedIn || st.Listed || st.LoginSupported {
		t.Fatalf("unexpected relay Status: %+v", st)
	}
	if !slices.Equal(st.Regions, []string{"us", "jp", "gb"}) || st.ClientCount != 28 || st.Degraded != 5 {
		t.Fatalf("unexpected regions/counts: %+v", st)
	}
	if c.SupportsCompactKey() {
		t.Fatal("SupportsCompactKey() = true for white-box relay, want false")
	}

	if _, err := c.Token(context.Background(), "", ""); !errors.Is(err, ErrTokenUnsupported) {
		t.Fatalf("Token err = %v, want ErrTokenUnsupported", err)
	}

	u, err := c.M3U8(context.Background(), "1720704575")
	if err != nil || u != "https://cdn.example/master.m3u8" {
		t.Fatalf("M3U8 = (%q, %v)", u, err)
	}

	k, err := c.Key(context.Background(), "1720704575", "skd://itunes.apple.com/p1494587610/c6")
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	if keyAttempts.Load() != 2 {
		t.Fatalf("keyAttempts = %d, want 2 (1 transient 502 retry)", keyAttempts.Load())
	}
	ct, _ := os.ReadFile(filepath.Join("..", "fairplay", "testdata", "track_1720704575_s1.ct"))
	pt, _ := os.ReadFile(filepath.Join("..", "fairplay", "testdata", "track_1720704575_s1.pt"))
	got := append([]byte(nil), ct...)
	k.DecryptSample(got)
	if !bytes.Equal(got, pt) {
		t.Fatal("decrypted golden vector mismatch")
	}

	lyr, err := c.Lyrics(context.Background(), "1720704575", LyricsRequestOptions{Syllable: true, Language: "ja"})
	if err != nil || lyr != "<tt/>" {
		t.Fatalf("Lyrics = (%q, %v)", lyr, err)
	}
}

func TestNativeLiteCompactNegotiationAndKeyEpoch(t *testing.T) {
	t.Parallel()
	var epoch atomic.Uint64
	epoch.Store(1)
	var keyCalls atomic.Int32
	var gotFormat atomic.Value

	k1 := bytes.Repeat([]byte{0x11}, 16)
	iv1 := bytes.Repeat([]byte{0x22}, 16)
	k2 := bytes.Repeat([]byte{0x33}, 16)
	iv2 := bytes.Repeat([]byte{0x44}, 16)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"regions":  []string{"jp"},
					"keyEpoch": epoch.Load(),
					"capabilities": map[string]any{
						"key":        true,
						"keyFormats": []string{"aes128cbc", "x86"},
					},
				},
			})
		case "/key":
			n := keyCalls.Add(1)
			gotFormat.Store(r.URL.Query().Get("format"))
			if r.URL.Query().Get("uri") == PrefetchKeyURI && r.URL.Query().Get("adamId") != PrefetchAdamID {
				t.Errorf("prefetch key sent adamId=%q, want 0", r.URL.Query().Get("adamId"))
			}
			kb, ivb := k1, iv1
			if n > 1 {
				kb, ivb = k2, iv2
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"arch":"aes128cbc","key":"` +
				base64.RawStdEncoding.EncodeToString(kb) + `","iv":"` +
				base64.RawStdEncoding.EncodeToString(ivb) + `"}}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !c.SupportsCompactKey() {
		t.Fatal("SupportsCompactKey() = false, want true")
	}
	got1, err := c.Key(context.Background(), "999", PrefetchKeyURI)
	if err != nil {
		t.Fatal(err)
	}
	if gotFormat.Load() != "aes128cbc" {
		t.Fatalf("format = %v, want aes128cbc", gotFormat.Load())
	}
	if !bytes.Equal(got1.KeyBytes(), k1) {
		t.Fatal("first key mismatch")
	}
	// Cached on second call.
	if _, err := c.Key(context.Background(), "999", PrefetchKeyURI); err != nil {
		t.Fatal(err)
	}
	if keyCalls.Load() != 1 {
		t.Fatalf("keyCalls = %d, want 1 (cached)", keyCalls.Load())
	}

	// Bump keyEpoch -> Status clears cached keys, including pinned prefetch.
	epoch.Store(2)
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	got2, err := c.Key(context.Background(), "999", PrefetchKeyURI)
	if err != nil {
		t.Fatal(err)
	}
	if keyCalls.Load() != 2 || !bytes.Equal(got2.KeyBytes(), k2) {
		t.Fatalf("after epoch bump: calls=%d, key match=%v", keyCalls.Load(), bytes.Equal(got2.KeyBytes(), k2))
	}
}
