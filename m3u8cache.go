package amcore

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

const (
	defaultM3U8CacheSize = 1024
	defaultM3U8CacheTTL  = 6 * time.Hour
)

type m3u8CacheItem struct {
	key       string
	accountID string
	adamID    string
	url       string
	expires   time.Time
}

// m3u8Cache is a bounded, TTL-expiring in-memory LRU cache for resolved master
// HLS playlist URLs keyed by (accountID, adamID). Safe for concurrent use.
type m3u8Cache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	now     func() time.Time
	ll      *list.List
	items   map[string]*list.Element
}

func newM3U8Cache(maxSize int, ttl time.Duration) *m3u8Cache {
	if maxSize <= 0 {
		maxSize = defaultM3U8CacheSize
	}
	if ttl <= 0 {
		ttl = defaultM3U8CacheTTL
	}
	return &m3u8Cache{
		maxSize: maxSize,
		ttl:     ttl,
		now:     time.Now,
		ll:      list.New(),
		items:   make(map[string]*list.Element, 64),
	}
}

func m3u8CacheKey(accountID, adamID string) string {
	return accountID + "\x00" + strings.TrimSpace(adamID)
}

func (c *m3u8Cache) Get(accountID, adamID string) (string, bool) {
	if c == nil || adamID == "" {
		return "", false
	}
	k := m3u8CacheKey(accountID, adamID)
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if !ok {
		return "", false
	}
	item := el.Value.(*m3u8CacheItem)
	if !c.now().Before(item.expires) {
		c.ll.Remove(el)
		delete(c.items, k)
		return "", false
	}
	c.ll.MoveToFront(el)
	return item.url, true
}

func (c *m3u8Cache) Put(accountID, adamID, masterURL string) {
	if c == nil {
		return
	}
	adamID = strings.TrimSpace(adamID)
	masterURL = strings.TrimSpace(masterURL)
	if adamID == "" || masterURL == "" {
		return
	}
	k := m3u8CacheKey(accountID, adamID)
	now := c.now()
	exp := now.Add(c.ttl)

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		item := el.Value.(*m3u8CacheItem)
		item.url = masterURL
		item.expires = exp
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&m3u8CacheItem{
		key:       k,
		accountID: accountID,
		adamID:    adamID,
		url:       masterURL,
		expires:   exp,
	})
	c.items[k] = el
	if c.ll.Len() > c.maxSize {
		// Sweep expired entries from the tail first before evicting live entries.
		for back := c.ll.Back(); back != nil && c.ll.Len() > c.maxSize; {
			prev := back.Prev()
			item := back.Value.(*m3u8CacheItem)
			if !now.Before(item.expires) {
				c.ll.Remove(back)
				delete(c.items, item.key)
			}
			back = prev
		}
		for c.ll.Len() > c.maxSize {
			back := c.ll.Back()
			if back == nil {
				break
			}
			c.ll.Remove(back)
			delete(c.items, back.Value.(*m3u8CacheItem).key)
		}
	}
}

func (c *m3u8Cache) Delete(accountID, adamID string) {
	if c == nil {
		return
	}
	k := m3u8CacheKey(accountID, adamID)
	c.mu.Lock()
	if el, ok := c.items[k]; ok {
		c.ll.Remove(el)
		delete(c.items, k)
	}
	c.mu.Unlock()
}

func (c *m3u8Cache) DeleteAdamID(adamID string) {
	if c == nil {
		return
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*m3u8CacheItem).adamID == adamID {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

func (c *m3u8Cache) DeleteAccount(accountID string) {
	if c == nil || accountID == "" {
		return
	}
	c.mu.Lock()
	for k, el := range c.items {
		if el.Value.(*m3u8CacheItem).accountID == accountID {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

func (c *m3u8Cache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.ll.Init()
	c.items = make(map[string]*list.Element, 64)
	c.mu.Unlock()
}
