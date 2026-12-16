package account

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func TestWindowsADIGoldenVectors(t *testing.T) {
	hEmpty := windowsGSAHash(nil)
	if got := hex.EncodeToString(hEmpty[:]); got != "18bd8a5c0e1cf6142746a2166ca7ac8298fcb5fe7e6417c8fbd4931b37ecfd0d" {
		t.Fatalf("windowsGSAHash(empty) = %s", got)
	}
	hHello := windowsGSAHash([]byte("hello windows adi"))
	if got := hex.EncodeToString(hHello[:]); got != "619b6bf2020c3b3c6a9385f8e2fef312c4c55bbc55fe856b87771ebe730817f9" {
		t.Fatalf("windowsGSAHash(hello) = %s", got)
	}
	b80 := make([]byte, 80)
	for i := range b80 {
		b80[i] = byte(i)
	}
	h80 := windowsGSAHash(b80)
	if got := hex.EncodeToString(h80[:]); got != "8a24458335a1d1f2a4b3efd0cb3de67e43225e7c3f37fb5724897d5a718af50c" {
		t.Fatalf("windowsGSAHash(80B) = %s", got)
	}

	sec := make([]byte, 208)
	for i := range sec {
		sec[i] = byte((i*17 + 3) & 0xFF)
	}
	key, err := decodeWindowsDeviceKey(sec)
	if err != nil {
		t.Fatalf("decodeWindowsDeviceKey: %v", err)
	}
	if got := hex.EncodeToString(key); got != "2cdf84e99cccca8a3ba416cf7a9f9564" {
		t.Fatalf("win device key = %s", got)
	}

	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	otp, err := generateWindowsOTP(seed, 56789012, key)
	if err != nil {
		t.Fatalf("generateWindowsOTP: %v", err)
	}
	if got := hex.EncodeToString(otp); got != "5eea3af791830c49479fd79f9a7d0476" {
		t.Fatalf("win otp = %s", got)
	}

	guid, err := windowsMachineGUID([]byte("test-seed"))
	if err != nil {
		t.Fatalf("WindowsMachineGUID: %v", err)
	}
	if guid != "D63CD08D.82AA4EB4.8E0CC64F.B466E909.BFC38796.64C5CAA8.D8CDEDA7" {
		t.Fatalf("WindowsMachineGUID = %s", guid)
	}
}

func TestWindowsSRPGoldenVectors(t *testing.T) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i + 1)
	}
	srp, err := newSRPClient(secret)
	if err != nil {
		t.Fatalf("newSRPClient: %v", err)
	}
	B := new(big.Int).Exp(srpGenerator, big.NewInt(12345), srpGroupPrime).Bytes()

	cases := []struct {
		proto string
		m1    string
		m2    string
		sk    string
	}{
		{
			proto: "s2k",
			m1:    "0b2d67b581244dc23a708f7d27f89b070770fc895b9f2c89cbb22f351b9cf18c",
			m2:    "8c6697bd59af9f06f9dd1a98492ac0417e1f24d4c6991d672c3dbd4f0211370c",
			sk:    "3129f98b10d42c3149e3d2adb7cd549f1a9efb9398bb1d83797fb69e8dc7d5c8",
		},
		{
			proto: "s2k_fo",
			m1:    "301c1862029b24a1b8dc74165683828b40351b7c9ce4014fcafa461e27e53946",
			m2:    "8d4cd4d034ed2f24d8132057ba8aab443277775a34d1f680bc15f5c307541b90",
			sk:    "31aa948c0d51a97024bcbe70c0fc4f486997aed9a589232c44a80b6e1092ec7a",
		},
	}
	for _, tc := range cases {
		m1, m2, sk, err := srp.computeProof(B, []byte("0123456789abcdef"), 1000, "alice@example.com", "secret-pass", tc.proto)
		if err != nil {
			t.Fatalf("%s computeProof: %v", tc.proto, err)
		}
		if hex.EncodeToString(m1) != tc.m1 {
			t.Fatalf("%s m1 = %x, want %s", tc.proto, m1, tc.m1)
		}
		if hex.EncodeToString(m2) != tc.m2 {
			t.Fatalf("%s m2 = %x, want %s", tc.proto, m2, tc.m2)
		}
		if hex.EncodeToString(sk) != tc.sk {
			t.Fatalf("%s sk = %x, want %s", tc.proto, sk, tc.sk)
		}
	}
}

