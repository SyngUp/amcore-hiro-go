package amcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestMediaTokenRefreshAndRejectPreserveEncryptedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "token@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4001")
	codec := newAcceptAEADCodec(0x61)

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	cl, _, err := mgr.Account(user)
	if err != nil {
		t.Fatalf("Account: %v", err)
	}
	sessPath := filepath.Join(root, "accounts", AccountID(user), "session.json")

	// Simulate finishMediaToken persisting a newly acquired MUT + API token.
	f := &tokenFlight{done: make(chan struct{}), cancel: func() {}}
	cl.tokMu.Lock()
	cl.tokFlight = f
	cl.tokMu.Unlock()
	cl.finishMediaToken(f, account.AMPTokens{
		MediaUserToken: "MUT_ENCRYPTED_999",
		APIToken:       "API_ENCRYPTED_888",
		AcquiredAt:     float64(time.Now().Unix()),
	}, nil)

	rawAfterRefresh, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	if !account.IsEncryptedEnvelope(rawAfterRefresh) || strings.Contains(string(rawAfterRefresh), "MUT_ENCRYPTED_999") {
		t.Fatalf("finishMediaToken wrote plaintext or lost envelope: %s", string(rawAfterRefresh))
	}
	loaded, err := account.LoadStoreSessionWithCodec(sessPath, codec)
	if err != nil || loaded.MediaUserToken != "MUT_ENCRYPTED_999" || loaded.APIToken != "API_ENCRYPTED_888" {
		t.Fatalf("reloaded session after refresh = %+v, err=%v", loaded, err)
	}

	// Simulate rejected MUT clear -> must stay encrypted and clear mediaUserToken.
	cl.rejectMediaToken("MUT_ENCRYPTED_999")
	rawAfterReject, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	if !account.IsEncryptedEnvelope(rawAfterReject) {
		t.Fatalf("rejectMediaToken lost encrypted envelope: %s", string(rawAfterReject))
	}
	cleared, err := account.LoadStoreSessionWithCodec(sessPath, codec)
	if err != nil || cleared.MediaUserToken != "" {
		t.Fatalf("reloaded session after reject = %+v, err=%v", cleared, err)
	}
}

func TestOpenStateDirNeverFallsBackOnLockedOrCorruptSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "fallback@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4002")
	acctDir := filepath.Join(root, "accounts", AccountID(user))
	codecA := newAcceptAEADCodec(0x62)
	codecB := newAcceptAEADCodec(0x63)

	// Place a valid plaintext store.json alongside session.json.
	plainSess, err := os.ReadFile(filepath.Join(acctDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acctDir, "store.json"), plainSess, 0o600); err != nil {
		t.Fatal(err)
	}
	// Encrypt session.json (and device.json) under codecA.
	sealedSess, err := codecA.Seal(account.PurposeSession, plainSess)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acctDir, "session.json"), sealedSess, 0o600); err != nil {
		t.Fatal(err)
	}

	// Wrong key must return ErrCredentialLocked, NEVER falling back to plaintext store.json.
	if _, err := OpenStateDir(acctDir, ClientOptions{StorageCodec: codecB}); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("OpenStateDir(wrong key) err = %v, want ErrCredentialLocked", err)
	}
	// Nil codec must return ErrCredentialLocked, NEVER falling back to plaintext store.json.
	if _, err := OpenStateDir(acctDir, ClientOptions{}); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("OpenStateDir(nil codec) err = %v, want ErrCredentialLocked", err)
	}

	// Tampered ciphertext under matching key -> ErrCredentialCorrupt, NEVER falling back to store.json.
	var env acceptEnvelope
	if err := json.Unmarshal(sealedSess, &env); err != nil {
		t.Fatal(err)
	}
	ct, _ := base64.StdEncoding.DecodeString(env.CT)
	ct[0] ^= 0xAA
	env.CT = base64.StdEncoding.EncodeToString(ct)
	corruptRaw, _ := json.Marshal(env)
	if err := os.WriteFile(filepath.Join(acctDir, "session.json"), corruptRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStateDir(acctDir, ClientOptions{StorageCodec: codecA}); !errors.Is(err, ErrCredentialCorrupt) {
		t.Fatalf("OpenStateDir(corrupt session) err = %v, want ErrCredentialCorrupt", err)
	}

	// Removing session.json allows strict os.ErrNotExist fallback to store.json.
	if err := os.Remove(filepath.Join(acctDir, "session.json")); err != nil {
		t.Fatal(err)
	}
	cl, err := OpenStateDir(acctDir, ClientOptions{StorageCodec: codecA})
	if err != nil {
		t.Fatalf("OpenStateDir(missing session.json -> store.json): %v", err)
	}
	if filepath.Base(cl.sessionPath) != "store.json" {
		t.Fatalf("sessionPath = %q, want store.json", cl.sessionPath)
	}
}

