package amcore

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

	"github.com/SyngUp/amcore-hiro-go/account"
)

type acceptAEADCodec struct {
	key []byte
	kid string
}

func newAcceptAEADCodec(seed byte) *acceptAEADCodec {
	key := bytes.Repeat([]byte{seed}, 32)
	h := sha256.Sum256(append([]byte("amdl:kid:v1:"), key...))
	return &acceptAEADCodec{key: key, kid: hex.EncodeToString(h[:8])}
}

type acceptEnvelope struct {
	Enc     int    `json:"$amdl_enc"`
	Alg     string `json:"alg"`
	KID     string `json:"kid"`
	Purpose string `json:"purpose"`
	Nonce   string `json:"nonce"`
	CT      string `json:"ct"`
}

func (c *acceptAEADCodec) Seal(purpose string, plaintext []byte) ([]byte, error) {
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
	return json.MarshalIndent(acceptEnvelope{
		Enc:     1,
		Alg:     "aes-256-gcm",
		KID:     c.kid,
		Purpose: purpose,
		Nonce:   base64.StdEncoding.EncodeToString(nonce),
		CT:      base64.StdEncoding.EncodeToString(ct),
	}, "", "  ")
}

func (c *acceptAEADCodec) Open(purpose string, raw []byte) ([]byte, error) {
	if !account.IsEncryptedEnvelope(raw) {
		return raw, nil
	}
	var env acceptEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCredentialCorrupt, err)
	}
	if env.Enc != 1 || env.Alg != "aes-256-gcm" {
		return nil, fmt.Errorf("%w: unsupported version", ErrCredentialCorrupt)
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

func TestCredentialStorageAcceptanceEagerMigrationAndLockedProtection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "alice@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "1001")
	acctDir := filepath.Join(root, "accounts", AccountID(user))

	// Confirm fixture starts as plaintext JSON on disk.
	beforeSess, err := os.ReadFile(filepath.Join(acctDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if account.IsEncryptedEnvelope(beforeSess) {
		t.Fatal("test fixture unexpectedly started encrypted")
	}

	codecA := newAcceptAEADCodec(0x11)
	codecB := newAcceptAEADCodec(0x22)

	// Opening with codecA must load the account AND eagerly migrate both files to encrypted envelopes.
	m1, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
	if err != nil {
		t.Fatalf("Open(codecA): %v", err)
	}
	if !m1.Ready() {
		t.Fatal("m1.Ready() = false after eager migration, want true")
	}
	accts := m1.Accounts()
	if len(accts) != 1 || !accts[0].Ready || accts[0].Locked || accts[0].DSID != "1001" {
		t.Fatalf("m1.Accounts() = %+v, want 1 ready unlocked account", accts)
	}
	_ = m1.Close()

	for _, name := range []string{"device.json", "session.json"} {
		raw, err := os.ReadFile(filepath.Join(acctDir, name))
		if err != nil {
			t.Fatalf("read migrated %s: %v", name, err)
		}
		if !account.IsEncryptedEnvelope(raw) {
			t.Fatalf("%s was not eagerly encrypted on disk", name)
		}
	}
	// identity.json must stay readable plaintext for account listing when locked.
	idRaw, err := os.ReadFile(filepath.Join(acctDir, "identity.json"))
	if err != nil || account.IsEncryptedEnvelope(idRaw) {
		t.Fatalf("identity.json should remain plaintext: err=%v", err)
	}

	// Reopening with the same key succeeds.
	m2, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
	if err != nil {
		t.Fatalf("reopen(codecA): %v", err)
	}
	if !m2.Ready() || len(m2.Accounts()) != 1 || !m2.Accounts()[0].Ready {
		t.Fatalf("reopen(codecA) accounts = %+v, ready=%v", m2.Accounts(), m2.Ready())
	}
	_ = m2.Close()

	// Reopening with a wrong key (or nil codec) surfaces the account as Locked, not Ready, and protects disk files.
	for _, tc := range []struct {
		name  string
		codec StorageCodec
	}{
		{"wrong_key", codecB},
		{"nil_codec", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Place an unrelated file in the account dir to prove ResetLockedAccount only removes credential files.
			mLocked, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: tc.codec})
			if err != nil {
				t.Fatalf("Open(%s): %v", tc.name, err)
			}
			defer mLocked.Close()
			if mLocked.Ready() {
				t.Fatalf("Manager.Ready() = true when only account is locked")
			}
			listed := mLocked.Accounts()
			if len(listed) != 1 || !listed[0].Locked || listed[0].Ready || listed[0].Name != user {
				t.Fatalf("locked Accounts() = %+v, want 1 locked account named %q", listed, user)
			}
			if _, _, err := mLocked.Account(user); !errors.Is(err, ErrCredentialLocked) {
				t.Fatalf("Account(locked) err = %v, want ErrCredentialLocked", err)
			}
			if _, _, err := mLocked.AccountForRegion("jp"); err == nil {
				t.Fatal("AccountForRegion(jp) returned locked account, want error")
			}
			if _, err := mLocked.ExportAccountFiles(user); !errors.Is(err, ErrCredentialLocked) {
				t.Fatalf("ExportAccountFiles(locked) err = %v, want ErrCredentialLocked", err)
			}
			if err := mLocked.RemoveAccount(user); !errors.Is(err, ErrCredentialLocked) {
				t.Fatalf("RemoveAccount(locked) err = %v, want ErrCredentialLocked", err)
			}
			if _, err := mLocked.StartLogin(t.Context(), user, "secret-pass"); !errors.Is(err, ErrCredentialLocked) {
				t.Fatalf("StartLogin(locked) err = %v, want ErrCredentialLocked", err)
			}
		})
	}

	// Explicit ResetLockedAccount clears credential files while preserving unrelated files.
	keepPath := filepath.Join(acctDir, "keep.txt")
	if err := os.WriteFile(keepPath, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	mReset, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatal(err)
	}
	defer mReset.Close()
	if err := mReset.ResetLockedAccount(user); err != nil {
		t.Fatalf("ResetLockedAccount: %v", err)
	}
	if len(mReset.Accounts()) != 0 {
		t.Fatalf("Accounts after ResetLockedAccount = %+v, want empty", mReset.Accounts())
	}
	for _, gone := range []string{"device.json", "session.json", "identity.json"} {
		if _, err := os.Stat(filepath.Join(acctDir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after ResetLockedAccount: %v", gone, err)
		}
	}
	if got, err := os.ReadFile(keepPath); err != nil || string(got) != "preserve" {
		t.Fatalf("unrelated file damaged by ResetLockedAccount: got=%q err=%v", got, err)
	}
}

