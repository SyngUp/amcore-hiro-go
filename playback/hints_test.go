package playback

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

const hintMaster = "https://aod.itunes.apple.com/catalog/master.m3u8"

func TestHintStoreMergeIsolationAndExpiry(t *testing.T) {
	s := NewHintStore()
	h := AudioHints{TraitsKnown: true, Traits: []string{"lossless"}}
	s.Note(" JP ", " 42 ", h)
	h.Traits[0] = "atmos"
	s.Note("jp", "42", AudioHints{MasterKnown: true, MasterURL: hintMaster})
	s.Note("jp", "42", AudioHints{})
	s.Note("jp", "42", AudioHints{MasterKnown: true, MasterURL: hintMaster + "?signature=private"})
	for _, sf := range []string{"us", ""} {
		if _, ok := s.Lookup(sf, "42"); ok {
			t.Fatalf("leak to %q", sf)
		}
	}
	for range 2 {
		got, ok := s.Lookup("JP", "42")
		if !ok || !got.MasterKnown || got.MasterURL != hintMaster || !got.TraitsKnown || !slices.Equal(got.Traits, []string{"lossless"}) {
			t.Fatalf("merged hints = %+v, %v", got, ok)
		}
		got.Traits[0] = "mutated"
	}
	s.Note("us", "42", h)
	s.Note("jp", "42", AudioHints{TraitsKnown: true, Traits: []string{}})
	if got, ok := s.Lookup("jp", "42"); !ok || !got.TraitsKnown || got.Traits == nil || len(got.Traits) != 0 || got.MasterURL != hintMaster {
		t.Fatalf("explicit empty list = %+v", got)
	}
	e := s.entries[catalogKey("jp", "42")].Value.(*hintEntry)
	e.traitsUntil = time.Time{}
	s.Note("jp", "42", AudioHints{MasterKnown: true})
	if got, ok := s.Lookup("jp", "42"); !ok || got.TraitsKnown || !got.MasterKnown || got.MasterURL != "" {
		t.Fatalf("master-only refresh revived expired traits: %+v", got)
	}
	e.masterUntil = time.Time{}
	if _, ok := s.Lookup("jp", "42"); ok {
		t.Fatal("expired record found")
	}
	s.Note("jp", "42", h)
	s.ClearStorefront(" JP ")
	if _, ok := s.Lookup("jp", "42"); ok {
		t.Fatal("jp was not cleared")
	}
	if _, ok := s.Lookup("us", "42"); !ok {
		t.Fatal("cleared another storefront")
	}
	s.Clear()
	s.Note("", "42", h)
	s.Note("jp", "i.42", h)
	s.Note("jp", "42", AudioHints{})
	if len(s.entries) != 0 || s.order.Len() != 0 {
		t.Fatal("retained unscoped, unknown or personal observations")
	}
}

func TestHintStoreLRUAndConcurrency(t *testing.T) {
	var s HintStore
	h := AudioHints{TraitsKnown: true}
	for i := range maxHints {
		s.Note("us", strconv.Itoa(i), h)
	}
	s.Lookup("us", "0")
	s.Note("jp", "1", h)
	if _, ok := s.Lookup("us", "1"); ok || len(s.entries) != maxHints {
		t.Fatal("did not evict the least recently used entry")
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for range 50 {
				s.Note("jp", "1", h)
				s.Lookup("jp", "1")
				if i%2 == 0 {
					s.ClearStorefront("jp")
				}
			}
		})
	}
	wg.Wait()
	if _, ok := s.Lookup("us", "0"); !ok {
		t.Fatal("lost recently used entry")
	}
}