func TestWholeAccountPreflightZeroWritesOnPartialLockOrCorrupt(t *testing.T) {
	t.Parallel()
	codecA := newAcceptAEADCodec(0x64)
	codecB := newAcceptAEADCodec(0x65)

	cases := []struct {
		name           string
		encryptFile    string
		tamperFile     string
		openCodec      StorageCodec
		unchangedPlain string
	}{
		{
			name:           "plain_device_locked_session",
			encryptFile:    "session.json",
			openCodec:      codecB,
			unchangedPlain: "device.json",
		},
		{
			name:           "locked_device_plain_session",
			encryptFile:    "device.json",
			openCodec:      codecB,
			unchangedPlain: "session.json",
		},
		{
			name:           "plain_device_corrupt_session",
			encryptFile:    "session.json",
			tamperFile:     "session.json",
			openCodec:      codecA,
			unchangedPlain: "device.json",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const user = "preflight@example.com"
			seedTestAccount(t, root, user, "143462-1,31", "4003")
			acctDir := filepath.Join(root, "accounts", AccountID(user))

			purpose := account.PurposeSession
			if tc.encryptFile == "device.json" {
				purpose = account.PurposeDevice
			}
			encPath := filepath.Join(acctDir, tc.encryptFile)
			origEncPlain, err := os.ReadFile(encPath)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := codecA.Seal(purpose, origEncPlain)
			if err != nil {
				t.Fatal(err)
			}
			if tc.tamperFile != "" {
				var env acceptEnvelope
				_ = json.Unmarshal(sealed, &env)
				ct, _ := base64.StdEncoding.DecodeString(env.CT)
				ct[0] ^= 0x55
				env.CT = base64.StdEncoding.EncodeToString(ct)
				sealed, _ = json.Marshal(env)
			}
			if err := os.WriteFile(encPath, sealed, 0o600); err != nil {
				t.Fatal(err)
			}

			plainPath := filepath.Join(acctDir, tc.unchangedPlain)
			beforePlain, err := os.ReadFile(plainPath)
			if err != nil {
				t.Fatal(err)
			}

			mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: tc.openCodec})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer mgr.Close()

			if mgr.Ready() {
				t.Fatal("mgr.Ready() = true, want false")
			}
			accts := mgr.Accounts()
			if len(accts) != 1 || !accts[0].Locked || accts[0].Ready {
				t.Fatalf("Accounts() = %+v, want 1 locked account", accts)
			}
			afterPlain, err := os.ReadFile(plainPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforePlain, afterPlain) {
				t.Fatalf("preflight failure modified sibling %s", tc.unchangedPlain)
			}
			if account.IsEncryptedEnvelope(afterPlain) {
				t.Fatalf("sibling %s was partially migrated despite preflight failure", tc.unchangedPlain)
			}
		})
	}
}

func TestEagerMigrationPreservesNestedStoreShadowDuplicateDirsAndOrphanDevice(t *testing.T) {
	t.Parallel()
	codec := newAcceptAEADCodec(0x66)

	t.Run("nested_store_preserves_unknown_fields_and_big_int", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		const user = "nested@example.com"
		seedTestAccount(t, root, user, "143462-1,31", "4004")
		acctDir := filepath.Join(root, "accounts", AccountID(user))
		if err := os.Remove(filepath.Join(acctDir, "session.json")); err != nil {
			t.Fatal(err)
		}
		nestedStore := []byte(`{
  "account": {
    "dsPersonId": "4004",
    "passwordToken": "PT_NESTED_SECRET",
    "bigNestedId": 9007199254740993123
  },
  "storefront": "143462-1,31",
  "customMeta": "preserve-me"
}`)
		storePath := filepath.Join(acctDir, "store.json")
		if err := os.WriteFile(storePath, nestedStore, 0o600); err != nil {
			t.Fatal(err)
		}
		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer mgr.Close()
		if !mgr.Ready() {
			t.Fatal("expected ready manager")
		}
		diskRaw, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		if !account.IsEncryptedEnvelope(diskRaw) {
			t.Fatal("store.json was not eagerly encrypted")
		}
		opened, err := codec.Open(account.PurposeSession, diskRaw)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(opened, nestedStore) {
			t.Fatalf("migrated store.json altered bytes:\ngot:  %s\nwant: %s", string(opened), string(nestedStore))
		}
	})

	t.Run("shadow_store_and_duplicate_dirs_all_encrypted", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		const user = "dup@example.com"
		legacyDir := seedLegacyLogin(t, root, user)
		seedTestAccount(t, root, user, "143462-1,31", "101")
		canonDir := filepath.Join(root, "accounts", AccountID(user))
		// Add a plaintext store.json shadow alongside session.json in canonDir.
		sessRaw, err := os.ReadFile(filepath.Join(canonDir, "session.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(canonDir, "store.json"), sessRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer mgr.Close()
		if len(mgr.Accounts()) != 1 || !mgr.Ready() {
			t.Fatalf("Accounts = %+v", mgr.Accounts())
		}
		for _, path := range []string{
			filepath.Join(canonDir, "device.json"),
			filepath.Join(canonDir, "session.json"),
			filepath.Join(canonDir, "store.json"),
			filepath.Join(legacyDir, "device.json"),
			filepath.Join(legacyDir, "session.json"),
		} {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if !account.IsEncryptedEnvelope(raw) {
				t.Fatalf("%s left unencrypted after migration", path)
			}
		}
	})

	t.Run("plaintext_orphan_device_eagerly_migrated", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		const user = "orphan@example.com"
		seedTestAccount(t, root, user, "143462-1,31", "4005")
		acctDir := filepath.Join(root, "accounts", AccountID(user))
		if err := os.Remove(filepath.Join(acctDir, "session.json")); err != nil {
			t.Fatal(err)
		}

		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer mgr.Close()
		if mgr.Ready() || len(mgr.Accounts()) != 0 {
			t.Fatalf("orphan device should not appear as ready account: ready=%v accts=%+v", mgr.Ready(), mgr.Accounts())
		}
		devRaw, err := os.ReadFile(filepath.Join(acctDir, "device.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !account.IsEncryptedEnvelope(devRaw) {
			t.Fatal("plaintext orphan device.json was not eagerly encrypted")
		}
	})
}

