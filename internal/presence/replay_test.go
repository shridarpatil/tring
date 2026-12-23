package presence

import (
	"context"
	"slices"
	"testing"
	"time"
)

// wantOnline checks OnlineAgents answers and lists exactly want, in any order.
func wantOnline(t *testing.T, e *factsEnv, tenant string, want ...string) {
	t.Helper()
	got, ok := e.s.OnlineAgents(context.Background(), tenant)
	if !ok {
		t.Fatalf("OnlineAgents(%s) ok=false", tenant)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("OnlineAgents(%s) = %v, want %v", tenant, got, want)
	}
}

func TestOnlineAgentsListsLiveOnly(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		sips := []string{"cleared", "expired", "live"}
		t.Cleanup(func() { forgetAll(e, sips) })
		e.s.onlineTTL = testOnCallTTL // short enough for Redis to wait out
		for _, sip := range sips {
			e.s.SetOnline(ctx, e.tenant, sip, "gw-a")
		}
		wantOnline(t, e, e.tenant, sips...)
		if err := e.s.ClearOnline(ctx, e.tenant, "cleared", "gw-a"); err != nil {
			t.Fatalf("ClearOnline = %v", err)
		}
		step := testOnCallTTL * 6 / 10
		e.advance(step)
		e.s.SetOnline(ctx, e.tenant, "live", "gw-a") // only "live" is refreshed
		e.advance(step)
		wantOnline(t, e, e.tenant, "live")
	})
}

func TestOnlineAgentsOtherHoldersClearKeepsMember(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-b") // B's newer socket takes over
		if err := e.s.ClearOnline(ctx, e.tenant, "1001", "gw-a"); err != nil {
			t.Fatalf("ClearOnline of another holder's fact = %v, want nil", err)
		}
		wantOnline(t, e, e.tenant, "1001")
		wantFacts(t, e, "1001", StatusOnline)
		if err := e.s.ClearOnline(ctx, e.tenant, "1001", "gw-b"); err != nil {
			t.Fatalf("ClearOnline = %v", err)
		}
		wantOnline(t, e, e.tenant)
	})
}

func TestOnlineAgentsIsPerTenant(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		other := e.tenant + "-other"
		t.Cleanup(func() {
			forgetAll(e, []string{"1001"})
			e.s.Forget(context.Background(), other, "1002")
		})
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnline(ctx, other, "1002", "gw-a")
		wantOnline(t, e, e.tenant, "1001")
		wantOnline(t, e, other, "1002")
	})
}

func TestResumeRoundTripAndExpiry(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		if _, ok := e.s.ResumeFor(ctx, e.tenant, "1001"); ok {
			t.Fatal("ResumeFor before any SetResume ok=true")
		}
		want := Resume{Room: "room-1", Phone: true, Auto: true}
		ttl := 400 * time.Millisecond
		e.s.SetResume(ctx, e.tenant, "1001", "gw-a", want, ttl)
		got, ok := e.s.ResumeFor(ctx, e.tenant, "1001")
		if !ok || got != want {
			t.Fatalf("ResumeFor = %+v, %v; want %+v, true", got, ok, want)
		}
		e.advance(ttl * 12 / 10)
		if got, ok := e.s.ResumeFor(ctx, e.tenant, "1001"); ok {
			t.Errorf("ResumeFor after its ttl = %+v, want none", got)
		}
		// No expiry would hold a slot for good: write nothing.
		e.s.SetResume(ctx, e.tenant, "1001", "gw-a", want, 0)
		if _, ok := e.s.ResumeFor(ctx, e.tenant, "1001"); ok {
			t.Error("SetResume with no ttl wrote a resume")
		}
	})
}

func TestResumeClearedOnlyByItsHolderAndRoom(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		r := Resume{Room: "room-1"}
		e.s.SetResume(ctx, e.tenant, "1001", "gw-a", r, time.Minute)
		for _, c := range []struct{ name, holder, room string }{
			{"wrong holder", "gw-b", "room-1"},
			{"wrong room", "gw-a", "room-2"},
		} {
			if err := e.s.ClearResume(ctx, e.tenant, "1001", c.holder, c.room); err != nil {
				t.Fatalf("%s: ClearResume = %v, want nil", c.name, err)
			}
			if got, ok := e.s.ResumeFor(ctx, e.tenant, "1001"); !ok || got != r {
				t.Errorf("%s: ResumeFor = %+v, %v; want it kept", c.name, got, ok)
			}
		}
		if err := e.s.ClearResume(ctx, e.tenant, "1001", "gw-a", "room-1"); err != nil {
			t.Fatalf("ClearResume = %v", err)
		}
		if got, ok := e.s.ResumeFor(ctx, e.tenant, "1001"); ok {
			t.Errorf("ResumeFor after its holder's clear = %+v, want none", got)
		}
	})
}

// formKeys reports whether the wrap-up key and callID's form key exist.
func formKeys(t *testing.T, e *factsEnv, sip, callID string) (wrap, form bool) {
	t.Helper()
	ex, _, ok := e.s.b.probe(context.Background(),
		[]string{wrapUpKey(e.tenant, sip), wrapUpFormKey(e.tenant, sip, callID)}, nil, 0)
	if !ok {
		t.Fatal("probe ok=false")
	}
	return ex[0], ex[1]
}

