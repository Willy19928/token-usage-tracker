package server

import (
	"slices"
	"sync"
)

const cacheSize = 8

// cache keeps the answers used last. Every key names all that its answer was
// counted from, so one that is out of date is not found again and drops out.
type cache[K comparable, V any] struct {
	mu      sync.Mutex
	entries []cacheEntry[K, V] // the one used last at the end
}

type cacheEntry[K comparable, V any] struct {
	key   K
	value V
}

func (c *cache[K, V]) get(key K) (value V, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	index := slices.IndexFunc(c.entries, func(e cacheEntry[K, V]) bool { return e.key == key })
	if index < 0 {
		return value, false
	}
	entry := c.entries[index]
	c.entries = append(slices.Delete(c.entries, index, index+1), entry)
	return entry.value, true
}

func (c *cache[K, V]) put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(e cacheEntry[K, V]) bool { return e.key == key })
	if len(c.entries) == cacheSize {
		c.entries = slices.Delete(c.entries, 0, 1)
	}
	c.entries = append(c.entries, cacheEntry[K, V]{key, value})
}

// load returns the answer kept for key, or works it out and keeps it.
func (c *cache[K, V]) load(key K, work func() (V, error)) (V, error) {
	if value, ok := c.get(key); ok {
		return value, nil
	}
	value, err := work()
	if err == nil {
		c.put(key, value)
	}
	return value, err
}
