package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	hdrRaw, _ := json.Marshal(map[string]any{"alg": "ES256", "kid": "TESTKID"})
	bodyRaw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal jwt payload: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(hdrRaw) + "." +
		base64.RawURLEncoding.EncodeToString(bodyRaw) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("fake-sig"))
}

func TestBuildSignedActionsPayload(t *testing.T) {
	bag := map[string]any{
		"signed-actions": map[string]any{
			"apiToken": map[string]any{
				"apiToken": map[string]any{
					"headers": []any{
						"x-apple-store-front",
						"x-apple-client-application",
						"x-request-timestamp",
						"x-apple-amd-m",
						"x-dsid",
					},
					"fields": []any{"clientId"},
				},
			},
		},
	}
	u := SFAPITokenBaseURL + "?clientId=" + DefaultClientID + "&version=1"
	headers := map[string]string{
		"X-Apple-Store-Front": " 143462-1,31 ",
		"X-Apple-AMD-M":       "AMDM_TOKEN_DATA",
		"X-Dsid":              "12345678901",
		"Accept":              "*/*",
	}
	got := string(BuildSignedActionsPayload(bag, u, headers, "apiToken"))
	want := "143462-1,31AMDM_TOKEN_DATA12345678901" + DefaultClientID
	if got != want {
		t.Fatalf("BuildSignedActionsPayload = %q, want %q", got, want)
	}

	// Default spec when bag lacks signed-actions.
	gotDefault := string(BuildSignedActionsPayload(nil, u, map[string]string{
		"X-Apple-Store-Front": "143441-1,29",
		"X-Apple-AMD-M":       "MID80",
		"X-Dsid":              "999",
	}, "apiToken"))
	if wantDefault := "143441-1,29MID80999" + DefaultClientID; gotDefault != wantDefault {
		t.Fatalf("default payload = %q, want %q", gotDefault, wantDefault)
	}
}

func TestParseJWTExpAndFreshness(t *testing.T) {
	tok := makeTestJWT(t, map[string]any{
		"iss": "UDK28SN10P",
		"iat": 1700000000,
		"exp": 1702592000,
	})
	exp, ok := ParseJWTExp(tok)
	if !ok || exp != 1702592000 {
		t.Fatalf("ParseJWTExp = (%v, %v), want (1702592000, true)", exp, ok)
	}
	if !IsAPITokenFresh(tok, 0, time.Unix(1700000100, 0), DefaultTokenExpirySkew) {
		t.Fatalf("expected token to be fresh")
	}
	if IsAPITokenFresh(tok, 0, time.Unix(1702591900, 0), DefaultTokenExpirySkew) {
		t.Fatalf("expected token within skew window to be stale")
	}
	if _, ok := ParseJWTExp("not-a-jwt"); ok {
		t.Fatalf("expected invalid jwt to return ok=false")
	}
	if IsAPITokenFresh("", 0, time.Unix(1700000000, 0), DefaultTokenExpirySkew) {
		t.Fatalf("expected empty token to be stale")
	}
}

func TestSessionAMPTokensPersistence(t *testing.T) {
	dir := t.TempDir()
	sessPath := filepath.Join(dir, "session.json")
	orig := &StoreSession{
		GUID:          "test-guid",
		UserAgent:     DefaultAgent,
		MachineID:     "MID-1",
		Storefront:    "143441-1,29",
		DSID:          "10002000300",
		PasswordToken: "PT_SECRET",
		Cookies:       &CookieJar{},
	}
	if err := SaveRunSession(sessPath, orig); err != nil {
		t.Fatalf("SaveRunSession: %v", err)
	}
	toks := AMPTokens{
		APIToken:          "eyJ.api.tok",
		MediaUserToken:    "MUT_VALUE_123",
		APITokenExpiresAt: 1702592000,
		AcquiredAt:        1700000000,
	}
	if err := UpdateSessionAMPTokens(sessPath, toks); err != nil {
		t.Fatalf("UpdateSessionAMPTokens: %v", err)
	}
	loaded, err := LoadStoreSession(sessPath)
	if err != nil {
		t.Fatalf("LoadStoreSession: %v", err)
	}
	if loaded.DSID != orig.DSID || loaded.PasswordToken != orig.PasswordToken {
		t.Fatalf("session credentials clobbered: dsid=%q", loaded.DSID)
	}
	if loaded.MediaUserToken != "MUT_VALUE_123" || loaded.APIToken != "eyJ.api.tok" ||
		loaded.APITokenExpiresAt != 1702592000 || loaded.MediaUserTokenAcquiredAt != 1700000000 {
		t.Fatalf("loaded AMP tokens mismatch: %+v", loaded)
	}

	// Non-existent path must be a no-op without error.
	if err := UpdateSessionAMPTokens(filepath.Join(dir, "missing.json"), toks); err != nil {
		t.Fatalf("UpdateSessionAMPTokens on missing file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing.json not to be created")
	}
}

