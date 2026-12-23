package signaling

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock"
	"github.com/shridarpatil/tring/internal/brain"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/routing"
)

const gwA, gwB = "gw-a", "gw-b"

// countingAvailability is the backend's Away flag: it answers every lookup
// with available (or err) and counts the lookups.
type countingAvailability struct {
	available bool
	err       error
	n         atomic.Int32
}

func (c *countingAvailability) AgentAvailable(context.Context, uuid.UUID, string) (bool, error) {
	c.n.Add(1)
	return c.available, c.err
}

// sharedEnv is two gateways, A and B, on one presence store and one
// reservations store, as two gateway processes share Redis.
type sharedEnv struct {
	t      *testing.T
	a, b   *Server
	store  *presence.Store
	avail  *countingAvailability
	tenant string
}

func twoServers(t *testing.T) *sharedEnv {
	return twoServersOn(t, presence.NewMem(), &countingAvailability{available: true})
}

func twoServersOn(t *testing.T, store *presence.Store, avail *countingAvailability) *sharedEnv {
	t.Helper()
	res := routing.NewMemReservations()
	gateway := func(holder string) *Server {
		sf, err := sfu.New(sfu.Config{})
		if err != nil {
			t.Fatalf("sfu.New: %v", err)
		}
		// The agents' presence sockets are served by a holder that does not
		// read the Away flag itself, as when it runs in another process: the
		// flag reaches the rings only through the cache and avail, which the
		// tests count.
		bus := events.NewLocal()
		t.Cleanup(bus.Close)
		agents := agentsock.New(agentsock.Config{Presence: store, HolderID: holder, Bus: bus})
		s := New(Config{SFU: sf, Presence: store, HolderID: holder, Availability: avail, Bus: bus})
		setAgents(s, agents)
		wireBus(bus, s)
		s.reservations = res
		s.router = routing.NewRouter(routing.NewMemQueue(), res, routing.NewMemRR(), store, nil, nil, s.log)
		s.agentRouter = brain.NewAgentRouter(nil, s.router, s, nil, s.log)
		return s
	}
	return &sharedEnv{t: t, a: gateway(gwA), b: gateway(gwB), store: store, avail: avail, tenant: uuid.NewString()}
}

// agentOnA gives sip a presence socket on A's holder (which writes the online
// fact for it), and returns what the holder sends on that socket.
func (e *sharedEnv) agentOnA(sip string) *fakeConn {
	e.t.Helper()
	return serveSocket(e.t, agentsOf(e.a), e.tenant, sip)
}

// ring runs one ring attempt on A the way the router does, and returns the
// candidates A offered the router. The attempt pops the given sips directly,
// so pop's own check is exercised whatever the candidates were.
func (e *sharedEnv) ring(target ivrdrive.Target, ringAll bool, sips ...string) []string {
	e.t.Helper()
	ctx := context.Background()
	var members func(context.Context) []string
	if !ringAll {
		members = func(context.Context) []string { return sips }
	}
	cands, eff, cleanup := e.a.Prepare(ctx, e.tenant+"/call-"+uuid.NewString(), target, ringAll, members, "ring_all", "")
	defer cleanup()
	got := cands(ctx)
	if _, err := eff.Ring(ctx, sips, 5*time.Millisecond); err != nil {
		e.t.Fatalf("ring: %v", err)
	}
	return got
}

// legOnB gives sip a call leg on B, as answering a ring there does.
func (e *sharedEnv) legOnB(sip string) *room.Participant {
	e.t.Helper()
	p, err := e.b.rooms.Join(room.RoomID(e.tenant+"/call-"+uuid.NewString()), sip)
	if err != nil {
		e.t.Fatalf("join: %v", err)
	}
	e.b.holdAgentLeg(p, e.tenant, sip, nil, "")
	return p
}

