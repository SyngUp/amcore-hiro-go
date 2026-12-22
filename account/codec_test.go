package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestNilCodecSaveRefusesOverwriteEncryptedEnvelope(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codec := newTestAEADCodec(0x71)
	devPath := filepath.Join(dir, "device.json")
	sessPath := filepath.Join(dir, "session.json")

	prof := testFixtureProfile()
	sess := testFixtureSession()

	if err := SaveProfileWithCodec(devPath, prof, codec); err != nil {
		t.Fatalf("SaveProfileWithCodec(encrypted): %v", err)
	}
	if err := SaveRunSessionWithCodec(sessPath, sess, codec); err != nil {
		t.Fatalf("SaveRunSessionWithCodec(encrypted): %v", err)
	}
	beforeDev, err := os.ReadFile(devPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeSess, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := SaveProfileWithCodec(devPath, prof, nil); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("SaveProfileWithCodec(nil over encrypted) err = %v, want ErrCredentialLocked", err)
	}
	if err := SaveProfile(devPath, prof); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("SaveProfile(over encrypted) err = %v, want ErrCredentialLocked", err)
	}
	if err := SaveRunSessionWithCodec(sessPath, sess, nil); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("SaveRunSessionWithCodec(nil over encrypted) err = %v, want ErrCredentialLocked", err)
	}
	if err := SaveRunSession(sessPath, sess); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("SaveRunSession(over encrypted) err = %v, want ErrCredentialLocked", err)
	}

	afterDev, err := os.ReadFile(devPath)
	if err != nil {
		t.Fatal(err)
	}
	afterSess, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeDev, afterDev) {
		t.Fatal("refused nil-codec SaveProfile modified encrypted device.json")
	}
	if !bytes.Equal(beforeSess, afterSess) {
		t.Fatal("refused nil-codec SaveRunSession modified encrypted session.json")
	}
}

type blockingSealCodec struct {
	inner       StorageCodec
	sealEntered chan struct{}
	releaseSeal chan struct{}
}

func (b *blockingSealCodec) Seal(purpose string, plaintext []byte) ([]byte, error) {
	select {
	case <-b.sealEntered:
	default:
		close(b.sealEntered)
	}
	<-b.releaseSeal
	return b.inner.Seal(purpose, plaintext)
}

func (b *blockingSealCodec) Open(purpose string, raw []byte) ([]byte, error) {
	return b.inner.Open(purpose, raw)
}

func TestWithSessionWriteLockSerializesTokenUpdates(t *testing.T) {
	dir := t.TempDir()
	base := newTestAEADCodec(0x72)
	sessPath := filepath.Join(dir, "session.json")
	sess := testFixtureSession()
	if err := SaveRunSessionWithCodec(sessPath, sess, base); err != nil {
		t.Fatal(err)
	}

	bc := &blockingSealCodec{
		inner:       base,
		sealEntered: make(chan struct{}),
		releaseSeal: make(chan struct{}),
	}

	tokenDone := make(chan error, 1)
	go func() {
		tokenDone <- sess.PersistAMPTokensWithCodec(sessPath, AMPTokens{MediaUserToken: "MUT_LOCKED"}, bc)
	}()

	<-bc.sealEntered

	lockEntered := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- WithSessionWriteLock(func() error {
			close(lockEntered)
			return nil
		})
	}()

	select {
	case <-lockEntered:
		t.Fatal("WithSessionWriteLock entered while PersistAMPTokensWithCodec was mid-Seal")
	case <-time.After(30 * time.Millisecond):
	}

	close(bc.releaseSeal)
	if err := <-tokenDone; err != nil {
		t.Fatalf("PersistAMPTokensWithCodec: %v", err)
	}
	if err := <-lockDone; err != nil {
		t.Fatalf("WithSessionWriteLock: %v", err)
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

	// UpdateSessionAMPTokens / UpdateSessionAMPTokensWithCodec (login == nil) with empty AMPTokens{}
	// MUST preserve existing mediaUserToken, unknown fields, and big ints.
	plainDoc := map[string]any{
		"dsid":           "9876543210",
		"passwordToken":  "PT_SUPER_SECRET_TOKEN",
		"mediaUserToken": "MUT_PRESERVE_ME",
		"bigNum":         json.Number("9007199254740993999"),
		"keep":           "yes",
	}
	plainRaw, _ := json.Marshal(plainDoc)
	sealed, _ := codec.Seal(PurposeSession, plainRaw)
	if err := os.WriteFile(sessPath, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionAMPTokensWithCodec(sessPath, AMPTokens{}, codec); err != nil {
		t.Fatalf("UpdateSessionAMPTokensWithCodec(empty): %v", err)
	}
	afterEmptyUpdate, _ := os.ReadFile(sessPath)
	openedAfterUpdate, err := codec.Open(PurposeSession, afterEmptyUpdate)
	if err != nil {
		t.Fatalf("open after empty update: %v", err)
	}
	if !strings.Contains(string(openedAfterUpdate), "MUT_PRESERVE_ME") {
		t.Fatalf("UpdateSessionAMPTokensWithCodec(empty) unexpectedly cleared mediaUserToken: %s", string(openedAfterUpdate))
	}
	if !strings.Contains(string(openedAfterUpdate), "9007199254740993999") || !strings.Contains(string(openedAfterUpdate), `"keep"`) {
		t.Fatalf("lost unknown field or big int: %s", string(openedAfterUpdate))
	}

	// Plaintext legacy UpdateSessionAMPTokens(path, AMPTokens{}) also preserves existing mediaUserToken.
	plainPath := filepath.Join(dir, "plain_session.json")
	if err := os.WriteFile(plainPath, plainRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionAMPTokens(plainPath, AMPTokens{}); err != nil {
		t.Fatalf("UpdateSessionAMPTokens(empty): %v", err)
	}
	loadedPlain, err := LoadStoreSession(plainPath)
	if err != nil || loadedPlain.MediaUserToken != "MUT_PRESERVE_ME" {
		t.Fatalf("UpdateSessionAMPTokens(empty) altered plaintext MUT: sess=%+v err=%v", loadedPlain, err)
	}

	// PersistAMPTokensWithCodec (login != nil) with empty AMPTokens{} clears matching mediaUserToken
	// while preserving unknown fields and big ints.
	sess.MediaUserToken = "MUT_PRESERVE_ME"
	if err := sess.PersistAMPTokensWithCodec(sessPath, AMPTokens{}, codec); err != nil {
		t.Fatalf("PersistAMPTokensWithCodec(clear): %v", err)
	}
	afterRaw, _ := os.ReadFile(sessPath)
	opened, err := codec.Open(PurposeSession, afterRaw)
	if err != nil {
		t.Fatalf("open after clear: %v", err)
	}
	if strings.Contains(string(opened), "MUT_PRESERVE_ME") {
		t.Fatalf("PersistAMPTokensWithCodec(empty) did not clear mediaUserToken: %s", string(opened))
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
	// Best-effort syncDir must not fail or panic on valid or invalid paths.
	syncDir(dir)
	syncDir(filepath.Join(dir, "does-not-exist"))
}