func TestWrapUpFormRoundTrip(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		endsAt := time.UnixMilli(1_800_000_000_123).Add(456 * time.Microsecond) // sub-ms dropped
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", endsAt, true, time.Minute)
		got, ok := e.s.WrapUpFor(ctx, e.tenant, "1001")
		if !ok {
			t.Fatal("WrapUpFor ok=false")
		}
		if got.CallID != "call-1" || !got.Require || !got.EndsAt.Equal(endsAt.Truncate(time.Millisecond)) {
			t.Errorf("WrapUpFor = %+v; want call-1, ends %v, require", got, endsAt.Truncate(time.Millisecond))
		}

		if _, err := e.s.ClearWrapUp(ctx, e.tenant, "1001", "call-2"); err != nil {
			t.Fatalf("ClearWrapUp for another call = %v, want nil", err)
		}
		if wrap, form := formKeys(t, e, "1001", "call-1"); !wrap || !form {
			t.Errorf("a clear for another call removed wrap-up %v form %v", !wrap, !form)
		}
		if _, ok := e.s.WrapUpFor(ctx, e.tenant, "1001"); !ok {
			t.Error("WrapUpFor after another call's clear ok=false")
		}

		if cleared, err := e.s.ClearWrapUp(ctx, e.tenant, "1001", "call-1"); err != nil || !cleared {
			t.Fatalf("ClearWrapUp = %v, %v; want cleared", cleared, err)
		}
		if wrap, form := formKeys(t, e, "1001", "call-1"); wrap || form {
			t.Errorf("after ClearWrapUp: wrap-up key %v, form key %v; want both gone", wrap, form)
		}
		if got, ok := e.s.WrapUpFor(ctx, e.tenant, "1001"); ok {
			t.Errorf("WrapUpFor after the clear = %+v, want none", got)
		}
	})
}

func TestWrapUpFormReassertKeepsDetails(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		endsAt := time.UnixMilli(1_800_000_000_000)
		ttl := 400 * time.Millisecond
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", endsAt, false, ttl)
		e.advance(ttl * 6 / 10)
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", endsAt, false, ttl) // the refresh
		e.advance(ttl * 6 / 10)                                            // past the first write's ttl
		got, ok := e.s.WrapUpFor(ctx, e.tenant, "1001")
		if !ok || got.CallID != "call-1" || got.Require || !got.EndsAt.Equal(endsAt) {
			t.Errorf("WrapUpFor after a refresh = %+v, %v; want call-1, %v, no require", got, ok, endsAt)
		}
	})
}

func TestForgetRemovesReplayFacts(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetResume(ctx, e.tenant, "1001", "gw-a", Resume{Room: "room-1"}, time.Minute)
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", time.UnixMilli(1_800_000_000_000), true, time.Minute)
		e.s.Forget(ctx, e.tenant, "1001")
		wantOnline(t, e, e.tenant)
		if _, ok := e.s.ResumeFor(ctx, e.tenant, "1001"); ok {
			t.Error("resume survived Forget")
		}
		if _, ok := e.s.WrapUpFor(ctx, e.tenant, "1001"); ok {
			t.Error("wrap-up form survived Forget")
		}
		if wrap, form := formKeys(t, e, "1001", "call-1"); wrap || form {
			t.Errorf("after Forget: wrap-up key %v, form key %v; want both gone", wrap, form)
		}
	})
}

func TestReplayDisabledStore(t *testing.T) {
	ctx := context.Background()
	for name, s := range map[string]*Store{"nil store": nil, "nil cache": New(nil)} {
		t.Run(name, func(t *testing.T) {
			s.SetResume(ctx, "t1", "1001", "gw-a", Resume{Room: "r"}, time.Minute)
			s.SetWrapUp(ctx, "t1", "1001", "call-1", time.Now(), true, time.Minute)
			if err := s.ClearResume(ctx, "t1", "1001", "gw-a", "r"); err != nil {
				t.Errorf("ClearResume on a disabled store = %v, want nil", err)
			}
			if sips, ok := s.OnlineAgents(ctx, "t1"); ok || sips != nil {
				t.Errorf("OnlineAgents = %v, %v; want nil, false", sips, ok)
			}
			if _, ok := s.ResumeFor(ctx, "t1", "1001"); ok {
				t.Error("ResumeFor ok=true on a disabled store")
			}
			if _, ok := s.WrapUpFor(ctx, "t1", "1001"); ok {
				t.Error("WrapUpFor ok=true on a disabled store")
			}
		})
	}
}

// The in-process store keeps the new facts bounded too: lapsed resume and
// form keys and online-set members are dropped.
func TestMemDropsExpiredReplayFacts(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s := NewMemAt(clk.now)
	m := s.b.(*memBackend)
	ctx := context.Background()
	for _, sip := range []string{"a", "b", "c"} {
		s.SetOnline(ctx, "t1", sip, "gw-a")
		s.SetResume(ctx, "t1", sip, "gw-a", Resume{Room: "r"}, time.Minute)
		s.SetWrapUp(ctx, "t1", sip, "call-"+sip, clk.now().Add(time.Minute), false, time.Minute)
	}
	clk.add(2*TTL + 2*time.Minute)
	s.SetOnline(ctx, "t2", "fresh", "gw-a") // any write sweeps
	if n := m.size(); n != 2 {              // fresh's online key and t2's online set
		t.Errorf("in-process store holds %d keys after expiry, want 2", n)
	}
}