// notRung fails the test if any ring on A reached sip's socket.
func notRung(t *testing.T, sip string, f *fakeConn, cands []string) {
	t.Helper()
	for _, c := range cands {
		if c == sip {
			t.Fatalf("%s offered as a candidate: %v", sip, cands)
		}
	}
	if f.saw(msgIncoming) {
		t.Fatalf("%s was sent incoming", sip)
	}
}

func rung(t *testing.T, sip string, f *fakeConn, cands []string) {
	t.Helper()
	if len(cands) != 1 || cands[0] != sip {
		t.Fatalf("candidates = %v, want [%s]", cands, sip)
	}
	if !f.saw(msgIncoming) {
		t.Fatalf("%s was not sent incoming", sip)
	}
}

func TestAgentOnCallElsewhereIsNotRung(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice := e.agentOnA("alice")
	leg := e.legOnB("alice")

	notRung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{AgentSIP: "alice"}, false, "alice"))
	if e.a.targetReachable(context.Background(), e.tenant, "alice", "") {
		t.Fatal("transfer target reachable while on a call on B")
	}

	e.b.releaseAgentLeg(leg.ID())
	if !e.a.targetReachable(context.Background(), e.tenant, "alice", "") {
		t.Fatal("transfer target unreachable once B's leg ended")
	}
	rung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
}

func TestAgentInWrapUpElsewhereIsNotRung(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice := e.agentOnA("alice")
	call := uuid.NewString()
	e.store.SetWrapUp(context.Background(), e.tenant, "alice", call, time.Now().Add(time.Minute), false, time.Minute) // B's wrap-up

	notRung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
	if e.a.targetReachable(context.Background(), e.tenant, "alice", "") {
		t.Fatal("transfer target reachable while wrapping up on B")
	}
	e.store.ClearWrapUp(context.Background(), e.tenant, "alice", call)
	rung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
}

// A socket still in A's map whose online fact is gone (a ghost agent) is not
// rung: the fact, not the map, says whether the agent is there.
func TestAgentWhoseOnlineFactIsGoneIsNotRung(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice := e.agentOnA("alice")
	e.store.ClearOnline(context.Background(), e.tenant, "alice", gwA)

	notRung(t, "alice", alice, e.ring(ivrdrive.Target{}, true, "alice"))
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{AgentSIP: "alice"}, false, "alice"))
}

func TestAwayAgentNotRungWhenCacheIsEmpty(t *testing.T) {
	t.Parallel()
	e := twoServersOn(t, presence.NewMem(), &countingAvailability{available: false})
	alice := e.agentOnA("alice")

	notRung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
	if e.avail.n.Load() == 0 {
		t.Fatal("the backend's Away flag was never read")
	}
	if e.a.targetReachable(context.Background(), e.tenant, "alice", "") {
		t.Fatal("Away transfer target reachable")
	}
}

func TestAvailabilityLookupFailureMeansNotRung(t *testing.T) {
	t.Parallel()
	e := twoServersOn(t, presence.NewMem(), &countingAvailability{err: errors.New("database down")})
	alice := e.agentOnA("alice")

	notRung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{}, true, "alice"))
}

func TestRingAllUsesSharedFacts(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice, bob, carol := e.agentOnA("alice"), e.agentOnA("bob"), e.agentOnA("carol")
	e.legOnB("alice")
	e.store.SetAvailability(context.Background(), e.tenant, "bob", false) // Away

	cands := e.ring(ivrdrive.Target{}, true, "alice", "bob", "carol")
	notRung(t, "alice", alice, cands)
	notRung(t, "bob", bob, cands)
	rung(t, "carol", carol, cands)
}

// waitOnline waits until the store has the harness agent online: ready is
// sent before that write lands.
func waitOnline(t *testing.T, s *Server, tenant, sip string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !s.cfg.Presence.IsOnline(context.Background(), tenant, sip) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never online", sip)
		}
		time.Sleep(time.Millisecond)
	}
}

