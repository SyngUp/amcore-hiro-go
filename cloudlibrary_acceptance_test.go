package amcore

import (
	"testing"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestClientCloudLibraryHelper(t *testing.T) {
	t.Parallel()
	var nilClient *Client
	if _, err := nilClient.CloudLibrary(); err == nil {
		t.Fatal("nil Client.CloudLibrary() = nil, want error")
	}
	sc, err := account.NewFirstBootStoreClient(nil, fairplay.DeviceIdentity{
		GUID:      "GUID-TEST",
		AndroidID: "0123456789abcdef",
	}, "143462-1,31")
	if err != nil {
		t.Fatalf("NewFirstBootStoreClient: %v", err)
	}
	c := &Client{
		store:   sc,
		session: &account.StoreSession{DSID: "123", PasswordToken: "tok", Storefront: "143462-1,31"},
	}
	cl, err := c.CloudLibrary()
	if err != nil || cl == nil {
		t.Fatalf("Client.CloudLibrary() = (%v, %v), want non-nil client", cl, err)
	}
}
