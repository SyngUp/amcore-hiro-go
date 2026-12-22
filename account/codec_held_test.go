package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStorageCodecHeldNestedStoreAndPreservation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codec := newTestAEADCodec(0x71)
	storePath := filepath.Join(dir, "store.json")

	nestedPlain := []byte(`{
  "storefront": "143462-1,31",
  "account": {
    "dsPersonId": "7777888899",
    "passwordToken": "PT_NESTED_ORIG"
  },
  "unknownBig": 9007199254740995555,
  "extraObj": {"keep": true}
}`)
	sealed1, err := codec.Seal(PurposeSession, nestedPlain)
	if err != nil {
		t.Fatal(err)
	}
	sealed2, err := codec.Seal(PurposeSession, nestedPlain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(sealed1, sealed2) {
		t.Fatal("two Seal calls on identical plaintext produced identical ciphertext (nonce reuse)")
	}
	if err := os.WriteFile(storePath, sealed1, 0o600); err != nil {
		t.Fatal(err)
	}

	sess, err := LoadStoreSessionWithCodec(storePath, codec)
	if err != nil {
		t.Fatalf("LoadStoreSessionWithCodec(nested): %v", err)
	}
	if sess.DSID != "7777888899" || sess.PasswordToken != "PT_NESTED_ORIG" {
		t.Fatalf("unexpected nested session: %+v", sess)
	}

	// UpdateSessionAMPTokensWithCodec on missing path is a no-op and must not create a file.
	missingPath := filepath.Join(dir, "missing.json")
	if err := UpdateSessionAMPTokensWithCodec(missingPath, AMPTokens{MediaUserToken: "X"}, codec); err != nil {
		t.Fatalf("UpdateSessionAMPTokensWithCodec(missing) = %v, want nil", err)
	}
	if _, err := os.Stat(missingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UpdateSessionAMPTokensWithCodec created missing file: %v", err)
	}

	// Replace session on disk with a rotated PasswordToken; old login's PersistAMPTokensWithCodec must return os.ErrClosed.
	rotated := *sess
	rotated.PasswordToken = "PT_NESTED_ROTATED"
	if err := SaveRunSessionWithCodec(storePath, &rotated, codec); err != nil {
		t.Fatalf("SaveRunSessionWithCodec(rotated): %v", err)
	}
	if err := sess.PersistAMPTokensWithCodec(storePath, AMPTokens{MediaUserToken: "STALE_MUT"}, codec); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stale PersistAMPTokensWithCodec err = %v, want os.ErrClosed", err)
	}
	reloaded, err := LoadStoreSessionWithCodec(storePath, codec)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.PasswordToken != "PT_NESTED_ROTATED" || reloaded.MediaUserToken == "STALE_MUT" {
		t.Fatalf("stale write clobbered rotated session: %+v", reloaded)
	}
}

func TestStorageCodecHeldEnvelopeDetection(t *testing.T) {
	t.Parallel()
	if IsEncryptedEnvelope([]byte(`{"dsid":"123","passwordToken":"abc"}`)) {
		t.Fatal("plaintext session misclassified as encrypted envelope")
	}
	if !IsEncryptedEnvelope([]byte(`  {"$amdl_enc": 1, "alg": "aes-256-gcm"}`)) {
		t.Fatal("valid envelope not detected by IsEncryptedEnvelope")
	}
	// Unknown version with nil codec must still refuse as locked rather than parsing as plaintext.
	dir := t.TempDir()
	unknownPath := filepath.Join(dir, "session.json")
	raw, _ := json.Marshal(map[string]any{"$amdl_enc": 99, "ct": "AAAA"})
	if err := os.WriteFile(unknownPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStoreSessionWithCodec(unknownPath, nil); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("LoadStoreSessionWithCodec(unknown envelope, nil) err = %v, want ErrCredentialLocked", err)
	}
}
