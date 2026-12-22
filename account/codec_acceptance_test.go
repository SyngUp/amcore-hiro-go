package account

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testAEADCodec struct {
	key []byte
	kid string
}

func newTestAEADCodec(seed byte) *testAEADCodec {
	key := bytes.Repeat([]byte{seed}, 32)
	h := sha256.Sum256(append([]byte("amdl:kid:v1:"), key...))
	return &testAEADCodec{
		key: key,
		kid: hex.EncodeToString(h[:8]),
	}
}

type testEnvelope struct {
	Enc     int    `json:"$amdl_enc"`
	Alg     string `json:"alg"`
	KID     string `json:"kid"`
	Purpose string `json:"purpose"`
	Nonce   string `json:"nonce"`
	CT      string `json:"ct"`
}

func (c *testAEADCodec) Seal(purpose string, plaintext []byte) ([]byte, error) {
	blk, err := aes.NewCipher(c.key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := []byte("amdl:cred:v1\x00" + purpose + "\x00" + c.kid)
	ct := gcm.Seal(nil, nonce, plaintext, aad)
	return json.MarshalIndent(testEnvelope{
		Enc:     1,
		Alg:     "aes-256-gcm",
		KID:     c.kid,
		Purpose: purpose,
		Nonce:   base64.StdEncoding.EncodeToString(nonce),
		CT:      base64.StdEncoding.EncodeToString(ct),
	}, "", "  ")
}

func (c *testAEADCodec) Open(purpose string, raw []byte) ([]byte, error) {
	if !IsEncryptedEnvelope(raw) {
		return raw, nil
	}
	var env testEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCredentialCorrupt, err)
	}
	if env.Enc != 1 || env.Alg != "aes-256-gcm" {
		return nil, fmt.Errorf("%w: unsupported envelope", ErrCredentialCorrupt)
	}
	if env.KID != c.kid {
		return nil, ErrCredentialLocked
	}
	if env.Purpose != purpose {
		return nil, fmt.Errorf("%w: purpose mismatch", ErrCredentialCorrupt)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, fmt.Errorf("%w: bad nonce", ErrCredentialCorrupt)
	}
	ct, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil {
		return nil, fmt.Errorf("%w: bad ciphertext", ErrCredentialCorrupt)
	}
	blk, err := aes.NewCipher(c.key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	aad := []byte("amdl:cred:v1\x00" + purpose + "\x00" + c.kid)
	pt, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCredentialCorrupt, err)
	}
	return pt, nil
}

func testFixtureProfile() *DeviceProfile {
	return &DeviceProfile{
		AndroidID:  "0123456789abcdef",
		DeviceID:   "DEV-ACCEPT-001",
		StoreGUID:  "AABBCCDDEEFF",
		GUID:       "AABBCCDDEEFF",
		Storefront: "143462-1,31",
		State: StateBody{
			Profile:       ProfileStore,
			ProfileData:   bytes.Repeat([]byte{0x11}, 60),
			Secondary:     bytes.Repeat([]byte{0x22}, 272),
			EncryptedSeed: bytes.Repeat([]byte{0x33}, 32),
			ExtraData:     bytes.Repeat([]byte{0x44}, 8),
		},
	}
}

func testFixtureSession() *StoreSession {
	jar := &CookieJar{}
	jar.cookies = []Cookie{{
		Name:   "mz_at0-1001",
		Value:  "COOKIE_SECRET_VALUE",
		Domain: ".itunes.apple.com",
		Path:   "/",
	}}
	return &StoreSession{
		GUID:           "AABBCCDDEEFF",
		Storefront:     "143462-1,31",
		DSID:           "9876543210",
		PasswordToken:  "PT_SUPER_SECRET_TOKEN",
		MediaUserToken: "MUT_INITIAL_SECRET",
		Cookies:        jar,
		Account:        map[string]any{},
	}
}