func TestLockedAccountMixedProtectionCapAndOrphanRecovery(t *testing.T) {
	t.Parallel()
	codecA := newAcceptAEADCodec(0x67)
	codecB := newAcceptAEADCodec(0x68)

	t.Run("mixed_locked_and_unlocked_accounts", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		seedTestAccount(t, root, "locked@example.com", "143462-1,31", "5001")
		// Migrate locked@example.com under codecA.
		mA, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
		if err != nil {
			t.Fatal(err)
		}
		lockedBundle, err := mA.ExportAccountFiles("locked@example.com")
		if err != nil {
			t.Fatal(err)
		}
		_ = mA.Close()

		// Seed unlocked@example.com in plaintext (will migrate to codecB on Open).
		seedTestAccount(t, root, "unlocked@example.com", "143441-1,29", "5002")
		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		if !mgr.Ready() {
			t.Fatal("Ready() = false when an unlocked account exists")
		}
		accts := mgr.Accounts()
		if len(accts) != 2 {
			t.Fatalf("Accounts() = %+v, want 2", accts)
		}
		var sawLocked, sawUnlocked bool
		for _, a := range accts {
			if a.Name == "locked@example.com" {
				sawLocked = true
				if !a.Locked || a.Ready || a.Default {
					t.Fatalf("locked account info invalid: %+v", a)
				}
			}
			if a.Name == "unlocked@example.com" {
				sawUnlocked = true
				if a.Locked || !a.Ready || !a.Default {
					t.Fatalf("unlocked account info invalid: %+v", a)
				}
			}
		}
		if !sawLocked || !sawUnlocked {
			t.Fatalf("missing expected accounts: %+v", accts)
		}
		if regions := mgr.Regions(); len(regions) != 1 || regions[0] != "us" {
			t.Fatalf("Regions() = %v, want [us]", regions)
		}
		if _, info, err := mgr.Account(""); err != nil || info.Name != "unlocked@example.com" {
			t.Fatalf("Account('') = %+v, err=%v", info, err)
		}
		if _, _, err := mgr.Account("locked@example.com"); !errors.Is(err, ErrCredentialLocked) {
			t.Fatalf("Account(locked) err = %v, want ErrCredentialLocked", err)
		}
		if err := mgr.SetDefault("locked@example.com"); !errors.Is(err, ErrCredentialLocked) {
			t.Fatalf("SetDefault(locked) err = %v, want ErrCredentialLocked", err)
		}
		if _, err := mgr.ImportAccountFiles(t.Context(), lockedBundle, true); !errors.Is(err, ErrCredentialLocked) {
			t.Fatalf("ImportAccountFiles(locked, overwrite=true) err = %v, want ErrCredentialLocked", err)
		}
		if err := mgr.ResetLockedAccount("unlocked@example.com"); err == nil {
			t.Fatal("ResetLockedAccount succeeded on unlocked account, want error")
		}
	})

	t.Run("locked_accounts_count_toward_cap_and_orphan_locked_device_protected", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		// Create 1 locked orphan device.json (no session) under codecA without identity.json.
		const orphanUser = "orphan-locked@example.com"
		seedTestAccount(t, root, orphanUser, "143462-1,31", "6000")
		orphanDir := filepath.Join(root, "accounts", AccountID(orphanUser))
		mA, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
		if err != nil {
			t.Fatal(err)
		}
		orphanBundle, err := mA.ExportAccountFiles(orphanUser)
		if err != nil {
			t.Fatal(err)
		}
		if err := mA.RemoveAccount(orphanUser); err != nil {
			t.Fatal(err)
		}
		_ = mA.Close()
		// Remove identity.json as well to verify username hash alias matching.
		if err := os.Remove(filepath.Join(orphanDir, "identity.json")); err != nil {
			t.Fatal(err)
		}

		// Seed 9 plaintext unlocked accounts -> total 10 (9 unlocked + 1 locked orphan).
		for i := 0; i < 9; i++ {
			seedTestAccount(t, root, fmt.Sprintf("u%d@example.com", i), "143462-1,31", fmt.Sprintf("610%d", i))
		}
		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		if len(mgr.Accounts()) != 10 {
			t.Fatalf("len(Accounts()) = %d, want 10", len(mgr.Accounts()))
		}

		// Locked orphan blocks StartLogin and ImportAccountFiles(overwrite=true).
		if _, err := mgr.StartLogin(t.Context(), orphanUser, "pw"); !errors.Is(err, ErrCredentialLocked) {
			t.Fatalf("StartLogin(locked orphan) err = %v, want ErrCredentialLocked", err)
		}
		if _, err := mgr.ImportAccountFiles(t.Context(), orphanBundle, true); !errors.Is(err, ErrCredentialLocked) {
			t.Fatalf("ImportAccountFiles(locked orphan, overwrite=true) err = %v, want ErrCredentialLocked", err)
		}

		// Adding an 11th distinct account must hit ErrAccountLimit because locked counts toward 10.
		extraRoot := t.TempDir()
		seedTestAccount(t, extraRoot, "eleventh@example.com", "143462-1,31", "6999")
		extraMgr, err := Open(extraRoot, ManagerOptions{DisableDiskKeyCache: true})
		if err != nil {
			t.Fatal(err)
		}
		extraBundle, err := extraMgr.ExportAccountFiles("eleventh@example.com")
		if err != nil {
			t.Fatal(err)
		}
		_ = extraMgr.Close()
		if _, err := mgr.ImportAccountFiles(t.Context(), extraBundle, false); !errors.Is(err, ErrAccountLimit) {
			t.Fatalf("11th import with locked slot err = %v, want ErrAccountLimit", err)
		}

		// ResetLockedAccount by username clears orphan locked dir (empty dir removed) and frees slot.
		if err := mgr.ResetLockedAccount(orphanUser); err != nil {
			t.Fatalf("ResetLockedAccount(orphan): %v", err)
		}
		if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("empty non-root locked dir not removed: %v", err)
		}
		if _, err := mgr.ImportAccountFiles(t.Context(), extraBundle, false); err != nil {
			t.Fatalf("import after ResetLockedAccount failed: %v", err)
		}
	})

	t.Run("reset_locked_root_state_dir_preserves_dir_and_unrelated_files", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		seedTestAccount(t, root, "root@example.com", "143462-1,31", "7001")
		acctDir := filepath.Join(root, "accounts", AccountID("root@example.com"))
		for _, name := range []string{"device.json", "session.json", "identity.json"} {
			if err := os.Rename(filepath.Join(acctDir, name), filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.RemoveAll(filepath.Join(root, "accounts"))
		mA, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
		if err != nil {
			t.Fatal(err)
		}
		_ = mA.Close()
		keep := filepath.Join(root, "user-note.txt")
		if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		stageLeftover := filepath.Join(root, ".session.json.leftover.stage")
		if err := os.WriteFile(stageLeftover, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}

		mB, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
		if err != nil {
			t.Fatal(err)
		}
		defer mB.Close()
		if err := mB.ResetLockedAccount("root@example.com"); err != nil {
			t.Fatalf("ResetLockedAccount(root): %v", err)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("root stateDir was deleted: %v", err)
		}
		if got, err := os.ReadFile(keep); err != nil || string(got) != "keep" {
			t.Fatalf("unrelated file damaged: got=%q err=%v", got, err)
		}
		if _, err := os.Stat(stageLeftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover stage marker not cleaned: %v", err)
		}
	})
}

