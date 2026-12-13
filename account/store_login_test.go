package account

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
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

func TestStoreClientAndroidUAStorefrontLocaleAndBagQuery(t *testing.T) {
	t.Parallel()

	prof := testStoreProfile()
	prof.Storefront = "143462-1,29"
	wantUA := fairplay.AndroidUserAgent(prof.AndroidID)
	if got := prof.UserAgent(); got != wantUA {
		t.Fatalf("profile.UserAgent() = %q, want %q", got, wantUA)
	}

	var seenBagURL, seenBagUA, seenAuthLang string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bag.xml") {
			seenBagURL = r.URL.RequestURI()
			seenBagUA = r.Header.Get("User-Agent")
			raw, _ := json.Marshal(map[string]any{
				"urlBag": map[string]any{
					"authenticateAccount": "https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/authenticate",
					"storeFrontId":        "143462",
				},
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
		seenAuthLang = r.Header.Get("Accept-Language")
		raw, _ := plist.MarshalXML(map[string]any{
			"m-allowed":     true,
			"dsPersonId":    "555",
			"passwordToken": "tok-jp",
		})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	hc := srv.Client()
	orig := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = srv.Listener.Addr().String()
		return orig.RoundTrip(clone)
	})
	sc, err := NewStoreClient(hc, prof)
	if err != nil {
		t.Fatal(err)
	}
	sc.SetSAP(testReadySAP())

	sess, err := sc.Login(context.Background(), "jp@example.com", "pw", "", nil)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !strings.Contains(seenBagURL, "format=json&locale=ja-JP") {
		t.Fatalf("bag request URI = %q, want format=json&locale=ja-JP", seenBagURL)
	}
	if seenBagUA != wantUA {
		t.Fatalf("bag User-Agent = %q, want %q", seenBagUA, wantUA)
	}
	if seenAuthLang != "ja-JP" {
		t.Fatalf("Accept-Language = %q, want ja-JP", seenAuthLang)
	}
	if sess.UserAgent != wantUA {
		t.Fatalf("session.UserAgent = %q, want %q", sess.UserAgent, wantUA)
	}

	// DeviceProfile JSON round-trip preserves explicit user_agent.
	prof.Agent = wantUA
	rawProf, err := prof.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := UnmarshalDeviceProfile(rawProf)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Agent != wantUA {
		t.Fatalf("reloaded.Agent = %q, want %q", reloaded.Agent, wantUA)
	}
}

