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

	"github.com/SyngUp/amcore-hiro-go/schedule"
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

func TestNewClientIgnoresNilOption(t *testing.T) {
	t.Parallel()
	c, err := NewClient(Config{Address: "https://wrapper.example.com"}, nil, WithUserAgent("custom-ua/1.0"), nil)
	if err != nil {
		t.Fatalf("NewClient with nil option failed: %v", err)
	}
	defer c.Close()
	if c.UserAgent() != "custom-ua/1.0" {
		t.Fatalf("UserAgent = %q, want custom-ua/1.0", c.UserAgent())
	}
}

func TestRedactAddressSchemelessAndMalformed(t *testing.T) {
	t.Parallel()

	const secret = "MY_SUPER_SECRET_TOKEN_123"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"schemeless-host-port", secret + "@wrapper.example.com:12340", "wrapper.example.com:12340"},
		{"schemeless-user-pass-path", "u:" + secret + "@wrapper.example.com:12340/v1/", "wrapper.example.com:12340/v1"},
		{"scheme-relative", "//" + secret + "@wrapper.example.com:12340/v1", "//wrapper.example.com:12340/v1"},
		{"malformed-space-host", "https://" + secret + "@bad host:12340/v1", "https://bad host:12340/v1"},
		{"malformed-bad-port", secret + "@wrapper.example.com:notaport", "wrapper.example.com:notaport"},
		{"malformed-multi-at", "https://tok@" + secret + "@bad host:999/path", "https://bad host:999/path"},
		{"at-before-scheme", secret + "@bad://wrapper.example.com", "bad://wrapper.example.com"},
		{"valid-at-in-path", "https://wrapper.example.com/users/alice@example.com", "https://wrapper.example.com/users/alice@example.com"},
		{"schemeless-plain", "wrapper.lan:12340", "wrapper.lan:12340"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RedactAddress(tc.raw)
			if got != tc.want {
				t.Fatalf("RedactAddress(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if strings.Contains(got, secret) {
				t.Fatalf("RedactAddress(%q) leaked secret: %q", tc.raw, got)
			}
		})
	}
}