func TestCommitPendingCrashRecoveryOnOpen(t *testing.T) {
	t.Parallel()
	codec := newAcceptAEADCodec(0x69)

	for _, phase := range []string{"before_any_rename", "mid_rename", "marker_leftover"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const user = "crash@example.com"
			seedTestAccount(t, root, user, "143462-1,31", "8001")
			acctDir := filepath.Join(root, "accounts", AccountID(user))

			devPlain, err := os.ReadFile(filepath.Join(acctDir, "device.json"))
			if err != nil {
				t.Fatal(err)
			}
			sessPlain, err := os.ReadFile(filepath.Join(acctDir, "session.json"))
			if err != nil {
				t.Fatal(err)
			}
			var sessDoc map[string]any
			if err := json.Unmarshal(sessPlain, &sessDoc); err != nil {
				t.Fatal(err)
			}
			sessDoc["passwordToken"] = "PT_RECOVERED_TOKEN"
			newSessPlain, err := json.Marshal(sessDoc)
			if err != nil {
				t.Fatal(err)
			}
			newDevSealed, err := codec.Seal(account.PurposeDevice, devPlain)
			if err != nil {
				t.Fatal(err)
			}
			newSessSealed, err := codec.Seal(account.PurposeSession, newSessPlain)
			if err != nil {
				t.Fatal(err)
			}

			devStage := ".device.json.test.stage"
			sessStage := ".session.json.test.stage"
			rec := commitPendingRecord{
				Files: []commitPendingEntry{
					{Target: "device.json", Stage: devStage},
					{Target: "session.json", Stage: sessStage},
				},
			}
			recRaw, _ := json.Marshal(rec)
			if err := os.WriteFile(filepath.Join(acctDir, commitPendingFile), recRaw, 0o600); err != nil {
				t.Fatal(err)
			}

			switch phase {
			case "before_any_rename":
				if err := os.WriteFile(filepath.Join(acctDir, devStage), newDevSealed, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(acctDir, sessStage), newSessSealed, 0o600); err != nil {
					t.Fatal(err)
				}
			case "mid_rename":
				if err := os.WriteFile(filepath.Join(acctDir, "device.json"), newDevSealed, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(acctDir, sessStage), newSessSealed, 0o600); err != nil {
					t.Fatal(err)
				}
			case "marker_leftover":
				if err := os.WriteFile(filepath.Join(acctDir, "device.json"), newDevSealed, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(acctDir, "session.json"), newSessSealed, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
			if err != nil {
				t.Fatalf("Open(%s): %v", phase, err)
			}
			defer mgr.Close()

			cl, _, err := mgr.Account(user)
			if err != nil {
				t.Fatalf("Account after recovery(%s): %v", phase, err)
			}
			if cl.Session().PasswordToken != "PT_RECOVERED_TOKEN" {
				t.Fatalf("PasswordToken = %q, want PT_RECOVERED_TOKEN", cl.Session().PasswordToken)
			}
			if _, err := os.Stat(filepath.Join(acctDir, commitPendingFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("commit.pending not removed after recovery: %v", err)
			}
		})
	}
}

func TestImportAccountFilesValidationOverwriteRetirementAndConcurrency(t *testing.T) {
	t.Parallel()
	codec := newAcceptAEADCodec(0x70)

	t.Run("validation_rejects_encrypted_and_incomplete_payloads", func(t *testing.T) {
		t.Parallel()
		src := t.TempDir()
		seedTestAccount(t, src, "valid@example.com", "143462-1,31", "9001")
		srcMgr, err := Open(src, ManagerOptions{DisableDiskKeyCache: true})
		if err != nil {
			t.Fatal(err)
		}
		validBundle, err := srcMgr.ExportAccountFiles("valid@example.com")
		if err != nil {
			t.Fatal(err)
		}
		_ = srcMgr.Close()

		sealedDev, _ := codec.Seal(account.PurposeDevice, validBundle.DeviceJSON)
		sealedSess, _ := codec.Seal(account.PurposeSession, validBundle.SessionJSON)

		dstMgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
		if err != nil {
			t.Fatal(err)
		}
		defer dstMgr.Close()

		badCases := []struct {
			name  string
			files AccountFiles
		}{
			{"encrypted_device", AccountFiles{DeviceJSON: sealedDev, SessionJSON: validBundle.SessionJSON}},
			{"encrypted_session", AccountFiles{DeviceJSON: validBundle.DeviceJSON, SessionJSON: sealedSess}},
			{"invalid_device_json", AccountFiles{DeviceJSON: []byte("{"), SessionJSON: validBundle.SessionJSON}},
			{"invalid_device_state", AccountFiles{DeviceJSON: []byte(`{"guid":"AA"}`), SessionJSON: validBundle.SessionJSON}},
			{"missing_dsid", AccountFiles{DeviceJSON: validBundle.DeviceJSON, SessionJSON: []byte(`{"passwordToken":"pt"}`)}},
			{"missing_password_token", AccountFiles{DeviceJSON: validBundle.DeviceJSON, SessionJSON: []byte(`{"dsid":"123"}`)}},
			{"invalid_identity_json", AccountFiles{DeviceJSON: validBundle.DeviceJSON, SessionJSON: validBundle.SessionJSON, IdentityJSON: []byte("{")}},
		}
		for _, tc := range badCases {
			if _, err := dstMgr.ImportAccountFiles(t.Context(), tc.files, false); err == nil {
				t.Fatalf("ImportAccountFiles(%s) succeeded, want error", tc.name)
			}
		}
		if len(dstMgr.Accounts()) != 0 {
			t.Fatalf("failed imports left accounts behind: %+v", dstMgr.Accounts())
		}
	})

	t.Run("overwrite_preserves_legacy_id_dir_default_duplicates_and_retires_old_client", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		const user = "legacy-over@example.com"
		legacyDir := seedLegacyLogin(t, root, user)
		seedTestAccount(t, root, user, "143462-1,31", "101")
		// Make legacyDir the primary by seeding accounts copy after or using accounts copy with legacy dup.
		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		oldClient, oldInfo, err := mgr.Account(user)
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.SetDefault(oldInfo.ID); err != nil {
			t.Fatal(err)
		}
		oldSession := oldClient.Session()
		oldSessionPath := oldClient.sessionPath

		exported, err := mgr.ExportAccountFiles(oldInfo.ID)
		if err != nil {
			t.Fatal(err)
		}
		var sessDoc map[string]any
		_ = json.Unmarshal(exported.SessionJSON, &sessDoc)
		sessDoc["passwordToken"] = "PT_OVERWRITE_NEW"
		exported.SessionJSON, _ = json.Marshal(sessDoc)

		newInfo, err := mgr.ImportAccountFiles(t.Context(), exported, true)
		if err != nil {
			t.Fatalf("ImportAccountFiles(overwrite=true): %v", err)
		}
		if newInfo.ID != oldInfo.ID || !newInfo.Default {
			t.Fatalf("overwrite lost stable ID/default: old=%+v new=%+v", oldInfo, newInfo)
		}
		// Stale client must get os.ErrClosed on MediaUserToken and PersistAMPTokensWithCodec.
		if _, _, _, err := oldClient.MediaUserToken(t.Context(), false); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("oldClient.MediaUserToken err = %v, want os.ErrClosed", err)
		}
		if err := oldSession.PersistAMPTokensWithCodec(oldSessionPath, account.AMPTokens{MediaUserToken: "STALE"}, codec); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("stale PersistAMPTokensWithCodec err = %v, want os.ErrClosed", err)
		}
		// RemoveAccount still covers duplicateDirs preserved across overwrite.
		if err := mgr.RemoveAccount(newInfo.ID); err != nil {
			t.Fatalf("RemoveAccount after overwrite: %v", err)
		}
		if _, err := os.Stat(filepath.Join(legacyDir, "session.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("duplicate dir session.json not removed after overwrite+RemoveAccount: %v", err)
		}
	})

	t.Run("concurrent_imports_respect_10_account_cap", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i := 0; i < 9; i++ {
			seedTestAccount(t, root, fmt.Sprintf("cap%d@example.com", i), "143462-1,31", fmt.Sprintf("910%d", i))
		}
		mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()

		const racers = 6
		bundles := make([]AccountFiles, racers)
		for i := 0; i < racers; i++ {
			tmp := t.TempDir()
			u := fmt.Sprintf("racer%d@example.com", i)
			seedTestAccount(t, tmp, u, "143462-1,31", fmt.Sprintf("950%d", i))
			tm, err := Open(tmp, ManagerOptions{DisableDiskKeyCache: true})
			if err != nil {
				t.Fatal(err)
			}
			b, err := tm.ExportAccountFiles(u)
			if err != nil {
				t.Fatal(err)
			}
			_ = tm.Close()
			bundles[i] = b
		}

		var succeeded, limitErrs atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(b AccountFiles) {
				defer wg.Done()
				<-start
				_, err := mgr.ImportAccountFiles(t.Context(), b, false)
				if err == nil {
					succeeded.Add(1)
				} else if errors.Is(err, ErrAccountLimit) {
					limitErrs.Add(1)
				} else {
					t.Errorf("unexpected error: %v", err)
				}
			}(bundles[i])
		}
		close(start)
		wg.Wait()

		if succeeded.Load() != 1 || limitErrs.Load() != racers-1 || len(mgr.Accounts()) != maxManagedAccounts {
			t.Fatalf("succeeded=%d limitErrs=%d total=%d, want 1/%d/%d",
				succeeded.Load(), limitErrs.Load(), len(mgr.Accounts()), racers-1, maxManagedAccounts)
		}
	})
}

func TestWriteAtomicCleansTempOnRenameFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "occupied")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "child"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(target, []byte("hello"), 0o600); err == nil {
		t.Fatal("expected writeAtomic failure on non-empty target dir")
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
	syncDir(dir)
	syncDir(filepath.Join(dir, "does-not-exist"))
}

type blockingSessionSealCodec struct {
	inner       StorageCodec
	sealEntered chan struct{}
	releaseSeal chan struct{}
	blockOnce   sync.Once
}

func (b *blockingSessionSealCodec) Seal(purpose string, plaintext []byte) ([]byte, error) {
	if purpose == account.PurposeSession {
		b.blockOnce.Do(func() {
			close(b.sealEntered)
			<-b.releaseSeal
		})
	}
	return b.inner.Seal(purpose, plaintext)
}

func (b *blockingSessionSealCodec) Open(purpose string, raw []byte) ([]byte, error) {
	return b.inner.Open(purpose, raw)
}

// Regression test for Blocker #2: a stale PersistAMPTokensWithCodec paused mid-Seal
// must never revert a concurrent ImportAccountFiles(..., overwrite=true).
func TestConcurrentStaleTokenWriteCannotRevertOverwriteImport(t *testing.T) {
	root := t.TempDir()
	const user = "race-token@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "7101")
	codec := newAcceptAEADCodec(0x73)

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	cl, info, err := mgr.Account(user)
	if err != nil {
		t.Fatal(err)
	}
	oldSess := cl.Session()
	sessPath := cl.sessionPath

	exported, err := mgr.ExportAccountFiles(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sessDoc map[string]any
	if err := json.Unmarshal(exported.SessionJSON, &sessDoc); err != nil {
		t.Fatal(err)
	}
	sessDoc["passwordToken"] = "PT_OVERWRITE_NEW_WIN"
	updatedSessBytes, err := json.Marshal(sessDoc)
	if err != nil {
		t.Fatal(err)
	}
	updatedBundle := exported
	updatedBundle.SessionJSON = updatedSessBytes

	bc := &blockingSessionSealCodec{
		inner:       codec,
		sealEntered: make(chan struct{}),
		releaseSeal: make(chan struct{}),
	}

	staleErrCh := make(chan error, 1)
	go func() {
		staleErrCh <- oldSess.PersistAMPTokensWithCodec(sessPath, account.AMPTokens{MediaUserToken: "MUT_STALE_WRITE"}, bc)
	}()

	// Wait until stale token write has passed DSID/PasswordToken check and is paused mid-Seal.
	<-bc.sealEntered

	importDone := make(chan error, 1)
	go func() {
		_, ierr := mgr.ImportAccountFiles(t.Context(), updatedBundle, true)
		importDone <- ierr
	}()

	// ImportAccountFiles must wait on account.WithSessionWriteLock until the paused write finishes.
	select {
	case ierr := <-importDone:
		t.Fatalf("ImportAccountFiles completed while PersistAMPTokensWithCodec held session lock: err=%v", ierr)
	case <-time.After(30 * time.Millisecond):
	}

	close(bc.releaseSeal)

	if err := <-staleErrCh; err != nil {
		t.Fatalf("in-flight PersistAMPTokensWithCodec before overwrite: %v", err)
	}
	if err := <-importDone; err != nil {
		t.Fatalf("ImportAccountFiles(overwrite=true): %v", err)
	}

	// Verify disk and memory hold the NEW overwritten PasswordToken, never reverted to old.
	reloaded, err := account.LoadStoreSessionWithCodec(sessPath, codec)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.PasswordToken != "PT_OVERWRITE_NEW_WIN" {
		t.Fatalf("disk PasswordToken = %q, want PT_OVERWRITE_NEW_WIN", reloaded.PasswordToken)
	}

	// A subsequent stale write after overwrite must be rejected with os.ErrClosed.
	if err := oldSess.PersistAMPTokensWithCodec(sessPath, account.AMPTokens{MediaUserToken: "MUT_LATE"}, codec); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("late PersistAMPTokensWithCodec err = %v, want os.ErrClosed", err)
	}
}

