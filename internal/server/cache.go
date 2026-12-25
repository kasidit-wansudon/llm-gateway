package server

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

const maxCachedBody = 1 << 20

type cacheKey [sha256.Size]byte

// newCacheKey covers every parameter. The virtual key is part of it: otherwise a
// fast answer would tell one team what another one has asked.
func newCacheKey(keyID int64, kind string, params map[string]json.RawMessage) cacheKey {
	b, _ := json.Marshal(params) // sorts the names and removes white space
	return sha256.Sum256(fmt.Appendf(nil, "%d %s %s", keyID, kind, b))
}

// cache keeps the most recently used answers for a limited time.
type cache struct {
	entries int
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	order *list.List // of *cached, most recently used first
	byKey map[cacheKey]*list.Element
}

type cached struct {
	key     cacheKey
	body    json.RawMessage
	expires time.Time
}

func newCache(entries int, ttl time.Duration, now func() time.Time) *cache {
	return &cache{entries: entries, ttl: ttl, now: now, order: list.New(), byKey: map[cacheKey]*list.Element{}}
}

func (c *cache) get(k cacheKey) (json.RawMessage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.byKey[k]
	if !ok {
		return nil, false
	}
	if hit := el.Value.(*cached); c.now().Before(hit.expires) {
		c.order.MoveToFront(el)
		return hit.body, true
	}
	c.remove(el)
	return nil, false
}

func (c *cache) put(k cacheKey, body json.RawMessage) {
	if len(body) > maxCachedBody {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.byKey[k]; ok {
		c.remove(old)
	}
	c.byKey[k] = c.order.PushFront(&cached{k, body, c.now().Add(c.ttl)})
	if c.order.Len() > c.entries {
		c.remove(c.order.Back())
	}
}

func (c *cache) remove(el *list.Element) {
	delete(c.byKey, c.order.Remove(el).(*cached).key)
}
