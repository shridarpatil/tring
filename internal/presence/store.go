package presence

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/shridarpatil/tring/internal/cache"
)

// backend is the storage the presence facts need. Redis (cacheBackend) and the
// in-process memBackend implement it, so a gateway without Redis runs exactly
// the logic a gateway with it does.
type backend interface {
	// get and mget read string keys; a miss or an error reads as absent
	// (mget reports an error as ok=false), as in internal/cache.
	get(ctx context.Context, key string) ([]byte, bool)
	mget(ctx context.Context, keys []string) ([][]byte, bool)
	set(ctx context.Context, key string, val []byte, ttl time.Duration)
	setNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error)
	// compareDelete and compareExpire act only while key still holds owner.
	compareDelete(ctx context.Context, key, owner string) (bool, error)
	compareExpire(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
	del(ctx context.Context, key string) error

	// zadd adds or rescores member, drops members scored at or below
	// pruneMax, and expires the whole set in ttl.
	zadd(ctx context.Context, key, member string, score, pruneMax int64, ttl time.Duration) error
	// zrem removes member and drops members scored at or below pruneMax.
	zrem(ctx context.Context, key, member string, pruneMax int64) error
	// probe is the one batched read: which of keys exist and which of zsets
	// hold a member scored above min. ok=false when it could not answer.
	probe(ctx context.Context, keys, zsets []string, min int64) (exists, above []bool, ok bool)
	// zrangeAbove lists the members of zset scored above min. ok=false when it
	// could not answer.
	zrangeAbove(ctx context.Context, zset string, min int64) ([]string, bool)

	// setAndZAdd is set of key and zadd of member to zset as one write.
	setAndZAdd(ctx context.Context, key string, val []byte, ttl time.Duration,
		zset, member string, score, pruneMax int64, zttl time.Duration) error
	// compareDeleteAndZRem is compareDelete of key and, only when that
	// deleted it, the removal of member from zset, as one write that no other
	// write can land in the middle of. It prunes zset at or below pruneMax.
	compareDeleteAndZRem(ctx context.Context, key, owner, zset, member string, pruneMax int64) (bool, error)
	// setAll sets every key in vals with ttl as one write.
	setAll(ctx context.Context, vals map[string][]byte, ttl time.Duration) error
	// compareDeleteWith is compareDelete of key plus, as one write, the
	// unconditional delete of every key in also.
	compareDeleteWith(ctx context.Context, key, owner string, also ...string) (bool, error)
	// compareJSONDelete deletes key only while it holds a JSON object whose
	// string fields named in want equal those values.
	compareJSONDelete(ctx context.Context, key string, want map[string]string) (bool, error)
	// compareJSONFlag sets the boolean field flag in each of keys that holds
	// a JSON object whose string field match equals want, keeping its
	// expiry, as one write.
	compareJSONFlag(ctx context.Context, keys []string, match, want, flag string) error
}

// cacheBackend is the Redis backend, over internal/cache.
type cacheBackend struct{ c *cache.Cache }

func (b cacheBackend) get(ctx context.Context, key string) ([]byte, bool) {
	return b.c.Get(ctx, key)
}

func (b cacheBackend) mget(ctx context.Context, keys []string) ([][]byte, bool) {
	return b.c.MGet(ctx, keys...)
}

func (b cacheBackend) set(ctx context.Context, key string, val []byte, ttl time.Duration) {
	b.c.Set(ctx, key, val, ttl)
}

func (b cacheBackend) setNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	return b.c.SetNX(ctx, key, val, ttl)
}

func (b cacheBackend) compareDelete(ctx context.Context, key, owner string) (bool, error) {
	return b.c.CompareDelete(ctx, key, owner)
}

func (b cacheBackend) compareExpire(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	return b.c.CompareExpire(ctx, key, owner, ttl)
}

func (b cacheBackend) del(ctx context.Context, key string) error {
	return b.c.Delete(ctx, key)
}

func (b cacheBackend) zadd(ctx context.Context, key, member string, score, pruneMax int64, ttl time.Duration) error {
	return b.c.ZAdd(ctx, key, member, score, pruneMax, ttl)
}

func (b cacheBackend) zrem(ctx context.Context, key, member string, pruneMax int64) error {
	return b.c.ZRem(ctx, key, member, pruneMax)
}

func (b cacheBackend) probe(ctx context.Context, keys, zsets []string, min int64) ([]bool, []bool, bool) {
	return b.c.Probe(ctx, keys, zsets, min)
}

func (b cacheBackend) zrangeAbove(ctx context.Context, zset string, min int64) ([]string, bool) {
	return b.c.ZRangeAbove(ctx, zset, min)
}

func (b cacheBackend) setAndZAdd(ctx context.Context, key string, val []byte, ttl time.Duration,
	zset, member string, score, pruneMax int64, zttl time.Duration) error {
	return b.c.SetAndZAdd(ctx, key, val, ttl, zset, member, score, pruneMax, zttl)
}

