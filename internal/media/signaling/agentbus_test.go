package signaling

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/trunkselect"
)

// declineData is an agent.decline payload.
func declineData(sip, roomName string) json.RawMessage {
	b, _ := json.Marshal(events.AgentDecline{SIP: sip, Room: roomName})
	return b
}

// published is one message a recordingBus was asked to publish.
type published struct {
	tenant, typ string
	data        json.RawMessage
}

// recordingBus is an in-process bus that records every publish. When block is
// set, each Publish first waits for it to close or its context to end (a
// stalled Redis honours the deadline), closing entered as the first starts.
type recordingBus struct {
	*events.Local
	mu      sync.Mutex
	got     []published
	block   chan struct{}
	entered chan struct{}
	once    sync.Once
}

func newRecordingBus(t *testing.T) *recordingBus {
	b := &recordingBus{Local: events.NewLocal()}
	t.Cleanup(b.Close)
	return b
}

func (b *recordingBus) Publish(ctx context.Context, tenant, typ string, data any) {
	raw, _ := json.Marshal(data)
	b.mu.Lock()
	b.got = append(b.got, published{tenant, typ, raw})
	b.mu.Unlock()
	if b.block != nil {
		b.once.Do(func() { close(b.entered) })
		select {
		case <-b.block:
		case <-ctx.Done():
			return
		}
	}
	b.Local.Publish(ctx, tenant, typ, data)
}

func (b *recordingBus) of(typ string) []published {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []published
	for _, p := range b.got {
		if p.typ == typ {
			out = append(out, p)
		}
	}
	return out
}

// wireBus registers s's holder's Deliver and s's DeclineFromBus on the bus,
// as cmd/tring does.
func wireBus(bus interface {
	On(string, func(string, json.RawMessage))
}, s *Server) {
	bus.On(events.TypeAgentDeliver, s.holder.Deliver)
	bus.On(events.TypeAgentDecline, s.DeclineFromBus)
}

// busServer is a gateway on the given bus (wired) and presence store.
func busServer(t *testing.T, bus *recordingBus, store *presence.Store, holder string) *Server {
	t.Helper()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	s := New(Config{SFU: sf, Bus: bus, Presence: store, HolderID: holder,
		JWTSecret: []byte(testControlSecret), Availability: fakeAvailability{true}})
	wireBus(bus, s)
	return s
}

// addSocket runs a presence socket for sip on s's holder, as a `register` on
// /rtc does, and returns what the holder writes on it. The cached Away flag
// and the online fact go in first (markOnline), so the greeting reads no
// database; it returns once the socket was told ready, i.e. is registered.
func addSocket(t *testing.T, s *Server, tenant, sip string) *fakeConn {
	t.Helper()
	markOnline(s, tenant, sip)
	return serveSocket(t, s.holder, tenant, sip)
}

// serveSocket runs a presence socket for sip on h over a pipe whose far end
// is copied into the returned fakeConn, and waits for its ready.
func serveSocket(t *testing.T, h *agentsock.Holder, tenant, sip string) *fakeConn {
	t.Helper()
	srv, cli := net.Pipe()
	f := &fakeConn{}
	go h.Serve(srv, uuid.MustParse(tenant), sip, false)
	go func() { _, _ = io.Copy(f, cli) }()
	t.Cleanup(func() { _ = cli.Close() })
	deadline := time.Now().Add(2 * time.Second)
	for !f.saw(msgReady) {
		if time.Now().After(deadline) {
			t.Fatalf("%s's presence socket was never told ready", sip)
		}
		time.Sleep(time.Millisecond)
	}
	return f
}

// frames returns every frame written on f, raw.
func (f *fakeConn) frames() []json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := readOnly{bytes.NewReader(f.buf.Bytes())}
	var out []json.RawMessage
	for {
		data, err := wsutil.ReadServerText(r)
		if err != nil {
			return out
		}
		out = append(out, data)
	}
}

func (f *fakeConn) msgs() []msg {
	var out []msg
	for _, raw := range f.frames() {
		var m msg
		_ = json.Unmarshal(raw, &m)
		out = append(out, m)
	}
	return out
}

