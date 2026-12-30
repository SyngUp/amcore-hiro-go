package activity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

type activityCapture struct {
	mu    sync.Mutex
	posts []map[string]any
	head  []http.Header
}

func (c *activityCapture) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID  string           `json:"client_id"`
		EventType string           `json:"event_type"`
		Data      []map[string]any `json:"data"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	c.head = append(c.head, r.Header.Clone())
	for _, e := range body.Data {
		e["client_id"] = body.ClientID
		e["event_type_envelope"] = body.EventType
		c.posts = append(c.posts, e)
	}
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (c *activityCapture) all() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.posts...)
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

func testReporter(cap *activityCapture, endpoint string) *Reporter {
	return New(Config{
		Endpoint:       endpoint,
		HTTPClient:     http.DefaultClient,
		DeveloperToken: func(context.Context) (string, error) { return "dev", nil },
		MediaUserToken: func(context.Context) (string, error) { return "user", nil },
		Storefront:     func(context.Context) (string, error) { return "us", nil },
	})
}

// The reporter turns real player positions into MusicKit's ordered start,
// pause, scrub and natural-end events, with the playing container and full
// duration on each one.
func TestReporterSendsOrderedMusicKitEvents(t *testing.T) {
	cap := &activityCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.serve))
	defer srv.Close()
	r := testReporter(cap, srv.URL)
	song := Song{ID: "1440763351", Duration: 328208 * time.Millisecond, Container: AlbumContainer("1440763349")}

	r.Start(song, 0, false)
	r.Pause(song.ID, 40400*time.Millisecond, song.Duration)
	r.Resume(song, 40400*time.Millisecond)
	r.Seek(song.ID, 48700*time.Millisecond, 308300*time.Millisecond, song.Duration)
	r.End(song.ID, 328208*time.Millisecond, EndNaturalEnd, song.Duration)
	r.Flush(2 * time.Second)

	posts := cap.all()
	if len(posts) != 6 {
		t.Fatalf("%d events, want 6: %+v", len(posts), posts)
	}
	want := []struct {
		typ, reason, hint int
		start, end        int64
	}{
		{EventStart, 0, HintContainerChanged, 0, 0},
		{EventEnd, EndPaused, 0, 0, 40000},
		{EventStart, 0, HintNotSpecified, 40000, 0},
		{EventEnd, EndScrubBegin, 0, 40000, 48000},
		{EventEnd, EndScrubEnd, 0, 48000, 308000},
		{EventEnd, EndNaturalEnd, 0, 308000, 328208},
	}
	for i, w := range want {
		e := posts[i]
		if int(num(e["event-type"])) != w.typ || int(num(e["end-reason-type"])) != w.reason || int(num(e["event-reason-hint-type"])) != w.hint {
			t.Errorf("event %d type/reason/hint: %+v", i, e)
		}
		if num(e["start-position-in-milliseconds"]) != w.start || num(e["end-position-in-milliseconds"]) != w.end {
			t.Errorf("event %d positions: %+v", i, e)
		}
		if num(e["media-duration-in-milliseconds"]) != 328208 || int(num(e["container-type"])) != ContainerAlbum {
			t.Errorf("event %d duration/container: %+v", i, e)
		}
	}
	ids, _ := posts[0]["container-ids"].(map[string]any)
	if ids["album-adam-id"] != "1440763349" || posts[0]["feature-name"] != AlbumFeature {
		t.Errorf("container ids/feature: %+v %v", ids, posts[0]["feature-name"])
	}
}

// Reporting honors the off switch and never invents events for songs without
// a catalog ID.
func TestReporterHonorsEnabledAndCatalogIDs(t *testing.T) {
	cap := &activityCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.serve))
	defer srv.Close()
	on := false
	r := New(Config{
		Endpoint:       srv.URL,
		DeveloperToken: func(context.Context) (string, error) { return "dev", nil },
		MediaUserToken: func(context.Context) (string, error) { return "user", nil },
		Enabled:        func() bool { return on },
	})
	song := Song{ID: "1440763351", Duration: time.Second}
	r.Start(song, 0, false)
	r.End(song.ID, time.Second, EndNaturalEnd, song.Duration)
	r.Start(Song{ID: "i.upload", Duration: time.Second}, 0, false)
	r.Flush(100 * time.Millisecond)
	if n := len(cap.all()); n != 0 {
		t.Fatalf("%d events while off or non-catalog", n)
	}
	on = true
	r.Start(song, 0, false)
	r.Flush(2 * time.Second)
	if n := len(cap.all()); n != 1 {
		t.Fatalf("%d events after enabling, want 1", n)
	}
}

func TestReporterNilContextAndOutboxHardening(t *testing.T) {
	t.Parallel()

	t.Run("nil_context_falls_back_to_background", func(t *testing.T) {
		t.Parallel()
		cap := &activityCapture{}
		srv := httptest.NewServer(http.HandlerFunc(cap.serve))
		defer srv.Close()
		r := NewWithContext(nil, Config{
			Endpoint:       srv.URL,
			HTTPClient:     srv.Client(),
			DeveloperToken: func(context.Context) (string, error) { return "dev", nil },
			MediaUserToken: func(context.Context) (string, error) { return "secret-token", nil },
		})
		r.Start(Song{ID: "1001", Duration: time.Second, Container: AlbumContainer("2002"), Mode: Mode{Repeat: 1}}, 0, false)
		r.Flush(2 * time.Second)
		posts := cap.all()
		if len(posts) != 1 {
			t.Fatalf("got %d posts, want 1", len(posts))
		}
		pm, _ := posts[0]["play-mode"].(map[string]any)
		if int(num(pm["repeat-play-mode"])) != 3 {
			t.Fatalf("repeat-play-mode for Repeat=1 = %v, want 3", pm["repeat-play-mode"])
		}
		r.mu.Lock()
		emptyNil := r.outbox == nil && cap2Zero(r.outbox)
		r.mu.Unlock()
		if !emptyNil {
			t.Fatalf("expected r.outbox to reset to nil after draining")
		}
	})

	t.Run("outbox_zeroes_popped_slot_and_caps_at_256", func(t *testing.T) {
		t.Parallel()
		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		var (
			once  sync.Once
			mu    sync.Mutex
			songs []string
			modes []int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var body struct {
				Data []map[string]any `json:"data"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			once.Do(func() {
				close(firstEntered)
				<-releaseFirst
			})
			mu.Lock()
			for _, e := range body.Data {
				ids, _ := e["ids"].(map[string]any)
				if id, ok := ids["subscription-adam-id"].(string); ok {
					songs = append(songs, id)
				}
				if pm, ok := e["play-mode"].(map[string]any); ok {
					modes = append(modes, int(num(pm["repeat-play-mode"])))
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		r := New(Config{
			Endpoint:       srv.URL,
			HTTPClient:     srv.Client(),
			DeveloperToken: func(context.Context) (string, error) { return "dev", nil },
			MediaUserToken: func(context.Context) (string, error) { return "sensitive-user-token", nil },
		})

		// Event 0 enters in-flight send and blocks on releaseFirst.
		r.Start(Song{ID: "10000", Duration: time.Second, Container: AlbumContainer("1"), Mode: Mode{Repeat: 0}}, 0, false)
		<-firstEntered

		// Capture backing array of queued events while drain is blocked.
		const extra = 300
		for i := 1; i <= extra; i++ {
			rep := i % 3
			r.Start(Song{
				ID:        strconv.Itoa(10000 + i),
				Duration:  time.Second,
				Container: AlbumContainer(strconv.Itoa(i)),
				Mode:      Mode{Repeat: rep},
			}, 0, false)
		}

		r.mu.Lock()
		queued := len(r.outbox)
		backing := r.outbox[:cap(r.outbox)]
		firstQueuedSong := r.outbox[0].song
		lastQueuedSong := r.outbox[len(r.outbox)-1].song
		r.mu.Unlock()

		if queued != outboxMost {
			t.Fatalf("outbox len = %d, want cap %d", queued, outboxMost)
		}
		// Oldest 44 queued events (10001..10044) were dropped; newest 256 (10045..10300) kept.
		if firstQueuedSong != "10045" || lastQueuedSong != "10300" {
			t.Fatalf("outbox range = [%s..%s], want [10045..10300]", firstQueuedSong, lastQueuedSong)
		}

		close(releaseFirst)
		r.Flush(5 * time.Second)

		// Verify every slot of the old backing array was zeroed so tokens & maps are never retained.
		for i, ev := range backing {
			if ev.token != "" || ev.container.IDs != nil {
				t.Fatalf("backing[%d] retained popped event state: token=%q ids=%v", i, ev.token, ev.container.IDs)
			}
		}
		r.mu.Lock()
		if r.outbox != nil || cap(r.outbox) != 0 {
			r.mu.Unlock()
			t.Fatalf("expected r.outbox == nil after drain, got len=%d cap=%d", len(r.outbox), cap(r.outbox))
		}
		r.mu.Unlock()

		mu.Lock()
		defer mu.Unlock()
		if len(songs) != 1+outboxMost {
			t.Fatalf("delivered %d events, want %d (1 in-flight + %d capped)", len(songs), 1+outboxMost, outboxMost)
		}
		if songs[0] != "10000" || songs[1] != "10045" || songs[len(songs)-1] != "10300" {
			t.Fatalf("delivered sequence = [%s, %s, ..., %s], want [10000, 10045, ..., 10300]", songs[0], songs[1], songs[len(songs)-1])
		}
		// Verify Repeat wire mappings preserved: 0->1, 1->3, 2->2.
		// Event 0 had Repeat=0 -> 1; 10045 has 45%3==0 -> 1; 10046 has 46%3==1 -> 3; 10047 has 47%3==2 -> 2.
		if modes[0] != 1 || modes[1] != 1 || modes[2] != 3 || modes[3] != 2 {
			t.Fatalf("repeat wire mappings = %v, want [1 1 3 2]", modes[:4])
		}
	})
}

func cap2Zero(s []playEvent) bool { return cap(s) == 0 }
