package amcore

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/AMDL-Web/amcore-go/fairplay"
)

const (
	defaultKeyCacheSize = 2048
	defaultDiskKeysKept = 2048
)

// KeyStore caches 32-byte FairPlay AES-128-CBC keys in an in-memory LRU and
// optionally persists them to disk as 32-byte binary files.
type KeyStore struct {
	mu       sync.Mutex
	maxMem   int
	ll       *list.List
	items    map[string]*list.Element
	diskDir  string
	maxDisk  int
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

func keyFilename(uri string) string {
	sum := sha256.Sum256([]byte(uri))
	return hex.EncodeToString(sum[:]) + ".key"
}

// Get retrieves a cached *fairplay.Key by keyURI from memory or disk.
func (s *KeyStore) Get(uri string) (*fairplay.Key, bool) {
	if s == nil || uri == "" {
		return nil, false
	}
	s.mu.Lock()
	if el, ok := s.items[uri]; ok {
		s.ll.MoveToFront(el)
		k := el.Value.(*keyCacheItem).key
		s.mu.Unlock()
		return k, true
	}
	diskDir := s.diskDir
	s.mu.Unlock()

	if diskDir == "" {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(diskDir, keyFilename(uri)))
	if err != nil {
		return nil, false
	}
	k, err := fairplay.UnmarshalKey(raw)
	if err != nil {
		_ = os.Remove(filepath.Join(diskDir, keyFilename(uri)))
		return nil, false
	}
	s.putMemory(uri, k)
	return k, true
}

// Put stores k in memory and (if configured) persists its 32-byte binary form
// atomically to disk.
func (s *KeyStore) Put(uri string, k *fairplay.Key) {
	if s == nil || uri == "" || k == nil {
		return
	}
	s.putMemory(uri, k)
	if s.diskDir != "" {
		if bin, err := k.MarshalBinary(); err == nil {
			_ = writeAtomic(filepath.Join(s.diskDir, keyFilename(uri)), bin, 0o600)
		}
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
