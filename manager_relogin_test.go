package amcore

import (
	"context"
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
)

func seedLegacyLogin(t *testing.T, root, user string) string {
	t.Helper()
	seedTestAccount(t, root, user, "143462-1,31", "101")
	dir := filepath.Join(root, "instances", legacyInstanceUUID(user))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "accounts", AccountID(user)), dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestManagerLegacyLoginInPlace(t *testing.T) {
	for _, identity := range []bool{true, false} {
		t.Run(fmt.Sprintf("identity=%t", identity), func(t *testing.T) {
			const user = "alice@example.com"
			root := t.TempDir()
			dir := seedLegacyLogin(t, root, user)
			if !identity {
				if err := os.Remove(filepath.Join(dir, "identity.json")); err != nil {
					t.Fatal(err)
				}
			}
			seedTestAccount(t, root, "other@example.com", "143462-1,31", "102")
			m, err := Open(root, ManagerOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if err := m.SetDefault(user); err != nil {
				t.Fatal(err)
			}
			old, err := m.BindPlayback(strings.ToUpper(user))
			if err != nil {
				t.Fatal(err)
			}
			other, err := m.BindPlayback("102")
			if err != nil {
				t.Fatal(err)
			}
			if a, err := m.loginAccountLocked("102"); a != nil || err != nil {
				t.Fatal("login selected an unrelated account by DSID")
			}
			existing, err := m.loginAccountLocked(user)
			if err != nil {
				t.Fatal(err)
			}
			got, device, err := m.loginDevice(user, existing)
			if err != nil || got != dir || device.GUID != old.account.client.Profile().GUID {
				t.Fatalf("legacy device not selected: %q %v", got, err)
			}
			canonical := filepath.Join(root, "accounts", AccountID(user))
			sess := *old.account.client.Session()
			sess.DSID = "102"
			if _, err := m.finalizeAccount(t.Context(), AccountID(user), user, canonical, device, &sess); !errors.Is(err, ErrCredentialsUnusable) || !old.Ready() {
				t.Fatalf("conflicting login: %v", err)
			}
			sess.DSID, sess.PasswordToken = "101", "fresh"
			if _, err := m.finalizeAccount(t.Context(), AccountID(user), user, canonical, device, &sess); err != nil {
				t.Fatal(err)
			}
			if old.Ready() || old.Lifetime().Err() == nil || !other.Ready() || len(m.Accounts()) != 2 {
				t.Fatal("replacement did not retire exactly the original login")
			}
			if old.account.client.sessionPath != "" || other.account.client.sessionPath == "" {
				t.Fatal("token persistence did not follow login retirement")
			}
			if _, err := os.Stat(canonical); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected canonical copy: %v", err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(root, ManagerOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			for _, sel := range []string{"", user, "101", AccountID(user), legacyInstanceUUID(user)} {
				cl, info, err := reopened.Account(sel)
				if err != nil || info.ID != filepath.Base(dir) || !info.Default || cl.Session().PasswordToken != "fresh" || len(reopened.Accounts()) != 2 {
					t.Fatalf("reopened selector %q: %+v %v", sel, info, err)
				}
			}
		})
	}
}