// markOnline writes the online fact a presence socket on s writes, and the
// cached available flag the api writes.
func markOnline(s *Server, tenant, sip string) {
	s.cfg.Presence.SetOnline(context.Background(), tenant, sip, s.cfg.HolderID)
	s.cfg.Presence.SetAvailability(context.Background(), tenant, sip, true)
}

// waitRingable waits until a ring on s would reach sip.
func waitRingable(t *testing.T, s *Server, tenant, sip string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !s.ringable(context.Background(), tenant, []string{sip})[sip] {
		if time.Now().After(deadline) {
			t.Fatalf("%s never ringable", sip)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestClickToCallRefusesAgentBusyElsewhere(t *testing.T) {
	t.Parallel()
	h := newCallHarness(t)
	tenant := h.tenant.String()
	waitOnline(t, h.srv, tenant, "alice")
	h.srv.cfg.Presence.SetOnCall(context.Background(), tenant, "alice", gwB)

	_, err := h.srv.Call(context.Background(), h.tenant, CallRequest{AgentSIP: "alice", To: "09812345678"})
	if !errors.Is(err, errAgentBusy) {
		t.Fatalf("err = %v, want %v", err, errAgentBusy)
	}
	if got := h.cl.snapshot(); len(got) != 0 {
		t.Fatalf("a call row was opened for a busy agent: %v", got)
	}
}

// An Away agent may still place their own call: click-to-call reads the facts
// alone, not the Away flag.
func TestClickToCallAllowsAwayAgent(t *testing.T) {
	t.Parallel()
	h := newCallHarness(t, connectLeg{err: errors.New("480 Temporarily Unavailable")})
	tenant := h.tenant.String()
	waitOnline(t, h.srv, tenant, "alice")
	h.srv.cfg.Presence.SetAvailability(context.Background(), tenant, "alice", false)

	h.call()
	h.answer()
	if got := waitEnd(t, h.cl); got != "failed:client_not_answered" {
		t.Fatalf("settled %q, want failed:client_not_answered", got)
	}
}

// failingReads is a store every read of which fails, as a Redis that is down.
type failingReads struct{}

func (failingReads) Ringable(context.Context, string, []string) (map[string]bool, bool) {
	return nil, false
}

func (failingReads) CachedAvailabilityMany(context.Context, string, []string) (map[string]bool, map[string]bool, bool) {
	return nil, nil, false
}

func (failingReads) OnlineAgents(context.Context, string) ([]string, bool) { return nil, false }

func (failingReads) IsOnline(context.Context, string, string) bool { return false }

func TestStoreUnavailableRingsNobody(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice := e.agentOnA("alice")
	e.a.reads = failingReads{}

	t0 := time.Now()
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{}, true, "alice"))
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{AgentSIP: "alice"}, false, "alice"))
	if e.a.targetReachable(context.Background(), e.tenant, "alice", "") {
		t.Fatal("transfer target reachable with the store down")
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("ring attempts with the store down took %v", d)
	}
}