func TestKeyRetry408And429AndMaxRetriesGuardrail(t *testing.T) {
	t.Parallel()

	// 1) Unit check on ReplyError.clientFault and keyRetryDelay cap.
	for _, tc := range []struct {
		name  string
		err   ReplyError
		fault bool
	}{
		{"http-408", ReplyError{HTTPStatus: http.StatusRequestTimeout}, false},
		{"http-429", ReplyError{HTTPStatus: http.StatusTooManyRequests}, false},
		{"code-408", ReplyError{HTTPStatus: http.StatusOK, Code: http.StatusRequestTimeout}, false},
		{"code-429", ReplyError{HTTPStatus: http.StatusOK, Code: http.StatusTooManyRequests}, false},
		{"http-429-code-400", ReplyError{HTTPStatus: http.StatusTooManyRequests, Code: http.StatusBadRequest}, false},
		{"http-400", ReplyError{HTTPStatus: http.StatusBadRequest}, true},
		{"http-403", ReplyError{HTTPStatus: http.StatusForbidden}, true},
		{"http-404", ReplyError{HTTPStatus: http.StatusNotFound}, true},
	} {
		if got := tc.err.clientFault(); got != tc.fault {
			t.Errorf("%s: clientFault() = %v, want %v", tc.name, got, tc.fault)
		}
	}

	kBytes := bytes.Repeat([]byte{0x55}, 16)
	ivBytes := bytes.Repeat([]byte{0x66}, 16)
	compactOK := `{"code":0,"msg":"SUCCESS","data":{"arch":"aes128cbc","key":"` +
		base64.RawStdEncoding.EncodeToString(kBytes) + `","iv":"` +
		base64.RawStdEncoding.EncodeToString(ivBytes) + `"}}`

	// 2) Verify HTTP 408 and 429 are retried on both /key and /key?kind=mv,
	// while HTTP 400 is not retried, and MaxRetries(0) executes 0 retries.
	var statusToSend atomic.Int32
	var retryAfterHeader atomic.Value
	retryAfterHeader.Store("")
	var failFirstN atomic.Int32
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"regions":["us"],"capabilities":{"key":true,"mvFairPlayKey":true,"keyFormats":["aes128cbc"]}}}`))
		case "/key":
			n := calls.Add(1)
			if n <= failFirstN.Load() {
				if ra, _ := retryAfterHeader.Load().(string); ra != "" {
					w.Header().Set("Retry-After", ra)
				}
				code := int(statusToSend.Load())
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"code":` + string(rune('0'+code/100)) + `00,"msg":"transient"}`))
				return
			}
			_, _ = w.Write([]byte(compactOK))
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL}, WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Status(t.Context()); err != nil {
		t.Fatal(err)
	}

	// RetryAfter cap check on keyRetryDelay.
	capped := c.keyRetryDelay(0, &ReplyError{HTTPStatus: http.StatusTooManyRequests, RetryAfter: time.Hour})
	if capped != maxKeyRetryAfter {
		t.Fatalf("keyRetryDelay cap = %v, want %v", capped, maxKeyRetryAfter)
	}

	// 408 and 429 succeed after 1 retry on both Key and MVFairPlayKey.
	for _, code := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		statusToSend.Store(int32(code))
		failFirstN.Store(1)
		calls.Store(0)
		uri := "skd://itunes.apple.com/P1/retry-" + http.StatusText(code)
		if _, err := c.Key(t.Context(), "100", uri); err != nil {
			t.Fatalf("Key(%d) failed: %v", code, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("Key(%d) calls = %d, want 2", code, calls.Load())
		}

		calls.Store(0)
		mvURI := "skd://itunes.apple.com/MV1/retry-" + http.StatusText(code)
		if _, err := c.MVFairPlayKey(t.Context(), "200", mvURI, MVKeyOptions{}); err != nil {
			t.Fatalf("MVFairPlayKey(%d) failed: %v", code, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("MVFairPlayKey(%d) calls = %d, want 2", code, calls.Load())
		}
	}

	// 400 is still a non-retryable client fault (1 attempt only).
	statusToSend.Store(http.StatusBadRequest)
	failFirstN.Store(10)
	calls.Store(0)
	if _, err := c.Key(t.Context(), "100", "skd://itunes.apple.com/P1/bad400"); err == nil {
		t.Fatal("expected HTTP 400 to fail")
	}
	if calls.Load() != 1 {
		t.Fatalf("HTTP 400 calls = %d, want 1", calls.Load())
	}

	// Contract #2: WithMaxRetries(ctx, 0) executes 0 retries for both Key/PrefetchKeys and MVFairPlayKey.
	statusToSend.Store(http.StatusTooManyRequests)
	failFirstN.Store(10)
	noRetryCtx := schedule.WithMaxRetries(t.Context(), 0)

	calls.Store(0)
	if err := c.PrefetchKeys(noRetryCtx, "100", []string{"skd://itunes.apple.com/P1/prefetch-0"}); err == nil {
		t.Fatal("expected PrefetchKeys with MaxRetries(0) to fail on 429")
	}
	if calls.Load() != 1 {
		t.Fatalf("PrefetchKeys MaxRetries(0) calls = %d, want 1 (0 retries)", calls.Load())
	}

	calls.Store(0)
	if _, err := c.MVFairPlayKey(noRetryCtx, "200", "skd://itunes.apple.com/MV1/prefetch-0", MVKeyOptions{}); err == nil {
		t.Fatal("expected MVFairPlayKey with MaxRetries(0) to fail on 429")
	}
	if calls.Load() != 1 {
		t.Fatalf("MVFairPlayKey MaxRetries(0) calls = %d, want 1 (0 retries)", calls.Load())
	}

	// WithMaxRetries(ctx, 1) caps retries to 1 (2 attempts total) even when retryDelays has 3 entries.
	calls.Store(0)
	oneRetryCtx := schedule.WithMaxRetries(t.Context(), 1)
	if _, err := c.Key(oneRetryCtx, "100", "skd://itunes.apple.com/P1/max1"); err == nil {
		t.Fatal("expected MaxRetries(1) to fail after 2 attempts")
	}
	if calls.Load() != 2 {
		t.Fatalf("MaxRetries(1) calls = %d, want 2", calls.Load())
	}

	// Retry-After is parsed onto ReplyError and honored in the retry wait.
	retryAfterHeader.Store("2")
	calls.Store(0)
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelWait()
	_, err = c.MVFairPlayKey(waitCtx, "200", "skd://itunes.apple.com/MV1/ra-wait", MVKeyOptions{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Retry-After wait cancel err = %v, want context.DeadlineExceeded", err)
	}
	// Must have stayed on attempt 1 during the 80ms window instead of immediately burning retries at 1ms.
	if calls.Load() != 1 {
		t.Fatalf("Retry-After: 2 ignored: calls=%d within 80ms, want 1", calls.Load())
	}

	// Verify RetryDelay() and RateLimited()/Cooldown() are populated on returned *ReplyError.
	calls.Store(0)
	_, err = c.MVFairPlayKey(noRetryCtx, "200", "skd://itunes.apple.com/MV1/ra-field", MVKeyOptions{})
	var re *ReplyError
	if !errors.As(err, &re) || re.RetryDelay() != 2*time.Second || !re.RateLimited() || !re.Cooldown() {
		t.Fatalf("expected *ReplyError with RetryDelay()=2s RateLimited=true Cooldown=true, got %v (%+v)", err, re)
	}

	// Verify 429 without Retry-After still reports RateLimited()==true and Cooldown()==true,
	// and PrefetchKeys with a plain context executes 0 retries (1 request only).
	retryAfterHeader.Store("")
	calls.Store(0)
	err = c.PrefetchKeys(t.Context(), "100", []string{"skd://itunes.apple.com/P1/prefetch-plain"})
	re = nil
	if !errors.As(err, &re) || !re.RateLimited() || !re.Cooldown() {
		t.Fatalf("PrefetchKeys 429 err = %v (%+v), want RateLimited && Cooldown", err, re)
	}
	if calls.Load() != 1 {
		t.Fatalf("PrefetchKeys plain ctx calls = %d, want 1 (zero extra retries)", calls.Load())
	}
}
