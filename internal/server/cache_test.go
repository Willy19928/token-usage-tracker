package server

import "testing"

func TestCacheKeepsTheAnswersUsedLast(t *testing.T) {
	var c cache[int, int]
	for key := range cacheSize {
		c.put(key, key*10)
	}
	if value, ok := c.get(0); !ok || value != 0 {
		t.Fatalf("get(0) = %d, %v", value, ok)
	}
	c.put(cacheSize, 80)
	if _, ok := c.get(1); ok {
		t.Fatal("the entry used longest ago was kept")
	}
	if len(c.entries) != cacheSize {
		t.Fatalf("%d entries, want %d", len(c.entries), cacheSize)
	}
	for _, key := range []int{0, 2, cacheSize} {
		if _, ok := c.get(key); !ok {
			t.Errorf("entry %d was dropped", key)
		}
	}
	c.put(2, 21)
	if value, _ := c.get(2); value != 21 || len(c.entries) != cacheSize {
		t.Fatalf("replaced entry = %d of %d", value, len(c.entries))
	}
}
