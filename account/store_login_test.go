package account

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func testStoreProfile() *DeviceProfile {
	return &DeviceProfile{
		AndroidID:  "0123456789abcdef",
		DeviceID:   "00000000-0000-4000-8000-000000000001",
		StoreGUID:  "0123456789AB",
		GUID:       "00112233445566778899aabbccddeeff0011.22334455.66778899.aabbccdd.eeff0011.22334455",
		Storefront: "143441-1,29",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
}

func testReadySAP() *SAPSession {
	return &SAPSession{
		macKey:     make([]byte, 16),
		setupNonce: make([]byte, 16),
		blob:       make([]byte, 448),
	}
}

func newMockStoreClient(t *testing.T, handler http.HandlerFunc) (*StoreClient, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	hc := srv.Client()
	orig := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = srv.Listener.Addr().String()
		return orig.RoundTrip(clone)
	})
	sc, err := NewStoreClient(hc, testStoreProfile())
	if err != nil {
		srv.Close()
		t.Fatalf("NewStoreClient: %v", err)
	}
	sc.SetSAP(testReadySAP())
	return sc, srv.Close
}

func TestStoreClientLoginDirectConfirmationAndBodyCookies(t *testing.T) {
	t.Parallel()

	sc, cleanup := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bag.xml") {
			raw, _ := plist.MarshalXML(map[string]any{
				"urlBag": map[string]any{
					"authenticateAccount": "https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/authenticate",
				},
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
		if strings.Contains(r.URL.Path, "authenticate") {
			w.Header().Add("Set-Cookie", "itspod=12; Domain=.apple.com; Path=/")
			w.Header().Set("X-Set-Apple-Store-Front", "143462-1,31")
			raw, _ := plist.MarshalXML(map[string]any{
				"m-allowed":     true,
				"dsPersonId":    "99887766",
				"passwordToken": "pw-direct-tok",
				"cookies": map[string]any{
					"myacinfo": map[string]any{
						"value":   "body-cookie-val",
						"domain":  ".apple.com",
						"path":    "/",
						"expires": "Wed, 01 Jan 2031 00:00:00 GMT",
					},
					"hostonly": map[string]any{
						"value": "fallback-host-val",
					},
					"emptyval": map[string]any{
						"value": "",
					},
				},
				"subscriptionStatus": map[string]any{
					"status": "Enabled",
					"secret": "should-not-be-persisted",
					"music": map[string]any{
						"status":               "Enabled",
						"isFamilySubscription": true,
						"email":                "user@example.com",
					},
				},
				"accountFlags": map[string]any{
					"isDisabledAccount": false,
					"isInFamily":        true,
					"unknownSensitive":  "drop-me",
				},
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	defer cleanup()

	sess, err := sc.Login(context.Background(), "user@example.com", "secret", "", nil)
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if sess.DSID != "99887766" || sess.PasswordToken != "pw-direct-tok" || sess.Storefront != "143462-1,31" {
		t.Fatalf("unexpected session metadata: %+v", sess)
	}
	hdr := sess.Cookies.HeaderFor("https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/authenticate")
	for _, want := range []string{"itspod=12", "myacinfo=body-cookie-val", "hostonly=fallback-host-val"} {
		if !strings.Contains(hdr, want) {
			t.Fatalf("cookie header %q missing %q", hdr, want)
		}
	}
	if strings.Contains(hdr, "emptyval=") {
		t.Fatalf("empty cookie value should be skipped: %q", hdr)
	}

	// Verify SaveRunSession + LoadStoreSession round-trip preserves sanitized subscriptionStatus & accountFlags.
	sessPath := filepath.Join(t.TempDir(), "session.json")
	if err := SaveRunSession(sessPath, sess); err != nil {
		t.Fatalf("SaveRunSession: %v", err)
	}
	rawJSON, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "should-not-be-persisted") ||
		strings.Contains(string(rawJSON), "user@example.com") ||
		strings.Contains(string(rawJSON), "drop-me") {
		t.Fatalf("unsanitized fields leaked into session.json:\n%s", string(rawJSON))
	}
	var doc map[string]any
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["subscriptionStatus"].(map[string]any); !ok {
		t.Fatalf("session.json missing subscriptionStatus: %s", string(rawJSON))
	}
	if _, ok := doc["accountFlags"].(map[string]any); !ok {
		t.Fatalf("session.json missing accountFlags: %s", string(rawJSON))
	}

	reloaded, err := LoadStoreSession(sessPath)
	if err != nil {
		t.Fatalf("LoadStoreSession: %v", err)
	}
	eval := EvaluateSubscriptionStatus(reloaded.Account, time.Now(), "session")
	if eval.Active == nil || !*eval.Active || !eval.IsFamily {
		t.Fatalf("reloaded subscription evaluation = %+v, want active family", eval)
	}
}

func TestStoreClientLoginSurfacesDialogStatusAndHints(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		reply     map[string]any
		wantParts []string
	}{
		{
			name: "dialog dict soft rejection without failureType",
			reply: map[string]any{
				"m-allowed": false,
				"status":    int64(2038),
				"dialog": map[string]any{
					"kind":    "terms",
					"message": "Please accept updated iTunes terms.",
				},
			},
			wantParts: []string{
				"failure unknown",
				"status 2038",
				"dialog terms",
				`message "Please accept updated iTunes terms."`,
			},
		},
		{
			name: "dialog string with service hint",
			reply: map[string]any{
				"m-allowed":   false,
				"failureType": "3058",
				"dialog":      "Device limit reached on this Apple ID",
			},
			wantParts: []string{
				"failure 3058",
				`dialog "Device limit reached on this Apple ID"`,
				"[3058]",
			},
		},
		{
			name: "non-empty non-SetUserAndReset action is still rejected",
			reply: map[string]any{
				"m-allowed":     true,
				"dsPersonId":    "123",
				"passwordToken": "tok",
				"action":        map[string]any{"kind": "Buy"},
			},
			wantParts: []string{
				"action Buy",
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc, cleanup := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "bag.xml") {
					raw, _ := plist.MarshalXML(map[string]any{
						"urlBag": map[string]any{
							"authenticateAccount": "https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/authenticate",
						},
					})
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(raw)
					return
				}
				raw, _ := plist.MarshalXML(tc.reply)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(raw)
			})
			defer cleanup()

			_, err := sc.Login(context.Background(), "user@example.com", "secret", "", nil)
			if err == nil {
				t.Fatal("expected login rejection error, got nil")
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q missing %q", err.Error(), part)
				}
			}
		})
	}
}