func TestFirstBootLoginSPChallengeProvisioning(t *testing.T) {
	t.Parallel()

	devID, err := fairplay.IdentityFromUsername("firstboot@example.com")
	if err != nil {
		t.Fatal(err)
	}
	wantSPIM := []byte("SPIM-CHALLENGE-BYTES-347")
	wantSPIMB64 := base64.StdEncoding.EncodeToString(wantSPIM)

	var (
		mu          sync.Mutex
		authCalls   int
		firstAMD    string
		firstAMDM   string
		secondAMD   string
		secondAMDM  string
		gotSPIM     []byte
		provisioned bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bag.xml") {
			raw, _ := json.Marshal(map[string]any{
				"urlBag": map[string]any{
					"authenticateAccount":     "https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/authenticate",
					"amd-finish-provisioning": "https://auth.itunes.apple.com/auth/v1/otp/1.5/finish",
				},
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
		mu.Lock()
		authCalls++
		call := authCalls
		mu.Unlock()

		if call == 1 {
			firstAMD = r.Header.Get("X-Apple-AMD")
			firstAMDM = r.Header.Get("X-Apple-AMD-M")
			w.Header().Set(AMDDataHeader, wantSPIMB64)
			w.Header().Set(AMDActionHeader, "SP")
			raw, _ := plist.MarshalXML(map[string]any{
				"m-allowed":       false,
				"customerMessage": "AMD-Action::SP",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
		secondAMD = r.Header.Get("X-Apple-AMD")
		secondAMDM = r.Header.Get("X-Apple-AMD-M")
		raw, _ := plist.MarshalXML(map[string]any{
			"m-allowed":     true,
			"dsPersonId":    "777888",
			"passwordToken": "pt-after-sp",
		})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	hc := srv.Client()
	orig := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = srv.Listener.Addr().String()
		return orig.RoundTrip(clone)
	})

	sc, err := NewFirstBootStoreClient(hc, devID, "143465-2,29")
	if err != nil {
		t.Fatal(err)
	}
	sc.SetSAP(testReadySAP())
	sc.SetProvisioner(func(ctx context.Context, spim []byte, _ map[string]any, _ http.Header) (*DeviceProfile, error) {
		gotSPIM = append([]byte(nil), spim...)
		provisioned = true
		p := testStoreProfile()
		p.AndroidID = devID.AndroidID
		p.GUID = devID.GUID
		p.DeviceID = devID.DeviceID
		p.Storefront = "143465-2,29"
		p.Agent = fairplay.AndroidUserAgent(devID.AndroidID)
		return p, nil
	})

	sess, err := sc.Login(context.Background(), "firstboot@example.com", "secret", "", nil)
	if err != nil {
		t.Fatalf("first-boot Login failed: %v", err)
	}
	if !provisioned || string(gotSPIM) != string(wantSPIM) {
		t.Fatalf("provisioned=%v gotSPIM=%q want=%q", provisioned, gotSPIM, wantSPIM)
	}
	if firstAMD != "" || firstAMDM != "" {
		t.Fatalf("first-boot attempt 1 should omit AMD headers, got AMD=%q AMD-M=%q", firstAMD, firstAMDM)
	}
	if secondAMD == "" || secondAMDM == "" {
		t.Fatalf("replayed login after SP should send AMD headers, got AMD=%q AMD-M=%q", secondAMD, secondAMDM)
	}
	if sess.DSID != "777888" || sess.PasswordToken != "pt-after-sp" || sess.MachineID == "" {
		t.Fatalf("unexpected session after SP bootstrap: %+v", sess)
	}
	if sc.Profile() == nil || sc.Profile().GUID != devID.GUID {
		t.Fatalf("StoreClient did not adopt provisioned profile")
	}
}

func TestOpenSAPSessionSendsXPRegisterProbe(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		seenURLs []string
		seenUA   string
	)
	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			seenURLs = append(seenURLs, req.URL.String())
			if req.URL.String() == xpRegisterURL {
				seenUA = req.Header.Get("User-Agent")
			}
			mu.Unlock()
			if req.URL.String() == xpRegisterURL {
				return nil, errors.New("probe network error should be ignored")
			}
			return nil, errors.New("stop at cert fetch")
		}),
	}
	bag := map[string]any{
		"sign-sap-setup-cert": "https://buy.itunes.apple.com/cert",
		"sign-sap-setup":      "https://buy.itunes.apple.com/sap",
	}
	_, _ = openSAPSession(context.Background(), hc, bag, map[string]string{"User-Agent": "Music/6.0 test"}, "android")

	if len(seenURLs) < 2 || seenURLs[0] != xpRegisterURL || seenURLs[1] != "https://buy.itunes.apple.com/cert" {
		t.Fatalf("expected xp register probe before cert fetch, got %v", seenURLs)
	}
	if seenUA != "Music/6.0 test" {
		t.Fatalf("xp register probe User-Agent = %q, want %q", seenUA, "Music/6.0 test")
	}
}

