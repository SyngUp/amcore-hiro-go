package amcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/AMDL-Web/amcore-go/account"
	"github.com/AMDL-Web/amcore-go/fairplay"
)

func TestParseAdamID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"1440857786", "1440857786"},
		{"https://music.apple.com/us/album/example/1440857781?i=1440857786", "1440857786"},
		{"https://music.apple.com/jp/song/test/1720704575", "1720704575"},
	}
	for _, tc := range cases {
		got, err := ParseAdamID(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseAdamID(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseAdamID(""); err == nil {
		t.Fatal("expected error for empty input")
	}
}

func TestKeyStoreMemoryAndDiskRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ks := NewKeyStore(dir, 4)

	keyBytes := bytes.Repeat([]byte{0x42}, 16)
	ivBytes := bytes.Repeat([]byte{0x24}, 16)
	k, err := fairplay.NewKey(keyBytes, ivBytes)
	if err != nil {
		t.Fatal(err)
	}
	uri := "skd://itunes.apple.com/P000000000/s1/e1"
	ks.Put(uri, k)

	got, ok := ks.Get(uri)
	if !ok || !bytes.Equal(got.KeyBytes(), keyBytes) || !bytes.Equal(got.IVBytes(), ivBytes) {
		t.Fatal("memory hit mismatch")
	}

	// Reload fresh store from disk only.
	ks2 := NewKeyStore(dir, 4)
	got2, ok := ks2.Get(uri)
	if !ok || !bytes.Equal(got2.KeyBytes(), keyBytes) || !bytes.Equal(got2.IVBytes(), ivBytes) {
		t.Fatal("disk reload mismatch")
	}

	ks2.Delete(uri)
	if _, ok := ks2.Get(uri); ok {
		t.Fatal("expected deleted key to be gone")
	}
}

func TestManagerMultiAccountLifecycle(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Open(dir, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if mgr.Ready() {
		t.Fatal("empty manager should not be ready")
	}
	if _, _, err := mgr.Account(""); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("expected ErrNoAccount, got %v", err)
	}

	// Seed two synthetic accounts on disk and reopen.
	for _, acct := range []struct {
		user       string
		storefront string
		dsid       string
	}{
		{"alice@example.com", "143441-1,29", "10001"},
		{"bob@example.com", "143462-9,29", "10002"},
	} {
		id := AccountID(acct.user)
		ad := filepath.Join(dir, "accounts", id)
		devID, err := fairplay.IdentityFromUsername(acct.user)
		if err != nil {
			t.Fatal(err)
		}
		prof := &account.DeviceProfile{
			AndroidID:  devID.AndroidID,
			GUID:       devID.GUID,
			DeviceID:   devID.DeviceID,
			Storefront: acct.storefront,
			State: account.StateBody{
				Profile:       account.ProfileStore,
				ProfileData:   make([]byte, 60),
				Secondary:     make([]byte, 272),
				EncryptedSeed: make([]byte, 32),
				ExtraData:     make([]byte, 8),
			},
		}
		sess := &account.StoreSession{
			DSID:          acct.dsid,
			PasswordToken: "test-password-token",
			Storefront:    acct.storefront,
			GUID:          devID.GUID,
		}
		if err := account.SaveProfile(filepath.Join(ad, "device.json"), prof); err != nil {
			t.Fatal(err)
		}
		if err := account.SaveRunSession(filepath.Join(ad, "session.json"), sess); err != nil {
			t.Fatal(err)
		}
		rawID, _ := json.Marshal(map[string]string{"username": acct.user})
		if err := writeAtomic(filepath.Join(ad, "identity.json"), rawID, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mgr2, err := Open(dir, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !mgr2.Ready() {
		t.Fatal("expected ready manager after loading seeded accounts")
	}
	accts := mgr2.Accounts()
	if len(accts) != 2 {
		t.Fatalf("got %d accounts, want 2", len(accts))
	}

	// Switch default by Apple ID and verify persistence.
	if err := mgr2.SetDefault("bob@example.com"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	_, info, err := mgr2.Account("")
	if err != nil || info.Name != "bob@example.com" || info.Region != "jp" {
		t.Fatalf("default account = %+v, err=%v", info, err)
	}

	// Context selector routes by region.
	ctx := WithAccount(context.Background(), "us")
	a, err := mgr2.pick(accountFromContext(ctx))
	if err != nil || a.name != "alice@example.com" {
		t.Fatalf("WithAccount(us) picked %+v, err=%v", a, err)
	}

	// Remove default account promotes remaining account.
	if err := mgr2.RemoveAccount("bob@example.com"); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	if len(mgr2.Accounts()) != 1 {
		t.Fatalf("expected 1 remaining account")
	}
	_, info, err = mgr2.Account("")
	if err != nil || info.Name != "alice@example.com" {
		t.Fatalf("after removal default = %+v, err=%v", info, err)
	}
}