func (b cacheBackend) compareDeleteAndZRem(ctx context.Context, key, owner, zset, member string, pruneMax int64) (bool, error) {
	return b.c.CompareDeleteAndZRem(ctx, key, owner, zset, member, pruneMax)
}

func (b cacheBackend) setAll(ctx context.Context, vals map[string][]byte, ttl time.Duration) error {
	return b.c.SetAll(ctx, vals, ttl)
}

func (b cacheBackend) compareDeleteWith(ctx context.Context, key, owner string, also ...string) (bool, error) {
	return b.c.CompareDeleteWith(ctx, key, owner, also...)
}

func (b cacheBackend) compareJSONDelete(ctx context.Context, key string, want map[string]string) (bool, error) {
	return b.c.CompareJSONDelete(ctx, key, want)
}

func (b cacheBackend) compareJSONFlag(ctx context.Context, keys []string, match, want, flag string) error {
	return b.c.CompareJSONFlag(ctx, keys, match, want, flag)
}

// memSweepEvery bounds how often a write scans the whole in-process store for
// expired entries; reads skip expired entries on their own, so the sweep only
// keeps memory bounded.
const memSweepEvery = time.Minute

// memBackend keeps everything in this process with the same expiry semantics
// as Redis. Safe for concurrent use.
type memBackend struct {
	now func() time.Time

	mu        sync.Mutex
	kv        map[string]memVal
	zsets     map[string]*memZSet
	lastSweep time.Time

	// probes and reads count batched and other reads, for tests asserting
	// one round trip.
	probes, reads int
}

type memVal struct {
	val []byte
	exp time.Time // zero = no expiry
}

type memZSet struct {
	members map[string]int64
	exp     time.Time
}

func newMemBackend(now func() time.Time) *memBackend {
	return &memBackend{now: now, kv: map[string]memVal{}, zsets: map[string]*memZSet{}, lastSweep: now()}
}

func expired(exp, now time.Time) bool { return !exp.IsZero() && !now.Before(exp) }

func expiry(now time.Time, ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return now.Add(ttl)
}

// liveVal returns key's value unless absent or expired. Caller holds mu.
func (m *memBackend) liveVal(key string, now time.Time) (memVal, bool) {
	v, ok := m.kv[key]
	if !ok {
		return memVal{}, false
	}
	if expired(v.exp, now) {
		delete(m.kv, key)
		return memVal{}, false
	}
	return v, true
}

// liveZSet returns key's set unless absent or expired. Caller holds mu.
func (m *memBackend) liveZSet(key string, now time.Time) (*memZSet, bool) {
	z, ok := m.zsets[key]
	if !ok {
		return nil, false
	}
	if expired(z.exp, now) {
		delete(m.zsets, key)
		return nil, false
	}
	return z, true
}

// wrote runs after every write: at most once per memSweepEvery it drops every
// expired entry, so keys nobody reads again do not pile up. Caller holds mu.
func (m *memBackend) wrote(now time.Time) {
	if now.Sub(m.lastSweep) < memSweepEvery {
		return
	}
	m.lastSweep = now
	for k, v := range m.kv {
		if expired(v.exp, now) {
			delete(m.kv, k)
		}
	}
	for k, z := range m.zsets {
		if expired(z.exp, now) {
			delete(m.zsets, k)
		}
	}
}

func (m *memBackend) get(_ context.Context, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	v, ok := m.liveVal(key, m.now())
	return v.val, ok
}

func (m *memBackend) mget(_ context.Context, keys []string) ([][]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	now := m.now()
	out := make([][]byte, len(keys))
	for i, k := range keys {
		if v, ok := m.liveVal(k, now); ok {
			out[i] = v.val
		}
	}
	return out, true
}

func (m *memBackend) set(_ context.Context, key string, val []byte, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.kv[key] = memVal{val: bytes.Clone(val), exp: expiry(now, ttl)}
	m.wrote(now)
}

func (m *memBackend) setNX(_ context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if _, ok := m.liveVal(key, now); ok {
		return false, nil
	}
	m.kv[key] = memVal{val: bytes.Clone(val), exp: expiry(now, ttl)}
	m.wrote(now)
	return true, nil
}

func (m *memBackend) compareDelete(_ context.Context, key, owner string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.liveVal(key, m.now())
	if !ok || string(v.val) != owner {
		return false, nil
	}
	delete(m.kv, key)
	return true, nil
}

func (m *memBackend) compareExpire(_ context.Context, key, owner string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	v, ok := m.liveVal(key, now)
	if !ok || string(v.val) != owner {
		return false, nil
	}
	v.exp = expiry(now, ttl)
	m.kv[key] = v
	return true, nil
}

func (m *memBackend) del(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.kv, key)
	delete(m.zsets, key)
	return nil
}

