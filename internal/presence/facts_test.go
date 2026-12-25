package presence

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/cache"
)

// testOnCallTTL is short so the Redis run can wait out an expiry in real time.
const testOnCallTTL = 400 * time.Millisecond

// factsEnv is one store under test plus a way to move its clock forward.
type factsEnv struct {
	s       *Store
	tenant  string
	advance func(time.Duration) // fake clock on the in-process store, a sleep on Redis
	mem     *memBackend         // nil on Redis
}

// fakeClock is the in-process store's injectable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// eachStore runs fn against the in-process store and, when TRING_TEST_REDIS is
// set, against Redis: both must give the same answers.
func eachStore(t *testing.T, fn func(t *testing.T, e *factsEnv)) {
	t.Helper()
	t.Run("mem", func(t *testing.T) {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		s := NewMemAt(clk.now)
		s.onCallTTL = testOnCallTTL
		fn(t, &factsEnv{s: s, tenant: "t1", advance: clk.add, mem: s.b.(*memBackend)})
	})
	t.Run("redis", func(t *testing.T) {
		addr := os.Getenv("TRING_TEST_REDIS")
		if addr == "" {
			t.Skip("TRING_TEST_REDIS not set")
		}
		c, err := cache.New(addr, os.Getenv("TRING_TEST_REDIS_PASSWORD"))
		if err != nil || c == nil {
			t.Skipf("redis not reachable at %s: %v", addr, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		s := New(c)
		s.onCallTTL = testOnCallTTL
		fn(t, &factsEnv{s: s, tenant: "test-" + uuid.NewString(), advance: time.Sleep})
	})
}

func TestRingableTruthTable(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		want := map[string]bool{}
		var sips []string
		for i := 0; i < 8; i++ {
			online, onCall, wrapUp := i&1 != 0, i&2 != 0, i&4 != 0
			sip := fmt.Sprintf("a%d", i)
			sips = append(sips, sip)
			if online {
				e.s.SetOnline(ctx, e.tenant, sip, "gw-a")
			}
			if onCall {
				e.s.SetOnCall(ctx, e.tenant, sip, "gw-a")
			}
			if wrapUp {
				e.s.SetWrapUp(ctx, e.tenant, sip, "call-1", time.Time{}, false, time.Minute)
			}
			want[sip] = online && !onCall && !wrapUp
		}
		t.Cleanup(func() { forgetAll(e, sips) })
		got, ok := e.s.Ringable(ctx, e.tenant, sips)
		if !ok {
			t.Fatal("Ringable ok=false")
		}
		for _, sip := range sips {
			if got[sip] != want[sip] {
				t.Errorf("%s: ringable %v, want %v", sip, got[sip], want[sip])
			}
		}
	})
}

func TestOnCallOnlyWriterClears(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
		// Another holder's entry left alone is not a failure: a caller
		// retrying until success must not retry it forever.
		if err := e.s.ClearOnCall(ctx, e.tenant, "1001", "gw-b"); err != nil {
			t.Fatalf("ClearOnCall of an absent entry = %v, want nil", err)
		}
		wantFacts(t, e, "1001", StatusOnCall)
		if err := e.s.ClearOnCall(ctx, e.tenant, "1001", "gw-a"); err != nil {
			t.Fatalf("ClearOnCall = %v, want nil", err)
		}
		wantFacts(t, e, "1001", StatusOnline)
	})
}

func TestOnCallTwoHoldersBothCount(t *testing.T) {
	for _, order := range [][2]string{{"gw-a", "gw-b"}, {"gw-b", "gw-a"}} {
		t.Run(order[0]+"-first", func(t *testing.T) {
			eachStore(t, func(t *testing.T, e *factsEnv) {
				ctx := context.Background()
				t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
				e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
				e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
				e.s.SetOnCall(ctx, e.tenant, "1001", "gw-b")
				wantFacts(t, e, "1001", StatusOnCall)
				e.s.ClearOnCall(ctx, e.tenant, "1001", order[0])
				wantFacts(t, e, "1001", StatusOnCall)
				e.s.ClearOnCall(ctx, e.tenant, "1001", order[1])
				wantFacts(t, e, "1001", StatusOnline)
			})
		})
	}
}