// Regression test for Blocker #3: RemoveAccount clears leftover commit.pending
// and *.stage/*.staged markers across primary and duplicate dirs so logout never resurrects.
func TestRemoveAccountClearsPendingCommitMarkersPreventingResurrection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "no-resurrect@example.com"
	legacyDir := seedLegacyLogin(t, root, user)
	seedTestAccount(t, root, user, "143462-1,31", "101")
	canonDir := filepath.Join(root, "accounts", AccountID(user))
	codec := newAcceptAEADCodec(0x74)

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Simulate an interrupted prior commit leaving commit.pending + .stage / .staged files.
	for _, dir := range []string{canonDir, legacyDir} {
		sessRaw, err := os.ReadFile(filepath.Join(dir, "session.json"))
		if err != nil {
			t.Fatal(err)
		}
		stageName := ".session.json.crash.stage"
		stagedExtra := ".device.json.crash.staged"
		if err := os.WriteFile(filepath.Join(dir, stageName), sessRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, stagedExtra), []byte("staged"), 0o600); err != nil {
			t.Fatal(err)
		}
		recRaw, _ := json.Marshal(commitPendingRecord{
			Files: []commitPendingEntry{{Target: "session.json", Stage: stageName}},
		})
		if err := os.WriteFile(filepath.Join(dir, commitPendingFile), recRaw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := mgr.RemoveAccount(user); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	_ = mgr.Close()

	for _, dir := range []string{canonDir, legacyDir} {
		for _, gone := range []string{"session.json", "store.json", commitPendingFile, ".session.json.crash.stage", ".device.json.crash.staged"} {
			if _, err := os.Stat(filepath.Join(dir, gone)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s/%s still exists after RemoveAccount: %v", dir, gone, err)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "device.json")); err != nil {
			t.Fatalf("device.json should be preserved on RemoveAccount: %v", err)
		}
	}

	reopened, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Ready() || len(reopened.Accounts()) != 0 {
		t.Fatalf("logged-out account resurrected on reopen: ready=%v accts=%+v", reopened.Ready(), reopened.Accounts())
	}
}

type failingSealCodec struct {
	sealErr error
}

func (f failingSealCodec) Seal(string, []byte) ([]byte, error) {
	return nil, f.sealErr
}

func (f failingSealCodec) Open(_ string, raw []byte) ([]byte, error) {
	if account.IsEncryptedEnvelope(raw) {
		return nil, ErrCredentialLocked
	}
	return raw, nil
}

// Regression test for Bug #4: eager migration Seal failure must not publish plaintext Ready.
func TestEagerMigrationSealFailureMarksAccountLockedNotReady(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"locked_vault", ErrCredentialLocked},
		{"generic_seal_error", errors.New("seal I/O failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const user = "seal-fail@example.com"
			seedTestAccount(t, root, user, "143462-1,31", "7201")
			acctDir := filepath.Join(root, "accounts", AccountID(user))
			beforeSess, _ := os.ReadFile(filepath.Join(acctDir, "session.json"))

			mgr, err := Open(root, ManagerOptions{
				DisableDiskKeyCache: true,
				StorageCodec:        failingSealCodec{sealErr: tc.err},
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer mgr.Close()

			if mgr.Ready() {
				t.Fatal("mgr.Ready() = true after eager migration Seal failure, want false")
			}
			accts := mgr.Accounts()
			if len(accts) != 1 || !accts[0].Locked || accts[0].Ready {
				t.Fatalf("Accounts() = %+v, want 1 locked unready account", accts)
			}
			afterSess, _ := os.ReadFile(filepath.Join(acctDir, "session.json"))
			if !bytes.Equal(beforeSess, afterSess) {
				t.Fatal("failed migration altered disk session.json")
			}
		})
	}
}

// Regression test for Bug #5: failed commit.pending recovery must not publish account as Ready.
func TestFailedCommitPendingRecoveryMarksAccountLockedNotReady(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "bad-recover@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "7301")
	acctDir := filepath.Join(root, "accounts", AccountID(user))

	// Replace identity.json with a non-empty directory so recovering a staged identity.json
	// fails os.Rename deterministically (even if running as root), while device.json and
	// session.json remain completely valid files on disk.
	idPath := filepath.Join(acctDir, "identity.json")
	if err := os.Remove(idPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(idPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(idPath, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageName := ".identity.json.fail.stage"
	if err := os.WriteFile(filepath.Join(acctDir, stageName), []byte(`{"username":"bad-recover@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	recRaw, _ := json.Marshal(commitPendingRecord{
		Files: []commitPendingEntry{{Target: "identity.json", Stage: stageName}},
	})
	if err := os.WriteFile(filepath.Join(acctDir, commitPendingFile), recRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenStateDir(acctDir, ClientOptions{}); err == nil {
		t.Fatal("OpenStateDir succeeded despite failed commit.pending recovery, want error")
	}

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	if mgr.Ready() {
		t.Fatal("mgr.Ready() = true despite failed commit.pending recovery, want false")
	}
	accts := mgr.Accounts()
	if len(accts) != 1 || !accts[0].Locked || accts[0].Ready {
		t.Fatalf("Accounts() = %+v, want 1 locked unready account", accts)
	}
	if _, err := os.Stat(filepath.Join(acctDir, commitPendingFile)); err != nil {
		t.Fatalf("commit.pending should remain on disk after failed recovery: %v", err)
	}
}

// Regression test for Bug #6: stale 2FA finalizeAccount must not overwrite a concurrent
// overwrite import committed while SubmitTwoFactor was finishing region lookup.
func TestStaleTwoFactorFinalizeCannotOverwriteConcurrentImport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "twofa-race@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "7401")
	codec := newAcceptAEADCodec(0x75)

	regionEntered := make(chan struct{})
	releaseRegion := make(chan struct{})
	var regionOnce sync.Once

	ampHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "/v1/me/storefront") {
				regionOnce.Do(func() {
					close(regionEntered)
					<-releaseRegion
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"jp"}]}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader(`{}`)),
			}, nil
		}),
	}
	ampClient := ampapi.NewClient(ampapi.Config{
		HTTPClient: ampHTTP,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev", time.Time{}, nil
		},
	})

	mgr, err := Open(root, ManagerOptions{
		DisableDiskKeyCache: true,
		StorageCodec:        codec,
		AMPClient:           ampClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	cl, info, err := mgr.Account(user)
	if err != nil {
		t.Fatal(err)
	}
	prof := *cl.Profile()
	prof.Storefront = ""
	exported, err := mgr.ExportAccountFiles(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sessDoc map[string]any
	if err := json.Unmarshal(exported.SessionJSON, &sessDoc); err != nil {
		t.Fatal(err)
	}
	sessDoc["passwordToken"] = "PT_CONCURRENT_IMPORT_WINS"
	importBundle := exported
	importBundle.SessionJSON, _ = json.Marshal(sessDoc)

	pw := []byte("twofa-secret-pw")
	id := AccountID(user)
	mgr.mu.Lock()
	mgr.logins[id] = &pendingLogin{
		id:         id,
		username:   user,
		password:   pw,
		dir:        filepath.Join(root, "accounts", id),
		profile:    &prof,
		created:    time.Now(),
		baseRev:    mgr.poolRevision,
		hasBaseRev: true,
		loginFn: func(context.Context, string, string, string) (*account.StoreSession, error) {
			return &account.StoreSession{
				DSID:           "7401",
				PasswordToken:  "PT_STALE_2FA_LOSES",
				MediaUserToken: "MUT_TRIGGERS_STOREFRONT",
				GUID:           prof.GUID,
			}, nil
		},
	}
	mgr.mu.Unlock()

	twoFADone := make(chan error, 1)
	go func() {
		_, terr := mgr.SubmitTwoFactor(t.Context(), id, "123456")
		twoFADone <- terr
	}()

	// Wait until SubmitTwoFactor has finished loginFn and is inside finalizeAccount's lookupRegion.
	<-regionEntered

	// Concurrent overwrite import commits a newer session while 2FA is finalizing.
	if _, err := mgr.ImportAccountFiles(t.Context(), importBundle, true); err != nil {
		close(releaseRegion)
		t.Fatalf("ImportAccountFiles(overwrite=true): %v", err)
	}

	close(releaseRegion)
	if err := <-twoFADone; !errors.Is(err, ErrLoginSessionNotFound) {
		t.Fatalf("stale SubmitTwoFactor err = %v, want ErrLoginSessionNotFound", err)
	}
	assertBytesZeroed(t, pw)

	clNow, _, err := mgr.Account(user)
	if err != nil {
		t.Fatal(err)
	}
	if clNow.Session().PasswordToken != "PT_CONCURRENT_IMPORT_WINS" {
		t.Fatalf("in-memory PasswordToken = %q, want PT_CONCURRENT_IMPORT_WINS", clNow.Session().PasswordToken)
	}
	reloaded, err := account.LoadStoreSessionWithCodec(filepath.Join(root, "accounts", id, "session.json"), codec)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.PasswordToken != "PT_CONCURRENT_IMPORT_WINS" {
		t.Fatalf("disk PasswordToken = %q, want PT_CONCURRENT_IMPORT_WINS", reloaded.PasswordToken)
	}
}

// Regression test for Bug #7: duplicate locked copies in root + canonical dir must both
// be tracked and cleaned by ResetLockedAccount so the account does not resurrect.
func TestDuplicateLockedRootAndCanonicalDirsResetCompletely(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "dup-locked@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "7501")
	canonDir := filepath.Join(root, "accounts", AccountID(user))
	codecA := newAcceptAEADCodec(0x76)
	codecB := newAcceptAEADCodec(0x77)

	// Encrypt canonical copy under codecA first.
	mA, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
	if err != nil {
		t.Fatal(err)
	}
	_ = mA.Close()

	// Copy the encrypted credential files into root stateDir as well (same AccountID).
	for _, name := range []string{"device.json", "session.json", "identity.json"} {
		raw, err := os.ReadFile(filepath.Join(canonDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mLocked, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatal(err)
	}
	defer mLocked.Close()
	if accts := mLocked.Accounts(); len(accts) != 1 || !accts[0].Locked {
		t.Fatalf("Accounts() = %+v, want 1 locked account", accts)
	}

	if err := mLocked.ResetLockedAccount(user); err != nil {
		t.Fatalf("ResetLockedAccount: %v", err)
	}
	_ = mLocked.Close()

	// Neither root nor canonical dir should still hold credential files; root dir itself remains.
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root stateDir was removed: %v", err)
	}
	for _, dir := range []string{root, canonDir} {
		for _, name := range []string{"device.json", "session.json", "identity.json"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s/%s survived ResetLockedAccount: %v", dir, name, err)
			}
		}
	}

	reopened, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.Accounts()) != 0 {
		t.Fatalf("locked account resurrected after ResetLockedAccount: %+v", reopened.Accounts())
	}
}

// Regression test for Bug #8: single-account root dir with missing identity.json,
// plaintext device.json, and locked session.json must block StartLogin before any HTTP call.
func TestStartLoginBlockedByRootLockedSessionWithoutIdentity(t *testing.T) {
	t.Parallel()
	const user = "root-noid@example.com"
	codecA := newAcceptAEADCodec(0x78)
	codecB := newAcceptAEADCodec(0x79)

	for _, tc := range []struct {
		name  string
		codec StorageCodec
	}{
		{"wrong_key", codecB},
		{"nil_codec", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			seedTestAccount(t, root, user, "143462-1,31", "7601")
			canonDir := filepath.Join(root, "accounts", AccountID(user))
			// Move device.json (plaintext) and session.json (encrypted under codecA) to root, without identity.json.
			if err := os.Rename(filepath.Join(canonDir, "device.json"), filepath.Join(root, "device.json")); err != nil {
				t.Fatal(err)
			}
			plainSess, err := os.ReadFile(filepath.Join(canonDir, "session.json"))
			if err != nil {
				t.Fatal(err)
			}
			sealedSess, err := codecA.Seal(account.PurposeSession, plainSess)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "session.json"), sealedSess, 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.RemoveAll(filepath.Join(root, "accounts"))

			var calls atomic.Int32
			mgr, err := Open(root, ManagerOptions{
				DisableDiskKeyCache: true,
				StorageCodec:        tc.codec,
				HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return nil, errors.New("unexpected network call")
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()

			if _, err := mgr.StartLogin(t.Context(), user, "pw"); !errors.Is(err, ErrCredentialLocked) {
				t.Fatalf("StartLogin err = %v, want ErrCredentialLocked", err)
			}
			if calls.Load() != 0 {
				t.Fatalf("StartLogin made %d HTTP requests despite locked root session", calls.Load())
			}
		})
	}
}

// Regression test for Bug #9: overwrite import by DSID must reject colliding with
// another unlocked account's username.
func TestImportOverwriteRejectsUsernameCollisionWithOtherAccount(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedTestAccount(t, root, "alice@example.com", "143462-1,31", "7701")
	seedTestAccount(t, root, "bob@example.com", "143441-1,29", "7702")
	codec := newAcceptAEADCodec(0x7A)

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	aliceBundle, err := mgr.ExportAccountFiles("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// Mutate identity username to bob@example.com while keeping alice's DSID (7701).
	aliceBundle.IdentityJSON = []byte(`{"username":"bob@example.com"}`)

	if _, err := mgr.ImportAccountFiles(t.Context(), aliceBundle, true); !errors.Is(err, ErrCredentialsUnusable) {
		t.Fatalf("ImportAccountFiles(username collision) err = %v, want ErrCredentialsUnusable", err)
	}
	accts := mgr.Accounts()
	if len(accts) != 2 {
		t.Fatalf("Accounts() = %+v, want 2 intact accounts", accts)
	}
	var names []string
	for _, a := range accts {
		names = append(names, a.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "alice@example.com") || !strings.Contains(strings.Join(names, ","), "bob@example.com") {
		t.Fatalf("existing account names damaged: %v", names)
	}
}

// Regression test for Bug #10: overwrite import with `{}` IdentityJSON (omitting username)
// must preserve existing username in both memory and identity.json on disk across restart.
func TestImportOverwriteWithEmptyIdentityPreservesUsernameAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		identityJSON []byte
		wantExtraKey string
	}{
		{"empty_object", []byte(`{}`), ""},
		{"extra_field_only", []byte(`{"device_id":"DEV-MERGED"}`), "DEV-MERGED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const user = "keep-name@example.com"
			seedTestAccount(t, root, user, "143462-1,31", "7801")
			codec := newAcceptAEADCodec(0x7B)

			mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
			if err != nil {
				t.Fatal(err)
			}
			exported, err := mgr.ExportAccountFiles(user)
			if err != nil {
				t.Fatal(err)
			}
			var sessDoc map[string]any
			_ = json.Unmarshal(exported.SessionJSON, &sessDoc)
			sessDoc["passwordToken"] = "PT_KEEP_NAME"
			exported.SessionJSON, _ = json.Marshal(sessDoc)
			exported.IdentityJSON = tc.identityJSON

			info, err := mgr.ImportAccountFiles(t.Context(), exported, true)
			if err != nil {
				t.Fatalf("ImportAccountFiles: %v", err)
			}
			if info.Name != user {
				t.Fatalf("in-memory Name = %q, want %q", info.Name, user)
			}
			_ = mgr.Close()

			idRaw, err := os.ReadFile(filepath.Join(root, "accounts", info.ID, "identity.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(idRaw), user) {
				t.Fatalf("on-disk identity.json lost username: %s", string(idRaw))
			}
			if tc.wantExtraKey != "" && !strings.Contains(string(idRaw), tc.wantExtraKey) {
				t.Fatalf("on-disk identity.json lost extra field: %s", string(idRaw))
			}

			reopened, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			accts := reopened.Accounts()
			if len(accts) != 1 || accts[0].Name != user {
				t.Fatalf("reopened Accounts() = %+v, want Name=%q", accts, user)
			}
		})
	}
}

// Regression test for Bug #11: when session.json is ENOENT and fallback store.json fails
// with a real non-ENOENT error, OpenStateDir must propagate the store.json error.
func TestOpenStateDirPropagatesStoreFallbackErrorInsteadOfENOENT(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "store-err@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "7901")
	acctDir := filepath.Join(root, "accounts", AccountID(user))

	if err := os.Remove(filepath.Join(acctDir, "session.json")); err != nil {
		t.Fatal(err)
	}
	// Make store.json a directory so os.ReadFile returns EISDIR (not ENOENT) deterministically.
	if err := os.Mkdir(filepath.Join(acctDir, "store.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := OpenStateDir(acctDir, ClientOptions{})
	if err == nil {
		t.Fatal("OpenStateDir succeeded when store.json is a directory, want error")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenStateDir masked store.json error as ENOENT: %v", err)
	}
}
