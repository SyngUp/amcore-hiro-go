package amcore

import (
	"context"
	"testing"
)

func TestClearManifestScopeDuringFetch(t *testing.T) {
	m, err := Open(t.TempDir(), ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	pool := playbackPool{scope: "a", primary: []*managedAccount{{id: "a"}}}
	m.m3u8.Put("ab", "42", "other")
	read := func(fetch func(context.Context, *managedAccount) (string, error)) (string, error) {
		return resolveManifest(t.Context(), m, m.m3u8Flights, pool, "42", "m3u8",
			func() (string, error, bool) {
				v, hit := m.m3u8.Get("a", "42")
				return v, nil, hit
			}, fetch, func(v string, _ error) {
				m.m3u8.Put("a", "42", v)
			})
	}
	started, resume := make(chan struct{}), make(chan struct{})
	done := make(chan string, 1)
	go func() {
		v, _ := read(func(context.Context, *managedAccount) (string, error) {
			close(started)
			<-resume
			return "old", nil
		})
		done <- v
	}()
	<-started
	m.clearManifestScope("a")
	close(resume)
	if got := <-done; got != "old" {
		t.Fatalf("original waiter: %q", got)
	}
	if v, err := read(func(context.Context, *managedAccount) (string, error) {
		return "new", nil
	}); err != nil || v != "new" {
		t.Fatalf("cleared flight repopulated cache: %q, %v", v, err)
	}
	if v, _ := m.m3u8.Get("ab", "42"); v != "other" {
		t.Fatal("cleared an unrelated scope")
	}
}
