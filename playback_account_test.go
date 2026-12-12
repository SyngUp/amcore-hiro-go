package amcore

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func TestPlaybackAccountKeepsIdentityAcrossDefaultChangesAndRemoval(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTestAccount(t, dir, "a@example.com", "143462-1,31", "20001")
	seedTestAccount(t, dir, "b@example.com", "143462-1,31", "20002")
	m, err := Open(dir, ManagerOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return plistMasterResponse("https://cdn.example/" + req.Header.Get("X-Dsid") + "/master.m3u8"), nil
	})}, DisableStoreGate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a, err := m.BindPlayback("a@example.com")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.BindPlayback("b@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDefault("b@example.com"); err != nil {
		t.Fatal(err)
	}
	ctx := WithAccount(t.Context(), "b@example.com")
	got, err := a.M3U8(ctx, "42")
	if err != nil || got != "https://cdn.example/20001/master.m3u8" {
		t.Fatalf("wrong account %q %v", got, err)
	}
	key, err := fairplay.NewKey(bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16))
	if err != nil {
		t.Fatal(err)
	}
	a.keys.Put("uri", key)
	for _, foreign := range []*KeyStore{m.keys, b.keys} {
		if _, ok := foreign.Get("uri"); ok {
			t.Fatal("key visible to another identity")
		}
	}
	if _, err := a.Key(ctx, "42", "uri"); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveAccount("a@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Key(ctx, "42", "uri"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("removed account still has key: %v", err)
	}
}