func TestManagerLegacyDeviceWithoutSession(t *testing.T) {
	const user = "legacy@example.com"
	root := t.TempDir()
	dir := seedLegacyLogin(t, root, user)
	for _, name := range []string{"identity.json", "session.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	m, err := Open(root, ManagerOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected login")
	})}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if got, prof, err := m.loginDevice(user, nil); err != nil || got != dir || prof == nil {
		t.Fatalf("device-only directory not reused: %q %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "device.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = m.StartLogin(t.Context(), user, "offline")
	var invalid *json.SyntaxError
	if !errors.As(err, &invalid) || calls.Load() != 0 {
		t.Fatalf("unreadable device: err=%v, requests=%d", err, calls.Load())
	}
}

func TestManagerRemoveDirectAccount(t *testing.T) {
	for _, fallbackOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("fallbackOnly=%t", fallbackOnly), func(t *testing.T) {
			dir := seedLegacyLogin(t, t.TempDir(), "alice@example.com")
			if err := os.Remove(filepath.Join(dir, "identity.json")); err != nil {
				t.Fatal(err)
			}
			session := filepath.Join(dir, "session.json")
			data, err := os.ReadFile(session)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "store.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			if fallbackOnly {
				if err := os.Remove(session); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "other"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			m, err := Open(dir, ManagerOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			old, err := m.BindPlayback("")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.RemoveAccount(old.account.id); err != nil {
				t.Fatal(err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(dir, ManagerOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if old.Ready() || reopened.Ready() {
				t.Fatal("removed login still active")
			}
			for _, name := range []string{"device.json", "other"} {
				if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestManagerReloginIsolatesLeases(t *testing.T) {
	const user = "alice@example.com"
	root := t.TempDir()
	seedTestAccount(t, root, user, "143462-1,31", "101")
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	m, err := Open(root, ManagerOptions{DisableStoreGate: true, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 2 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		body := fmt.Sprintf(`{"leaseDurationInSeconds":%d}`, 300*n)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	defer unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	replace := func() {
		t.Helper()
		a, err := m.pick(user)
		if err != nil {
			t.Fatal(err)
		}
		profile, session := *a.client.Profile(), *a.client.Session()
		if _, err := m.finalizeAccount(ctx, a.id, user, a.dir, &profile, &session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.EnsurePlaybackLease(ctx, user, "42"); err != nil {
		t.Fatal(err)
	}
	replace()
	if m.leases[AccountID(user)] != nil {
		t.Fatal("cached lease survived login replacement")
	}
	done := make(chan *LeaseState, 1)
	go func() {
		lease, _ := m.EnsurePlaybackLease(ctx, user, "42")
		done <- lease
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	replace()
	checkFresh := func() {
		t.Helper()
		lease, err := m.EnsurePlaybackLease(ctx, user, "42")
		if err != nil || !lease.Active || lease.Duration != 900*time.Second || calls.Load() != 3 {
			t.Fatalf("fresh lease: %+v err=%v requests=%d", lease, err, calls.Load())
		}
	}
	checkFresh()
	unblock()
	if late := <-done; late == nil || late.Active || late.StopMode != "local" {
		t.Fatal("retired flight returned an active lease or failed")
	}
	checkFresh()
}

func TestManagerLogoutCoversExistingDuplicate(t *testing.T) {
	const user = "legacy@example.com"
	root := t.TempDir()
	legacy := seedLegacyLogin(t, root, user)
	seedTestAccount(t, root, user, "143462-1,31", "101")
	m, err := Open(root, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if len(m.Accounts()) != 1 {
		t.Fatal("duplicate login was loaded twice")
	}
	if err := m.RemoveAccount(filepath.Base(legacy)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{legacy, filepath.Join(root, "accounts", AccountID(user))} {
		if _, err := os.Stat(filepath.Join(dir, "device.json")); err != nil {
			t.Fatal(err)
		}
	}
	again, err := Open(root, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.Ready() {
		t.Fatal("duplicate login restored after removal")
	}
}

func TestManagerConflictingLegacyIdentities(t *testing.T) {
	const user = "conflict@example.com"
	root := t.TempDir()
	legacy := seedLegacyLogin(t, root, user)
	seedTestAccount(t, root, user, "143462-1,31", "102")
	m, err := Open(root, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.loginAccountLocked(user); !errors.Is(err, ErrCredentialsUnusable) {
		t.Fatalf("ambiguous login: %v", err)
	}
	if err := m.SetDefault(filepath.Base(legacy)); err != nil {
		t.Fatal(err)
	}
	if _, info, err := m.Account(""); err != nil || info.DSID != "101" || !info.Default {
		t.Fatalf("wrong default: %+v %v", info, err)
	}
	if err := m.RemoveAccount(user); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("ambiguous username removed a login: %v", err)
	}
	if err := m.RemoveAccount(filepath.Base(legacy)); err != nil {
		t.Fatal(err)
	}
	if got := m.Accounts(); len(got) != 1 || got[0].DSID != "102" {
		t.Fatalf("removed the wrong login: %+v", got)
	}
}

func TestOpenStateDirOnlyFallsBackForMissingSession(t *testing.T) {
	t.Parallel()
	dir := seedLegacyLogin(t, t.TempDir(), "legacy@example.com")
	primary := filepath.Join(dir, "session.json")
	legacy := filepath.Join(dir, "store.json")
	if err := os.Rename(primary, legacy); err != nil {
		t.Fatal(err)
	}
	if cl, err := OpenStateDir(dir, ClientOptions{}); err != nil || cl.sessionPath != legacy {
		t.Fatalf("legacy open: %v", err)
	}
	if err := os.Symlink("session.json", primary); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := OpenStateDir(dir, ClientOptions{}); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed session lookup silently selected old login: %v", err)
	}
}
