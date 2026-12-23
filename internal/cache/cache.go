// Package cache is a thin, generic Redis-backed key/value cache.
//
// It deals only in keys, byte values, and TTLs — it knows nothing about
// flows, tenants, or any domain type. Callers own their key namespaces and
// (de)serialization; this package just stores bytes with an expiry. That
// keeps it reusable for whatever else needs caching later (resolved tenant
// config, ICE servers, rate-limit counters, …).
//
// Redis is OPTIONAL for the best-effort surface. A nil *Cache is valid and
// behaves as a no-op (caching disabled), so self-hosters who don't run Redis
// still get correct — just uncached — behaviour. Reads and writes are
// best-effort: a Redis error is treated as a miss / dropped write so a
// transient cache problem never turns into a request failure. Two methods opt
// OUT of best-effort and return their error so the caller decides: Delete
// (invalidation — stale data may matter), SetNX and GetDel (single-use markers — a
// caller cannot treat an unreachable Redis as "first use" without opening a
// replay window). For those, Redis is a hard dependency.
package cache

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Cache wraps a Redis client. Construct with New; a nil *Cache is a valid
// no-op cache (every read misses, every write/delete is a no-op).
type Cache struct {
	rdb *redis.Client
}

// Options builds the go-redis client options for addr (host:port) and an
// optional password (Redis AUTH / requirepass; empty = no auth). Every Redis
// client in the app is built from this so connection settings can't drift
// between call sites.
//
// ContextTimeoutEnabled makes a command's context deadline bound its socket
// reads and writes. Without it go-redis ignores the deadline once a command
// is on the wire and waits out its own 3 s read timeout on a Redis that stops
// answering, so the gateway's 500 ms presence writes and ring reads would each
// block about 3 s. The client's own timeouts still apply to calls with no
// deadline (or a later one), and blocking pops still get their block time plus
// 10 s: none of their callers passes a deadline.
func Options(addr, password string) *redis.Options {
	return &redis.Options{Addr: addr, Password: password, ContextTimeoutEnabled: true}
}

// New dials Redis at addr (host:port), authenticating with password when
// non-empty, and verifies the connection with a short ping. An empty addr
// returns (nil, nil) — caching disabled. A non-empty addr that can't be
// reached (or rejects the password) returns an error so the caller can
// decide whether to fail hard or log-and-disable.
func New(addr, password string) (*Cache, error) {
	if addr == "" {
		return nil, nil
	}
	rdb := redis.NewClient(Options(addr, password))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return &Cache{rdb: rdb}, nil
}

// Get returns the bytes stored at key. A nil cache, a cache miss, or any
// Redis error all return ok=false, so the caller falls back to its source of
// truth — the cache never turns a transient Redis problem into a failure.
func (c *Cache) Get(ctx context.Context, key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	b, err := c.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false // redis.Nil (miss) or transport error
	}
	return b, true
}

// MGet returns the bytes at each key, in order, in one round trip: nil for a
// missing key. ok is false on a nil cache or a Redis error, so the caller can
// fall back to reading key by key.
func (c *Cache) MGet(ctx context.Context, keys ...string) ([][]byte, bool) {
	if c == nil {
		return nil, false
	}
	if len(keys) == 0 {
		return nil, true
	}
	vals, err := c.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, false
	}
	out := make([][]byte, len(vals))
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[i] = []byte(s)
		}
	}
	return out, true
}

// Set stores val at key with the given TTL. Best-effort: a nil cache or a
// Redis error is ignored, since the caller already holds the value and a
// failed write just means the next read misses again. A ttl <= 0 stores the
// key without expiry — pass a positive TTL unless you mean that.
func (c *Cache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) {
	if c == nil {
		return
	}
	_ = c.rdb.Set(ctx, key, val, ttl).Err()
}

// SetNX atomically sets key→val with the given TTL only if the key is absent.
// Used for single-use markers — e.g. consuming a one-time token's jti. Returns
// (true, nil) when it set the key (the FIRST writer), (false, nil) when the key
// already existed (a replay), and (false, err) when the operation could not be
// performed at all — a nil cache (Redis not configured) or a Redis transport
// error.
//
// Unlike the best-effort reads/writes above, SetNX does NOT swallow the error:
// a caller enforcing single-use cannot treat "couldn't reach Redis" as "first
// use" without opening a replay window, so it MUST surface the error and let
// the caller decide. The gateway fails CLOSED on it (see gateway.consumeToken);
// Redis is therefore a hard dependency for single-use enforcement.
func (c *Cache) SetNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	if c == nil {
		return false, errors.New("cache: redis not configured")
	}
	return c.rdb.SetNX(ctx, key, val, ttl).Result()
}