func makeSignedTestSPIM(t *testing.T, targetKey []byte) []byte {
	t.Helper()
	sp, err := parseProvStartParams()
	if err != nil {
		t.Fatalf("parseProvStartParams: %v", err)
	}
	end, err := parseProvEndParams()
	if err != nil {
		t.Fatalf("parseProvEndParams: %v", err)
	}
	params := sp.responseKey

	// Find an invertible 64B tail.
	var tail64 []byte
	var matrices [4][8]byte
	for idx := 0; idx < 5000; idx++ {
		h := sha512.Sum512([]byte(fmt.Sprintf("win-spim-tail-%d", idx)))
		ok := true
		for mIdx, mc := range params.inputMatrixCodecs {
			basis := mc.basisOffset
			for _, col := range mc.columns {
				img := applyLinear(col.columnMap[:], h[col.sourceByte])
				for bit := uint(0); bit < 8; bit++ {
					if (col.rowMask>>bit)&1 != 0 {
						basis[bit] ^= img
					}
				}
			}
			if _, err := invertByteMap(basis); err != nil {
				ok = false
				break
			}
			matrices[mIdx] = basis
		}
		if ok {
			tail64 = h[:]
			break
		}
	}
	if len(tail64) != 64 {
		t.Fatal("failed to locate invertible SPIM tail")
	}

	var invDec, invEnc [4][8]byte
	for i := 0; i < 4; i++ {
		var err error
		if invDec[i], err = invertByteMap(params.decodedKeyMaps[i]); err != nil {
			t.Fatal(err)
		}
		if invEnc[i], err = invertByteMap(params.encodedKeyMaps[i]); err != nil {
			t.Fatal(err)
		}
	}
	sched, err := expandAES128Key(targetKey)
	if err != nil {
		t.Fatal(err)
	}
	material := make([]byte, 240)
	for pos := 0; pos < 176; pos++ {
		want := sched[pos/16][pos%16]
		row := pos % 4
		v := applyLinear(invDec[row][:], want)
		v = applyLinear(matrices[row][:], v)
		v ^= params.roundKeyMasks[pos]
		material[pos] = applyLinear(invEnc[row][:], v)
	}
	copy(material[176:240], tail64)

	prev := append([]byte(nil), sp.spim.iv[:]...)
	encMat := make([]byte, 240)
	for off := 0; off < 240; off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = material[off+i] ^ prev[i]
		}
		prev, err = aesBlockEncrypt(sp.spim.key[:], blk)
		if err != nil {
			t.Fatal(err)
		}
		copy(encMat[off:off+16], prev)
	}

	body := make([]byte, 347)
	binary.BigEndian.PutUint32(body[0:4], 4)
	binary.BigEndian.PutUint32(body[4:8], 240)
	copy(body[8:248], encMat)
	for i := 0; i < 16; i++ {
		body[248+i] = byte(i*11 + 3)
	}
	binary.BigEndian.PutUint32(body[264:268], 52)
	binary.BigEndian.PutUint32(body[268:272], 4)
	for i := 0; i < 48; i++ {
		body[272+i] = byte(i*13 + 7)
	}
	binary.BigEndian.PutUint32(body[320:324], provPTMMarker)
	sum := sha1.Sum(body[4:324])
	tag, err := transformEndDigest(sum[:], end.authKey[:])
	if err != nil {
		t.Fatal(err)
	}
	copy(body[324:344], tag)
	return body
}