func TestStoreClientLoginTwoFactorCodeRejectedSentinel(t *testing.T) {
	t.Parallel()

	sc, cleanup := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bag.xml") {
			raw, _ := plist.MarshalXML(map[string]any{
				"urlBag": map[string]any{
					"authenticateAccount": "https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/authenticate",
				},
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
		raw, _ := plist.MarshalXML(map[string]any{
			"errorCode":       "-22947",
			"customerMessage": "MZFinance.BadLogin.Configurator_message",
		})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})
	defer cleanup()

	// Without code -> ErrTwoFactorRequired
	if _, err := sc.Login(context.Background(), "user@example.com", "secret", "", nil); !errors.Is(err, ErrTwoFactorRequired) {
		t.Fatalf("expected ErrTwoFactorRequired, got %v", err)
	}
	// With 6-digit code -> ErrTwoFactorCodeRejected
	if _, err := sc.Login(context.Background(), "user@example.com", "secret", "123456", nil); !errors.Is(err, ErrTwoFactorCodeRejected) {
		t.Fatalf("expected ErrTwoFactorCodeRejected, got %v", err)
	}
	// With non-digit 6-char code -> rejected before network
	if _, err := sc.Login(context.Background(), "user@example.com", "secret", "12ab56", nil); err == nil {
		t.Fatal("expected non-digit verification code to fail validation")
	}
}