// CompareDelete releases an owned key without deleting a replacement owner's key.
func (c *Cache) CompareDelete(ctx context.Context, key, owner string) (bool, error) {
	if c == nil {
		return false, errors.New("cache: redis not configured")
	}
	n, err := c.rdb.Eval(ctx, `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) else return 0 end`, []string{key}, owner).Int()
	return n == 1, err
}

// CompareExpire renews a lease only while it still belongs to the caller.
func (c *Cache) CompareExpire(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if c == nil {
		return false, errors.New("cache: redis not configured")
	}
	n, err := c.rdb.Eval(ctx, `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE', KEYS[1], ARGV[2]) else return 0 end`, []string{key}, owner, ttl.Milliseconds()).Int()
	return n == 1, err
}

// GetDel atomically reads and deletes key, for single-use values such as SSO
// state and one-time codes. Returns (val, true, nil) for the one consumer,
// (nil, false, nil) on a miss (never set, expired or already consumed), and
// (nil, false, err) when Redis is not configured or unreachable.
//
// Like SetNX it does NOT swallow errors: treating "couldn't reach Redis" as a
// plain miss is harmless, but the caller must be able to tell it apart to
// answer "unavailable" rather than "invalid", and must never fall back to a
// non-consuming read that would allow replay.
func (c *Cache) GetDel(ctx context.Context, key string) ([]byte, bool, error) {
	if c == nil {
		return nil, false, errors.New("cache: redis not configured")
	}
	b, err := c.rdb.GetDel(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

// Delete removes a key (cache invalidation). Returns any Redis error so the
// caller can log it — a failed delete means readers see stale data until the
// TTL expires. A nil cache is a no-op.
func (c *Cache) Delete(ctx context.Context, key string) error {
	if c == nil {
		return nil
	}
	return c.rdb.Del(ctx, key).Err()
}

// ─── List ops (FIFO queues) ─────────────────────────────────────────
//
// These back the orchestrator's cross-process call queue. Still generic Redis
// primitives (no domain types). Best-effort like the K/V reads/writes: a nil
// cache or a Redis error degrades to "empty list" rather than failing — the
// caller (a queued caller's poll loop) then just keeps waiting.

// RPush appends val to the list at key (FIFO tail) and refreshes the list's TTL
// so a fully-abandoned queue self-expires. Best-effort.
func (c *Cache) RPush(ctx context.Context, key, val string, ttl time.Duration) {
	if c == nil {
		return
	}
	pipe := c.rdb.TxPipeline()
	pipe.RPush(ctx, key, val)
	pipe.Expire(ctx, key, ttl)
	_, _ = pipe.Exec(ctx)
}

// LPush prepends val to the list at key (FIFO head) and refreshes the list's
// TTL, for an element that must go back to the front. Best-effort.
func (c *Cache) LPush(ctx context.Context, key, val string, ttl time.Duration) {
	if c == nil {
		return
	}
	pipe := c.rdb.TxPipeline()
	pipe.LPush(ctx, key, val)
	pipe.Expire(ctx, key, ttl)
	_, _ = pipe.Exec(ctx)
}

// LHeadLive returns the head of the list at key, first popping every leading
// element whose liveness key (leasePrefix+element) no longer exists. Atomic
// (one Lua script), so a concurrent RPush or LRem can't interleave with the
// sweep. ok=false on a nil cache, an empty list, or a Redis error. The lease
// keys are computed in the script, so this assumes a single Redis node, not
// Redis Cluster.
func (c *Cache) LHeadLive(ctx context.Context, key, leasePrefix string) (string, bool) {
	if c == nil {
		return "", false
	}
	s, err := c.rdb.Eval(ctx, `
while true do
  local h = redis.call('LINDEX', KEYS[1], 0)
  if not h then return false end
  if redis.call('EXISTS', ARGV[1] .. h) == 1 then return h end
  redis.call('LPOP', KEYS[1])
end`, []string{key}, leasePrefix).Text()
	if err != nil {
		return "", false
	}
	return s, true
}

// LRem removes all occurrences of val from the list at key (tickets are unique,
// so this drops exactly the one waiter). Best-effort.
func (c *Cache) LRem(ctx context.Context, key, val string) {
	if c == nil {
		return
	}
	_ = c.rdb.LRem(ctx, key, 0, val).Err()
}

// LLen returns the list length (0 on a nil cache, miss, or error).
func (c *Cache) LLen(ctx context.Context, key string) int {
	if c == nil {
		return 0
	}
	n, err := c.rdb.LLen(ctx, key).Result()
	if err != nil {
		return 0
	}
	return int(n)
}

// ─── Sorted-set ops (scored leases) ─────────────────────────────────
//
// A sorted set whose scores are expiry times lets several owners each hold an
// entry under one key, each entry lapsing on its own. Like CompareDelete these
// return their error (a nil cache included) so the caller decides what a write
// it could not make means.

// ZAdd adds or rescores member at key, drops every member scored at or below
// pruneMax (lapsed entries), and expires the whole key in ttl so a set nobody
// writes any more disappears. One transaction.
func (c *Cache) ZAdd(ctx context.Context, key, member string, score, pruneMax int64, ttl time.Duration) error {
	if c == nil {
		return errors.New("cache: redis not configured")
	}
	pipe := c.rdb.TxPipeline()
	pipe.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(pruneMax, 10))
	pipe.ZAdd(ctx, key, redis.Z{Score: float64(score), Member: member})
	pipe.PExpire(ctx, key, ttl)
	_, err := pipe.Exec(ctx)
	return err
}

// ZRem removes member from the set at key and drops every member scored at or
// below pruneMax. Other members are untouched. One transaction.
func (c *Cache) ZRem(ctx context.Context, key, member string, pruneMax int64) error {
	if c == nil {
		return errors.New("cache: redis not configured")
	}
	pipe := c.rdb.TxPipeline()
	pipe.ZRem(ctx, key, member)
	pipe.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(pruneMax, 10))
	_, err := pipe.Exec(ctx)
	return err
}