func TestNoteHintsPartialUpdatesAndPersistence(t *testing.T) {
	dir := t.TempDir()
	newResolver := func() *Resolver {
		r, srv := testResolver(t, nil, func(cfg *Config) { cfg.CacheDir = dir })
		t.Cleanup(srv.Close)
		t.Cleanup(r.Close)
		return r
	}
	r := newResolver()
	r.NoteAudio("1", nil)
	r.NoteAudioMaster("1", []string{}, " ")
	if r.CacheEntries() != 0 {
		t.Fatal("empty legacy input created a negative entry")
	}
	r.NoteAudioMaster("1", []string{"hi-res-lossless", "atmos"}, hintMaster)
	r.NoteAudioMaster("1", nil, "")
	r.NoteAudio("1", []string{})
	r.NoteHints("1", AudioHints{})
	if a, ok := r.cachedAudio("1"); !ok || !a.lossless || !a.hiRes || !a.atmos || a.master != hintMaster {
		t.Fatalf("stub erased a known field: %+v", a)
	}
	r.NoteAudioMaster("1", nil, hintMaster+"?v=2")
	r.NoteAudioMaster("2", nil, hintMaster)
	r.NoteHints("3", AudioHints{TraitsKnown: true, MasterKnown: true, MasterURL: hintMaster})
	r.NoteHints("3", AudioHints{MasterKnown: true})
	r = newResolver()
	if a, ok := r.cachedAudio("1"); !ok || !a.lossless || !a.hiRes || !a.atmos || a.master != hintMaster+"?v=2" {
		t.Fatalf("master-only refresh erased traits: %+v", a)
	}
	if a, ok := r.cachedAudio("2"); ok || a.master != hintMaster {
		t.Fatalf("master-only entry inferred traits: %+v", a)
	}
	if a, ok := r.cachedAudio("3"); !ok || a.lossless || !a.masterKnown || a.master != "" {
		t.Fatalf("lost explicit negatives: %+v", a)
	}
}

func TestLegacyAudioCacheRetainsMasterAndProbesUnknownTraits(t *testing.T) {
	dir := t.TempDir()
	raw := fmt.Sprintf(`{"audio":{"1":{"lossless":false,"hiRes":false,"atmos":false,"master":%q,"at":%d},"2":{"lossless":true,"at":%d}}}`, hintMaster, time.Now().UnixMilli(), time.Now().UnixMilli())
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var rec captured
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		if req.URL.Query().Get("kind") == "binaural" {
			w.WriteHeader(404)
			io.WriteString(w, `{"code":"noAudio"}`)
			return
		}
		io.WriteString(w, `{"sampleRate":96000,"bitDepth":24}`)
	}, func(cfg *Config) { cfg.CacheDir = dir })
	defer srv.Close()
	defer r.Close()
	if a, ok := r.cachedAudio("2"); !ok || !a.lossless {
		t.Fatal("lost positive legacy traits")
	}
	st, err := r.Resolve(t.Context(), Request{ID: "1", Quality: "hires+headphones"})
	if err != nil || st.Quality != "hires" || st.NoAtmos || len(rec.all()) != 2 {
		t.Fatalf("legacy stub pruned candidates: %+v %v %v", st, err, rec.all())
	}
	u, err := url.Parse(st.URL)
	if err != nil || u.Query().Get("master") != hintMaster || u.Query().Get("device") != "1" {
		t.Fatalf("missing catalog or device probe: %v %v", st, err)
	}
}

func TestHintPriorityAndPlanReuse(t *testing.T) {
	store := NewHintStore()
	store.Note("jp", "1", AudioHints{TraitsKnown: true, MasterKnown: true, MasterURL: hintMaster})
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		io.WriteString(w, `{"sampleRate":96000,"bitDepth":24}`)
	}, func(cfg *Config) { cfg.Scope.Storefront = " JP "; cfg.Hints = store })
	defer srv.Close()
	defer r.Close()
	req := Request{ID: "1", Quality: "hires+headphones"}
	check := func(codec, master, device string, noAtmos bool) {
		t.Helper()
		st, err := r.Resolve(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(st.URL)
		if err != nil || st.Codec != codec || st.NoAtmos != noAtmos || u.Query().Get("master") != master || u.Query().Get("device") != device {
			t.Fatalf("unexpected plan: %+v, %v", st, err)
		}
	}
	check("aac", hintMaster, "", true)
	r.NoteAudio("1", []string{"lossless"})
	check("alac", hintMaster, "", true)
	r.NoteHints("1", AudioHints{MasterKnown: true})
	check("alac", "", "", true)
	req.Hints = AudioHints{TraitsKnown: true, Traits: []string{"hi-res-lossless"}, MasterKnown: true, MasterURL: hintMaster}
	check("alac", hintMaster, "1", true)
	req.Hints = AudioHints{TraitsKnown: true, Traits: []string{"atmos"}}
	check("aac-binaural", "", "", false)
	req.Hints = AudioHints{TraitsKnown: true, MasterKnown: true, MasterURL: hintMaster}
	req.Policy.Mode = Strict
	check("aac-binaural", "", "", false)
}