func TestOnCallDeadHolderExpiresAlone(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-b")
		step := testOnCallTTL * 6 / 10
		e.advance(step)
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-b") // only B is alive to refresh
		e.advance(step)                              // A's entry is past its TTL now
		wantFacts(t, e, "1001", StatusOnCall)
		e.s.ClearOnCall(ctx, e.tenant, "1001", "gw-b")
		wantFacts(t, e, "1001", StatusOnline)
	})
}

func TestOnCallExpiresWithoutRefresh(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
		e.advance(testOnCallTTL * 12 / 10)
		wantFacts(t, e, "1001", StatusOnline)
	})
}

func TestOnCallRefreshKeepsIt(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
		for i := 0; i < 3; i++ {
			e.advance(testOnCallTTL * 6 / 10)
			e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
		}
		wantFacts(t, e, "1001", StatusOnCall)
	})
}

func TestOnlineNewestHolderWins(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-b")
		if err := e.s.ClearOnline(ctx, e.tenant, "1001", "gw-a"); err != nil {
			t.Fatalf("ClearOnline of another holder's fact = %v, want nil", err)
		}
		wantFacts(t, e, "1001", StatusOnline)
		e.s.ClearOnline(ctx, e.tenant, "1001", "gw-b")
		wantFacts(t, e, "1001", StatusOffline)
	})
}

func TestWrapUpClearedOnlyForItsCall(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", time.Time{}, false, time.Minute)
		if cleared, err := e.s.ClearWrapUp(ctx, e.tenant, "1001", "call-2"); err != nil || cleared {
			t.Fatalf("ClearWrapUp of another call's wrap-up = %v, %v; want not cleared, nil", cleared, err)
		}
		wantFacts(t, e, "1001", StatusWrapUp)

		// A newer call's wrap-up replaces the first; the first's clear is stale.
		wrapTTL := 400 * time.Millisecond
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-2", time.Time{}, false, wrapTTL)
		if cleared, _ := e.s.ClearWrapUp(ctx, e.tenant, "1001", "call-1"); cleared {
			t.Fatal("a stale clear reported clearing the newer wrap-up")
		}
		wantFacts(t, e, "1001", StatusWrapUp)

		e.advance(wrapTTL * 12 / 10)
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a") // keep the online key fresh on Redis
		wantFacts(t, e, "1001", StatusOnline)
	})
}

func TestFactsPrecedence(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		sips := []string{"offline", "oncall", "wrapup", "online"}
		t.Cleanup(func() { forgetAll(e, sips) })

		// On a call beats everything, even with no online key: a call leg
		// is busy whether or not the presence socket is up.
		e.s.SetOnCall(ctx, e.tenant, "offline", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "offline", "call-1", time.Time{}, false, time.Minute)
		wantFacts(t, e, "offline", StatusOnCall)
		// Without the call, no online key is offline, wrap-up or not.
		e.s.ClearOnCall(ctx, e.tenant, "offline", "gw-a")
		wantFacts(t, e, "offline", StatusOffline)

		// On a call beats wrap-up.
		e.s.SetOnline(ctx, e.tenant, "oncall", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "oncall", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "oncall", "call-1", time.Time{}, false, time.Minute)
		wantFacts(t, e, "oncall", StatusOnCall)

		e.s.SetOnline(ctx, e.tenant, "wrapup", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "wrapup", "call-1", time.Time{}, false, time.Minute)
		wantFacts(t, e, "wrapup", StatusWrapUp)

		e.s.SetOnline(ctx, e.tenant, "online", "gw-a")
		wantFacts(t, e, "online", StatusOnline)
	})
}

