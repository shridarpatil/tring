package cache

import (
	"context"
	"os"
	"testing"
	"time"
)

// A nil *Cache is the "caching disabled" sentinel used throughout the app
// (empty TRING_REDIS_ADDR, or Redis unreachable at startup). Every method
// must be safe on it: reads miss, writes/deletes are no-ops, none panic.
func TestNilCacheIsSafeNoOp(t *testing.T) {
	var c *Cache // nil
	ctx := context.Background()

	if _, ok := c.Get(ctx, "k"); ok {
		t.Error("Get on nil cache returned ok=true, want miss")
	}
	c.Set(ctx, "k", []byte("v"), time.Minute) // must not panic
	if err := c.Delete(ctx, "k"); err != nil {
		t.Errorf("Delete on nil cache = %v, want nil", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close on nil cache = %v, want nil", err)
	}
}

// An empty address means "no Redis configured" and must yield a nil cache
// (not an error), so callers can treat the result uniformly.
func TestNewEmptyAddrDisablesCache(t *testing.T) {
	c, err := New("", "")
	if err != nil {
		t.Fatalf("New(\"\") error = %v, want nil", err)
	}
	if c != nil {
		t.Errorf("New(\"\") = %v, want nil cache", c)
	}
}

// Every Redis client is built from Options, so the password must land in the
// go-redis options (sent as AUTH on connect) and an empty one must mean no auth.
func TestOptionsSetsAddrAndPassword(t *testing.T) {
	o := Options("127.0.0.1:6379", "s3cret-pass")
	if o.Addr != "127.0.0.1:6379" {
		t.Errorf("Addr = %q, want 127.0.0.1:6379", o.Addr)
	}
	if o.Password != "s3cret-pass" {
		t.Error("Password not set from argument")
	}
	if !o.ContextTimeoutEnabled {
		t.Error("ContextTimeoutEnabled off: a context deadline would not bound a stalled command")
	}
	if o := Options("127.0.0.1:6379", ""); o.Password != "" {
		t.Error("empty password should yield no auth, got a non-empty Password")
	}
}

// testRedis returns a live cache or skips; TRING_TEST_REDIS is host:port with
// no password.
func testRedis(t *testing.T) *Cache {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		t.Skip("TRING_TEST_REDIS not set")
	}
	c, err := New(addr, "")
	if err != nil || c == nil {
		t.Skipf("redis unavailable: %v", err)
	}
	if err := c.rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// GetDel backs single-use SSO state/code: the second read must miss.
func TestGetDelSingleUse(t *testing.T) {
	c := testRedis(t)
	ctx := context.Background()
	const k = "test:getdel:single-use"
	c.Set(ctx, k, []byte("v"), time.Minute)

	val, ok, err := c.GetDel(ctx, k)
	if err != nil || !ok || string(val) != "v" {
		t.Fatalf("first GetDel = %q,%v,%v; want v,true,nil", val, ok, err)
	}
	val, ok, err = c.GetDel(ctx, k)
	if err != nil || ok || val != nil {
		t.Fatalf("second GetDel = %q,%v,%v; want nil,false,nil", val, ok, err)
	}
}

// A nil cache must surface an error, not a miss, so single-use callers fail closed.
func TestGetDelNilCache(t *testing.T) {
	var c *Cache
	if _, ok, err := c.GetDel(context.Background(), "k"); err == nil || ok {
		t.Errorf("GetDel on nil cache = ok %v, err %v; want error", ok, err)
	}
}

// The sorted-set writes report a nil cache as an error and the batched read as
// ok=false, so presence callers can fail closed instead of reading "absent".
func TestSortedSetNilCache(t *testing.T) {
	var c *Cache
	ctx := context.Background()
	if err := c.ZAdd(ctx, "z", "m", 2, 1, time.Minute); err == nil {
		t.Error("ZAdd on nil cache returned nil error")
	}
	if err := c.ZRem(ctx, "z", "m", 1); err == nil {
		t.Error("ZRem on nil cache returned nil error")
	}
	if _, _, ok := c.Probe(ctx, []string{"k"}, []string{"z"}, 1); ok {
		t.Error("Probe on nil cache returned ok=true")
	}
}

// ZAdd prunes lapsed members and sets the key's TTL; ZRem removes only its
// member; Probe reads existence and live members in one pipeline.
func TestSortedSetLeases(t *testing.T) {
	c := testRedis(t)
	ctx := context.Background()
	const z, k, missing = "test:zset:leases", "test:zset:plain", "test:zset:missing"
	t.Cleanup(func() { _ = c.Delete(ctx, z); _ = c.Delete(ctx, k) })
	_ = c.Delete(ctx, z)

	if err := c.ZAdd(ctx, z, "old", 100, 0, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := c.ZAdd(ctx, z, "a", 300, 150, time.Minute); err != nil { // prunes "old"
		t.Fatal(err)
	}
	if err := c.ZAdd(ctx, z, "b", 200, 150, time.Minute); err != nil {
		t.Fatal(err)
	}
	if n := c.rdb.ZCard(ctx, z).Val(); n != 2 {
		t.Errorf("ZCard = %d, want 2 (lapsed member pruned)", n)
	}
	if ttl := c.rdb.PTTL(ctx, z).Val(); ttl <= 0 || ttl > time.Minute {
		t.Errorf("PTTL = %v, want within a minute", ttl)
	}
	c.Set(ctx, k, []byte("v"), time.Minute)

	ex, ab, ok := c.Probe(ctx, []string{k, missing}, []string{z, missing}, 250)
	if !ok || !ex[0] || ex[1] || !ab[0] || ab[1] {
		t.Fatalf("Probe(min 250) = %v %v %v, want [true false] [true false] true", ex, ab, ok)
	}
	if _, ab, _ := c.Probe(ctx, nil, []string{z}, 300); ab[0] {
		t.Error("Probe min is exclusive: a member scored exactly 300 must not count")
	}

	if err := c.ZRem(ctx, z, "a", 0); err != nil {
		t.Fatal(err)
	}
	if _, ab, _ := c.Probe(ctx, nil, []string{z}, 150); !ab[0] {
		t.Error("ZRem of a removed b too")
	}
	if _, ab, _ := c.Probe(ctx, nil, []string{z}, 250); ab[0] {
		t.Error("ZRem did not remove a")
	}
}

// The index-set and compare writes report a nil cache as an error (reads as
// ok=false), like their neighbours, and SetAll is a no-op.
func TestIndexedWritesNilCache(t *testing.T) {
	var c *Cache
	ctx := context.Background()
	if _, ok := c.ZRangeAbove(ctx, "z", 1); ok {
		t.Error("ZRangeAbove on nil cache returned ok=true")
	}
	if err := c.SetAndZAdd(ctx, "k", []byte("v"), time.Minute, "z", "m", 2, 1, time.Minute); err == nil {
		t.Error("SetAndZAdd on nil cache returned nil error")
	}
	if _, err := c.CompareDeleteAndZRem(ctx, "k", "v", "z", "m", 1); err == nil {
		t.Error("CompareDeleteAndZRem on nil cache returned nil error")
	}
	if _, err := c.CompareDeleteWith(ctx, "k", "v", "k2"); err == nil {
		t.Error("CompareDeleteWith on nil cache returned nil error")
	}
	if _, err := c.CompareJSONDelete(ctx, "k", map[string]string{"a": "b"}); err == nil {
		t.Error("CompareJSONDelete on nil cache returned nil error")
	}
	c.SetAll(ctx, map[string][]byte{"k": []byte("v")}, time.Minute) // must not panic
}

// SetAndZAdd writes a value and its index entry together; CompareDeleteAndZRem
// removes the entry only with its owner's value; ZRangeAbove lists live members.
func TestIndexedValue(t *testing.T) {
	c := testRedis(t)
	ctx := context.Background()
	const k, z = "test:indexed:key", "test:indexed:set"
	t.Cleanup(func() { _ = c.Delete(ctx, k); _ = c.Delete(ctx, z) })
	_ = c.Delete(ctx, z)

	if err := c.SetAndZAdd(ctx, "test:indexed:old", []byte("x"), time.Minute, z, "old", 100, 0, time.Minute); err != nil {
		t.Fatal(err)
	}
	_ = c.Delete(ctx, "test:indexed:old")
	if err := c.SetAndZAdd(ctx, k, []byte("a"), time.Minute, z, "m", 300, 150, time.Minute); err != nil {
		t.Fatal(err)
	}
	if v, ok := c.Get(ctx, k); !ok || string(v) != "a" {
		t.Fatalf("Get = %q %v, want a", v, ok)
	}
	if ttl := c.rdb.PTTL(ctx, z).Val(); ttl <= 0 || ttl > time.Minute {
		t.Errorf("set PTTL = %v, want within a minute", ttl)
	}
	if m, ok := c.ZRangeAbove(ctx, z, 0); !ok || len(m) != 1 || m[0] != "m" {
		t.Fatalf("ZRangeAbove = %v %v, want [m] (old pruned)", m, ok)
	}
	if m, ok := c.ZRangeAbove(ctx, z, 300); !ok || len(m) != 0 {
		t.Errorf("ZRangeAbove min is exclusive: got %v %v", m, ok)
	}
	if m, ok := c.ZRangeAbove(ctx, "test:indexed:missing", 0); !ok || len(m) != 0 {
		t.Errorf("ZRangeAbove of a missing set = %v %v, want empty, true", m, ok)
	}

	if del, err := c.CompareDeleteAndZRem(ctx, k, "b", z, "m", 0); err != nil || del {
		t.Fatalf("CompareDeleteAndZRem by another owner = %v %v, want false nil", del, err)
	}
	if m, _ := c.ZRangeAbove(ctx, z, 0); len(m) != 1 {
		t.Error("another owner's clear removed the member")
	}
	if del, err := c.CompareDeleteAndZRem(ctx, k, "a", z, "m", 0); err != nil || !del {
		t.Fatalf("CompareDeleteAndZRem = %v %v, want true nil", del, err)
	}
	if _, ok := c.Get(ctx, k); ok {
		t.Error("key survived its owner's clear")
	}
	if m, _ := c.ZRangeAbove(ctx, z, 0); len(m) != 0 {
		t.Errorf("member survived its owner's clear: %v", m)
	}
}

// SetAll writes keys with one ttl; CompareDeleteWith deletes its extra keys
// whether or not the compare matched, and the main key only when it did.
func TestSetAllAndCompareDeleteWith(t *testing.T) {
	c := testRedis(t)
	ctx := context.Background()
	const k, a, b = "test:cdw:key", "test:cdw:a", "test:cdw:b"
	t.Cleanup(func() { _ = c.Delete(ctx, k); _ = c.Delete(ctx, a); _ = c.Delete(ctx, b) })
	c.SetAll(ctx, map[string][]byte{k: []byte("own"), a: []byte("1"), b: []byte("2")}, time.Minute)
	for _, key := range []string{k, a, b} {
		if ttl := c.rdb.PTTL(ctx, key).Val(); ttl <= 0 || ttl > time.Minute {
			t.Errorf("%s PTTL = %v, want within a minute", key, ttl)
		}
	}
	if del, err := c.CompareDeleteWith(ctx, k, "other", a); err != nil || del {
		t.Fatalf("CompareDeleteWith by another owner = %v %v, want false nil", del, err)
	}
	if _, ok := c.Get(ctx, k); !ok {
		t.Error("another owner's compare deleted the key")
	}
	if _, ok := c.Get(ctx, a); ok {
		t.Error("extra key kept on a failed compare")
	}
	if del, err := c.CompareDeleteWith(ctx, k, "own", b); err != nil || !del {
		t.Fatalf("CompareDeleteWith = %v %v, want true nil", del, err)
	}
	if _, ok := c.Get(ctx, k); ok {
		t.Error("key survived its owner's compare")
	}
	if _, ok := c.Get(ctx, b); ok {
		t.Error("extra key survived")
	}
}

// CompareJSONDelete deletes only when every named field matches.
func TestCompareJSONDelete(t *testing.T) {
	c := testRedis(t)
	ctx := context.Background()
	const k = "test:cjd:key"
	t.Cleanup(func() { _ = c.Delete(ctx, k) })
	c.Set(ctx, k, []byte(`{"holder":"gw-a","room":"r1","phone":true}`), time.Minute)
	for _, want := range []map[string]string{
		{"holder": "gw-b", "room": "r1"},
		{"holder": "gw-a", "room": "r2"},
		{"holder": "gw-a", "missing": "x"},
	} {
		if del, err := c.CompareJSONDelete(ctx, k, want); err != nil || del {
			t.Errorf("CompareJSONDelete(%v) = %v %v, want false nil", want, del, err)
		}
	}
	if del, err := c.CompareJSONDelete(ctx, "test:cjd:missing", map[string]string{"a": "b"}); err != nil || del {
		t.Errorf("CompareJSONDelete of a missing key = %v %v, want false nil", del, err)
	}
	c.Set(ctx, "test:cjd:notjson", []byte("plain"), time.Minute)
	t.Cleanup(func() { _ = c.Delete(ctx, "test:cjd:notjson") })
	if del, err := c.CompareJSONDelete(ctx, "test:cjd:notjson", map[string]string{"a": "b"}); err != nil || del {
		t.Errorf("CompareJSONDelete of a non-JSON value = %v %v, want false nil", del, err)
	}
	if del, err := c.CompareJSONDelete(ctx, k, map[string]string{"holder": "gw-a", "room": "r1"}); err != nil || !del {
		t.Fatalf("CompareJSONDelete = %v %v, want true nil", del, err)
	}
	if _, ok := c.Get(ctx, k); ok {
		t.Error("key survived a matching CompareJSONDelete")
	}
}
