package signaling

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/presence"
)

// factWrite is one presence fact write the server made, and whether the agent
// was ringable straight after it.
type factWrite struct {
	op       string
	ringable bool
}

// factRecorder wraps an in-process store and logs every fact write the
// server makes, in order, with the agent's ringability after each.
type factRecorder struct {
	*presence.Store
	mu     sync.Mutex
	writes []factWrite
}

func (r *factRecorder) record(ctx context.Context, op, tenant, sip string) {
	ringable, ok := r.Ringable(ctx, tenant, []string{sip})
	r.mu.Lock()
	r.writes = append(r.writes, factWrite{op: op, ringable: ok && ringable[sip]})
	r.mu.Unlock()
}

func (r *factRecorder) SetOnline(ctx context.Context, tenant, sip, holder string) {
	r.Store.SetOnline(ctx, tenant, sip, holder)
	r.record(ctx, "SetOnline", tenant, sip)
}

func (r *factRecorder) ClearOnline(ctx context.Context, tenant, sip, holder string) error {
	err := r.Store.ClearOnline(ctx, tenant, sip, holder)
	r.record(ctx, "ClearOnline", tenant, sip)
	return err
}

func (r *factRecorder) SetOnCall(ctx context.Context, tenant, sip, holder string) {
	r.Store.SetOnCall(ctx, tenant, sip, holder)
	r.record(ctx, "SetOnCall", tenant, sip)
}

func (r *factRecorder) ClearOnCall(ctx context.Context, tenant, sip, holder string) error {
	err := r.Store.ClearOnCall(ctx, tenant, sip, holder)
	r.record(ctx, "ClearOnCall", tenant, sip)
	return err
}

func (r *factRecorder) SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) {
	r.Store.SetWrapUp(ctx, tenant, sip, callID, endsAt, require, ttl)
	r.record(ctx, "SetWrapUp", tenant, sip)
}

func (r *factRecorder) ClearWrapUp(ctx context.Context, tenant, sip, callID string) error {
	err := r.Store.ClearWrapUp(ctx, tenant, sip, callID)
	r.record(ctx, "ClearWrapUp", tenant, sip)
	return err
}

func (r *factRecorder) log() []factWrite {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]factWrite(nil), r.writes...)
}

const factsHolder = "gw-facts-test"

// factsEnv is a server whose fact writes go through a recorder over an
// in-process store, with the agent "alice" in a fresh tenant.
type factsEnv struct {
	t      *testing.T
	s      *Server
	store  *presence.Store
	rec    *factRecorder
	wl     *wrapCallLog
	rooms  *room.Manager
	tenant string
}

func newFactsEnv(t *testing.T) *factsEnv {
	t.Helper()
	store := presence.NewMem()
	rec := &factRecorder{Store: store}
	wl := newWrapCallLog(map[string]int{"": 60}, false)
	s := &Server{
		cfg: Config{
			Presence: store, Calls: wl, HolderID: factsHolder,
			Availability: fakeAvailability{true},
		},
		agents:    map[string]map[string]*conn{},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
		facts:     rec,
	}
	bus := events.NewLocal()
	t.Cleanup(bus.Close)
	wire(bus, s)
	s.cfg.Bus = bus
	return &factsEnv{t: t, s: s, store: store, rec: rec, wl: wl, rooms: room.NewManager(room.Options{}), tenant: uuid.NewString()}
}

func (e *factsEnv) status() string {
	return e.store.Status(context.Background(), e.tenant, "alice")
}