func TestCredentialStorageAcceptanceExportAndImportRoundTrip(t *testing.T) {
	t.Parallel()
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()
	const user = "bob@example.com"
	seedTestAccount(t, srcRoot, user, "143462-1,31", "2002")

	srcCodec := newAcceptAEADCodec(0x31)
	dstCodec := newAcceptAEADCodec(0x42)

	srcMgr, err := Open(srcRoot, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: srcCodec})
	if err != nil {
		t.Fatalf("src Open: %v", err)
	}
	defer srcMgr.Close()

	exported, err := srcMgr.ExportAccountFiles(user)
	if err != nil {
		t.Fatalf("ExportAccountFiles: %v", err)
	}
	if len(exported.DeviceJSON) == 0 || len(exported.SessionJSON) == 0 {
		t.Fatal("exported DeviceJSON or SessionJSON is empty")
	}
	if account.IsEncryptedEnvelope(exported.DeviceJSON) || account.IsEncryptedEnvelope(exported.SessionJSON) {
		t.Fatal("ExportAccountFiles returned encrypted envelope instead of plaintext JSON")
	}
	if _, err := account.UnmarshalDeviceProfile(exported.DeviceJSON); err != nil {
		t.Fatalf("exported DeviceJSON invalid: %v", err)
	}
	expSess, err := account.UnmarshalStoreSession(exported.SessionJSON)
	if err != nil || expSess.DSID != "2002" {
		t.Fatalf("exported SessionJSON invalid: sess=%+v err=%v", expSess, err)
	}

	// Import into a brand-new encrypted Manager with a different key.
	dstMgr, err := Open(dstRoot, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: dstCodec})
	if err != nil {
		t.Fatalf("dst Open: %v", err)
	}
	defer dstMgr.Close()

	info, err := dstMgr.ImportAccountFiles(t.Context(), exported, false)
	if err != nil {
		t.Fatalf("ImportAccountFiles: %v", err)
	}
	if info.DSID != "2002" || !info.Ready || info.Locked || info.Name != user {
		t.Fatalf("imported AccountInfo = %+v", info)
	}
	if !dstMgr.Ready() || len(dstMgr.Accounts()) != 1 {
		t.Fatalf("dstMgr not hot-loaded: ready=%v accounts=%+v", dstMgr.Ready(), dstMgr.Accounts())
	}

	// Disk files in dstRoot must be sealed under dstCodec (not plaintext, not srcCodec).
	dstAcctDir := filepath.Join(dstRoot, "accounts", info.ID)
	for _, name := range []string{"device.json", "session.json"} {
		raw, err := os.ReadFile(filepath.Join(dstAcctDir, name))
		if err != nil {
			t.Fatalf("read imported %s: %v", name, err)
		}
		if !account.IsEncryptedEnvelope(raw) {
			t.Fatalf("imported %s is not encrypted on disk", name)
		}
		if strings.Contains(string(raw), "2002") && name == "session.json" {
			t.Fatalf("imported session.json leaked plaintext DSID")
		}
	}

	// Duplicate DSID import with overwrite=false must return ErrAccountExists.
	if _, err := dstMgr.ImportAccountFiles(t.Context(), exported, false); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("duplicate import(overwrite=false) err = %v, want ErrAccountExists", err)
	}

	// Overwrite=true updates existing account in place, preserving ID and default.
	var sessDoc map[string]any
	if err := json.Unmarshal(exported.SessionJSON, &sessDoc); err != nil {
		t.Fatal(err)
	}
	sessDoc["passwordToken"] = "PT_ROTATED_TOKEN"
	updatedSessBytes, err := json.Marshal(sessDoc)
	if err != nil {
		t.Fatal(err)
	}
	updatedFiles := exported
	updatedFiles.SessionJSON = updatedSessBytes
	overInfo, err := dstMgr.ImportAccountFiles(t.Context(), updatedFiles, true)
	if err != nil {
		t.Fatalf("duplicate import(overwrite=true): %v", err)
	}
	if overInfo.ID != info.ID {
		t.Fatalf("overwrite changed account ID: got %q want %q", overInfo.ID, info.ID)
	}
	cl, _, err := dstMgr.Account(info.ID)
	if err != nil {
		t.Fatalf("dstMgr.Account after overwrite: %v", err)
	}
	if cl.Session().PasswordToken != "PT_ROTATED_TOKEN" {
		t.Fatalf("PasswordToken after overwrite = %q, want PT_ROTATED_TOKEN", cl.Session().PasswordToken)
	}

	// Reopen dstRoot in a brand-new Manager to prove persistence survived restart.
	_ = dstMgr.Close()
	reopened, err := Open(dstRoot, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: dstCodec})
	if err != nil {
		t.Fatalf("reopen dstRoot: %v", err)
	}
	defer reopened.Close()
	cl2, _, err := reopened.Account(info.ID)
	if err != nil || cl2.Session().PasswordToken != "PT_ROTATED_TOKEN" {
		t.Fatalf("reopened imported account mismatch: cl=%v err=%v", cl2, err)
	}
}

