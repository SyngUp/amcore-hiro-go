package amcore

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

const (
	defaultKeyCacheSize = 2048
	defaultDiskKeysKept = 16384
	diskPruneBatchSize  = 64
)

// KeyStore caches 32-byte FairPlay AES-128-CBC keys in an in-memory LRU and
// optionally persists them to disk as 32-byte binary files with mtime-based
// eviction capped at maxDisk entries.
type KeyStore struct {
	mu         sync.Mutex
	maxMem     int
	ll         *list.List
	items      map[string]*list.Element
	diskDir    string
	maxDisk    int
	diskWrites int
}

type keyCacheItem struct {
	uri string
	key *fairplay.Key
}

// NewKeyStore creates an in-memory (and optionally disk-backed) FairPlay key store.
func NewKeyStore(diskDir string, maxMem int) *KeyStore {
	if maxMem <= 0 {
		maxMem = defaultKeyCacheSize
	}
	return &KeyStore{
		maxMem:  maxMem,
		ll:      list.New(),
		items:   make(map[string]*list.Element, 64),
		diskDir: strings.TrimSpace(diskDir),
		maxDisk: defaultDiskKeysKept,
	}
}

// SetMaxDisk configures the maximum number of .key files retained on disk
// (<= 0 disables automatic eviction).
func (s *KeyStore) SetMaxDisk(n int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.maxDisk = n
	s.mu.Unlock()
}

func keyFilename(uri string) string {
	sum := sha256.Sum256([]byte(uri))
	return hex.EncodeToString(sum[:]) + ".key"
}

// Get retrieves a cached *fairplay.Key by keyURI from memory or disk.
func (s *KeyStore) Get(uri string) (*fairplay.Key, bool) {
	k, _, ok := s.getWithTier(uri)
	return k, ok
}

func (s *KeyStore) getWithTier(uri string) (*fairplay.Key, string, bool) {
	if s == nil || uri == "" {
		return nil, "", false
	}
	s.mu.Lock()
	if el, ok := s.items[uri]; ok {
		s.ll.MoveToFront(el)
		k := el.Value.(*keyCacheItem).key
		s.mu.Unlock()
		return k, "memory", true
	}
	diskDir := s.diskDir
	s.mu.Unlock()

	if diskDir == "" {
		return nil, "", false
	}
	path := filepath.Join(diskDir, keyFilename(uri))
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", false
	}
	k, err := fairplay.UnmarshalKey(raw)
	if err != nil {
		_ = os.Remove(path)
		return nil, "", false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	s.putMemory(uri, k)
	return k, "disk", true
}

// Put stores k in memory and (if configured) persists its 32-byte binary form
// atomically to disk, pruning the oldest on-disk entries when maxDisk is exceeded.
func (s *KeyStore) Put(uri string, k *fairplay.Key) {
	if s == nil || uri == "" || k == nil {
		return
	}
	s.putMemory(uri, k)
	s.mu.Lock()
	diskDir := s.diskDir
	maxDisk := s.maxDisk
	s.mu.Unlock()
	if diskDir == "" {
		return
	}
	bin, err := k.MarshalBinary()
	if err != nil {
		return
	}
	if err := writeAtomic(filepath.Join(diskDir, keyFilename(uri)), bin, 0o600); err != nil {
		return
	}
	if maxDisk <= 0 {
		return
	}
	s.mu.Lock()
	s.diskWrites++
	shouldPrune := maxDisk <= diskPruneBatchSize || s.diskWrites%diskPruneBatchSize == 0
	s.mu.Unlock()
	if shouldPrune {
		pruneKeyDir(diskDir, maxDisk)
	}
}

func pruneKeyDir(dir string, limit int) {
	if dir == "" || limit <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type diskEntry struct {
		name    string
		modTime time.Time
	}
	var keys []diskEntry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".key") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		keys = append(keys, diskEntry{name: e.Name(), modTime: info.ModTime()})
	}
	if len(keys) <= limit {
		return
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].modTime.Equal(keys[j].modTime) {
			return keys[i].modTime.Before(keys[j].modTime)
		}
		return keys[i].name < keys[j].name
	})
	for _, victim := range keys[:len(keys)-limit] {
		_ = os.Remove(filepath.Join(dir, victim.name))
	}
}

func (s *KeyStore) putMemory(uri string, k *fairplay.Key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[uri]; ok {
		el.Value.(*keyCacheItem).key = k
		s.ll.MoveToFront(el)
		return
	}
	el := s.ll.PushFront(&keyCacheItem{uri: uri, key: k})
	s.items[uri] = el
	for s.ll.Len() > s.maxMem {
		back := s.ll.Back()
		if back == nil {
			break
		}
		s.ll.Remove(back)
		delete(s.items, back.Value.(*keyCacheItem).uri)
	}
}

// Delete removes uri from both memory and disk caches.
func (s *KeyStore) Delete(uri string) {
	if s == nil || uri == "" {
		return
	}
	s.mu.Lock()
	if el, ok := s.items[uri]; ok {
		s.ll.Remove(el)
		delete(s.items, uri)
	}
	diskDir := s.diskDir
	s.mu.Unlock()

	if diskDir != "" {
		_ = os.Remove(filepath.Join(diskDir, keyFilename(uri)))
	}
}

// Clear removes all cached keys from memory.
func (s *KeyStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ll.Init()
	s.items = make(map[string]*list.Element, 64)
	s.mu.Unlock()
}