func TestRingableManyAgentsOneRoundTrip(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		var sips []string
		want := map[string]bool{}
		for i := 0; i < 50; i++ {
			sip := fmt.Sprintf("agent-%02d", i)
			sips = append(sips, sip)
			online := i%5 != 0
			if online {
				e.s.SetOnline(ctx, e.tenant, sip, "gw-a")
			}
			switch i % 3 {
			case 1:
				e.s.SetOnCall(ctx, e.tenant, sip, "gw-b")
			case 2:
				if i%2 == 0 {
					e.s.SetWrapUp(ctx, e.tenant, sip, "call-"+sip, time.Time{}, false, time.Minute)
				}
			}
			want[sip] = online && i%3 != 1 && !(i%3 == 2 && i%2 == 0)
		}
		t.Cleanup(func() { forgetAll(e, sips) })

		var before memCounts
		if e.mem != nil {
			before = e.mem.counts()
		}
		got, ok := e.s.Ringable(ctx, e.tenant, sips)
		if !ok {
			t.Fatal("Ringable ok=false")
		}
		if e.mem != nil {
			after := e.mem.counts()
			if after.probes-before.probes != 1 || after.reads != before.reads {
				t.Errorf("Ringable made %d batched reads and %d other reads, want 1 and 0",
					after.probes-before.probes, after.reads-before.reads)
			}
		}
		if len(got) != len(sips) {
			t.Errorf("Ringable returned %d agents, want %d", len(got), len(sips))
		}
		for _, sip := range sips {
			if got[sip] != want[sip] {
				t.Errorf("%s: ringable %v, want %v", sip, got[sip], want[sip])
			}
		}
	})
}

func TestDisabledStore(t *testing.T) {
	ctx := context.Background()
	for name, s := range map[string]*Store{"nil store": nil, "nil cache": New(nil)} {
		t.Run(name, func(t *testing.T) {
			s.SetOnline(ctx, "t1", "1001", "gw-a")
			s.SetOnCall(ctx, "t1", "1001", "gw-a")
			s.SetWrapUp(ctx, "t1", "1001", "call-1", time.Time{}, false, time.Minute)
			// Nothing to clear is not a failure: no retry for a store that
			// is off.
			_, clearWrapErr := s.ClearWrapUp(ctx, "t1", "1001", "call-1")
			for name, err := range map[string]error{
				"ClearOnline": s.ClearOnline(ctx, "t1", "1001", "gw-a"),
				"ClearOnCall": s.ClearOnCall(ctx, "t1", "1001", "gw-a"),
				"ClearWrapUp": clearWrapErr,
			} {
				if err != nil {
					t.Errorf("%s on a disabled store = %v, want nil", name, err)
				}
			}
			if m, ok := s.Ringable(ctx, "t1", []string{"1001"}); ok || m["1001"] {
				t.Errorf("Ringable = %v, %v; want ok=false", m, ok)
			}
			if got := s.Facts(ctx, "t1", "1001"); got != StatusOffline {
				t.Errorf("Facts = %q, want offline", got)
			}
			if _, _, ok := s.CachedAvailabilityMany(ctx, "t1", []string{"1001"}); ok {
				t.Error("CachedAvailabilityMany ok=true on a disabled store")
			}
			s.Forget(ctx, "t1", "1001")
		})
	}
	if !NewMem().Enabled() {
		t.Error("NewMem must be enabled")
	}
}

func TestCachedAvailabilityMany(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		sips := []string{"here", "away", "unknown"}
		t.Cleanup(func() { forgetAll(e, sips) })
		e.s.SetAvailability(ctx, e.tenant, "here", true)
		e.s.SetAvailability(ctx, e.tenant, "away", false)
		avail, known, ok := e.s.CachedAvailabilityMany(ctx, e.tenant, sips)
		if !ok {
			t.Fatal("CachedAvailabilityMany ok=false")
		}
		if !known["here"] || !avail["here"] {
			t.Errorf("here: known %v avail %v, want true true", known["here"], avail["here"])
		}
		if !known["away"] || avail["away"] {
			t.Errorf("away: known %v avail %v, want true false", known["away"], avail["away"])
		}
		if known["unknown"] || avail["unknown"] {
			t.Errorf("unknown: known %v avail %v, want false false", known["unknown"], avail["unknown"])
		}
	})
}