// waitStatus polls the store until alice's derived status is want.
func (e *factsEnv) waitStatus(want string) {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for e.status() != want {
		if time.Now().After(deadline) {
			e.t.Fatalf("status = %q, want %q", e.status(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// presenceSocket is one of alice's presence sockets: the messages the server
// sent on it, and a channel closed when its handler returns.
type presenceSocket struct {
	cli  net.Conn
	msgs chan msg
	done chan struct{}
}

// register opens a presence socket for alice and reads it in the background,
// so the server's writes never block on the pipe.
func (e *factsEnv) register() *presenceSocket {
	e.t.Helper()
	srv, cli := net.Pipe()
	ps := &presenceSocket{cli: cli, msgs: make(chan msg, 32), done: make(chan struct{})}
	go func() { e.s.handleAgentPresence(&conn{Conn: srv}, e.tenant, "alice", false); close(ps.done) }()
	e.t.Cleanup(func() { _ = cli.Close() })
	go func() {
		for {
			data, err := wsutil.ReadServerText(cli)
			if err != nil {
				return
			}
			var m msg
			if json.Unmarshal(data, &m) == nil {
				select {
				case ps.msgs <- m:
				default:
				}
			}
		}
	}()
	e.waitFor(ps, msgReady)
	return ps
}

// waitFor reads ps until a message of type typ arrives.
func (e *factsEnv) waitFor(ps *presenceSocket, typ string) msg {
	e.t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case m := <-ps.msgs:
			if m.Type == typ {
				return m
			}
		case <-timeout:
			e.t.Fatalf("no %s message", typ)
		}
	}
}

func (e *factsEnv) close(ps *presenceSocket) {
	e.t.Helper()
	_ = ps.cli.Close()
	select {
	case <-ps.done:
	case <-time.After(2 * time.Second):
		e.t.Fatal("presence handler did not exit")
	}
}

// join gives alice a call leg in a fresh room, as answering a ring does.
func (e *factsEnv) join() *room.Participant {
	e.t.Helper()
	return e.joinAs("alice")
}

// joinAs gives sip a call leg in a fresh room.
func (e *factsEnv) joinAs(sip string) *room.Participant {
	e.t.Helper()
	p, err := e.rooms.Join(room.RoomID(e.tenant+"/call-"+uuid.NewString()), sip)
	if err != nil {
		e.t.Fatalf("join: %v", err)
	}
	e.s.holdAgentLeg(p, e.tenant, sip, nil, "")
	return p
}

// answeredCall is join for a call that connected and has a call row, so its
// end goes into wrap-up.
func (e *factsEnv) answeredCall() (*room.Participant, uuid.UUID) {
	p := e.join()
	id := e.wl.open(string(p.Room().ID()))
	e.s.markLegsConnected(p.Room().ID())
	return p, id
}

func TestRegisterSetsOnlineAndCloseClearsIt(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	e.close(ps)
	if got := e.status(); got != presence.StatusOffline {
		t.Fatalf("status after close = %q, want offline", got)
	}
}

func TestSupersededSocketDoesNotClearOnline(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	tab1 := e.register()
	e.waitStatus(presence.StatusOnline)
	tab2 := e.register()
	e.waitFor(tab1, msgSuperseded)
	e.close(tab1)
	if got := e.status(); got != presence.StatusOnline {
		t.Fatalf("status after the superseded tab closed = %q, want online", got)
	}
	e.close(tab2)
	if got := e.status(); got != presence.StatusOffline {
		t.Fatalf("status after the last tab closed = %q, want offline", got)
	}
}

func TestJoinSetsOnCallAndLeaveClearsIt(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	e.register()
	e.waitStatus(presence.StatusOnline)
	p := e.join()
	if got := e.status(); got != presence.StatusOnCall {
		t.Fatalf("status with a leg up = %q, want on_call", got)
	}
	e.s.releaseAgentLeg(p.ID())
	if got := e.status(); got != presence.StatusOnline {
		t.Fatalf("status after the leg ended = %q, want online", got)
	}
}

func TestTwoLegsOneAgentClearOnceBothEnd(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	e.register()
	e.waitStatus(presence.StatusOnline)
	p1, p2 := e.join(), e.join()
	e.s.releaseAgentLeg(p1.ID())
	if got := e.status(); got != presence.StatusOnCall {
		t.Fatalf("status with one of two legs left = %q, want on_call", got)
	}
	e.s.releaseAgentLeg(p2.ID())
	if got := e.status(); got != presence.StatusOnline {
		t.Fatalf("status after both legs ended = %q, want online", got)
	}
}

// The wrap-up fact must land before the on-call one is cleared: in between,
// another gateway reading the facts would see a free agent.
func TestWrapUpWrittenBeforeOnCallCleared(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	p, id := e.answeredCall()
	e.s.releaseAgentLeg(p.ID())
	e.waitFor(ps, msgWrapUp)
	if !e.s.endWrapUp(e.tenant, "alice", id, false) {
		t.Fatal("endWrapUp found no wrap-up")
	}

	writes := e.rec.log()
	idx := func(op string) int {
		for i, w := range writes {
			if w.op == op {
				return i
			}
		}
		t.Fatalf("no %s in %+v", op, writes)
		return -1
	}
	setOnCall, setWrap, clearOnCall, clearWrap := idx("SetOnCall"), idx("SetWrapUp"), idx("ClearOnCall"), idx("ClearWrapUp")
	if setWrap > clearOnCall {
		t.Fatalf("SetWrapUp (#%d) after ClearOnCall (#%d): %+v", setWrap, clearOnCall, writes)
	}
	for i := setOnCall; i < clearWrap; i++ {
		if writes[i].ringable {
			t.Fatalf("agent ringable after write #%d %s, before the wrap-up finished: %+v", i, writes[i].op, writes)
		}
	}
	if !writes[clearWrap].ringable {
		t.Fatalf("agent not ringable once the wrap-up finished: %+v", writes)
	}
}

func TestWrapUpSavedClearsIt(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	p, id := e.answeredCall()
	e.s.releaseAgentLeg(p.ID())
	e.waitFor(ps, msgWrapUp)
	e.s.endWrapUp(e.tenant, "alice", id, false)
	if !e.store.Available(context.Background(), e.tenant, "alice") {
		t.Fatalf("agent not ringable after saving the wrap-up (status %q)", e.status())
	}
}

func TestWrapUpTimeoutClearsIt(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	p := e.join()
	id := uuid.New()
	e.s.startWrapUp(p.ID(), agentLeg{tenant: e.tenant, sip: "alice", callID: id}, 50*time.Millisecond, false)
	e.waitFor(ps, msgWrapUpEnd)
	if !e.store.Available(context.Background(), e.tenant, "alice") {
		t.Fatalf("agent not ringable after the wrap-up timed out (status %q)", e.status())
	}
}

// A dropped write heals: the server's refresh re-asserts the on-call fact
// while the leg is up, so it outlives its TTL, and a removed entry comes back
// within one interval. Once the leg ends it is not brought back.
func TestOnCallRefreshedWhileOnCall(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	e.s.presenceRefresh = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.s.RunPresenceRefresh(ctx)
	e.register()
	e.waitStatus(presence.StatusOnline)
	p := e.join()

	e.store.ClearOnCall(context.Background(), e.tenant, "alice", factsHolder) // behind the server's back
	e.waitStatus(presence.StatusOnCall)

	e.s.releaseAgentLeg(p.ID())
	for range 5 {
		time.Sleep(e.s.presenceRefresh)
		if got := e.status(); got != presence.StatusOnline {
			t.Fatalf("status after the leg ended = %q, want online", got)
		}
	}
}

// The refresh re-asserts a running wrap-up too: deleted behind the server's
// back, it is back within one interval.
func TestWrapUpReassertedByRefresh(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	e.s.presenceRefresh = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.s.RunPresenceRefresh(ctx)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	p, id := e.answeredCall()
	e.s.releaseAgentLeg(p.ID())
	e.waitFor(ps, msgWrapUp)

	e.store.ClearWrapUp(context.Background(), e.tenant, "alice", id.String()) // behind the server's back
	e.waitStatus(presence.StatusWrapUp)

	e.s.endWrapUp(e.tenant, "alice", id, false)
	for range 5 {
		time.Sleep(e.s.presenceRefresh)
		if got := e.status(); got != presence.StatusOnline {
			t.Fatalf("status after the wrap-up ended = %q, want online", got)
		}
	}
}

// The api reads one status per agent; it is derived from the facts and moves
// through the same values as before.
func TestStatusDerivedForTheAPI(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	p, id := e.answeredCall()
	if got := e.status(); got != presence.StatusOnCall {
		t.Fatalf("on a call: status %q, want on_call", got)
	}
	e.s.releaseAgentLeg(p.ID())
	e.waitFor(ps, msgWrapUp)
	if got := e.status(); got != presence.StatusWrapUp {
		t.Fatalf("in wrap-up: status %q, want wrap_up", got)
	}
	e.s.endWrapUp(e.tenant, "alice", id, false)
	if got := e.status(); got != presence.StatusOnline {
		t.Fatalf("after wrap-up: status %q, want online", got)
	}
	e.close(ps)
	if got := e.status(); got != presence.StatusOffline {
		t.Fatalf("after close: status %q, want offline", got)
	}
}

// A call leg makes the agent busy with or without a presence socket: the api
// (rename guard, dashboard) reads on_call, and offline once the leg ends.
func TestStatusOnCallWithoutPresenceSocket(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	p := e.join()
	if got := e.status(); got != presence.StatusOnCall {
		t.Fatalf("leg up, no presence socket: status %q, want on_call", got)
	}
	e.s.releaseAgentLeg(p.ID())
	if got := e.status(); got != presence.StatusOffline {
		t.Fatalf("leg ended, no presence socket: status %q, want offline", got)
	}
}

// stallingFacts is a store whose writes for stalled agents block until their
// context ends, as a blackholed Redis does. It counts the writes that stalled
// and, when entered is set, closes it as the first one starts.
type stallingFacts struct {
	*presence.Store
	mu      sync.Mutex
	stalled map[string]bool // sip → writes block; "*" stalls every agent
	stalls  int
	entered chan struct{}
}

func (f *stallingFacts) stall(ctx context.Context, sip string) bool {
	f.mu.Lock()
	st := f.stalled[sip] || f.stalled["*"]
	if st {
		f.stalls++
		if f.entered != nil && f.stalls == 1 {
			close(f.entered)
		}
	}
	f.mu.Unlock()
	if st {
		<-ctx.Done()
	}
	return st
}

func (f *stallingFacts) stallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stalls
}

func (f *stallingFacts) set(sip string, on bool) {
	f.mu.Lock()
	f.stalled[sip] = on
	f.mu.Unlock()
}

func (f *stallingFacts) SetOnline(ctx context.Context, tenant, sip, holder string) {
	if !f.stall(ctx, sip) {
		f.Store.SetOnline(ctx, tenant, sip, holder)
	}
}

func (f *stallingFacts) ClearOnline(ctx context.Context, tenant, sip, holder string) error {
	if f.stall(ctx, sip) {
		return ctx.Err()
	}
	return f.Store.ClearOnline(ctx, tenant, sip, holder)
}

func (f *stallingFacts) SetOnCall(ctx context.Context, tenant, sip, holder string) {
	if !f.stall(ctx, sip) {
		f.Store.SetOnCall(ctx, tenant, sip, holder)
	}
}

func (f *stallingFacts) ClearOnCall(ctx context.Context, tenant, sip, holder string) error {
	if f.stall(ctx, sip) {
		return ctx.Err()
	}
	return f.Store.ClearOnCall(ctx, tenant, sip, holder)
}

func (f *stallingFacts) SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) {
	if !f.stall(ctx, sip) {
		f.Store.SetWrapUp(ctx, tenant, sip, callID, endsAt, require, ttl)
	}
}

func (f *stallingFacts) ClearWrapUp(ctx context.Context, tenant, sip, callID string) error {
	if f.stall(ctx, sip) {
		return ctx.Err()
	}
	return f.Store.ClearWrapUp(ctx, tenant, sip, callID)
}

// otherStripe returns a sip whose fact lock differs from sip's.
func otherStripe(s *Server, tenant, sip string) string {
	for i := 0; ; i++ {
		o := "b" + uuid.NewString()[:8]
		if s.factLock(tenant+"|"+o) != s.factLock(tenant+"|"+sip) {
			return o
		}
	}
}

// A stalled store write costs its own call path one fact timeout, and an
// agent on another lock stripe is not held up meanwhile: bob's leg starts and
// is written while alice's write is still stalled. Checked by order, with a
// generous timeout, not by milliseconds a loaded runner might miss.
func TestStalledFactWriteIsBounded(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	sf := &stallingFacts{Store: e.store, stalled: map[string]bool{"alice": true}, entered: make(chan struct{})}
	e.s.facts = sf
	e.s.factTimeout = time.Second
	bob := otherStripe(e.s, e.tenant, "alice")

	aliceDone := make(chan struct{})
	go func() {
		defer close(aliceDone)
		e.joinAs("alice")
	}()
	select {
	case <-sf.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("alice's write never started")
	}
	e.joinAs(bob)
	select {
	case <-aliceDone:
		t.Fatal("alice's stalled write returned before bob's leg start finished")
	default:
	}
	if got := e.store.Status(context.Background(), e.tenant, bob); got != presence.StatusOnCall {
		t.Fatalf("bob status %q, want on_call", got)
	}
	select {
	case <-aliceDone: // bounded by the fact timeout, not the store
	case <-time.After(10 * time.Second):
		t.Fatal("alice's leg start never returned")
	}
}

// With the store stalled, a refresh pass gives up after its first timed-out
// write instead of spending a timeout on every agent.
func TestRefreshStopsOnStalledStore(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	sf := &stallingFacts{Store: e.store, stalled: map[string]bool{}}
	e.s.facts = sf
	e.s.factTimeout = 20 * time.Millisecond
	for i := range 20 {
		e.joinAs("agent" + string(rune('a'+i)))
	}
	sf.set("*", true)
	e.s.refreshFacts()
	if n := sf.stallCount(); n != 1 {
		t.Fatalf("refresh over 20 agents with a stalled store made %d stalled writes, want 1", n)
	}
}

// The old socket closes, and before its clear runs a new tab registers and
// sets online (same holder ID): the old socket's clear must not remove the
// new tab's online fact.
func TestOldSocketCloseKeepsNewTabOnline(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	gate, reached := make(chan struct{}), make(chan struct{})
	var once sync.Once // only the old socket's close waits
	e.s.onlineClearHook = func() { once.Do(func() { close(reached); <-gate }) }
	old := e.register()
	e.waitStatus(presence.StatusOnline)
	_ = old.cli.Close()
	<-reached // the old socket has left the registry and is about to clear
	e.register()
	e.waitStatus(presence.StatusOnline)
	close(gate)
	select {
	case <-old.done:
	case <-time.After(2 * time.Second):
		t.Fatal("old presence handler did not exit")
	}
	if got := e.status(); got != presence.StatusOnline {
		t.Fatalf("after the old socket's close: status %q, want online", got)
	}
}

// failingClears is a store whose next onCall ClearOnCall and wrapUp
// ClearWrapUp calls fail without touching the store, as a Redis error does;
// later ones go through. It counts every clear it is asked for.
type failingClears struct {
	*presence.Store
	mu             sync.Mutex
	onCall, wrapUp int // clears still to fail
	calls          int
}

func (f *failingClears) fail(n *int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if *n > 0 {
		*n--
		return true
	}
	return false
}

func (f *failingClears) ClearOnCall(ctx context.Context, tenant, sip, holder string) error {
	if f.fail(&f.onCall) {
		return errors.New("redis: connection refused")
	}
	return f.Store.ClearOnCall(ctx, tenant, sip, holder)
}

func (f *failingClears) ClearWrapUp(ctx context.Context, tenant, sip, callID string) error {
	if f.fail(&f.wrapUp) {
		return errors.New("redis: connection refused")
	}
	return f.Store.ClearWrapUp(ctx, tenant, sip, callID)
}

func (f *failingClears) clearCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// pendingClears is how many failed clears the server still holds for a retry.
func (e *factsEnv) pendingClears() int {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	return len(e.s.clears)
}

func (e *factsEnv) ringable() bool {
	return e.store.Available(context.Background(), e.tenant, "alice")
}

// A wrap-up saved early whose clear fails would leave the agent unringable,
// with no form to end it, until the fact expires. The refresh retries it.
func TestFailedWrapUpClearRetried(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	fc := &failingClears{Store: e.store, wrapUp: 1}
	e.s.facts = fc
	ps := e.register()
	e.waitStatus(presence.StatusOnline)
	p, id := e.answeredCall()
	e.s.releaseAgentLeg(p.ID())
	e.waitFor(ps, msgWrapUp)
	if !e.s.endWrapUp(e.tenant, "alice", id, false) {
		t.Fatal("endWrapUp found no wrap-up")
	}
	if got := e.status(); got != presence.StatusWrapUp || e.pendingClears() != 1 {
		t.Fatalf("after the failed clear: status %q, %d pending clears; want wrap_up and 1", got, e.pendingClears())
	}
	e.s.refreshFacts()
	if !e.ringable() {
		t.Fatalf("agent not ringable after one refresh (status %q)", e.status())
	}
	if n := e.pendingClears(); n != 0 {
		t.Fatalf("%d pending clears after the retry landed, want 0", n)
	}
}

// The same for the on-call entry, whether the leg's end frees the agent
// (endAgentLeg) or starts a wrap-up (startWrapUp).
func TestFailedOnCallClearRetried(t *testing.T) {
	t.Parallel()
	t.Run("free", func(t *testing.T) {
		t.Parallel()
		e := newFactsEnv(t)
		fc := &failingClears{Store: e.store, onCall: 1}
		e.s.facts = fc
		e.register()
		e.waitStatus(presence.StatusOnline)
		p := e.join()
		e.s.releaseAgentLeg(p.ID())
		if got := e.status(); got != presence.StatusOnCall || e.pendingClears() != 1 {
			t.Fatalf("after the failed clear: status %q, %d pending clears; want on_call and 1", got, e.pendingClears())
		}
		e.s.refreshFacts()
		if !e.ringable() {
			t.Fatalf("agent not ringable after one refresh (status %q)", e.status())
		}
		if n := e.pendingClears(); n != 0 {
			t.Fatalf("%d pending clears after the retry landed, want 0", n)
		}
	})
	t.Run("wrap-up", func(t *testing.T) {
		t.Parallel()
		e := newFactsEnv(t)
		fc := &failingClears{Store: e.store, onCall: 1}
		e.s.facts = fc
		ps := e.register()
		e.waitStatus(presence.StatusOnline)
		p, _ := e.answeredCall()
		e.s.releaseAgentLeg(p.ID())
		e.waitFor(ps, msgWrapUp)
		if got := e.status(); got != presence.StatusOnCall || e.pendingClears() != 1 {
			t.Fatalf("after the failed clear: status %q, %d pending clears; want on_call and 1", got, e.pendingClears())
		}
		e.s.refreshFacts()
		if got := e.status(); got != presence.StatusWrapUp {
			t.Fatalf("after one refresh: status %q, want wrap_up", got)
		}
		if n := e.pendingClears(); n != 0 {
			t.Fatalf("%d pending clears after the retry landed, want 0", n)
		}
	})
}

// A pending clear never removes a fact this gateway has set again since: not
// the on-call entry of a new leg, not the wrap-up of a new call.
func TestPendingClearSkipsAFactSetAgain(t *testing.T) {
	t.Parallel()
	t.Run("on-call", func(t *testing.T) {
		t.Parallel()
		e := newFactsEnv(t)
		fc := &failingClears{Store: e.store, onCall: 1}
		e.s.facts = fc
		e.register()
		e.waitStatus(presence.StatusOnline)
		e.s.releaseAgentLeg(e.join().ID()) // its clear fails
		p2 := e.join()
		e.s.refreshFacts()
		if got := e.status(); got != presence.StatusOnCall {
			t.Fatalf("with a new leg up after a refresh: status %q, want on_call", got)
		}
		if n := e.pendingClears(); n != 0 {
			t.Fatalf("%d pending clears with the fact set again, want 0 (dropped)", n)
		}
		e.s.releaseAgentLeg(p2.ID())
		if !e.ringable() {
			t.Fatalf("agent not ringable after the new leg ended (status %q)", e.status())
		}
	})
	t.Run("wrap-up", func(t *testing.T) {
		t.Parallel()
		e := newFactsEnv(t)
		fc := &failingClears{Store: e.store, wrapUp: 1}
		e.s.facts = fc
		ps := e.register()
		e.waitStatus(presence.StatusOnline)
		p, id := e.answeredCall()
		e.s.releaseAgentLeg(p.ID())
		e.waitFor(ps, msgWrapUp)
		e.s.endWrapUp(e.tenant, "alice", id, false) // its clear fails
		e.waitFor(ps, msgWrapUpEnd)
		p2, id2 := e.answeredCall()
		e.s.releaseAgentLeg(p2.ID())
		e.waitFor(ps, msgWrapUp)
		before := fc.clearCalls()
		e.s.refreshFacts()
		if got := e.status(); got != presence.StatusWrapUp {
			t.Fatalf("with a new wrap-up running after a refresh: status %q, want wrap_up", got)
		}
		if n := fc.clearCalls() - before; n != 0 {
			t.Fatalf("refresh issued %d clears with a new wrap-up running, want 0", n)
		}
		if n := e.pendingClears(); n != 0 {
			t.Fatalf("%d pending clears with a wrap-up running, want 0 (dropped)", n)
		}
		e.s.endWrapUp(e.tenant, "alice", id2, false)
		if !e.ringable() {
			t.Fatalf("agent not ringable after the new wrap-up ended (status %q)", e.status())
		}
	})
}

// A pending clear whose fact has lapsed by itself is dropped without a write,
// so the record cannot grow.
func TestPendingClearDroppedOnceItsFactLapsed(t *testing.T) {
	t.Parallel()
	e := newFactsEnv(t)
	fc := &failingClears{Store: e.store}
	e.s.facts = fc
	k := e.tenant + "|alice"
	e.s.noteClear(pendingClear{agent: k}, false, time.Now().Add(-time.Second))
	e.s.noteClear(pendingClear{agent: k, callID: uuid.New()}, false, time.Now().Add(-time.Second))
	e.s.refreshFacts()
	if n := fc.clearCalls(); n != 0 {
		t.Fatalf("refresh issued %d clears for lapsed facts, want 0", n)
	}
	if n := e.pendingClears(); n != 0 {
		t.Fatalf("%d pending clears after their facts lapsed, want 0", n)
	}
}