func makeSignedTestPTM(t *testing.T, spim, trustKey, payload, iv []byte) []byte {
	t.Helper()
	end, err := parseProvEndParams()
	if err != nil {
		t.Fatal(err)
	}
	material, err := decodeSPIMMaterial(spim[8:248], end.spim)
	if err != nil {
		t.Fatal(err)
	}
	respKey, err := decodeResponseKey(material, end.responseKey)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := aesBlockEncrypt(respKey, trustKey)
	if err != nil {
		t.Fatal(err)
	}
	payloadKey, err := aesBlockEncrypt(end.keyDerivationKey[:], inter)
	if err != nil {
		t.Fatal(err)
	}
	prev := append([]byte(nil), iv...)
	ct := make([]byte, len(payload))
	for off := 0; off < len(payload); off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = payload[off+i] ^ prev[i]
		}
		prev, err = aesBlockEncrypt(payloadKey, blk)
		if err != nil {
			t.Fatal(err)
		}
		copy(ct[off:off+16], prev)
	}
	size := len(ct) + 55
	pkt := make([]byte, size)
	binary.BigEndian.PutUint32(pkt[0:4], 4)
	copy(pkt[4:20], iv)
	binary.BigEndian.PutUint32(pkt[20:24], uint32(len(ct)))
	copy(pkt[24:24+len(ct)], ct)
	binary.BigEndian.PutUint32(pkt[size-31:size-27], provPTMMarker)
	sum := sha1.Sum(pkt[4 : size-27])
	tag, err := transformEndDigest(sum[:], end.authKey[:])
	if err != nil {
		t.Fatal(err)
	}
	copy(pkt[size-27:size-7], tag)
	return pkt
}

func TestWindowsGrandSlamProvisioningRoundTrip(t *testing.T) {
	spim := makeSignedTestSPIM(t, []byte("0123456789abcdef"))
	selRand := make([]byte, 64)
	for i := range selRand {
		selRand[i] = byte(i + 1)
	}
	hw := make([]byte, 20)
	for i := range hw {
		hw[i] = byte(0xA0 + i)
	}
	entropy := bodyEntropy{
		SessionRandom: make([]byte, 32),
		FirstNonce:    make([]byte, 20),
		SecondNonce:   make([]byte, 20),
		Padding:       make([]byte, 12),
	}
	for i := range entropy.SessionRandom {
		entropy.SessionRandom[i] = byte(0x20 + i)
	}
	nonce := []byte("0123456789ABCDEF")
	sess, err := newGrandSlamProvisioningSession(spim, selRand, hw, entropy, nonce, 1733700000, platformWindows)
	if err != nil {
		t.Fatalf("newGrandSlamProvisioningSession: %v", err)
	}
	if len(sess.Request()) != provGSAPktLen {
		t.Fatalf("cpim length = %d, want %d", len(sess.Request()), provGSAPktLen)
	}

	sec := make([]byte, windowsSecondarySize)
	for i := range sec {
		sec[i] = byte((i*17 + 3) & 0xFF)
	}
	payload := make([]byte, windowsSecondarySize+48)
	binary.BigEndian.PutUint32(payload[0:4], windowsSecondarySize)
	copy(payload[4:4+windowsSecondarySize], sec)
	binary.BigEndian.PutUint32(payload[windowsSecondarySize+4:windowsSecondarySize+8], 32)
	copy(payload[windowsSecondarySize+8:windowsSecondarySize+40], entropy.SessionRandom)

	trustKey := []byte("fedcba9876543210")
	ptm := makeSignedTestPTM(t, spim, trustKey, payload, []byte("1122334455667788"))
	state, err := sess.Finish(ptm, trustKey)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if state.Profile != profileGrandSlam || len(state.Secondary) != windowsSecondarySize {
		t.Fatalf("unexpected state: profile=0x%x sec=%d", state.Profile, len(state.Secondary))
	}

	prof := &DeviceProfile{
		GUID:          "AABBCCDD.11223344.55667788.99AABBCC.DDEEFF00.11223344.55667788",
		State:         state,
		DeviceID:      "11111111-2222-4333-8444-555555555555",
		LocalUserHash: "0123456789ABCDEF",
		RoutingInfo:   "17106176",
		PlatformName:  "windows",
	}
	hdrs, err := prof.anisetteHeaders(1733700000)
	if err != nil {
		t.Fatalf("AnisetteHeaders: %v", err)
	}
	rawOTP, err := base64.StdEncoding.DecodeString(hdrs["X-Apple-I-MD"])
	if err != nil || len(rawOTP) != 28 || rawOTP[3] != 5 || rawOTP[27] != 2 {
		t.Fatalf("unexpected Windows OTP envelope: len=%d err=%v raw=%x", len(rawOTP), err, rawOTP)
	}
	if hdrs["User-Agent"] != "iCloud/7.4" || hdrs["X-Apple-I-MD-RINFO"] != "17106176" {
		t.Fatalf("unexpected anisette headers: %+v", hdrs)
	}
}