func TestSharedMasterAloneUsesDeviceWithCallbackStorefront(t *testing.T) {
	store := NewHintStore()
	store.Note("us", "42", AudioHints{MasterKnown: true, MasterURL: hintMaster})
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if q.Get("master") != hintMaster || q.Get("device") != "1" || q.Get("kind") != "" {
			t.Errorf("unexpected prepare query: %v", q)
		}
		io.WriteString(w, `{"sampleRate":96000,"bitDepth":24}`)
	}, func(cfg *Config) { cfg.Hints = store })
	defer srv.Close()
	defer r.Close()
	req := Request{ID: "42", Quality: "hires"}
	st, err := r.Resolve(t.Context(), req)
	if err != nil || st.Quality != "hires" || !r.PreparedOrPreparing(req) {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestMasterRefreshDoesNotExtendNegativeTraits(t *testing.T) {
	r, srv := testResolver(t, nil, nil)
	defer srv.Close()
	defer r.Close()
	old := time.Now().Add(-audioCacheFor + time.Hour).UnixMilli()
	r.state.Audio["1"] = audioEntry{TraitsKnown: true, At: old}
	r.NoteAudioMaster("1", nil, hintMaster)
	a := r.state.Audio["1"].active(time.Now().Add(2 * time.Hour).UnixMilli())
	if a.TraitsKnown || !a.MasterKnown || a.Master != hintMaster {
		t.Fatalf("unexpected fields after traits expired: %+v", a)
	}
}

func TestFreshSharedHintsSupersedeOlderDiskTraitsFieldByField(t *testing.T) {
	dir := t.TempDir()
	scope := Scope{Storefront: "jp"}
	scopedDir := scope.Dir(dir)
	if err := os.MkdirAll(scopedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).UnixMilli()
	seed := `{"audio":{"1":{"traitsKnown":true,"lossless":true,"masterKnown":true,"master":"` + hintMaster + `","at":` + strconv.FormatInt(at, 10) + `,"masterAt":` + strconv.FormatInt(at, 10) + `}}}`
	if err := os.WriteFile(filepath.Join(scopedDir, stateFileName), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reopening an album where Apple added Atmos notes fresh traits (without
	// touching the older disk master URL) into the shared HintStore.
	store := NewHintStore()
	store.Note("jp", "1", AudioHints{TraitsKnown: true, Traits: []string{"lossless", "atmos"}})

	var gotKind, gotMaster string
	r, srv := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		gotKind = req.URL.Query().Get("kind")
		gotMaster = req.URL.Query().Get("master")
		if gotKind == "binaural" {
			io.WriteString(w, `{"codec":"aac-binaural","bitRate":256000}`)
			return
		}
		io.WriteString(w, `{"sampleRate":48000,"bitDepth":24}`)
	}, func(cfg *Config) {
		cfg.CacheDir = dir
		cfg.Scope.Storefront = "jp"
		cfg.Hints = store
	})
	defer srv.Close()
	req := Request{ID: "1", Quality: "hires+headphones"}
	st, err := r.Resolve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if gotKind != "binaural" || st.Quality != "atmos-binaural" {
		t.Fatalf("expected fresh Atmos hint to win, got kind=%q stream=%+v", gotKind, st)
	}
	if _, err := r.Resolve(t.Context(), Request{ID: "1", Quality: "lossless"}); err != nil || gotMaster != hintMaster {
		t.Fatalf("expected disk master preserved on stereo resolve, got master=%q err=%v", gotMaster, err)
	}
	r.Close()

	// The refreshed Atmos trait must also be persisted to playback.json so a
	// subsequent restart with an empty HintStore still attempts Atmos while
	// keeping the preserved disk master URL.
	gotKind, gotMaster = "", ""
	r2, srv2 := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		gotKind = req.URL.Query().Get("kind")
		gotMaster = req.URL.Query().Get("master")
		if gotKind == "binaural" {
			io.WriteString(w, `{"codec":"aac-binaural","bitRate":256000}`)
			return
		}
		io.WriteString(w, `{"sampleRate":48000,"bitDepth":24}`)
	}, func(cfg *Config) {
		cfg.CacheDir = dir
		cfg.Scope.Storefront = "jp"
		cfg.Hints = NewHintStore()
	})
	defer srv2.Close()
	defer r2.Close()
	if _, err := r2.Resolve(t.Context(), req); err != nil || gotKind != "binaural" {
		t.Fatalf("after restart with empty HintStore: kind=%q err=%v, want binaural", gotKind, err)
	}
	if _, err := r2.Resolve(t.Context(), Request{ID: "1", Quality: "lossless"}); err != nil || gotMaster != hintMaster {
		t.Fatalf("after restart stereo master=%q err=%v, want %q", gotMaster, err, hintMaster)
	}
}