func (m *memBackend) zadd(_ context.Context, key, member string, score, pruneMax int64, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.zaddLocked(key, member, score, pruneMax, ttl, now)
	m.wrote(now)
	return nil
}

// zaddLocked is zadd's write. Caller holds mu.
func (m *memBackend) zaddLocked(key, member string, score, pruneMax int64, ttl time.Duration, now time.Time) {
	z, ok := m.liveZSet(key, now)
	if !ok {
		z = &memZSet{members: map[string]int64{}}
		m.zsets[key] = z
	}
	z.prune(pruneMax)
	z.members[member] = score
	z.exp = expiry(now, ttl)
}

func (m *memBackend) zrem(_ context.Context, key, member string, pruneMax int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.zremLocked(key, member, pruneMax, m.now())
	return nil
}

// zremLocked removes member (when non-empty) and prunes. Caller holds mu.
func (m *memBackend) zremLocked(key, member string, pruneMax int64, now time.Time) {
	z, ok := m.liveZSet(key, now)
	if !ok {
		return
	}
	if member != "" {
		delete(z.members, member)
	}
	z.prune(pruneMax)
	if len(z.members) == 0 { // Redis deletes an empty set
		delete(m.zsets, key)
	}
}

func (m *memBackend) zrangeAbove(_ context.Context, zset string, min int64) ([]string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	z, ok := m.liveZSet(zset, m.now())
	if !ok {
		return []string{}, true
	}
	out := []string{}
	for mem, score := range z.members {
		if score > min {
			out = append(out, mem)
		}
	}
	return out, true
}

func (m *memBackend) setAndZAdd(_ context.Context, key string, val []byte, ttl time.Duration,
	zset, member string, score, pruneMax int64, zttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.kv[key] = memVal{val: bytes.Clone(val), exp: expiry(now, ttl)}
	m.zaddLocked(zset, member, score, pruneMax, zttl, now)
	m.wrote(now)
	return nil
}

func (m *memBackend) compareDeleteAndZRem(_ context.Context, key, owner, zset, member string, pruneMax int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	v, ok := m.liveVal(key, now)
	if !ok || string(v.val) != owner {
		m.zremLocked(zset, "", pruneMax, now)
		return false, nil
	}
	delete(m.kv, key)
	m.zremLocked(zset, member, pruneMax, now)
	return true, nil
}

func (m *memBackend) setAll(_ context.Context, vals map[string][]byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, v := range vals {
		m.kv[k] = memVal{val: bytes.Clone(v), exp: expiry(now, ttl)}
	}
	m.wrote(now)
	return nil
}

func (m *memBackend) compareDeleteWith(_ context.Context, key, owner string, also ...string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	deleted := false
	if v, ok := m.liveVal(key, m.now()); ok && string(v.val) == owner {
		delete(m.kv, key)
		deleted = true
	}
	for _, k := range also {
		delete(m.kv, k)
	}
	return deleted, nil
}

func (m *memBackend) compareJSONDelete(_ context.Context, key string, want map[string]string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.liveVal(key, m.now())
	if !ok {
		return false, nil
	}
	var obj map[string]any
	if json.Unmarshal(v.val, &obj) != nil {
		return false, nil
	}
	for f, w := range want {
		if got, ok := obj[f].(string); !ok || got != w {
			return false, nil
		}
	}
	delete(m.kv, key)
	return true, nil
}

func (m *memBackend) compareJSONFlag(_ context.Context, keys []string, match, want, flag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, k := range keys {
		v, ok := m.liveVal(k, now)
		if !ok || v.exp.IsZero() {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(v.val, &obj) != nil {
			continue
		}
		var got string
		if json.Unmarshal(obj[match], &got) != nil || got != want {
			continue
		}
		obj[flag] = json.RawMessage("true")
		raw, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		v.val = raw
		m.kv[k] = v
	}
	return nil
}

func (z *memZSet) prune(max int64) {
	for mem, score := range z.members {
		if score <= max {
			delete(z.members, mem)
		}
	}
}

func (m *memBackend) probe(_ context.Context, keys, zsets []string, min int64) ([]bool, []bool, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probes++
	now := m.now()
	exists, above := make([]bool, len(keys)), make([]bool, len(zsets))
	for i, k := range keys {
		_, exists[i] = m.liveVal(k, now)
	}
	for i, k := range zsets {
		z, ok := m.liveZSet(k, now)
		if !ok {
			continue
		}
		for _, score := range z.members {
			if score > min {
				above[i] = true
				break
			}
		}
	}
	return exists, above, true
}

// memCounts is a snapshot of the read counters, for tests.
type memCounts struct{ probes, reads int }

func (m *memBackend) counts() memCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	return memCounts{probes: m.probes, reads: m.reads}
}

// size is how many keys the store holds, expired or not, for tests.
func (m *memBackend) size() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.kv) + len(m.zsets)
}
