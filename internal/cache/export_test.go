package cache

import "github.com/redis/go-redis/v9"

// NewUnchecked builds a cache on addr without New's ping, so a test can point
// one at a server that never answers.
func NewUnchecked(addr string) *Cache {
	return &Cache{rdb: redis.NewClient(Options(addr, ""))}
}
