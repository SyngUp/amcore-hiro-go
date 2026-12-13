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
