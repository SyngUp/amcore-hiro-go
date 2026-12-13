package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
)

func syncServer(t *testing.T, items func(offset, call int) []string) (*Client, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		off, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		all := items(off, int(calls.Add(1)))
		if all == nil {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		stop := min(off+limit, len(all))
		rows := []map[string]any{}
		for i := off; i < stop; i++ {
			rows = append(rows, map[string]any{"id": all[i], "type": "library-songs", "attributes": map[string]any{"name": all[i]}})
		}
		doc := map[string]any{"data": rows, "meta": map[string]int{"total": len(all)}}
		if stop < len(all) {
			doc["next"] = fmt.Sprintf("/v1/me/library/songs?offset=%d", stop)
		}
		json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	return newTestLibraryClient(t, srv.URL), calls
}

func TestSyncRecentAndReconcile(t *testing.T) {
	c, calls := syncServer(t, func(int, int) []string { return []string{"d", "a", "b", "c"} })
	prev := Snapshot{Scope: "a", Kind: KindSongs, Items: []Item{{ID: "a", Name: "old"}, {ID: "b"}, {ID: "c"}}}
	opts := SyncOptions{Kind: KindSongs, Scope: "a", PageSize: 2, RecentOnly: true}
	d, err := c.Sync(t.Context(), "test", opts, prev)
	if err != nil || d.Full || len(d.Added) != 1 || d.Added[0].ID != "d" || len(d.Updated) != 1 || d.Updated[0].Name != "a" || len(d.Next.Items) != 4 || calls.Load() != 1 {
		t.Fatalf("recent: %+v, %v", d, err)
	}
	if prev.Items[0].Name != "old" {
		t.Fatal("mutated previous")
	}
	c, _ = syncServer(t, func(int, int) []string { return []string{"d", "a", "c"} })
	d, err = c.Sync(t.Context(), "test", opts, d.Next)
	if err != nil || !d.Full || len(d.Removed) != 1 || d.Removed[0].ID != "b" || len(d.Updated) != 1 || d.Updated[0].ID != "c" {
		t.Fatalf("full: %+v, %v", d, err)
	}
	opts.Scope = "b"
	if _, err = c.Sync(t.Context(), "test", opts, d.Next); err == nil {
		t.Fatal("accepted another account's snapshot")
	}
}

func TestSyncRejectsIncompleteAndMovingPages(t *testing.T) {
	for _, tc := range []struct {
		name  string
		items func(int, int) []string
	}{
		{"head moves", func(off, call int) []string {
			if call > 2 {
				return []string{"e", "a", "b"}
			}
			return []string{"a", "b", "c"}
		}},
		{"duplicate", func(off, call int) []string { return []string{"a", "b", "b"} }},
		{"shrinking", func(off, call int) []string {
			if off != 0 {
				return []string{"a", "b"}
			}
			return []string{"a", "b", "c"}
		}},
		{"incomplete", func(off, call int) []string {
			if off != 0 {
				return nil
			}
			return []string{"a", "b", "c"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := syncServer(t, tc.items)
			d, err := c.Sync(t.Context(), "test", SyncOptions{Kind: KindSongs, Scope: "a", PageSize: 2}, Snapshot{})
			if err == nil || tc.name != "incomplete" && !errors.Is(err, ErrUnstablePage) || d.Next.Items != nil || d.Added != nil {
				t.Fatalf("partial diff: %+v, %v", d, err)
			}
		})
	}
}

func TestScanNewSongsBoundsAndAnchorLoss(t *testing.T) {
	all := []Song{{ID: "z"}, {ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}
	fetch := func(ctx context.Context, offset, limit int) ([]Song, bool, error) {
		end := min(len(all), offset+limit)
		return all[offset:end], end < len(all), nil
	}
	for _, cap := range []int{2, 3, 5} {
		d, err := ScanNewSongs(t.Context(), []string{"a", "b"}, 0, cap, fetch)
		if err != nil || len(d.Scanned) > cap {
			t.Fatalf("cap %d: %+v %v", cap, d, err)
		}
		if cap < 3 && (len(d.Added) > 0 || d.FoundAnchor) || cap >= 3 && (!d.FoundAnchor || len(d.Added) != 1 || d.Added[0].ID != "z") {
			t.Fatalf("cap %d: %+v", cap, d)
		}
	}
}

// Only an explicit empty collection may produce removals from a full snapshot.
func TestSyncRejectsMissingCollections(t *testing.T) {
	for _, body := range []string{"", "{}", `{"data":null}`, `{"data":[null]}`, `{"data":[{"id":"bad"}]}`, `{"data":[]}`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if body == "" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			c := newTestLibraryClient(t, srv.URL)
			prev := Snapshot{Scope: "a", Kind: KindSongs, Items: []Item{{ID: "saved"}}}
			diff, err := c.Sync(t.Context(), "token", SyncOptions{Kind: KindSongs, Scope: "a"}, prev)
			songs, _, pageErr := c.SongsNewestFirst(t.Context(), "token", 0, 2)
			if body == `{"data":[]}` {
				if err != nil || !diff.Full || len(diff.Removed) != 1 || pageErr != nil || len(songs) != 0 {
					t.Fatalf("empty library %v, %v, %v", diff, err, pageErr)
				}
				return
			}
			if !errors.Is(err, ErrUnstablePage) || diff.Full || len(diff.Removed) != 0 || diff.Next.Scope != "" || !errors.Is(pageErr, ErrUnstablePage) {
				t.Fatalf("invalid response caused changes %+v, %v / %v", diff, err, pageErr)
			}
		})
	}
}

// Removing a row from a previously fetched page silently shifts the next
// offset over an unseen song. The checkpoint must stay at the old boundary.
func TestScanNewSongsRejectsDeletionDuringPaging(t *testing.T) {
	all := []Song{{ID: "one"}, {ID: "two"}, {ID: "skipped"}, {ID: "anchor"}}
	calls := 0
	scan, err := ScanNewSongs(t.Context(), []string{"anchor"}, 1, 10, func(_ context.Context, off, n int) ([]Song, bool, error) {
		calls++
		if calls == 2 {
			all = all[1:]
		}
		end := min(len(all), off+n)
		return all[off:end], end < len(all), nil
	})
	if !errors.Is(err, ErrUnstablePage) || scan.FoundAnchor || len(scan.Added) != 0 || len(scan.Scanned) != 0 {
		t.Fatalf("missed deletion: %+v %v", scan, err)
	}
}
