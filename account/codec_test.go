package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsEncryptedEnvelopeEdgeCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  []byte
		want bool
	}{
		{"nil", nil, false},
		{"empty", []byte(""), false},
		{"whitespace", []byte(" \t\r\n "), false},
		{"plaintext_object", []byte(`{"dsid":"123"}`), false},
		{"array_with_marker", []byte(`[{"$amdl_enc":1}]`), false},
		{"nested_marker_only", []byte(`{"nested":{"$amdl_enc":1}}`), false},
		{"truncated_json", []byte(`{"$amdl_enc": 1`), false},
		{"valid_envelope", []byte(`{"$amdl_enc":1,"alg":"aes-256-gcm"}`), true},
		{"valid_with_whitespace", []byte("\n\t  {\"$amdl_enc\": 1, \"ct\": \"abc\"} \r\n"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsEncryptedEnvelope(tc.raw); got != tc.want {
				t.Fatalf("IsEncryptedEnvelope(%q) = %v, want %v", string(tc.raw), got, tc.want)
			}
		})
	}
}

func TestCodecNilPreservesLegacyAndRefusesEncrypted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	devPath := filepath.Join(dir, "device.json")
	sessPath := filepath.Join(dir, "session.json")

	prof := testFixtureProfile()
	sess := testFixtureSession()

	if err := SaveProfileWithCodec(devPath, prof, nil); err != nil {
		t.Fatalf("SaveProfileWithCodec(nil): %v", err)
	}
	if err := SaveRunSessionWithCodec(sessPath, sess, nil); err != nil {
		t.Fatalf("SaveRunSessionWithCodec(nil): %v", err)
	}
	devRaw, _ := os.ReadFile(devPath)
	sessRaw, _ := os.ReadFile(sessPath)
	if IsEncryptedEnvelope(devRaw) || IsEncryptedEnvelope(sessRaw) {
		t.Fatal("nil codec unexpectedly wrote encrypted envelope")
	}
	gotProf, err := LoadProfileWithCodec(devPath, nil)
	if err != nil || gotProf.GUID != prof.GUID {
		t.Fatalf("LoadProfileWithCodec(nil): prof=%+v err=%v", gotProf, err)
	}
	gotSess, err := LoadStoreSessionWithCodec(sessPath, nil)
	if err != nil || gotSess.DSID != sess.DSID {
		t.Fatalf("LoadStoreSessionWithCodec(nil): sess=%+v err=%v", gotSess, err)
	}
}

func TestPersistAMPTokensWithCodecErrorsAndMissingFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codec := newTestAEADCodec(0x77)
	missing := filepath.Join(dir, "missing.json")

	// UpdateSessionAMPTokensWithCodec on missing file is a no-op and does not create it.
	if err := UpdateSessionAMPTokensWithCodec(missing, AMPTokens{MediaUserToken: "MUT"}, codec); err != nil {
		t.Fatalf("UpdateSessionAMPTokensWithCodec(missing): %v", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file was created: %v", err)
	}

	// PersistAMPTokensWithCodec on missing file returns os.ErrClosed.
	sess := testFixtureSession()
	if err := sess.PersistAMPTokensWithCodec(missing, AMPTokens{MediaUserToken: "MUT"}, codec); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("PersistAMPTokensWithCodec(missing) err = %v, want os.ErrClosed", err)
	}

	// PersistAMPTokensWithCodec returns os.ErrClosed when disk PasswordToken or DSID changed.
	sessPath := filepath.Join(dir, "session.json")
	if err := SaveRunSessionWithCodec(sessPath, sess, codec); err != nil {
		t.Fatal(err)
	}
	stale := *sess
	stale.PasswordToken = "PT_OLD"
	if err := stale.PersistAMPTokensWithCodec(sessPath, AMPTokens{MediaUserToken: "MUT_STALE"}, codec); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("PersistAMPTokensWithCodec(stale PT) err = %v, want os.ErrClosed", err)
	}
	staleDSID := *sess
	staleDSID.DSID = "0000"
	if err := staleDSID.PersistAMPTokensWithCodec(sessPath, AMPTokens{MediaUserToken: "MUT_STALE"}, codec); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("PersistAMPTokensWithCodec(stale DSID) err = %v, want os.ErrClosed", err)
	}

	// UpdateSessionAMPTokensWithCodec clears mediaUserToken on empty AMPTokens{} while preserving unknown fields & big ints.
	plainDoc := map[string]any{
		"dsid":           "9876543210",
		"passwordToken":  "PT_SUPER_SECRET_TOKEN",
		"mediaUserToken": "MUT_CLEAR_ME",
		"bigNum":         json.Number("9007199254740993999"),
		"keep":           "yes",
	}
	plainRaw, _ := json.Marshal(plainDoc)
	sealed, _ := codec.Seal(PurposeSession, plainRaw)
	if err := os.WriteFile(sessPath, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionAMPTokensWithCodec(sessPath, AMPTokens{}, codec); err != nil {
		t.Fatalf("UpdateSessionAMPTokensWithCodec(clear): %v", err)
	}
	afterRaw, _ := os.ReadFile(sessPath)
	opened, err := codec.Open(PurposeSession, afterRaw)
	if err != nil {
		t.Fatalf("open after clear: %v", err)
	}
	if strings.Contains(string(opened), "MUT_CLEAR_ME") {
		t.Fatalf("mediaUserToken not cleared: %s", string(opened))
	}
	if !strings.Contains(string(opened), "9007199254740993999") || !strings.Contains(string(opened), `"keep"`) {
		t.Fatalf("lost unknown field or big int: %s", string(opened))
	}
}

func TestWriteFileAtomicCleansTempOnRenameFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Create a non-empty directory at the target path so os.Rename fails.
	target := filepath.Join(dir, "target.json")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "child"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(target, bytes.Repeat([]byte("a"), 16), 0o600); err == nil {
		t.Fatal("expected writeFileAtomic to fail when target is a non-empty directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file after rename failure: %s", e.Name())
		}
	}
}