// Probe answers, in one pipelined round trip, which of keys exist and which of
// zsets hold a member scored strictly above min. ok is false on a nil cache or
// any Redis error: the caller then knows nothing, rather than reading a
// failure as "absent".
func (c *Cache) Probe(ctx context.Context, keys, zsets []string, min int64) (exists, above []bool, ok bool) {
	if c == nil {
		return nil, nil, false
	}
	exists, above = make([]bool, len(keys)), make([]bool, len(zsets))
	if len(keys) == 0 && len(zsets) == 0 {
		return exists, above, true
	}
	pipe := c.rdb.Pipeline()
	ex := make([]*redis.IntCmd, len(keys))
	for i, k := range keys {
		ex[i] = pipe.Exists(ctx, k)
	}
	zc := make([]*redis.IntCmd, len(zsets))
	lo := "(" + strconv.FormatInt(min, 10)
	for i, k := range zsets {
		zc[i] = pipe.ZCount(ctx, k, lo, "+inf")
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, nil, false
	}
	for i, cmd := range ex {
		exists[i] = cmd.Val() > 0
	}
	for i, cmd := range zc {
		above[i] = cmd.Val() > 0
	}
	return exists, above, true
}

// ZRangeAbove returns the members of the sorted set at key scored strictly
// above min. ok is false on a nil cache or a Redis error, so the caller can
// tell "none" from "could not ask"; a missing key is an empty answer.
func (c *Cache) ZRangeAbove(ctx context.Context, key string, min int64) ([]string, bool) {
	if c == nil {
		return nil, false
	}
	m, err := c.rdb.ZRangeByScore(ctx, key, &redis.ZRangeBy{
		Min: "(" + strconv.FormatInt(min, 10), Max: "+inf",
	}).Result()
	if err != nil {
		return nil, false
	}
	return m, true
}

// SetAndZAdd stores val at key with ttl and, in the same transaction, does what
// ZAdd does for member of zset (add or rescore, prune at or below pruneMax,
// expire the set in zttl), so a value and its entry in an index set are
// written together.
func (c *Cache) SetAndZAdd(ctx context.Context, key string, val []byte, ttl time.Duration,
	zset, member string, score, pruneMax int64, zttl time.Duration) error {
	if c == nil {
		return errors.New("cache: redis not configured")
	}
	pipe := c.rdb.TxPipeline()
	pipe.Set(ctx, key, val, ttl)
	pipe.ZRemRangeByScore(ctx, zset, "-inf", strconv.FormatInt(pruneMax, 10))
	pipe.ZAdd(ctx, zset, redis.Z{Score: float64(score), Member: member})
	pipe.PExpire(ctx, zset, zttl)
	_, err := pipe.Exec(ctx)
	return err
}