func TestStorageCodecAcceptanceProfileAndSessionRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codecA := newTestAEADCodec(0xAA)
	codecB := newTestAEADCodec(0xBB)

	devPath := filepath.Join(dir, "device.json")
	sessPath := filepath.Join(dir, "session.json")

	prof := testFixtureProfile()
	sess := testFixtureSession()

	if err := SaveProfileWithCodec(devPath, prof, codecA); err != nil {
		t.Fatalf("SaveProfileWithCodec: %v", err)
	}
	if err := SaveRunSessionWithCodec(sessPath, sess, codecA); err != nil {
		t.Fatalf("SaveRunSessionWithCodec: %v", err)
	}

	// Verify actual bytes on disk are encrypted envelopes with 0600 perms and no plaintext secrets.
	for _, tc := range []struct {
		path   string
		forbid string
	}{
		{devPath, "111111111111"},
		{sessPath, "PT_SUPER_SECRET_TOKEN"},
		{sessPath, "COOKIE_SECRET_VALUE"},
		{sessPath, "MUT_INITIAL_SECRET"},
	} {
		raw, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatalf("read %s: %v", tc.path, err)
		}
		if !IsEncryptedEnvelope(raw) {
			t.Fatalf("%s is not an encrypted envelope: %s", tc.path, string(raw))
		}
		if strings.Contains(string(raw), tc.forbid) {
			t.Fatalf("%s leaked plaintext secret %q", tc.path, tc.forbid)
		}
		info, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.path, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", tc.path, info.Mode().Perm())
		}
	}

	// Reload with matching key succeeds.
	gotProf, err := LoadProfileWithCodec(devPath, codecA)
	if err != nil {
		t.Fatalf("LoadProfileWithCodec(keyA): %v", err)
	}
	if gotProf.GUID != prof.GUID || !bytes.Equal(gotProf.State.ProfileData, prof.State.ProfileData) {
		t.Fatalf("loaded profile mismatch: %+v", gotProf)
	}
	gotSess, err := LoadStoreSessionWithCodec(sessPath, codecA)
	if err != nil {
		t.Fatalf("LoadStoreSessionWithCodec(keyA): %v", err)
	}
	if gotSess.DSID != sess.DSID || gotSess.PasswordToken != sess.PasswordToken || gotSess.MediaUserToken != sess.MediaUserToken {
		t.Fatalf("loaded session mismatch: %+v", gotSess)
	}

	// Wrong key -> ErrCredentialLocked.
	if _, err := LoadProfileWithCodec(devPath, codecB); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("LoadProfileWithCodec(keyB) err = %v, want ErrCredentialLocked", err)
	}
	if _, err := LoadStoreSessionWithCodec(sessPath, codecB); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("LoadStoreSessionWithCodec(keyB) err = %v, want ErrCredentialLocked", err)
	}

	// Nil codec (and legacy loaders) must detect encrypted envelope -> ErrCredentialLocked.
	if _, err := LoadProfile(devPath); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("LoadProfile(encrypted) err = %v, want ErrCredentialLocked", err)
	}
	if _, err := LoadStoreSession(sessPath); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("LoadStoreSession(encrypted) err = %v, want ErrCredentialLocked", err)
	}

	// Swapping device.json ciphertext into session.json must fail purpose/AAD check.
	devRaw, _ := os.ReadFile(devPath)
	swapPath := filepath.Join(dir, "swapped_session.json")
	if err := os.WriteFile(swapPath, devRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStoreSessionWithCodec(swapPath, codecA); !errors.Is(err, ErrCredentialCorrupt) {
		t.Fatalf("LoadStoreSessionWithCodec(swapped device) err = %v, want ErrCredentialCorrupt", err)
	}

	// Tampered ciphertext under matching key -> ErrCredentialCorrupt.
	sessRaw, _ := os.ReadFile(sessPath)
	var env testEnvelope
	if err := json.Unmarshal(sessRaw, &env); err != nil {
		t.Fatal(err)
	}
	ctBytes, _ := base64.StdEncoding.DecodeString(env.CT)
	ctBytes[0] ^= 0xFF
	env.CT = base64.StdEncoding.EncodeToString(ctBytes)
	tampered, _ := json.Marshal(env)
	tamperPath := filepath.Join(dir, "tampered_session.json")
	if err := os.WriteFile(tamperPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStoreSessionWithCodec(tamperPath, codecA); !errors.Is(err, ErrCredentialCorrupt) {
		t.Fatalf("LoadStoreSessionWithCodec(tampered) err = %v, want ErrCredentialCorrupt", err)
	}
}

func TestStorageCodecAcceptanceAMPTokenEditAndLegacyRefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codec := newTestAEADCodec(0xCC)
	sessPath := filepath.Join(dir, "session.json")

	// Start with an encrypted session containing an extra custom field to verify preservation.
	plainDoc := map[string]any{
		"dsid":          "9876543210",
		"passwordToken": "PT_EDIT_SECRET",
		"storefront":    "143462-1,31",
		"customField":   "keep-me",
		"largeAccount":  json.Number("9007199254740993123"),
	}
	plainRaw, err := json.Marshal(plainDoc)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := codec.Seal(PurposeSession, plainRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessPath, sealed, 0o600); err != nil {
		t.Fatal(err)
	}

	sess, err := LoadStoreSessionWithCodec(sessPath, codec)
	if err != nil {
		t.Fatalf("LoadStoreSessionWithCodec: %v", err)
	}

	// Legacy nil-codec UpdateSessionAMPTokens / PersistAMPTokens must refuse encrypted file without modifying bytes.
	beforeRaw, _ := os.ReadFile(sessPath)
	if err := UpdateSessionAMPTokens(sessPath, AMPTokens{MediaUserToken: "PLAIN_LEAK"}); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("UpdateSessionAMPTokens(encrypted, nil codec) err = %v, want ErrCredentialLocked", err)
	}
	if err := sess.PersistAMPTokens(sessPath, AMPTokens{MediaUserToken: "PLAIN_LEAK"}); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("PersistAMPTokens(encrypted, nil codec) err = %v, want ErrCredentialLocked", err)
	}
	afterRefusal, _ := os.ReadFile(sessPath)
	if !bytes.Equal(beforeRaw, afterRefusal) {
		t.Fatal("refused nil-codec token write modified encrypted session.json")
	}

	// PersistAMPTokensWithCodec updates tokens, keeps file encrypted, preserves unknown fields.
	if err := sess.PersistAMPTokensWithCodec(sessPath, AMPTokens{
		MediaUserToken: "MUT_NEW_999",
		APIToken:       "API_JWT_888",
		AcquiredAt:     1700000100,
	}, codec); err != nil {
		t.Fatalf("PersistAMPTokensWithCodec(update): %v", err)
	}
	updatedDisk, _ := os.ReadFile(sessPath)
	if !IsEncryptedEnvelope(updatedDisk) || strings.Contains(string(updatedDisk), "MUT_NEW_999") {
		t.Fatalf("updated session.json leaked plaintext or lost envelope: %s", string(updatedDisk))
	}
	openedRaw, err := codec.Open(PurposeSession, updatedDisk)
	if err != nil {
		t.Fatalf("open updated session: %v", err)
	}
	if !strings.Contains(string(openedRaw), "9007199254740993123") || !strings.Contains(string(openedRaw), `"keep-me"`) {
		t.Fatalf("updated session lost unknown field or big integer: %s", string(openedRaw))
	}

	// Clearing rejected MUT via empty AMPTokens{} removes mediaUserToken while staying encrypted.
	sess.MediaUserToken = "MUT_NEW_999"
	if err := sess.PersistAMPTokensWithCodec(sessPath, AMPTokens{}, codec); err != nil {
		t.Fatalf("PersistAMPTokensWithCodec(clear): %v", err)
	}
	clearedSess, err := LoadStoreSessionWithCodec(sessPath, codec)
	if err != nil {
		t.Fatalf("LoadStoreSessionWithCodec(cleared): %v", err)
	}
	if clearedSess.MediaUserToken != "" {
		t.Fatalf("MediaUserToken after clear = %q, want empty", clearedSess.MediaUserToken)
	}
}