func TestStoreClientGETContentTypeAndNoSignAndExchange(t *testing.T) {
	apiJWT := makeTestJWT(t, map[string]any{"exp": 1900000000})
	var gotAPITokenCT, gotAPITokenMethod, gotCreateCT, gotCreateSig, gotCreateBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apiToken":
			gotAPITokenMethod = r.Method
			gotAPITokenCT = r.Header.Get("Content-Type")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"` + apiJWT + `"}`))
		case "/createMusicToken":
			gotCreateCT = r.Header.Get("Content-Type")
			gotCreateSig = r.Header.Get("X-Apple-ActionSignature")
			raw, _ := io.ReadAll(r.Body)
			gotCreateBody = string(raw)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"MUT_LIVE_TOKEN"}`))
		case "/createMusicTokenRefused":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"failureType":"2002","customerMessage":"Session expired"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prof := &DeviceProfile{
		GUID: "GUID-TEST",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		Storefront: "143462-1,31",
	}
	client, err := NewStoreClient(srv.Client(), prof)
	if err != nil {
		t.Fatalf("NewStoreClient: %v", err)
	}
	client.mu.Lock()
	client.bag = map[string]any{
		"sf-api-token-service-url": srv.URL + "/apiToken",
		"createMusicToken":         srv.URL + "/createMusicToken",
	}
	client.mu.Unlock()

	sess := &StoreSession{
		GUID:          "GUID-TEST",
		Storefront:    "143462-1,31",
		DSID:          "10002000300",
		PasswordToken: "PT_SECRET",
		Cookies:       &CookieJar{},
	}

	tok, err := client.ExchangeAPIToken(context.Background(), sess, DefaultClientID, 1)
	if err != nil {
		t.Fatalf("ExchangeAPIToken: %v", err)
	}
	if tok != apiJWT {
		t.Fatalf("ExchangeAPIToken = %q, want %q", tok, apiJWT)
	}
	if gotAPITokenMethod != http.MethodGet || gotAPITokenCT != "" {
		t.Fatalf("GET /apiToken method=%q Content-Type=%q, want GET and empty Content-Type", gotAPITokenMethod, gotAPITokenCT)
	}

	mut, err := client.ExchangeMediaUserToken(context.Background(), sess, tok, time.Unix(1700000000, 0), DefaultBundleID, DefaultAgent)
	if err != nil {
		t.Fatalf("ExchangeMediaUserToken: %v", err)
	}
	if mut != "MUT_LIVE_TOKEN" {
		t.Fatalf("ExchangeMediaUserToken = %q, want MUT_LIVE_TOKEN", mut)
	}
	if gotCreateSig != "" {
		t.Fatalf("createMusicToken must not send X-Apple-ActionSignature, got %q", gotCreateSig)
	}
	if !strings.HasPrefix(gotCreateCT, "application/json") || !strings.Contains(gotCreateBody, `"assertion":"`+apiJWT+`"`) {
		t.Fatalf("unexpected createMusicToken CT=%q body=%s", gotCreateCT, gotCreateBody)
	}

	// Verify session expiry classification on createMusicToken refusal (failureType 2002).
	client.mu.Lock()
	client.bag["createMusicToken"] = srv.URL + "/createMusicTokenRefused"
	client.mu.Unlock()
	_, err = client.ExchangeMediaUserToken(context.Background(), sess, tok, time.Unix(1700000000, 0), DefaultBundleID, DefaultAgent)
	if !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("refusal err = %v, want errors.Is(_, ErrSessionExpired)", err)
	}
}

func TestAPITokenHonorsEarlierEmbeddedExpiry(t *testing.T) {
	t.Parallel()
	now := time.Unix(1700000000, 0)
	for _, exp := range []int64{-1, 0, now.Unix() - 1} {
		token := makeTestJWT(t, map[string]any{"exp": exp})
		if IsAPITokenFresh(token, float64(now.Add(time.Hour).Unix()), now, 0) {
			t.Errorf("accepted expired JWT with exp %d", exp)
		}
	}
}

type eofThenOKTransport struct {
	getAttempts  atomic.Int32
	postAttempts atomic.Int32
	failGETTimes int32
	sigs         []string
	reply        func(*http.Request) (*http.Response, error)
}