func TestStoreLoginDirectNativeConfirmationAndBodyCookies(t *testing.T) {
	// Direct native confirmation (m-allowed=true, dsPersonId+passwordToken, empty action)
	// plus structured cookies dict in plist body.
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bag":
			body, _ := plist.MarshalXML(map[string]any{
				"authenticateAccount": srv.URL + "/auth",
				"storeFrontId":        "143441",
			})
			_, _ = w.Write(body)
		case "/auth":
			body, _ := plist.MarshalXML(map[string]any{
				"m-allowed":     true,
				"dsPersonId":    "123456789",
				"passwordToken": "tok-direct-native",
				"cookies": map[string]any{
					"itspod": map[string]any{
						"value":  "42",
						"domain": ".apple.com",
						"path":   "/",
					},
				},
			})
			_, _ = w.Write(body)
		}
	}))
	defer srv.Close()

	// Build a minimal valid Store profile + ready SAPSession.
	sec := make([]byte, 272)
	prof := &DeviceProfile{
		AndroidID: "0123456789abcdef",
		GUID:      "AABBCCDDEEFF",
		StoreGUID: "AABBCCDDEEFF",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     sec,
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		Storefront: "143441-1,29",
	}
	sap := &SAPSession{
		macKey: make([]byte, 16),
		blob:   make([]byte, 448),
	}
	sc, err := newStoreClientWithOptions(srv.Client(), prof, storeClientOptions{
		BagURL: srv.URL + "/bag",
		SAP:    sap,
	})
	if err != nil {
		t.Fatalf("NewStoreClientWithOptions: %v", err)
	}
	sess, err := sc.Login(context.Background(), "alice@example.com", "pw", "", nil)
	if err != nil {
		t.Fatalf("direct native login failed: %v", err)
	}
	if sess.DSID != "123456789" || sess.PasswordToken != "tok-direct-native" {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if pod := ResolveStorePod(sess); pod != "42" {
		t.Fatalf("merged body cookie itspod = %q, want 42", pod)
	}
}

func TestFormatStoreRejectionSurfacesDialogAndStatus(t *testing.T) {
	msg := formatStoreRejection(map[string]any{
		"status":          int64(420),
		"customerMessage": "Review Required",
		"action":          map[string]any{"kind": "OpenURL"},
		"dialog": map[string]any{
			"kind":        "terms",
			"explanation": "Please accept updated terms in Settings.",
		},
	}, "auth: store login rejected")
	for _, want := range []string{
		"status 420",
		"action OpenURL",
		"dialog terms",
		"Please accept updated terms",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("rejection message %q missing %q", msg, want)
		}
	}
}

func TestDecryptGSASessionBlobRoundTrip(t *testing.T) {
	sessKey := make([]byte, 32)
	for i := range sessKey {
		sessKey[i] = byte(i + 7)
	}
	plain := []byte("<dict><key>adsid</key><string>001122-33</string></dict>")
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), make([]byte, pad)...)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	ck := hmacSHA256Bytes(sessKey, []byte("extra data key:"))
	iv := hmacSHA256Bytes(sessKey, []byte("extra data iv:"))[:16]
	blk, _ := aes.NewCipher(ck)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, padded)

	got, err := decryptGSASessionBlob(ct, sessKey)
	if err != nil {
		t.Fatalf("decryptGSASessionBlob: %v", err)
	}
	doc, err := parseGSASessionPlist(got)
	if err != nil {
		t.Fatalf("parseGSASessionPlist: %v", err)
	}
	if stringField(doc, "adsid") != "001122-33" {
		t.Fatalf("unexpected adsid: %+v", doc)
	}
	_ = time.Now()
}

type rewriteHostTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (r *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = r.target.Scheme
	clone.URL.Host = r.target.Host
	return r.base.RoundTrip(clone)
}