// CompareDeleteAndZRem deletes key only while it holds owner and, in the same
// script, removes member from zset only when that delete happened; members
// scored at or below pruneMax are dropped either way. Being one script, no
// other writer's SetAndZAdd can land between the delete and the removal and
// leave its value without its index entry. deleted reports whether key was
// owner's.
func (c *Cache) CompareDeleteAndZRem(ctx context.Context, key, owner, zset, member string, pruneMax int64) (bool, error) {
	if c == nil {
		return false, errors.New("cache: redis not configured")
	}
	n, err := c.rdb.Eval(ctx, `
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[3])
if redis.call('GET', KEYS[1]) == ARGV[1] then
  redis.call('DEL', KEYS[1])
  redis.call('ZREM', KEYS[2], ARGV[2])
  return 1
end
return 0`, []string{key, zset}, owner, member, pruneMax).Int()
	return n == 1, err
}

// SetAll stores every value in vals with the same ttl in one transaction, so
// keys that belong together appear and expire together. Best-effort like Set:
// the error is for a caller that logs it.
func (c *Cache) SetAll(ctx context.Context, vals map[string][]byte, ttl time.Duration) error {
	if c == nil {
		return errors.New("cache: redis not configured")
	}
	if len(vals) == 0 {
		return nil
	}
	pipe := c.rdb.TxPipeline()
	for k, v := range vals {
		pipe.Set(ctx, k, v, ttl)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// CompareDeleteWith deletes key only while it holds owner and, in the same
// script, deletes every key in also whatever key held: for keys that belong
// to owner alone (their names say so), which are stale once owner is cleared
// whether or not owner still holds key. deleted reports whether key was
// owner's.
func (c *Cache) CompareDeleteWith(ctx context.Context, key, owner string, also ...string) (bool, error) {
	if c == nil {
		return false, errors.New("cache: redis not configured")
	}
	n, err := c.rdb.Eval(ctx, `
local n = 0
if redis.call('GET', KEYS[1]) == ARGV[1] then n = redis.call('DEL', KEYS[1]) end
for i = 2, #KEYS do redis.call('DEL', KEYS[i]) end
return n`, append([]string{key}, also...), owner).Int()
	return n == 1, err
}

// CompareJSONDelete deletes key only while its value is a JSON object whose
// string fields named in want hold exactly those values, in one script. A
// missing key or a value that is not such an object deletes nothing.
func (c *Cache) CompareJSONDelete(ctx context.Context, key string, want map[string]string) (bool, error) {
	if c == nil {
		return false, errors.New("cache: redis not configured")
	}
	args := make([]any, 0, 2*len(want))
	for f, v := range want {
		args = append(args, f, v)
	}
	n, err := c.rdb.Eval(ctx, `
local raw = redis.call('GET', KEYS[1])
if not raw then return 0 end
local ok, v = pcall(cjson.decode, raw)
if not ok or type(v) ~= 'table' then return 0 end
for i = 1, #ARGV, 2 do
  if v[ARGV[i]] ~= ARGV[i + 1] then return 0 end
end
return redis.call('DEL', KEYS[1])`, []string{key}, args...).Int()
	return n == 1, err
}

// CompareJSONFlag sets the boolean field flag to true in each of keys whose
// value is a JSON object with the string field match equal to want, keeping
// the key's expiry, in one script. A missing key, one that does not match and
// one without an expiry are left alone.
func (c *Cache) CompareJSONFlag(ctx context.Context, keys []string, match, want, flag string) error {
	if c == nil {
		return errors.New("cache: redis not configured")
	}
	if len(keys) == 0 {
		return nil
	}
	return c.rdb.Eval(ctx, `
for i = 1, #KEYS do
  local raw = redis.call('GET', KEYS[i])
  if raw then
    local ok, v = pcall(cjson.decode, raw)
    if ok and type(v) == 'table' and v[ARGV[1]] == ARGV[2] then
      v[ARGV[3]] = true
      local ttl = redis.call('PTTL', KEYS[i])
      if ttl > 0 then
        redis.call('SET', KEYS[i], cjson.encode(v), 'PX', ttl)
      end
    end
  end
end
return 0`, keys, match, want, flag).Err()
}

// Close releases the Redis connection pool. Safe on a nil cache.
func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	return c.rdb.Close()
}