func (rt *eofThenOKTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet {
		n := rt.getAttempts.Add(1)
		rt.sigs = append(rt.sigs, r.Header.Get("X-Apple-ActionSignature"))
		if n <= rt.failGETTimes {
			return nil, io.EOF
		}
		return rt.reply(r)
	}
	rt.postAttempts.Add(1)
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	return nil, io.EOF
}

func TestStoreClientRetriesTransientEOFOnIdempotentGETOnly(t *testing.T) {
	t.Parallel()
	apiJWT := makeTestJWT(t, map[string]any{"exp": 1900000000})
	rt := &eofThenOKTransport{
		failGETTimes: 1,
		reply: func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "bag.xml") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/xml"}},
					Body: io.NopCloser(strings.NewReader(
						`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>sf-api-token-service-url</key><string>https://buy.itunes.test/apiToken</string><key>createMusicToken</key><string>https://buy.itunes.test/createMusicToken</string></dict></plist>`,
					)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"token":"` + apiJWT + `"}`)),
			}, nil
		},
	}

	prof := &DeviceProfile{
		GUID: "GUID-EOF-TEST",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		Storefront: "143462-1,31",
	}
	client, err := NewStoreClient(&http.Client{Transport: rt}, prof)
	if err != nil {
		t.Fatalf("NewStoreClient: %v", err)
	}
	client.mu.Lock()
	client.sap = testReadySAP()
	client.mu.Unlock()

	// 1. Unsigned GET (LoadBag via doHTTP) recovers from single io.EOF in 2 attempts.
	if _, err := client.LoadBag(context.Background()); err != nil {
		t.Fatalf("LoadBag after single EOF: %v", err)
	}
	if got := rt.getAttempts.Load(); got != 2 {
		t.Fatalf("LoadBag GET attempts = %d, want 2", got)
	}

	// 2. Signed GET (ExchangeAPIToken via doSessionHTTP) recovers from single io.EOF
	// in 2 attempts and regenerates a fresh SAP signature nonce on retry.
	rt.getAttempts.Store(0)
	rt.sigs = nil
	sess := &StoreSession{
		GUID:          "GUID-EOF-TEST",
		Storefront:    "143462-1,31",
		DSID:          "10002000300",
		PasswordToken: "PT_SECRET",
		Cookies:       &CookieJar{},
	}
	tok, err := client.ExchangeAPIToken(context.Background(), sess, DefaultClientID, 1)
	if err != nil || tok != apiJWT {
		t.Fatalf("ExchangeAPIToken after single EOF = (%q, %v)", tok, err)
	}
	if got := rt.getAttempts.Load(); got != 2 {
		t.Fatalf("ExchangeAPIToken GET attempts = %d, want 2", got)
	}
	if len(rt.sigs) != 2 || rt.sigs[0] == "" || rt.sigs[1] == "" || rt.sigs[0] == rt.sigs[1] {
		t.Fatalf("expected distinct non-empty SAP signatures across retry, got %q vs %q", rt.sigs[0], rt.sigs[1])
	}

	// 3. Persistent EOF on GET stops at 2 attempts (never loops further).
	rt.getAttempts.Store(0)
	rt.failGETTimes = 5
	if _, err := client.ExchangeAPIToken(context.Background(), sess, DefaultClientID, 1); !errors.Is(err, io.EOF) {
		t.Fatalf("persistent EOF err = %v, want io.EOF", err)
	}
	if got := rt.getAttempts.Load(); got != 2 {
		t.Fatalf("persistent EOF GET attempts = %d, want 2", got)
	}

	// 4. POST (ExchangeMediaUserToken) must NEVER retry on io.EOF (1 attempt only).
	if _, err := client.ExchangeMediaUserToken(context.Background(), sess, apiJWT, time.Unix(1700000000, 0), DefaultBundleID, DefaultAgent); !errors.Is(err, io.EOF) {
		t.Fatalf("POST EOF err = %v, want io.EOF", err)
	}
	if got := rt.postAttempts.Load(); got != 1 {
		t.Fatalf("POST attempts = %d, want 1", got)
	}
}

type cancelOnCloseIdleTransport struct {
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (rt *cancelOnCloseIdleTransport) RoundTrip(*http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return nil, io.ErrUnexpectedEOF
}

func (rt *cancelOnCloseIdleTransport) CloseIdleConnections() {
	if rt.cancel != nil {
		rt.cancel()
	}
}

func TestSignedGETReusedKeepAliveEOFSendsAtMostTwiceWithDistinctNonces(t *testing.T) {
	t.Parallel()
	apiJWT := makeTestJWT(t, map[string]any{"exp": 1900000000})
	var (
		mu       sync.Mutex
		apiSigs  []string
		failNext int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		if r.Header.Get("Content-Length") != "" || len(r.TransferEncoding) != 0 {
			t.Errorf("unexpected GET body framing: CL=%q TE=%v", r.Header.Get("Content-Length"), r.TransferEncoding)
		}
		mu.Lock()
		apiSigs = append(apiSigs, r.Header.Get("X-Apple-ActionSignature"))
		shouldDrop := failNext > 0
		if shouldDrop {
			failNext--
		}
		mu.Unlock()
		if shouldDrop {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not support Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"` + apiJWT + `"}`))
	}))
	defer srv.Close()

	hc := srv.Client()
	warmSingleConn := func() {
		t.Helper()
		resp, err := hc.Get(srv.URL + "/warm")
		if err != nil {
			t.Fatalf("warm GET: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	prof := &DeviceProfile{
		GUID: "GUID-KEEPALIVE-EOF",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		Storefront: "143462-1,31",
	}
	client, err := NewStoreClient(hc, prof)
	if err != nil {
		t.Fatalf("NewStoreClient: %v", err)
	}
	client.mu.Lock()
	client.sap = testReadySAP()
	client.bag = map[string]any{"sf-api-token-service-url": srv.URL + "/apiToken"}
	client.mu.Unlock()
	sess := &StoreSession{
		GUID:          "GUID-KEEPALIVE-EOF",
		Storefront:    "143462-1,31",
		DSID:          "10002000300",
		PasswordToken: "PT_SECRET",
		Cookies:       &CookieJar{},
	}

	// Persistent EOF on a warmed HTTP/1.1 keep-alive connection must send
	// exactly 2 wire requests (never 3 via Transport auto-replay) with 2 distinct nonces.
	warmSingleConn()
	mu.Lock()
	apiSigs = nil
	failNext = 5
	mu.Unlock()
	if _, err := client.ExchangeAPIToken(context.Background(), sess, DefaultClientID, 1); !errors.Is(err, io.EOF) {
		t.Fatalf("persistent keep-alive EOF err = %v, want io.EOF", err)
	}
	mu.Lock()
	gotSigs := append([]string(nil), apiSigs...)
	mu.Unlock()
	if len(gotSigs) != 2 || gotSigs[0] == "" || gotSigs[1] == "" || gotSigs[0] == gotSigs[1] {
		t.Fatalf("persistent keep-alive EOF sent %d requests sigs=%v, want 2 distinct non-empty signatures", len(gotSigs), gotSigs)
	}

	// Single EOF on a warmed connection recovers on the 2nd attempt with a fresh nonce.
	warmSingleConn()
	mu.Lock()
	apiSigs = nil
	failNext = 1
	mu.Unlock()
	tok, err := client.ExchangeAPIToken(context.Background(), sess, DefaultClientID, 1)
	if err != nil || tok != apiJWT {
		t.Fatalf("single keep-alive EOF ExchangeAPIToken = (%q, %v)", tok, err)
	}
	mu.Lock()
	gotSigs = append([]string(nil), apiSigs...)
	mu.Unlock()
	if len(gotSigs) != 2 || gotSigs[0] == gotSigs[1] {
		t.Fatalf("single keep-alive EOF sent %d requests sigs=%v, want 2 distinct signatures", len(gotSigs), gotSigs)
	}

	// Context cancellation during CloseIdleConnections must not fire a 2nd attempt.
	ctx1, cancel1 := context.WithCancel(context.Background())
	rt1 := &cancelOnCloseIdleTransport{cancel: cancel1}
	_, _, _, err = doHTTP(ctx1, &http.Client{Transport: rt1}, http.MethodGet, "https://init.itunes.test/bag.xml", nil, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || rt1.calls.Load() != 1 {
		t.Fatalf("doHTTP cancel-during-close: calls=%d err=%v, want 1 and ErrUnexpectedEOF", rt1.calls.Load(), err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	rt2 := &cancelOnCloseIdleTransport{cancel: cancel2}
	cl2, err := NewStoreClient(&http.Client{Transport: rt2}, prof)
	if err != nil {
		t.Fatal(err)
	}
	cl2.mu.Lock()
	cl2.sap = testReadySAP()
	cl2.bag = map[string]any{"sf-api-token-service-url": "https://buy.itunes.test/apiToken"}
	cl2.mu.Unlock()
	_, err = cl2.ExchangeAPIToken(ctx2, sess, DefaultClientID, 1)
	if !errors.Is(err, io.ErrUnexpectedEOF) || rt2.calls.Load() != 1 {
		t.Fatalf("ExchangeAPIToken cancel-during-close: calls=%d err=%v, want 1 and ErrUnexpectedEOF", rt2.calls.Load(), err)
	}
}