func TestProvisionStoreAndroidControlHeadersAndLUOverride(t *testing.T) {
	t.Parallel()

	devID, err := fairplay.BuildIdentity("4b83c5e60a33f2d6", "", "derived")
	if err != nil {
		t.Fatal(err)
	}
	wantUA := fairplay.AndroidUserAgent(devID.AndroidID)
	wantCI := fairplay.AndroidClientInfo(devID.AndroidID)
	luSum := sha256.Sum256([]byte(devID.DeviceID))
	wantLU := hex.EncodeToString(luSum[:])

	var captured []struct {
		url     string
		headers http.Header
	}
	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			captured = append(captured, struct {
				url     string
				headers http.Header
			}{url: req.URL.String(), headers: req.Header.Clone()})

			var payload map[string]any
			switch {
			case strings.Contains(req.URL.Path, "bag.xml"):
				payload = map[string]any{
					"urlBag": map[string]any{
						"amd-finish-provisioning": "https://auth.itunes.apple.com/auth/v1/otp/1.5/finish",
					},
				}
			case req.URL.Host == "gsa.apple.com":
				payload = map[string]any{
					"urls": map[string]any{
						"midStartProvisioning": "https://gsd.apple.com/grandslam/MidService/startMachineProvisioning",
					},
				}
			case req.URL.Host == "gsd.apple.com":
				// Fail cleanly after capturing headers so we verify all control headers without needing a real SPIM.
				return &http.Response{
					StatusCode: http.StatusTeapot,
					Header:     http.Header{},
					Body:       http.NoBody,
				}, nil
			default:
				return nil, errors.New("unexpected URL: " + req.URL.String())
			}
			raw, _ := plist.MarshalXML(payload)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       ioNopCloserBytes(raw),
			}, nil
		}),
	}

	_, err = ProvisionStoreWithOptions(context.Background(), hc, devID, ProvisionStoreOptions{
		Storefront: "143465-2,29",
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 418") {
		t.Fatalf("expected HTTP 418 stop at gsd start, got: %v", err)
	}
	if len(captured) != 3 {
		t.Fatalf("captured %d requests, want 3", len(captured))
	}
	bagHdr := captured[0].headers
	if bagHdr.Get("User-Agent") != wantUA || bagHdr.Get("Accept-Language") != "zh-CN" {
		t.Fatalf("bag headers = UA:%q Lang:%q, want UA:%q Lang:zh-CN", bagHdr.Get("User-Agent"), bagHdr.Get("Accept-Language"), wantUA)
	}
	for idx, req := range captured[1:] {
		h := req.headers
		if h.Get("User-Agent") != "AppleMusic/6.0" ||
			h.Get("X-Apple-Client-App-Name") != "Music" ||
			h.Get("X-MMe-Client-Info") != wantCI ||
			h.Get("X-Apple-I-MD-LU") != wantLU ||
			h.Get("X-Apple-Locale") != "zh_CN" ||
			h.Get("X-Apple-I-TimeZone") != "Asia/Shanghai" {
			t.Fatalf("control req[%d] (%s) headers mismatch: %+v", idx, req.url, h)
		}
	}
}

func TestDeviceProfileNormalizesLegacyAndroidDTAndTurkeyStorefront(t *testing.T) {
	p := &DeviceProfile{
		AndroidID:    "4b83c5e60a33f2d6",
		PlatformName: "store",
		Agent:        "Music/6.0 Android/13 model/CPH2451 build/TP1A.220905.001 (dt:64)",
	}
	for _, platform := range []string{"store", "  android ", " \t"} {
		p.PlatformName = platform
		if got := p.UserAgent(); got != "Music/6.0 Android/13 model/CPH2451 build/TP1A.220905.001 (dt:66)" {
			t.Fatalf("UserAgent() = %q", got)
		}
	}
	loc, tz := StorefrontRegion("143480-2,31")
	if loc != "tr_TR" || tz != "Europe/Istanbul" {
		t.Fatalf("StorefrontRegion(143480-2,31) = (%q, %q), want (tr_TR, Europe/Istanbul)", loc, tz)
	}
}