// waitFrame waits until f has a frame of type typ for room rm.
func waitFrame(t *testing.T, f *fakeConn, typ, rm string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, m := range f.msgs() {
			if m.Type == typ && m.Room == rm {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s for %s in %+v", typ, rm, f.msgs())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRingGoesThroughTheBus(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	s := busServer(t, bus, presence.NewMem(), gwA)
	tenant := uuid.NewString()
	alice := addSocket(t, s, tenant, "alice")

	ctx := context.Background()
	cands, eff, cleanup := s.Prepare(ctx, tenant+"/call-1", ivrdrive.Target{Team: "sales", Label: "Lead"}, false,
		func(context.Context) []string { return []string{"alice"} }, "ring_all", "")
	defer cleanup()
	if got := cands(ctx); len(got) != 1 || got[0] != "alice" {
		t.Fatalf("candidates %v, want [alice]", got)
	}
	if _, err := eff.Ring(ctx, []string{"alice"}, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	var rings []events.AgentDeliver
	for _, p := range bus.of(events.TypeAgentDeliver) {
		d, err := events.DecodeAgentDeliver(p.data)
		if err != nil {
			t.Fatal(err)
		}
		if p.tenant != tenant || d.SIP != "alice" {
			t.Fatalf("delivery for %s/%s, want %s/alice", p.tenant, d.SIP, tenant)
		}
		if d.Kind == events.KindRing {
			rings = append(rings, d)
		}
	}
	if len(rings) != 1 {
		t.Fatalf("%d ring deliveries published, want 1", len(rings))
	}
	if rings[0].ExpiresMS <= time.Now().UnixMilli() {
		t.Fatalf("ring expires_ms %d is not ahead", rings[0].ExpiresMS)
	}
	waitFrame(t, alice, msgIncoming, "call-1")
	for _, raw := range alice.frames() {
		var m msg
		_ = json.Unmarshal(raw, &m)
		if m.Type == msgIncoming && !bytes.Equal(raw, rings[0].Msg) {
			t.Fatalf("socket got %s, bus carried %s", raw, rings[0].Msg)
		}
	}
}

// busHarness is a callHarness (real sockets) on a server built by busServer.
func busHarness(t *testing.T, bus *recordingBus, store *presence.Store) *callHarness {
	t.Helper()
	h := &callHarness{t: t, tenant: uuid.New()}
	h.srv = busServer(t, bus, store, gwA)
	ts := httptest.NewServer(h.srv.Handler())
	t.Cleanup(ts.Close)
	h.url = strings.Replace(ts.URL, "http://", "ws://", 1)
	return h
}

// nothingOf fails if c receives a message of type typ within d.
func nothingOf(t *testing.T, c net.Conn, typ string, d time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	for {
		m, err := tryRead(c)
		if err != nil {
			return
		}
		if m.Type == typ {
			t.Fatalf("got %+v", m)
		}
	}
}

func TestDeclineTravelsOnTheBus(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	h := busHarness(t, bus, presence.NewMem())
	tenant := h.tenant.String()
	pres := h.register("alice")
	waitOnline(t, h.srv, tenant, "alice")
	bob := addSocket(t, h.srv, tenant, "bob")

	ctx := context.Background()
	members := func(context.Context) []string { return []string{"alice", "bob"} }
	cands, eff, cleanup := h.srv.Prepare(ctx, tenant+"/call-d", ivrdrive.Target{Team: "sales"}, false, members, "sequential", "")
	defer cleanup()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = eff.Ring(ctx, []string{"alice", "bob"}, time.Minute)
	}()
	if m := h.readUntil(pres, msgIncoming); m.Room != "call-d" {
		t.Fatalf("incoming %+v", m)
	}
	h.send(pres, msg{Type: msgDecline, Room: "call-d"})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the ring did not advance on the decline")
	}
	if got := bus.of(events.TypeAgentDecline); len(got) != 1 || string(got[0].data) != string(declineData("alice", "call-d")) {
		t.Fatalf("declines published %+v", got)
	}
	h.readUntil(pres, msgCancelRing)

	next := cands(ctx)
	if len(next) != 1 || next[0] != "bob" {
		t.Fatalf("candidates after the decline %v, want [bob]", next)
	}
	if _, err := eff.Ring(ctx, next, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFrame(t, bob, msgIncoming, "call-d")
}

// Two gateways on one bus each ring alice for their own call: a decline of
// A's call ends A's ring only.
func TestDeclineForAnotherGatewaysRingIsIgnored(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	store := presence.NewMem()
	a, b := busServer(t, bus, store, gwA), busServer(t, bus, store, gwB)
	tenant := uuid.NewString()
	addSocket(t, a, tenant, "alice")

	ring := func(s *Server, name string) (chan struct{}, func()) {
		ctx := context.Background()
		_, eff, cleanup := s.Prepare(ctx, tenant+"/"+name, ivrdrive.Target{AgentSIP: "alice"}, false,
			func(context.Context) []string { return []string{"alice"} }, "", "")
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = eff.Ring(ctx, []string{"alice"}, time.Minute)
		}()
		return done, cleanup
	}
	onA, cleanA := ring(a, "call-a")
	defer cleanA()
	onB, cleanB := ring(b, "call-b")
	defer cleanB()
	for _, s := range []*Server{a, b} { // both rings are up
		deadline := time.Now().Add(2 * time.Second)
		for {
			s.mu.Lock()
			n := len(s.invites)
			s.mu.Unlock()
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("ring never invited alice")
			}
			time.Sleep(time.Millisecond)
		}
	}

	bus.Publish(context.Background(), tenant, events.TypeAgentDecline, events.AgentDecline{SIP: "bob", Room: "call-a"})
	bus.Publish(context.Background(), tenant, events.TypeAgentDecline, events.AgentDecline{SIP: "alice", Room: "call-a"})
	select {
	case <-onA:
	case <-time.After(2 * time.Second):
		t.Fatal("A's ring did not end on alice's decline")
	}
	select {
	case <-onB:
		t.Fatal("a decline of A's call ended B's ring")
	case <-time.After(20 * time.Millisecond):
	}
	b.mu.Lock()
	invited := b.invites[room.RoomID(tenant+"/call-b")]["alice"]
	b.mu.Unlock()
	if !invited {
		t.Fatal("B's invite for alice was revoked")
	}
}

