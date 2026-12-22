package amcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/account"
)

func TestCredentialStorageHeldMixedPlaintextLockedPreflight(t *testing.T) {
	t.Parallel()
	for _, lockDevice := range []bool{true, false} {
		name := "session_locked_device_plain"
		if lockDevice {
			name = "device_locked_session_plain"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const user = "mixed@example.com"
			seedTestAccount(t, root, user, "143462-1,31", "4001")
			acctDir := filepath.Join(root, "accounts", AccountID(user))

			oldCodec := newAcceptAEADCodec(0x61)
			newCodec := newAcceptAEADCodec(0x62)

			targetFile := "session.json"
			siblingFile := "device.json"
			purpose := account.PurposeSession
			if lockDevice {
				targetFile = "device.json"
				siblingFile = "session.json"
				purpose = account.PurposeDevice
			}

			// Seal only one of the two files with oldCodec; keep the sibling plaintext.
			targetPath := filepath.Join(acctDir, targetFile)
			siblingPath := filepath.Join(acctDir, siblingFile)
			targetRaw, err := os.ReadFile(targetPath)
			if err != nil {
				t.Fatal(err)
			}
			sealedTarget, err := oldCodec.Seal(purpose, targetRaw)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(targetPath, sealedTarget, 0o600); err != nil {
				t.Fatal(err)
			}
			siblingBefore, err := os.ReadFile(siblingPath)
			if err != nil {
				t.Fatal(err)
			}

			// Open with newCodec: preflight MUST see the locked file and perform ZERO writes to sibling!
			mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: newCodec})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer mgr.Close()

			if mgr.Ready() {
				t.Fatal("mgr.Ready() = true for partially locked account, want false")
			}
			accts := mgr.Accounts()
			if len(accts) != 1 || !accts[0].Locked || accts[0].Ready {
				t.Fatalf("Accounts() = %+v, want 1 locked account", accts)
			}

			siblingAfter, err := os.ReadFile(siblingPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(siblingBefore, siblingAfter) {
				t.Fatalf("preflight violated: plaintext sibling %s was modified despite locked %s", siblingFile, targetFile)
			}
		})
	}
}

func TestCredentialStorageHeldPrimaryLockedNeverFallsBackToStoreJSON(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "fallback@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4002")
	acctDir := filepath.Join(root, "accounts", AccountID(user))

	sessPath := filepath.Join(acctDir, "session.json")
	storePath := filepath.Join(acctDir, "store.json")
	origSess, err := os.ReadFile(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	// Write a plaintext backup store.json while locking primary session.json under oldCodec.
	if err := os.WriteFile(storePath, origSess, 0o600); err != nil {
		t.Fatal(err)
	}
	oldCodec := newAcceptAEADCodec(0x63)
	newCodec := newAcceptAEADCodec(0x64)
	sealedSess, err := oldCodec.Seal(account.PurposeSession, origSess)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessPath, sealedSess, 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: newCodec})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	if mgr.Ready() {
		t.Fatal("Manager fell back to plaintext store.json while primary session.json was locked")
	}
	accts := mgr.Accounts()
	if len(accts) != 1 || !accts[0].Locked || accts[0].Ready {
		t.Fatalf("Accounts() = %+v, want 1 locked account", accts)
	}
	// Neither store.json nor device.json should have been partially migrated.
	if gotStore, _ := os.ReadFile(storePath); !bytes.Equal(gotStore, origSess) {
		t.Fatal("store.json was modified while primary session.json was locked")
	}
}

func TestCredentialStorageHeldShadowPlaintextEliminatedOnEagerMigration(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "shadow@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4003")
	acctDir := filepath.Join(root, "accounts", AccountID(user))
	origSess, err := os.ReadFile(filepath.Join(acctDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Also place a plaintext backup store.json alongside session.json.
	storePath := filepath.Join(acctDir, "store.json")
	if err := os.WriteFile(storePath, origSess, 0o600); err != nil {
		t.Fatal(err)
	}

	codec := newAcceptAEADCodec(0x65)
	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	// Ensure store.json is either encrypted or removed — never left as plaintext secret on disk.
	if raw, err := os.ReadFile(storePath); err == nil {
		if !account.IsEncryptedEnvelope(raw) {
			t.Fatalf("backup store.json remained plaintext after eager migration: %s", string(raw))
		}
	}
}

func TestCredentialStorageHeldOrphanDeviceLockedAndMigrated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "orphan@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4004")
	acctDir := filepath.Join(root, "accounts", AccountID(user))
	// Simulate logged-out account with remaining provisioned device.json.
	if err := os.Remove(filepath.Join(acctDir, "session.json")); err != nil {
		t.Fatal(err)
	}

	codecA := newAcceptAEADCodec(0x66)
	codecB := newAcceptAEADCodec(0x67)

	m1, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
	if err != nil {
		t.Fatalf("Open(codecA): %v", err)
	}
	_ = m1.Close()

	devRaw, err := os.ReadFile(filepath.Join(acctDir, "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !account.IsEncryptedEnvelope(devRaw) {
		t.Fatal("orphan plaintext device.json was not eagerly migrated")
	}

	// Opening with wrong key must block StartLogin from wiping or re-provisioning over locked device.json.
	m2, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatalf("Open(codecB): %v", err)
	}
	defer m2.Close()

	if _, err := m2.StartLogin(t.Context(), user, "pw"); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("StartLogin over locked orphan device.json err = %v, want ErrCredentialLocked", err)
	}
	devAfter, err := os.ReadFile(filepath.Join(acctDir, "device.json"))
	if err != nil || !bytes.Equal(devRaw, devAfter) {
		t.Fatalf("locked orphan device.json was altered by blocked StartLogin: err=%v", err)
	}
}