func TestForgetRemovesFacts(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		e.s.SetOnCall(ctx, e.tenant, "1001", "gw-a")
		e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", time.Time{}, false, time.Minute)
		e.s.Forget(ctx, e.tenant, "1001")
		wantFacts(t, e, "1001", StatusOffline)
		// Online again under the same name: nothing of the old agent remains.
		e.s.SetOnline(ctx, e.tenant, "1001", "gw-a")
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		wantFacts(t, e, "1001", StatusOnline)
	})
}

// The in-process store backs a gateway without Redis for its whole life, so
// expired entries must be dropped rather than pile up.
func TestMemDropsExpired(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s := NewMemAt(clk.now)
	m := s.b.(*memBackend)
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		sip := fmt.Sprintf("a%d", i)
		s.SetOnline(ctx, "t1", sip, "gw-a")
		s.SetOnCall(ctx, "t1", sip, "gw-a")
		s.SetWrapUp(ctx, "t1", sip, "call", time.Time{}, false, time.Minute)
	}
	clk.add(2*time.Minute + time.Second)
	s.SetOnline(ctx, "t1", "fresh", "gw-a") // any write sweeps
	if n := m.size(); n != 2 {              // fresh's online key and the tenant's online set
		t.Errorf("in-process store holds %d keys after expiry, want 2", n)
	}
}

// The in-process store is shared by the gateway's goroutines.
func TestMemConcurrentUse(t *testing.T) {
	s := NewMem()
	ctx := context.Background()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			holder := fmt.Sprintf("gw-%d", g)
			for i := 0; i < 200; i++ {
				sip := fmt.Sprintf("a%d", i%10)
				s.SetOnline(ctx, "t1", sip, holder)
				s.SetOnCall(ctx, "t1", sip, holder)
				s.SetWrapUp(ctx, "t1", sip, holder, time.Time{}, false, time.Minute)
				s.SetResume(ctx, "t1", sip, holder, Resume{Room: "r"}, time.Minute)
				_, _ = s.Ringable(ctx, "t1", []string{sip, "a0"})
				_, _ = s.OnlineAgents(ctx, "t1")
				_, _ = s.ResumeFor(ctx, "t1", sip)
				_, _ = s.WrapUpFor(ctx, "t1", sip)
				s.ClearResume(ctx, "t1", sip, holder, "r")
				_ = s.Facts(ctx, "t1", sip)
				s.ClearOnCall(ctx, "t1", sip, holder)
				s.ClearWrapUp(ctx, "t1", sip, holder)
				s.ClearOnline(ctx, "t1", sip, holder)
			}
		}(g)
	}
	wg.Wait()
}

func TestFactKeysAreTenantScoped(t *testing.T) {
	if got := onlineKey("t1", "1001"); got != "presence:online:t1:1001" {
		t.Errorf("onlineKey = %q", got)
	}
	if got := onCallKey("t1", "1001"); got != "presence:oncall:t1:1001" {
		t.Errorf("onCallKey = %q", got)
	}
	if got := wrapUpKey("t1", "1001"); got != "presence:wrapup:t1:1001" {
		t.Errorf("wrapUpKey = %q", got)
	}
	if got := onlineSetKey("t1"); got != "presence:onlineset:t1" {
		t.Errorf("onlineSetKey = %q", got)
	}
	if got := resumeKey("t1", "1001"); got != "presence:resume:t1:1001" {
		t.Errorf("resumeKey = %q", got)
	}
	if got := wrapUpFormKey("t1", "1001", "call-1"); got != "presence:wrapupform:t1:1001:call-1" {
		t.Errorf("wrapUpFormKey = %q", got)
	}
}

func wantFacts(t *testing.T, e *factsEnv, sip, want string) {
	t.Helper()
	if got := e.s.Facts(context.Background(), e.tenant, sip); got != want {
		t.Errorf("%s: Facts = %q, want %q", sip, got, want)
	}
	got, ok := e.s.Ringable(context.Background(), e.tenant, []string{sip})
	if !ok {
		t.Fatalf("%s: Ringable ok=false", sip)
	}
	if got[sip] != (want == StatusOnline) {
		t.Errorf("%s: Ringable %v with Facts %q", sip, got[sip], want)
	}
}