func TestPublishIsNotUnderTheServerLock(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	bus.block, bus.entered = make(chan struct{}), make(chan struct{})
	s := busServer(t, bus, presence.NewMem(), gwA)
	s.busTimeout = time.Minute // only the release ends the publish
	tenant := uuid.NewString()
	addSocket(t, s, tenant, "alice")

	ringDone := make(chan struct{})
	go func() {
		defer close(ringDone)
		ctx := context.Background()
		_, eff, cleanup := s.Prepare(ctx, tenant+"/call-p", ivrdrive.Target{}, false,
			func(context.Context) []string { return []string{"alice"} }, "ring_all", "")
		defer cleanup()
		_, _ = eff.Ring(ctx, []string{"alice"}, 5*time.Millisecond)
	}()
	<-bus.entered

	registered := make(chan struct{})
	go func() {
		defer close(registered)
		s.holder.Serve(&fakeConn{}, uuid.MustParse(tenant), "bob", false)
	}()
	select {
	case <-registered:
	case <-time.After(2 * time.Second):
		t.Fatal("an agent could not register while a ring was publishing")
	}
	select {
	case <-ringDone:
		t.Fatal("the publish ended before the release: the test proved nothing")
	default:
	}
	close(bus.block)
	<-ringDone
}

// noOnlineList is a store whose online list cannot be read.
type noOnlineList struct{ *presence.Store }

func (noOnlineList) OnlineAgents(context.Context, string) ([]string, bool) { return nil, false }

func TestRingAllReadsTheOnlineList(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	store := presence.NewMem()
	s := busServer(t, bus, store, gwB)
	tenant := uuid.NewString()
	ctx := context.Background()
	// alice's socket is on another gateway; bob is not online anywhere.
	store.SetOnline(ctx, tenant, "alice", gwA)
	store.SetAvailability(ctx, tenant, "alice", true)
	store.SetAvailability(ctx, tenant, "bob", true)

	cands, _, cleanup := s.Prepare(ctx, tenant+"/call-all", ivrdrive.Target{}, true, nil, "ring_all", "")
	defer cleanup()
	if got := cands(ctx); len(got) != 1 || got[0] != "alice" {
		t.Fatalf("ring-all candidates %v, want [alice]", got)
	}
	s.reads = noOnlineList{store}
	if got := cands(ctx); len(got) != 0 {
		t.Fatalf("ring-all candidates with the store down %v, want none", got)
	}
}