// slowReads holds every Ringable read until release is closed (or its context
// ends), as a Redis under load does, and closes entered on the first one.
type slowReads struct {
	*presence.Store
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (r *slowReads) Ringable(ctx context.Context, tenant string, sips []string) (map[string]bool, bool) {
	r.once.Do(func() { close(r.entered) })
	select {
	case <-r.release:
	case <-ctx.Done():
		return nil, false
	}
	return r.Store.Ringable(ctx, tenant, sips)
}

// A ring waiting on a slow store holds no lock other work needs: an agent
// registers on the same gateway while the ring's read is still waiting. The
// read is held until the registration is done, so the order is checked, not a
// time a loaded runner might miss.
func TestSlowStoreDoesNotHoldTheServerLock(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	e.agentOnA("alice")
	slow := &slowReads{Store: e.store, entered: make(chan struct{}), release: make(chan struct{})}
	e.a.reads = slow
	e.a.ringTimeout = time.Minute // only the release ends the read

	ringDone := make(chan struct{})
	go func() {
		defer close(ringDone)
		e.ring(ivrdrive.Target{}, true, "alice")
	}()
	select {
	case <-slow.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the ring never read the store")
	}

	srv, cli := net.Pipe()
	t.Cleanup(func() { _ = cli.Close() })
	go agentsOf(e.a).Serve(srv, uuid.MustParse(e.tenant), "bob", "", false)
	if m := readMsg(t, cli); m.Type != msgReady {
		t.Fatalf("first message = %+v, want ready", m)
	}
	select {
	case <-ringDone:
		t.Fatal("the ring finished before its read was released")
	default:
	}
	close(slow.release)
	<-ringDone
}

// The on-call fact follows the legs this gateway holds: written with the
// first, kept while one is left, cleared with the last.
func TestOnCallFollowsLegs(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	rec := &factRecorder{Store: e.store}
	e.a.facts = rec
	e.agentOnA("alice")
	join := func() *room.Participant {
		p, err := e.a.rooms.Join(room.RoomID(e.tenant+"/call-"+uuid.NewString()), "alice")
		if err != nil {
			t.Fatalf("join: %v", err)
		}
		e.a.holdAgentLeg(p, e.tenant, "alice", nil, "")
		return p
	}
	status := func() string { return e.store.Status(context.Background(), e.tenant, "alice") }

	p1, p2 := join(), join()
	sets := 0
	for _, w := range rec.log() {
		if w.op == "SetOnCall" {
			sets++
		}
	}
	if sets != 1 {
		t.Fatalf("SetOnCall written %d times for two legs, want 1", sets)
	}
	e.a.releaseAgentLeg(p1.ID())
	if got := status(); got != presence.StatusOnCall {
		t.Fatalf("one of two legs ended: status %q, want on_call", got)
	}
	e.a.releaseAgentLeg(p2.ID())
	if got := status(); got != presence.StatusOnline {
		t.Fatalf("both legs ended: status %q, want online", got)
	}
	if e.a.agentOnCall(e.tenant, "alice") {
		t.Fatal("A still counts a leg for alice")
	}
}

// testClock is a settable clock for a presence store.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// A gateway that dies mid-call stops refreshing its on-call entry: once that
// lapses, the agent is rung again elsewhere.
func TestDeadGatewaysOnCallExpires(t *testing.T) {
	t.Parallel()
	clk := &testClock{t: time.Now()}
	e := twoServersOn(t, presence.NewMemAt(clk.now), &countingAvailability{available: true})
	alice := e.agentOnA("alice")
	e.store.SetOnCall(context.Background(), e.tenant, "alice", gwB) // and B dies
	notRung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))

	clk.advance(presence.TTL + time.Second)
	e.store.SetOnline(context.Background(), e.tenant, "alice", gwA) // A's refresh tick
	rung(t, "alice", alice, e.ring(ivrdrive.Target{Team: "sales"}, false, "alice"))
}

// A leg whose wrap-up is still being decided keeps the agent on a call: their
// other leg ending meanwhile must not free them before the wrap-up starts.
func TestPendingWrapUpKeepsAgentOnCall(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	gate := make(chan struct{})
	e.wl.wmu.Lock()
	e.wl.gate = gate // hold the wrap-up settings lookup
	e.wl.wmu.Unlock()

	answered, _ := e.answeredCall()
	other := e.join()
	e.s.releaseAgentLeg(answered.ID()) // deciding: waits on the gate
	e.s.releaseAgentLeg(other.ID())
	if got := e.status(); got != presence.StatusOnCall {
		t.Fatalf("one leg ended, the other's wrap-up pending: status %q, want on_call", got)
	}
	close(gate)
	e.waitFor(ps, msgWrapUp)
	if got := e.status(); got != presence.StatusWrapUp {
		t.Fatalf("after the wrap-up started: status %q, want wrap_up", got)
	}
}

