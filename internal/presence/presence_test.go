package presence

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/cache"
)

// A nil/disabled store must report Enabled()==false and never claim an agent is
// online — callers rely on that to fall back to pre-cutover behaviour (ring all
// agents / show "unknown") instead of treating everyone as offline.
func TestDisabledStoreIsSafe(t *testing.T) {
	ctx := context.Background()

	var nilStore *Store
	if nilStore.Enabled() {
		t.Error("nil *Store should not be Enabled")
	}
	if nilStore.IsOnline(ctx, "t1", "1001") {
		t.Error("nil *Store must not report online")
	}
	// SetOnline/ClearOnline on a nil store must be no-ops, not panics.
	nilStore.SetOnline(ctx, "t1", "1001", "gw-a")
	nilStore.ClearOnline(ctx, "t1", "1001", "gw-a")
	// The availability cache misses (so callers read the DB) and never panics.
	if _, ok := nilStore.CachedAvailability(ctx, "t1", "1001"); ok {
		t.Error("nil *Store must miss the availability cache")
	}
	nilStore.FillAvailability(ctx, "t1", "1001", false)
	nilStore.SetAvailability(ctx, "t1", "1001", false)

	// Built on a nil cache (Redis disabled) — same contract.
	s := New(nil)
	if s.Enabled() {
		t.Error("store over a nil cache should not be Enabled")
	}
	if s.IsOnline(ctx, "t1", "1001") {
		t.Error("disabled store must not report online")
	}
}

// testRedis returns a cache on a real Redis (TRING_TEST_REDIS or the dev
// default), skipping the test if none is reachable — SETNX is the behaviour
// under test, so an in-memory stand-in wouldn't prove anything.
func testRedis(t *testing.T) *cache.Cache {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	c, err := cache.New(addr, os.Getenv("TRING_TEST_REDIS_PASSWORD"))
	if err != nil || c == nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	return c
}

// A gateway's cache fill from a DB read that predates an API update must never
// overwrite the API's newer value, whichever reaches Redis first.
func TestAvailabilityStaleFillLoses(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()

	// API write first, then the stale fill: the fill is dropped.
	tenant := "test-" + uuid.NewString()
	t.Cleanup(func() { _ = s.b.del(ctx, availabilityKey(tenant, "1001")) })
	s.SetAvailability(ctx, tenant, "1001", false)
	s.FillAvailability(ctx, tenant, "1001", true)
	if v, ok := s.CachedAvailability(ctx, tenant, "1001"); !ok || v {
		t.Fatalf("after set(away) then stale fill: got (%v, %v), want away", v, ok)
	}

	// Stale fill first, then the API write: the write wins.
	tenant2 := "test-" + uuid.NewString()
	t.Cleanup(func() { _ = s.b.del(ctx, availabilityKey(tenant2, "1001")) })
	s.FillAvailability(ctx, tenant2, "1001", true)
	s.SetAvailability(ctx, tenant2, "1001", false)
	if v, ok := s.CachedAvailability(ctx, tenant2, "1001"); !ok || v {
		t.Fatalf("after stale fill then set(away): got (%v, %v), want away", v, ok)
	}

	// A plain miss is filled, so the next connect skips the DB.
	tenant3 := "test-" + uuid.NewString()
	t.Cleanup(func() { _ = s.b.del(ctx, availabilityKey(tenant3, "1001")) })
	s.FillAvailability(ctx, tenant3, "1001", false)
	if v, ok := s.CachedAvailability(ctx, tenant3, "1001"); !ok || v {
		t.Fatalf("fill on a miss: got (%v, %v), want away", v, ok)
	}
}

// A wrap-up agent is connected but must not be rung: Available is false while
// Status and IsOnline still report them connected.
func TestWrapUpNotAvailable(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })

		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", time.Time{}, false, time.Minute)
		if e.s.Available(ctx, e.tenant, "1001") {
			t.Error("wrap_up agent must not be Available")
		}
		if got := e.s.Status(ctx, e.tenant, "1001"); got != StatusWrapUp {
			t.Errorf("Status = %q, want wrap_up", got)
		}
		if !e.s.IsOnline(ctx, e.tenant, "1001") {
			t.Error("wrap_up agent is connected, IsOnline should be true")
		}

		e.s.ClearWrapUp(ctx, e.tenant, "1001", "call-1")
		if !e.s.Available(ctx, e.tenant, "1001") {
			t.Error("after the wrap-up ends the agent should be Available")
		}
	})
}

// One round trip reads a team's presence, with the same answers as reading
// agent by agent.
func TestAvailableManyMatchesSingleReads(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		sips := []string{"free", "busy", "wrapping", "offline"}
		t.Cleanup(func() { forgetAll(e, sips) })
		for _, sip := range sips[:3] {
			e.s.SetOnline(ctx, e.tenant, sip, "gw-a")
		}
		e.s.SetOnCall(ctx, e.tenant, "busy", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "wrapping", "call-1", time.Time{}, false, time.Minute)

		many, ok := e.s.AvailableMany(ctx, e.tenant, sips)
		if !ok {
			t.Fatal("AvailableMany failed")
		}
		for _, sip := range sips {
			if many[sip] != e.s.Available(ctx, e.tenant, sip) {
				t.Errorf("%s: AvailableMany %v, Available %v", sip, many[sip], e.s.Available(ctx, e.tenant, sip))
			}
		}
		if !many["free"] || many["busy"] || many["wrapping"] || many["offline"] {
			t.Errorf("AvailableMany = %v, want only free", many)
		}
	})
}