func TestWindowsGrandSlamClientConcurrentLookupNoRace(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(15 * time.Millisecond)
		body, _ := plist.MarshalXML(map[string]any{
			"urls": map[string]any{"gsService": "https://gsa.apple.com/grandslam/GsService2"},
		})
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	target, _ := url.Parse(srv.URL)
	hc := &http.Client{Transport: &rewriteHostTransport{base: srv.Client().Transport, target: target}}
	winProf := &DeviceProfile{
		State: StateBody{
			Profile:       profileGrandSlam,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, windowsSecondarySize),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		DeviceID:      "11223344-5566-7788-99AA-BBCCDDEEFF00",
		LocalUserHash: "LUHASH",
		RoutingInfo:   "17106176",
		PlatformName:  "windows",
	}
	cli, err := newWindowsGrandSlamClient(hc, winProf, nil, func() time.Time { return time.Unix(1743703500, 0).UTC() })
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			urls, err := cli.Lookup(context.Background())
			if err != nil {
				errs <- err
				return
			}
			// Mutate returned copy to verify isolation.
			urls["gsService"] = "mutated"
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Lookup error: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 4 lookups into 1 HTTP call, got %d", hits.Load())
	}
	if got := cli.urlFor("gsService"); got != "https://gsa.apple.com/grandslam/GsService2" {
		t.Fatalf("cached gsService mutated to %q", got)
	}
}

