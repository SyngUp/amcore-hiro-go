package playback

import (
	"container/list"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

// AudioHints records independent facts from a catalog song. A known empty
// list or URL means confirmed absence. An unknown field never rules out a
// rendition. MasterURL is for public extendedAssetUrls.enhancedHls only.
type AudioHints struct {
	TraitsKnown bool
	Traits      []string
	MasterKnown bool
	MasterURL   string
}

const maxHints = 4096

type hintKey struct {
	storefront, id string
}

type hintEntry struct {
	key hintKey
	AudioHints
	traitsAt, masterAt       int64
	traitsUntil, masterUntil time.Time
}

var lastAudioStamp atomic.Int64

func nextAudioStamp() int64 {
	now := time.Now().UnixMilli()
	for {
		prev := lastAudioStamp.Load()
		next := max(now, prev+1)
		if lastAudioStamp.CompareAndSwap(prev, next) {
			return next
		}
	}
}

func observeAudioStamp(at int64) {
	for {
		prev := lastAudioStamp.Load()
		if at <= prev || lastAudioStamp.CompareAndSwap(prev, at) {
			return
		}
	}
}

// HintStore shares public catalog facts between browsing and playback. It
// holds up to 4096 songs across storefronts. Each field expires independently
// after seven days. The zero value is ready for concurrent use.
type HintStore struct {
	mu      sync.Mutex
	entries map[hintKey]*list.Element
	order   list.List
}

// NewHintStore returns an empty in-memory store.
func NewHintStore() *HintStore { return &HintStore{} }

func catalogKey(sf, id string) hintKey {
	return hintKey{strings.ToLower(strings.TrimSpace(sf)), strings.TrimSpace(id)}
}

// Note merges known fields for a catalog song. Missing storefronts, personal
// library IDs and empty observations are ignored. Keep potentially signed
// query strings and fragments out of this cross-account store.
func (s *HintStore) Note(storefront, id string, h AudioHints) {
	if strings.ContainsAny(h.MasterURL, "?#") {
		h.MasterKnown = false
	}
	key := catalogKey(storefront, id)
	if key.storefront == "" || !ampapi.IsCatalogID(key.id) || !h.TraitsKnown && !h.MasterKnown {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[hintKey]*list.Element)
	}
	el := s.entries[key]
	if el == nil {
		el = s.order.PushFront(&hintEntry{key: key})
		s.entries[key] = el
		if len(s.entries) > maxHints {
			s.remove(s.order.Back())
		}
	} else {
		s.order.MoveToFront(el)
	}
	e := el.Value.(*hintEntry)
	until := time.Now().Add(audioCacheFor)
	stamp := nextAudioStamp()
	if h.TraitsKnown {
		e.TraitsKnown, e.Traits, e.traitsAt, e.traitsUntil = true, slices.Clone(h.Traits), stamp, until
	}
	if h.MasterKnown {
		e.MasterKnown, e.MasterURL, e.masterAt, e.masterUntil = true, sanitizeMasterURL(h.MasterURL), stamp, until
	}
}

// Lookup returns a private copy if at least one field is still known.
func (s *HintStore) Lookup(storefront, id string) (AudioHints, bool) {
	h, _, _, ok := s.lookupTimed(storefront, id)
	return h, ok
}

func (s *HintStore) lookupTimed(storefront, id string) (AudioHints, int64, int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el := s.entries[catalogKey(storefront, id)]
	if el == nil {
		return AudioHints{}, 0, 0, false
	}
	e := el.Value.(*hintEntry)
	now := time.Now()
	h := e.AudioHints
	traitsAt, masterAt := e.traitsAt, e.masterAt
	if !now.Before(e.traitsUntil) {
		h.TraitsKnown, h.Traits, traitsAt = false, nil, 0
	}
	if !now.Before(e.masterUntil) {
		h.MasterKnown, h.MasterURL, masterAt = false, "", 0
	}
	if !h.TraitsKnown && !h.MasterKnown {
		s.remove(el)
		return AudioHints{}, 0, 0, false
	}
	s.order.MoveToFront(el)
	h.Traits = slices.Clone(h.Traits)
	return h, traitsAt, masterAt, true
}

func (s *HintStore) remove(el *list.Element) {
	delete(s.entries, s.order.Remove(el).(*hintEntry).key)
}

// Clear forgets all storefronts.
func (s *HintStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.entries)
	s.order.Init()
}

// ClearStorefront forgets only the given storefront.
func (s *HintStore) ClearStorefront(storefront string) {
	sf := strings.ToLower(strings.TrimSpace(storefront))
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, el := range s.entries {
		if key.storefront == sf {
			s.remove(el)
		}
	}
}