func TestStoreLoginRetriesCrossStorefrontSetUserAndReset(t *testing.T) {
	var nativeCalls int
	var seenStorefronts []string
	var seenLangs []string
	var seenCookies []string

	sc, cleanup := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "bag.xml"):
			raw, _ := plist.MarshalXML(map[string]any{
				"storeFrontId":             "143441",
				"storefront-header-suffix": "-1,29",
				"authenticateAccount":      "https://auth.example/native",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		case r.URL.Path == "/native":
			nativeCalls++
			seenStorefronts = append(seenStorefronts, r.Header.Get("X-Apple-Store-Front"))
			seenLangs = append(seenLangs, r.Header.Get("Accept-Language"))
			seenCookies = append(seenCookies, r.Header.Get("Cookie"))
			w.Header().Set("X-Set-Apple-Store-Front", "143480-2,31")
			if nativeCalls == 1 {
				w.Header().Add("Set-Cookie", "itspod=6; Path=/")
				raw, _ := plist.MarshalXML(map[string]any{
					"action":    map[string]any{"kind": "SetUserAndReset"},
					"m-allowed": false,
				})
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(raw)
				return
			}
			raw, _ := plist.MarshalXML(map[string]any{
				"action":        map[string]any{"kind": "SetUserAndReset"},
				"m-allowed":     true,
				"dsPersonId":    "17741610157",
				"passwordToken": "tr-token",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	sess, err := sc.Login(context.Background(), "user@example.com", "pw", "", nil)
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if nativeCalls != 2 {
		t.Fatalf("nativeCalls = %d, want 2", nativeCalls)
	}
	if seenStorefronts[0] != "143441-1,29" || seenStorefronts[1] != "143480-2,31" {
		t.Fatalf("seenStorefronts = %v", seenStorefronts)
	}
	if seenLangs[1] != "tr-TR" {
		t.Fatalf("retry Accept-Language = %q, want tr-TR", seenLangs[1])
	}
	if !strings.Contains(seenCookies[1], "itspod=6") {
		t.Fatalf("retry Cookie = %q, want itspod=6", seenCookies[1])
	}
	if sess.Storefront != "143480-2,31" || sess.PasswordToken != "tr-token" {
		t.Fatalf("unexpected session: %+v", sess)
	}
}

func TestStoreLoginExistingProfileSkipsSPReprovisioning(t *testing.T) {
	provisionerCalled := false
	sc, cleanup := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "bag.xml"):
			raw, _ := plist.MarshalXML(map[string]any{
				"storeFrontId":             "143441",
				"storefront-header-suffix": "-1,29",
				"authenticateAccount":      "https://auth.example/native",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		case r.URL.Path == "/native":
			w.Header().Set("X-Apple-AMD-Action", "SP")
			w.Header().Set("X-Apple-AMD-Data", base64.StdEncoding.EncodeToString([]byte("spim-payload")))
			raw, _ := plist.MarshalXML(map[string]any{
				"m-allowed":       false,
				"customerMessage": "AMD-Action::SP",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	sc.SetProvisioner(func(context.Context, []byte, map[string]any, http.Header) (*DeviceProfile, error) {
		provisionerCalled = true
		return nil, errors.New("should not be called")
	})

	_, err := sc.Login(context.Background(), "user@example.com", "pw", "", nil)
	if err == nil {
		t.Fatal("expected SP rejection error when profile already has valid ADI")
	}
	if provisionerCalled {
		t.Fatal("existing provisioned profile must not invoke SP login provisioner")
	}
}

func TestStoreLoginPost2FASetUserAndResetClearsCode(t *testing.T) {
	nativeCalls := 0
	var seenPasswords []string

	sc, cleanup := newMockStoreClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "bag.xml"):
			raw, _ := plist.MarshalXML(map[string]any{
				"storeFrontId":             "143441",
				"storefront-header-suffix": "-1,29",
				"authenticateAccount":      "https://auth.example/native",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		case r.URL.Path == "/native":
			nativeCalls++
			var bodyBytes []byte
			if r.Body != nil {
				bodyBytes, _ = io.ReadAll(r.Body)
			}
			reqDoc, _ := plist.UnmarshalXMLDict(bodyBytes)
			seenPasswords = append(seenPasswords, stringField(reqDoc, "password"))
			if nativeCalls == 1 {
				w.Header().Set("X-Set-Apple-Store-Front", "143480-2,31")
				raw, _ := plist.MarshalXML(map[string]any{
					"action":    map[string]any{"kind": "SetUserAndReset"},
					"m-allowed": false,
				})
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(raw)
				return
			}
			raw, _ := plist.MarshalXML(map[string]any{
				"action":        map[string]any{"kind": "SetUserAndReset"},
				"m-allowed":     true,
				"dsPersonId":    "17741610157",
				"passwordToken": "tr-post-2fa",
			})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	sess, err := sc.Login(context.Background(), "user@example.com", "pw", "654321", nil)
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if nativeCalls != 2 || len(seenPasswords) != 2 {
		t.Fatalf("nativeCalls=%d seenPasswords=%v", nativeCalls, seenPasswords)
	}
	if seenPasswords[0] != "pw654321" || seenPasswords[1] != "pw" {
		t.Fatalf("expected consumed 2FA code cleared on retry, got %v", seenPasswords)
	}
	if sess.PasswordToken != "tr-post-2fa" {
		t.Fatalf("unexpected token: %q", sess.PasswordToken)
	}

	// Verify UnmarshalStoreSession normalizes legacy dt!=66 User-Agent.
	loaded, err := UnmarshalStoreSession([]byte(`{"guid":"G","userAgent":"Music/6.0 Android/13 model/Pixel 7 build/TQ3A.230805.001 (dt:65) ","storefront":"143480-2,31","dsid":"1","passwordToken":"tok"}`))
	if err != nil {
		t.Fatalf("UnmarshalStoreSession failed: %v", err)
	}
	if loaded.UserAgent != "Music/6.0 Android/13 model/Pixel 7 build/TQ3A.230805.001 (dt:66)" {
		t.Fatalf("loaded.UserAgent = %q", loaded.UserAgent)
	}
}

func TestProvisionStoreSyncsAuthoritativeClockAndProfileJSONInterop(t *testing.T) {
	// 1. ProvisionStoreWithOptions updates X-Apple-I-Client-Time from authoritative bag.xml Date header.
	var gsaClientTime string
	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "bag.xml") {
				raw, _ := plist.MarshalXML(map[string]any{
					"urlBag": map[string]any{
						"amd-finish-provisioning": "https://auth.itunes.apple.com/auth/v1/otp/1.5/finish",
					},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Date": {"Fri, 01 Jan 2027 00:00:00 GMT"},
					},
					Body: ioNopCloserBytes(raw),
				}, nil
			}
			gsaClientTime = req.Header.Get("X-Apple-I-Client-Time")
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       ioNopCloserBytes(nil),
			}, nil
		}),
	}
	id, err := fairplay.BuildIdentity("4b83c5e60a33f2d6", "", "test")
	if err != nil {
		t.Fatalf("BuildIdentity: %v", err)
	}
	_, err = ProvisionStoreWithOptions(context.Background(), hc, id, ProvisionStoreOptions{Storefront: "143462-1,29"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
	if !strings.HasPrefix(gsaClientTime, "2027-01-01T00:00:0") {
		t.Fatalf("X-Apple-I-Client-Time = %q, expected synced 2027-01-01T00:00:0xZ", gsaClientTime)
	}

	// 2. stateBodyJSON accepts uint64 integer, hex string ("0xffffffffffffffff"), and decimal string,
	// while still marshaling as JSON integer 18446744073709551615.
	for _, rawProfile := range []string{`18446744073709551615`, `"0xffffffffffffffff"`, `"18446744073709551615"`} {
		payload := `{"profile":` + rawProfile + `,"profile_data":"` + strings.Repeat("aa", 60) +
			`","secondary":"` + strings.Repeat("bb", 272) +
			`","encrypted_seed":"` + strings.Repeat("cc", 32) +
			`","extra_data":"0000000000000000"}`
		var j stateBodyJSON
		if err := json.Unmarshal([]byte(payload), &j); err != nil {
			t.Fatalf("Unmarshal(%s): %v", rawProfile, err)
		}
		sb, err := stateBodyFromJSON(j)
		if err != nil {
			t.Fatalf("stateBodyFromJSON(%s): %v", rawProfile, err)
		}
		if sb.Profile != ProfileStore {
			t.Fatalf("Profile = 0x%x, want 0x%x", sb.Profile, ProfileStore)
		}
		encoded, err := json.Marshal(sb.ToJSON())
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if !strings.Contains(string(encoded), `"profile":18446744073709551615`) {
			t.Fatalf("marshaled stateBodyJSON missing integer uint64 max: %s", string(encoded))
		}
	}

	// 3. ServiceErrorHint diagnoses AMD-Action::SM and AMD-Action::RP.
	if hint := ServiceErrorHint("AMD-Action::SM"); !strings.Contains(hint, "system clock") {
		t.Fatalf("ServiceErrorHint(AMD-Action::SM) = %q", hint)
	}
	if hint := ServiceErrorHint("AMD-Action::RP"); !strings.Contains(hint, "re-provision") {
		t.Fatalf("ServiceErrorHint(AMD-Action::RP) = %q", hint)
	}
}

type bytesReadCloser struct{ *strings.Reader }

func (bytesReadCloser) Close() error { return nil }

func ioNopCloserBytes(b []byte) bytesReadCloser {
	return bytesReadCloser{strings.NewReader(string(b))}
}
