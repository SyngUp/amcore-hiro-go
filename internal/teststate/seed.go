// Package teststate builds offline account directories for integration tests.
package teststate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

// Seed writes a simulated account without making any network requests.
func Seed(t testing.TB, stateDir, id, user, storefront, dsid string) {
	t.Helper()

	ad := filepath.Join(stateDir, "accounts", id)
	devID, err := fairplay.IdentityFromUsername(user)
	if err != nil {
		t.Fatal(err)
	}
	prof := &account.DeviceProfile{
		AndroidID:  devID.AndroidID,
		GUID:       devID.GUID,
		DeviceID:   devID.DeviceID,
		Storefront: storefront,
		State: account.StateBody{
			Profile:       account.ProfileStore,
			ProfileData:   make([]byte, 60),
			Secondary:     make([]byte, 272),
			EncryptedSeed: make([]byte, 32),
			ExtraData:     make([]byte, 8),
		},
	}
	sess := &account.StoreSession{
		DSID:          dsid,
		PasswordToken: "tok-" + dsid,
		Storefront:    storefront,
		GUID:          devID.GUID,
		Cookies:       &account.CookieJar{},
	}
	if err := account.SaveProfile(filepath.Join(ad, "device.json"), prof); err != nil {
		t.Fatal(err)
	}
	if err := account.SaveRunSession(filepath.Join(ad, "session.json"), sess); err != nil {
		t.Fatal(err)
	}
	rawID, _ := json.Marshal(map[string]string{"username": user})
	if err := os.WriteFile(filepath.Join(ad, "identity.json"), rawID, 0o600); err != nil {
		t.Fatal(err)
	}
}
