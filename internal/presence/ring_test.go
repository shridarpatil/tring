package presence

import (
	"context"
	"testing"
	"time"
)

func TestRingSetCancelRead(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		if _, ok := e.s.RingFor(ctx, e.tenant, "1001"); ok {
			t.Fatal("RingFor before any SetRing ok=true")
		}
		ttl := 400 * time.Millisecond
		r1 := Ring{Room: "room-1", ExpiresMS: 1_700_000_030_000}
		if err := e.s.SetRing(ctx, e.tenant, "1001", r1, ttl); err != nil {
			t.Fatalf("SetRing = %v", err)
		}
		if got, ok := e.s.RingFor(ctx, e.tenant, "1001"); !ok || got != r1 {
			t.Fatalf("RingFor = %+v, %v; want %+v", got, ok, r1)
		}

		// A newer ring replaces it; a cancel for the older room is late and
		// must not mark the newer ring cancelled.
		r2 := Ring{Room: "room-2", ExpiresMS: 1_700_000_060_000}
		if err := e.s.SetRing(ctx, e.tenant, "1001", r2, ttl); err != nil {
			t.Fatalf("SetRing = %v", err)
		}
		if err := e.s.CancelRing(ctx, e.tenant, "1001", "room-1"); err != nil {
			t.Fatalf("CancelRing for another room = %v, want nil", err)
		}
		if got, ok := e.s.RingFor(ctx, e.tenant, "1001"); !ok || got != r2 {
			t.Fatalf("after a cancel for another room: RingFor = %+v, %v; want %+v", got, ok, r2)
		}
		if err := e.s.CancelRing(ctx, e.tenant, "1001", "room-2"); err != nil {
			t.Fatalf("CancelRing = %v", err)
		}
		want := r2
		want.Cancelled = true
		if got, ok := e.s.RingFor(ctx, e.tenant, "1001"); !ok || got != want {
			t.Fatalf("after its cancel: RingFor = %+v, %v; want %+v", got, ok, want)
		}

		// The cancel keeps the ring's expiry: it lapses with its ttl.
		e.advance(ttl * 12 / 10)
		if got, ok := e.s.RingFor(ctx, e.tenant, "1001"); ok {
			t.Errorf("RingFor after its ttl = %+v, want none", got)
		}
		// A cancel with no ring writes nothing.
		if err := e.s.CancelRing(ctx, e.tenant, "1001", "room-2"); err != nil {
			t.Fatalf("CancelRing with no ring = %v", err)
		}
		if got, ok := e.s.RingFor(ctx, e.tenant, "1001"); ok {
			t.Errorf("CancelRing with no ring wrote %+v", got)
		}
		// No expiry would keep a ring forever: write nothing.
		if err := e.s.SetRing(ctx, e.tenant, "1001", r1, 0); err != nil {
			t.Fatalf("SetRing with no ttl = %v", err)
		}
		if _, ok := e.s.RingFor(ctx, e.tenant, "1001"); ok {
			t.Error("SetRing with no ttl wrote a ring")
		}
	})
}

// A ring-all writes every agent's ring, and cancels them, one write each.
func TestRingsBatched(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		sips := []string{"1001", "1002", "1003"}
		t.Cleanup(func() { forgetAll(e, append(sips, "1004")) })
		r := Ring{Room: "room-1", ExpiresMS: 1_700_000_030_000}
		if err := e.s.SetRings(ctx, e.tenant, sips, r, time.Minute); err != nil {
			t.Fatalf("SetRings = %v", err)
		}
		other := Ring{Room: "room-9", ExpiresMS: 1_700_000_030_000}
		if err := e.s.SetRing(ctx, e.tenant, "1004", other, time.Minute); err != nil {
			t.Fatalf("SetRing = %v", err)
		}
		for _, sip := range sips {
			if got, ok := e.s.RingFor(ctx, e.tenant, sip); !ok || got != r {
				t.Fatalf("%s: RingFor = %+v, %v; want %+v", sip, got, ok, r)
			}
		}
		if err := e.s.CancelRings(ctx, e.tenant, append(sips[:2:2], "1004", "none"), "room-1"); err != nil {
			t.Fatalf("CancelRings = %v", err)
		}
		cancelled := r
		cancelled.Cancelled = true
		for sip, want := range map[string]Ring{"1001": cancelled, "1002": cancelled, "1003": r, "1004": other} {
			if got, ok := e.s.RingFor(ctx, e.tenant, sip); !ok || got != want {
				t.Errorf("%s: RingFor = %+v, %v; want %+v", sip, got, ok, want)
			}
		}
		if _, ok := e.s.RingFor(ctx, e.tenant, "none"); ok {
			t.Error("CancelRings wrote a ring for an agent that had none")
		}
	})
}

// Forget drops a retired name's last ring with its other facts.
func TestForgetDropsRing(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		if err := e.s.SetRing(ctx, e.tenant, "1001", Ring{Room: "room-1", ExpiresMS: 1}, time.Minute); err != nil {
			t.Fatalf("SetRing = %v", err)
		}
		e.s.Forget(ctx, e.tenant, "1001")
		if _, ok := e.s.RingFor(ctx, e.tenant, "1001"); ok {
			t.Error("ring survived Forget")
		}
	})
}