func forgetAll(e *factsEnv, sips []string) {
	for _, sip := range sips {
		e.s.Forget(context.Background(), e.tenant, sip)
	}
}

// failingBackend is the in-process store with every compare-and-delete and
// set removal failing, as an unreachable Redis does.
type failingBackend struct{ *memBackend }

var errDown = errors.New("redis: connection refused")

func (failingBackend) compareDelete(context.Context, string, string) (bool, error) {
	return false, errDown
}

func (failingBackend) zrem(context.Context, string, string, int64) error { return errDown }

func (failingBackend) compareDeleteAndZRem(context.Context, string, string, string, string, int64) (bool, error) {
	return false, errDown
}

func (failingBackend) compareDeleteWith(context.Context, string, string, ...string) (bool, error) {
	return false, errDown
}

func (failingBackend) compareJSONDelete(context.Context, string, map[string]string) (bool, error) {
	return false, errDown
}

// A clear the store could not make reports it, so the gateway can retry it.
func TestClearsReportAStoreFailure(t *testing.T) {
	ctx := context.Background()
	s := &Store{b: failingBackend{newMemBackend(time.Now)}, now: time.Now, onCallTTL: TTL, onlineTTL: TTL}
	if err := s.ClearOnline(ctx, "t1", "1001", "gw-a"); !errors.Is(err, errDown) {
		t.Errorf("ClearOnline = %v, want the store's error", err)
	}
	if err := s.ClearOnCall(ctx, "t1", "1001", "gw-a"); !errors.Is(err, errDown) {
		t.Errorf("ClearOnCall = %v, want the store's error", err)
	}
	if _, err := s.ClearWrapUp(ctx, "t1", "1001", "call-1"); !errors.Is(err, errDown) {
		t.Errorf("ClearWrapUp = %v, want the store's error", err)
	}
	if err := s.ClearResume(ctx, "t1", "1001", "gw-a", "room-1"); !errors.Is(err, errDown) {
		t.Errorf("ClearResume = %v, want the store's error", err)
	}
}

func TestWrapUpCallTellsNoneFromUnknown(t *testing.T) {
	eachStore(t, func(t *testing.T, e *factsEnv) {
		ctx := context.Background()
		t.Cleanup(func() { forgetAll(e, []string{"1001"}) })
		if id, known := e.s.WrapUpCall(ctx, e.tenant, "1001"); !known || id != "" {
			t.Fatalf("no wrap-up: %q, known=%v; want \"\", true", id, known)
		}
		if err := e.s.SetWrapUp(ctx, e.tenant, "1001", "call-1", time.Time{}, false, time.Minute); err != nil {
			t.Fatal(err)
		}
		if id, known := e.s.WrapUpCall(ctx, e.tenant, "1001"); !known || id != "call-1" {
			t.Fatalf("in wrap-up: %q, known=%v; want call-1, true", id, known)
		}
	})
	if id, known := New(nil).WrapUpCall(context.Background(), "t1", "1001"); !known || id != "" {
		t.Fatalf("disabled store: %q, known=%v; want none, known", id, known)
	}
}

// Offline is "nobody to ring until they log in": no presence socket and no
// call leg. An agent on a call whose socket dropped is busy, not offline.
func TestOffline(t *testing.T) {
	ctx := context.Background()
	s := NewMem()
	if off, ok := s.Offline(ctx, "t", "alice"); !ok || !off {
		t.Fatalf("never seen: Offline = %v, %v; want true, true", off, ok)
	}
	s.SetOnline(ctx, "t", "alice", "h")
	if off, ok := s.Offline(ctx, "t", "alice"); !ok || off {
		t.Fatalf("online: Offline = %v, %v; want false, true", off, ok)
	}
	s.SetOnCall(ctx, "t", "bob", "gw")
	if off, ok := s.Offline(ctx, "t", "bob"); !ok || off {
		t.Fatalf("on a call with no socket: Offline = %v, %v; want false, true", off, ok)
	}
	var none *Store
	if _, ok := none.Offline(ctx, "t", "alice"); ok {
		t.Fatal("a disabled store must not answer")
	}
}