func TestClickToCallOfflineFromTheFact(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	store := presence.NewMem()
	o, cl := newConnectOriginator(), newConnectCallLog()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	trunks := fakeTrunkResolver{trunks: []trunkselect.Trunk{{E164: "+912240000000", Name: "t_0a1b2c3d4e5f"}}}
	s := New(Config{SFU: sf, Originator: o, Trunks: trunks, Calls: cl, Bus: bus, Presence: store, HolderID: gwB})
	wireBus(bus, s)
	tenant := uuid.New()
	req := CallRequest{AgentSIP: "alice", To: "09812345678", Label: "Lead"}

	if _, err := s.Call(context.Background(), tenant, req); err != errAgentOffline {
		t.Fatalf("Call with alice offline: %v, want errAgentOffline", err)
	}

	// Online on another gateway: no socket here, and the call goes ahead.
	store.SetOnline(context.Background(), tenant.String(), "alice", gwA)
	if _, err := s.Call(context.Background(), tenant, req); err != nil {
		t.Fatalf("Call with alice online elsewhere: %v", err)
	}
	var ring events.AgentDeliver
	deadline := time.Now().Add(2 * time.Second)
	for ring.SIP == "" {
		for _, p := range bus.of(events.TypeAgentDeliver) {
			if d, _ := events.DecodeAgentDeliver(p.data); d.Kind == events.KindRing {
				ring = d
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no ring published")
		}
		time.Sleep(time.Millisecond)
	}
	var in msg
	_ = json.Unmarshal(ring.Msg, &in)
	if !in.Auto || !in.Phone || ring.SIP != "alice" {
		t.Fatalf("ring %+v / %+v, want alice's auto phone ring", ring, in)
	}
	// End it: alice declines (from wherever her socket is).
	bus.Publish(context.Background(), tenant.String(), events.TypeAgentDecline, events.AgentDecline{SIP: "alice", Room: in.Room})
	if got := waitEnd(t, cl); got != "failed:agent_not_answered" {
		t.Fatalf("settled %q", got)
	}
}

// resumeWrites records the resume fact writes a server makes.
type resumeWrites struct {
	*presence.Store
	mu  sync.Mutex
	ops []string
}

func (r *resumeWrites) SetResume(ctx context.Context, tenant, sip, holder string, v presence.Resume, ttl time.Duration) {
	r.Store.SetResume(ctx, tenant, sip, holder, v, ttl)
	r.mu.Lock()
	r.ops = append(r.ops, "set:"+v.Room)
	r.mu.Unlock()
}

func (r *resumeWrites) ClearResume(ctx context.Context, tenant, sip, holder, rm string) error {
	err := r.Store.ClearResume(ctx, tenant, sip, holder, rm)
	r.mu.Lock()
	r.ops = append(r.ops, "clear:"+rm)
	r.mu.Unlock()
	return err
}

func (r *resumeWrites) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.mu.Lock()
		ops := append([]string(nil), r.ops...)
		r.mu.Unlock()
		if len(ops) >= n {
			return ops
		}
		if time.Now().After(deadline) {
			t.Fatalf("resume writes %v, want %d", ops, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestResumeFactFollowsTheLeg(t *testing.T) {
	t.Parallel()
	harness := func(grace time.Duration) (*callHarness, *resumeWrites) {
		store := presence.NewMem()
		h := &callHarness{t: t, tenant: uuid.New()}
		sf, err := sfu.New(sfu.Config{})
		if err != nil {
			t.Fatal(err)
		}
		h.srv = New(Config{SFU: sf, JWTSecret: []byte(testControlSecret), Grace: grace, Presence: store, Availability: fakeAvailability{true}})
		rec := &resumeWrites{Store: store}
		h.srv.facts = rec
		ts := httptest.NewServer(h.srv.Handler())
		t.Cleanup(ts.Close)
		h.url = strings.Replace(ts.URL, "http://", "ws://", 1)
		h.pres = h.register("alice")
		return h, rec
	}

	tenant := func(h *callHarness) string { return h.tenant.String() }
	present := func(h *callHarness, when string) {
		t.Helper()
		if r, ok := h.srv.cfg.Presence.ResumeFor(context.Background(), tenant(h), "alice"); !ok || r.Room != "r1" {
			t.Fatalf("resume fact %+v %v %s, want r1", r, ok, when)
		}
	}
	absent := func(h *callHarness, when string) {
		t.Helper()
		if _, ok := h.srv.cfg.Presence.ResumeFor(context.Background(), tenant(h), "alice"); ok {
			t.Fatalf("resume fact left %s", when)
		}
	}
	lastOps := func(rec *resumeWrites, n int, want ...string) {
		t.Helper()
		ops := rec.wait(t, n)
		if len(ops) != n || strings.Join(ops[n-len(want):], ",") != strings.Join(want, ",") {
			t.Fatalf("resume writes %v, want %d ending %v", ops, n, want)
		}
	}

	h, rec := harness(time.Minute)
	slot := func() *room.Participant {
		r, ok := h.srv.rooms.Get(room.RoomID(tenant(h) + "/r1"))
		if !ok || len(r.Participants()) != 1 {
			t.Fatal("alice's slot in r1 is gone")
		}
		return r.Participants()[0]
	}
	// Drop → the fact.
	dropCall(h)
	lastOps(rec, 1, "set:r1")
	present(h, "after the drop")

	// A reloaded page reattaches, then is itself reloaded before its media
	// came back: the slot is still held with no live socket, so the fact
	// stays (re-asserted when that socket closes) for the next page.
	c1 := h.dial()
	h.send(c1, msg{Type: msgJoin, Room: "r1"})
	h.readUntil(c1, msgJoined)
	present(h, "after a reattach whose media is not up")
	_ = c1.Close()
	lastOps(rec, 2, "set:r1", "set:r1")
	present(h, "after the reattached socket closed")

	// A rejoin whose media connects → cleared.
	c2 := h.dial()
	h.send(c2, msg{Type: msgJoin, Room: "r1"})
	h.readUntil(c2, msgJoined)
	slot().MarkConnected() // what the peer's OnConnected does
	lastOps(rec, 3, "clear:r1")
	absent(h, "after the media came back")

	// Dropped again, then the leg ends → cleared.
	_ = c2.Close()
	lastOps(rec, 4, "set:r1")
	slot().Leave()
	lastOps(rec, 5, "clear:r1")
	absent(h, "after the leg ended")

	// Drop → the fact; the grace window ends → cleared.
	h, rec = harness(200 * time.Millisecond)
	dropCall(h)
	if ops := rec.wait(t, 2); ops[0] != "set:r1" || ops[1] != "clear:r1" {
		t.Fatalf("resume writes %v, want set then clear on expiry", ops)
	}
}

// A holder passed in without the bus it publishes declines on is refused: the
// in-process bus New would make is not that bus.
func TestNewRefusesHolderWithoutItsBus(t *testing.T) {
	t.Parallel()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("New accepted Config.Agents with a nil Bus")
		}
	}()
	New(Config{SFU: sf, Agents: agentsock.New(agentsock.Config{})})
}

// ringFactBus is a recordingBus that reads the agent's last-ring fact as each
// delivery is published, so a test sees what a socket registering at that
// moment would read.
type ringFactBus struct {
	*recordingBus
	store *presence.Store
	mu    sync.Mutex
	seen  []ringSeen
}

type ringSeen struct {
	d    events.AgentDeliver
	ring presence.Ring
	ok   bool
}

func (b *ringFactBus) Publish(ctx context.Context, tenant, typ string, data any) {
	if d, ok := data.(events.AgentDeliver); ok && typ == events.TypeAgentDeliver {
		r, found := b.store.RingFor(ctx, tenant, d.SIP)
		b.mu.Lock()
		b.seen = append(b.seen, ringSeen{d, r, found})
		b.mu.Unlock()
	}
	b.recordingBus.Publish(ctx, tenant, typ, data)
}

// Every ring and cancel the gateway publishes is recorded as the agent's last
// ring before it goes out: a socket that registers after the publish reads a
// fact at least as new as what was published.
func TestRingFactPrecedesItsPublish(t *testing.T) {
	t.Parallel()
	store := presence.NewMem()
	bus := &ringFactBus{recordingBus: newRecordingBus(t), store: store}
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Bus: bus, Presence: store, HolderID: gwA,
		JWTSecret: []byte(testControlSecret), Availability: fakeAvailability{true}})
	wireBus(bus, s)
	tenant := uuid.NewString()
	alice := addSocket(t, s, tenant, "alice")
	bob := addSocket(t, s, tenant, "bob")

	ctx := context.Background()
	members := func(context.Context) []string { return []string{"alice", "bob"} }
	_, eff, cleanup := s.Prepare(ctx, tenant+"/call-f", ivrdrive.Target{Team: "sales"}, false, members, "ring_all", "")
	defer cleanup()
	if _, err := eff.Ring(ctx, []string{"alice", "bob"}, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFrame(t, alice, msgCancelRing, "call-f")
	waitFrame(t, bob, msgCancelRing, "call-f")

	bus.mu.Lock()
	seen := append([]ringSeen(nil), bus.seen...)
	bus.mu.Unlock()
	kinds := map[string]int{}
	for _, x := range seen {
		var m msg
		_ = json.Unmarshal(x.d.Msg, &m)
		kinds[x.d.Kind]++
		want := presence.Ring{Room: m.Room, ExpiresMS: x.ring.ExpiresMS, Cancelled: x.d.Kind == events.KindCancel}
		if x.d.Kind == events.KindRing {
			want.ExpiresMS = x.d.ExpiresMS
		}
		if !x.ok || x.ring != want || m.Room != "call-f" {
			t.Errorf("publishing %s for %s: fact %+v (ok=%v), want %+v", x.d.Kind, x.d.SIP, x.ring, x.ok, want)
		}
	}
	if kinds[events.KindRing] != 2 || kinds[events.KindCancel] != 2 {
		t.Fatalf("published %v, want a ring and a cancel each", kinds)
	}
}