func TestEstablishWindowsPlaybackContextFallbackPropagatesHTTPErrors(t *testing.T) {
	guid, err := fairplay.BuildGUID("0123456789abcdef", "", "")
	if err != nil {
		t.Fatal(err)
	}
	storeProf := &DeviceProfile{
		AndroidID: "0123456789abcdef",
		GUID:      guid,
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	winProf := &DeviceProfile{
		State: StateBody{
			Profile:       profileGrandSlam,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, windowsSecondarySize),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
		DeviceID:      "11223344-5566-7788-99AA-BBCCDDEEFF00",
		LocalUserHash: "LUHASH",
		RoutingInfo:   "17106176",
		PlatformName:  "windows",
	}
	sess := &StoreSession{DSID: "123456789", GUID: guid, PasswordToken: "ptok", Storefront: "143441-1,29"}

	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		wantExp    bool
	}{
		{"401", http.StatusUnauthorized, "", true},
		{"429", http.StatusTooManyRequests, "15", false},
		{"503", http.StatusServiceUnavailable, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"leaseDurationInSeconds":300}`))
					return
				}
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			sc, err := newStoreClientWithOptions(srv.Client(), storeProf, storeClientOptions{Protocol: "windows"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = establishWindowsPlaybackContext(context.Background(), sc, sess, winProf, storeProf, "12345", windowsPlaybackOptions{
				GUID:              guid,
				DispatchURL:       srv.URL + "/dispatch",
				NoSign:            true,
				SkipFetchPlaylist: true,
			})
			if err == nil {
				t.Fatalf("fallback HTTP %d returned nil error", tc.status)
			}
			if tc.wantExp && !errors.Is(err, ErrSessionExpired) {
				t.Fatalf("HTTP 401 error %v does not wrap ErrSessionExpired", err)
			}
			var reqErr ampapi.RequestError
			if !errors.As(err, &reqErr) || reqErr.StatusCode != tc.status {
				t.Fatalf("error %v missing ampapi.RequestError status %d (got %+v)", err, tc.status, reqErr)
			}
			if tc.retryAfter == "15" && reqErr.RetryAfter != 15*time.Second {
				t.Fatalf("RetryAfter = %v, want 15s", reqErr.RetryAfter)
			}
		})
	}
}

func TestStoreClientLoadBagWithHeadersSingleflightAndCancel(t *testing.T) {
	storeProf := &DeviceProfile{
		AndroidID: "0123456789abcdef",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}

	// Concurrent cold calls with headers must coalesce via bagFlight.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"urlBag":{"storefront":"143462-1,31"}}`))
	}))
	defer srv.Close()
	sc, err := newStoreClientWithOptions(srv.Client(), storeProf, storeClientOptions{BagURL: srv.URL + "/bag?format=json"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := sc.loadBagWithHeaders(context.Background(), map[string]string{"X-Test": "1"}); err != nil {
				t.Errorf("LoadBagWithHeaders: %v", err)
			}
		}()
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected 1 coalesced bag request, got %d", hits.Load())
	}

	// Canceled caller must not publish a cold bag after returning ctx.Err().
	started := make(chan struct{})
	release := make(chan struct{})
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"urlBag":{"storefront":"143462-1,31"}}`))
	}))
	defer srv2.Close()
	sc2, err := newStoreClientWithOptions(srv2.Client(), storeProf, storeClientOptions{BagURL: srv2.URL + "/bag?format=json"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := sc2.loadBagWithHeaders(ctx, map[string]string{"X-Test": "1"})
		done <- err
	}()
	<-started
	cancel()
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled LoadBagWithHeaders err = %v, want context.Canceled", err)
	}
}

func TestWindowsDispatchHTTP200BusinessRejectionAndPlaylistCooldown(t *testing.T) {
	guid, err := fairplay.BuildGUID("0123456789abcdef", "", "")
	if err != nil {
		t.Fatal(err)
	}
	storeProf := &DeviceProfile{
		AndroidID: "0123456789abcdef",
		GUID:      guid,
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	winProf := &DeviceProfile{
		AndroidID:     "0123456789abcdef",
		GUID:          guid,
		DeviceID:      "11223344-5566-7788-99AA-BBCCDDEEFF00",
		LocalUserHash: "LUHASH",
		RoutingInfo:   "17106176",
		PlatformName:  "windows",
		State: StateBody{
			Profile:       profileGrandSlam,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, windowsSecondarySize),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	sess := &StoreSession{DSID: "123456789", GUID: guid, PasswordToken: "ptok", Storefront: "143441-1,29"}

	// 1) HTTP 200 with errorCode=5002 at request 1 must return ErrSessionExpired immediately (1 call, no fallback).
	var calls1 atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls1.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errorCode":5002}`))
	}))
	defer srv1.Close()
	sc1, err := newStoreClientWithOptions(srv1.Client(), storeProf, storeClientOptions{Protocol: "windows"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = establishWindowsPlaybackContext(context.Background(), sc1, sess, winProf, storeProf, "12345", windowsPlaybackOptions{
		GUID:              guid,
		DispatchURL:       srv1.URL + "/dispatch",
		NoSign:            true,
		SkipFetchPlaylist: true,
	})
	if !errors.Is(err, ErrSessionExpired) || calls1.Load() != 1 {
		t.Fatalf("req1 5002: calls=%d err=%v, want calls=1 ErrSessionExpired", calls1.Load(), err)
	}

	// 2) HTTP 200 with errorCode=5002 at request 2 (track fallback) must return ErrSessionExpired, not empty URL with nil error.
	var calls2 atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls2.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"leaseDurationInSeconds":300}`))
			return
		}
		_, _ = w.Write([]byte(`{"errorCode":5002}`))
	}))
	defer srv2.Close()
	sc2, err := newStoreClientWithOptions(srv2.Client(), storeProf, storeClientOptions{Protocol: "windows"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = establishWindowsPlaybackContext(context.Background(), sc2, sess, winProf, storeProf, "12345", windowsPlaybackOptions{
		GUID:              guid,
		DispatchURL:       srv2.URL + "/dispatch",
		NoSign:            true,
		SkipFetchPlaylist: true,
	})
	if !errors.Is(err, ErrSessionExpired) || calls2.Load() != 2 {
		t.Fatalf("req2 5002: calls=%d err=%v, want calls=2 ErrSessionExpired", calls2.Load(), err)
	}

	// 3) fetchWindowsHLSPlaylist 429 + Retry-After must preserve ampapi.RequestError cooldown.
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "15")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429.Close()
	sc429, err := newStoreClientWithOptions(srv429.Client(), storeProf, storeClientOptions{Protocol: "windows"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = fetchWindowsHLSPlaylist(context.Background(), sc429, sess, srv429.URL+"/master.m3u8", "")
	var reqErr ampapi.RequestError
	if !errors.As(err, &reqErr) || reqErr.StatusCode != http.StatusTooManyRequests || reqErr.RetryAfter != 15*time.Second {
		t.Fatalf("Windows HLS playlist 429 lost cooldown: %+v err=%v", reqErr, err)
	}
}