func TestCredentialStorageHeldRootDirLockedAndSafeReset(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Seed into temp subdir then move device.json + session.json directly into single-account root without identity.json.
	seedTmp := t.TempDir()
	seedTestAccount(t, seedTmp, "rootuser@example.com", "143462-1,31", "4005")
	srcDir := filepath.Join(seedTmp, "accounts", AccountID("rootuser@example.com"))
	for _, f := range []string{"device.json", "session.json"} {
		b, err := os.ReadFile(filepath.Join(srcDir, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unrelatedPath := filepath.Join(root, "unrelated.txt")
	if err := os.WriteFile(unrelatedPath, []byte("keep-root-file"), 0o600); err != nil {
		t.Fatal(err)
	}

	codecA := newAcceptAEADCodec(0x68)
	codecB := newAcceptAEADCodec(0x69)

	m1, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
	if err != nil {
		t.Fatal(err)
	}
	_ = m1.Close()

	mLocked, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatal(err)
	}
	defer mLocked.Close()

	accts := mLocked.Accounts()
	if len(accts) != 1 || !accts[0].Locked {
		t.Fatalf("root-dir locked Accounts() = %+v, want 1 locked account", accts)
	}
	if err := mLocked.ResetLockedAccount(accts[0].ID); err != nil {
		t.Fatalf("ResetLockedAccount(root): %v", err)
	}
	if got, err := os.ReadFile(unrelatedPath); err != nil || string(got) != "keep-root-file" {
		t.Fatalf("ResetLockedAccount damaged unrelated root file: got=%q err=%v", got, err)
	}
	for _, f := range []string{"device.json", "session.json"} {
		if _, err := os.Stat(filepath.Join(root, f)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("root %s still exists after ResetLockedAccount: %v", f, err)
		}
	}
}

func TestCredentialStorageHeldImportRejectsInvalidAndLockedOverwrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "lockedimp@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4006")
	acctDir := filepath.Join(root, "accounts", AccountID(user))
	plainDev, _ := os.ReadFile(filepath.Join(acctDir, "device.json"))
	plainSess, _ := os.ReadFile(filepath.Join(acctDir, "session.json"))
	plainID, _ := os.ReadFile(filepath.Join(acctDir, "identity.json"))

	codecA := newAcceptAEADCodec(0x6A)
	codecB := newAcceptAEADCodec(0x6B)

	m1, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecA})
	if err != nil {
		t.Fatal(err)
	}
	_ = m1.Close()

	mLocked, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatal(err)
	}
	defer mLocked.Close()

	// Importing over a locked account matching the same username/dir must be refused even with overwrite=true.
	if _, err := mLocked.ImportAccountFiles(t.Context(), AccountFiles{
		DeviceJSON:   plainDev,
		SessionJSON:  plainSess,
		IdentityJSON: plainID,
	}, true); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("ImportAccountFiles over locked account err = %v, want ErrCredentialLocked", err)
	}

	// Importing encrypted envelope bytes as input must be rejected cleanly.
	sealedDev, _ := codecA.Seal(account.PurposeDevice, plainDev)
	freshMgr, err := Open(t.TempDir(), ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codecB})
	if err != nil {
		t.Fatal(err)
	}
	defer freshMgr.Close()
	if _, err := freshMgr.ImportAccountFiles(t.Context(), AccountFiles{
		DeviceJSON:  sealedDev,
		SessionJSON: plainSess,
	}, false); err == nil {
		t.Fatal("ImportAccountFiles accepted encrypted device envelope instead of plaintext")
	}

	// Missing passwordToken must be rejected.
	var badSess map[string]any
	_ = json.Unmarshal(plainSess, &badSess)
	delete(badSess, "passwordToken")
	badSessRaw, _ := json.Marshal(badSess)
	if _, err := freshMgr.ImportAccountFiles(t.Context(), AccountFiles{
		DeviceJSON:  plainDev,
		SessionJSON: badSessRaw,
	}, false); err == nil {
		t.Fatal("ImportAccountFiles accepted session without passwordToken")
	}
}

func TestCredentialStorageHeldConcurrentOverwriteExportAndStaleToken(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const user = "race@example.com"
	seedTestAccount(t, root, user, "143462-1,31", "4007")
	codec := newAcceptAEADCodec(0x6C)

	mgr, err := Open(root, ManagerOptions{DisableDiskKeyCache: true, StorageCodec: codec})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	origClient, _, err := mgr.Account(user)
	if err != nil {
		t.Fatal(err)
	}
	origSess := origClient.Session()
	origSessPath := filepath.Join(root, "accounts", AccountID(user), "session.json")

	baseBundle, err := mgr.ExportAccountFiles(user)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 6; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			var doc map[string]any
			_ = json.Unmarshal(baseBundle.SessionJSON, &doc)
			doc["passwordToken"] = "PT_CONCURRENT_" + string(rune('A'+i))
			b, _ := json.Marshal(doc)
			if _, err := mgr.ImportAccountFiles(t.Context(), AccountFiles{
				DeviceJSON:   baseBundle.DeviceJSON,
				SessionJSON:  b,
				IdentityJSON: baseBundle.IdentityJSON,
			}, true); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if exp, err := mgr.ExportAccountFiles(user); err != nil {
				errs <- err
			} else if !strings.Contains(string(exp.SessionJSON), "4007") {
				errs <- errors.New("concurrent export returned corrupt session")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent overwrite/export error: %v", err)
	}

	// Original client's stale session write must now fail with os.ErrClosed.
	if err := origSess.PersistAMPTokensWithCodec(origSessPath, account.AMPTokens{MediaUserToken: "LATE_MUT"}, codec); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stale token write after overwrite err = %v, want os.ErrClosed", err)
	}
}