func TestCredentialStorageAcceptanceImportAccountLimit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codec := newAcceptAEADCodec(0x55)

	// Seed 10 accounts directly and open with codec.
	for i := 0; i < 10; i++ {
		seedTestAccount(t, root, fmt.Sprintf("user%d@example.com", i), "143462-1,31", fmt.Sprintf("300%d", i))
	}
	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatalf("Open(10 accounts): %v", err)
	}
	defer mgr.Close()

	// Prepare an 11th account bundle.
	extraRoot := t.TempDir()
	seedTestAccount(t, extraRoot, "extra@example.com", "143462-1,31", "3999")
	extraMgr, err := Open(extraRoot, ManagerOptions{DisableDiskKeyCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer extraMgr.Close()
	extraBundle, err := extraMgr.ExportAccountFiles("extra@example.com")
	if err != nil {
		t.Fatalf("ExportAccountFiles(extra): %v", err)
	}
	if _, err := mgr.ImportAccountFiles(t.Context(), extraBundle, false); !errors.Is(err, ErrAccountLimit) {
		t.Fatalf("11th import err = %v, want ErrAccountLimit", err)
	}

	// Replacing an existing account at the 10-account cap with overwrite=true must still succeed.
	existingBundle, err := mgr.ExportAccountFiles("user0@example.com")
	if err != nil {
		t.Fatalf("ExportAccountFiles(user0): %v", err)
	}
	if _, err := mgr.ImportAccountFiles(t.Context(), existingBundle, true); err != nil {
		t.Fatalf("overwrite existing at 10-account cap failed: %v", err)
	}
}
