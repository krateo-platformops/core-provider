package discoverycache

import "time"

func SetNow(c *Cache, f func() time.Time) { c.now = f }

func TTL(c *Cache) time.Duration { return c.ttl }

func Len(c *Cache) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