// droppingFacts is a store that loses one kind of write, as a timed-out
// Redis write does: the fact is missing until the next refresh.
type droppingFacts struct {
	*presence.Store
	dropOnCall, dropWrapUp bool
}

func (d *droppingFacts) SetOnCall(ctx context.Context, tenant, sip, holder string) {
	if !d.dropOnCall {
		d.Store.SetOnCall(ctx, tenant, sip, holder)
	}
}

func (d *droppingFacts) SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) {
	if !d.dropWrapUp {
		d.Store.SetWrapUp(ctx, tenant, sip, callID, endsAt, require, ttl)
	}
}

// notRungHere checks that the shared facts call sip free (the write was
// lost) and yet no ring or transfer on A reaches them: A knows they are busy.
func (e *sharedEnv) notRungHere(sip string, f *fakeConn) {
	e.t.Helper()
	if !e.store.Available(context.Background(), e.tenant, sip) {
		e.t.Fatalf("the store has %s busy: the write was not lost", sip)
	}
	notRung(e.t, sip, f, e.ring(ivrdrive.Target{Team: "sales"}, false, sip))
	notRung(e.t, sip, f, e.ring(ivrdrive.Target{}, true, sip))
	if e.a.targetReachable(context.Background(), e.tenant, sip, "") {
		e.t.Fatalf("transfer target %s reachable while busy here", sip)
	}
}

func TestLostOnCallWriteStillNotRungHere(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice := e.agentOnA("alice")
	e.a.facts = &droppingFacts{Store: e.store, dropOnCall: true}
	p, err := e.a.rooms.Join(room.RoomID(e.tenant+"/call-"+uuid.NewString()), "alice")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	e.a.holdAgentLeg(p, e.tenant, "alice", nil, "")
	e.notRungHere("alice", alice)
}

func TestLostWrapUpWriteStillNotRungHere(t *testing.T) {
	t.Parallel()
	e := twoServers(t)
	alice := e.agentOnA("alice")
	e.a.facts = &droppingFacts{Store: e.store, dropWrapUp: true}
	wl := newWrapCallLog(map[string]int{"": 60}, false)
	e.a.cfg.Calls = wl
	rid := room.RoomID(e.tenant + "/call-" + uuid.NewString())
	p, err := e.a.rooms.Join(rid, "alice")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	e.a.holdAgentLeg(p, e.tenant, "alice", nil, "")
	wl.open(string(rid))
	e.a.markLegsConnected(rid)
	e.a.releaseAgentLeg(p.ID())
	deadline := time.Now().Add(2 * time.Second)
	for !alice.saw(msgWrapUp) {
		if time.Now().After(deadline) {
			t.Fatal("no wrap-up started")
		}
		time.Sleep(time.Millisecond)
	}
	e.notRungHere("alice", alice)
}

// Click-to-call checks this gateway's own legs as well as the facts.
func TestClickToCallRefusesAgentBusyHereWithLostWrite(t *testing.T) {
	t.Parallel()
	h := newCallHarness(t)
	tenant := h.tenant.String()
	waitOnline(t, h.srv, tenant, "alice")
	h.srv.facts = &droppingFacts{Store: h.srv.cfg.Presence, dropOnCall: true}
	p, err := h.srv.rooms.Join(room.RoomID(tenant+"/call-"+uuid.NewString()), "alice")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	h.srv.holdAgentLeg(p, tenant, "alice", nil, "")
	if !h.srv.cfg.Presence.Available(context.Background(), tenant, "alice") {
		t.Fatal("the store has alice busy: the write was not lost")
	}
	if _, err := h.srv.Call(context.Background(), h.tenant, CallRequest{AgentSIP: "alice", To: "09812345678"}); !errors.Is(err, errAgentBusy) {
		t.Fatalf("err = %v, want %v", err, errAgentBusy)
	}
}
