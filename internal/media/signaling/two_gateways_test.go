package signaling

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
	"github.com/shridarpatil/tring/internal/brain"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/routing"
)

// lossyBus is one in-process bus shared by two gateways, as one Redis is. A
// publish for which drop returns true is lost, as a pub/sub message is during
// a Redis blip.
type lossyBus struct {
	*events.Local
	mu   sync.Mutex
	drop func(typ string, data any) bool
}

func (b *lossyBus) Publish(ctx context.Context, tenant, typ string, data any) {
	b.mu.Lock()
	drop := b.drop
	b.mu.Unlock()
	if drop != nil && drop(typ, data) {
		return
	}
	b.Local.Publish(ctx, tenant, typ, data)
}

func (b *lossyBus) setDrop(drop func(typ string, data any) bool) {
	b.mu.Lock()
	b.drop = drop
	b.mu.Unlock()
}

// gwTeams is a team resolver with a strategy and a ring time per team.
type gwTeams struct {
	members  map[string][]string
	strategy string
	ring     int // seconds per attempt
}

func (g gwTeams) TeamSIPs(_ context.Context, _ uuid.UUID, team string) ([]string, error) {
	return g.members[team], nil
}

func (g gwTeams) TeamConfig(_ context.Context, _ uuid.UUID, team string) (routing.TeamConfig, bool, error) {
	if _, ok := g.members[team]; !ok {
		return routing.TeamConfig{}, false, nil
	}
	return routing.TeamConfig{Name: team, Strategy: g.strategy, RingSeconds: g.ring, MaxWait: 30}, true, nil
}

// gateways is two gateway processes, A and B, sharing one presence store, one
// reservations store and one bus, as two gateways share Redis. a and b are
// the same tenant seen through each gateway's /rtc: presence sockets register
// on A, calls arrive on B, and an agent's call socket joins B directly (in
// production the api's relay takes it there).
type gateways struct {
	t     *testing.T
	a, b  *callHarness
	store *presence.Store
	res   routing.Reservations
	bus   *lossyBus
	wl    *wrapCallLog
}

func twoGateways(t *testing.T, teams gwTeams, wl *wrapCallLog) *gateways {
	t.Helper()
	store := presence.NewMem()
	res := routing.NewMemReservations()
	bus := &lossyBus{Local: events.NewLocal()}
	t.Cleanup(bus.Close)
	if wl == nil {
		wl = newWrapCallLog(map[string]int{"": 0}, false)
	}
	tenant := uuid.New()
	gateway := func(holder string) *callHarness {
		sf, err := sfu.New(sfu.Config{})
		if err != nil {
			t.Fatalf("sfu.New: %v", err)
		}
		s := New(Config{SFU: sf, Presence: store, HolderID: holder, Bus: bus, Calls: wl, Teams: teams,
			JWTSecret: []byte(testControlSecret), Availability: fakeAvailability{true}})
		s.reservations = res
		s.router = routing.NewRouter(routing.NewMemQueue(), res, routing.NewMemRR(), store, nil, nil, s.log)
		s.agentRouter = brain.NewAgentRouter(teams, s.router, s, nil, s.log)
		wireBus(bus, s)
		ts := httptest.NewServer(s.Handler())
		t.Cleanup(ts.Close)
		return &callHarness{t: t, srv: s, tenant: tenant, url: strings.Replace(ts.URL, "http://", "ws://", 1)}
	}
	return &gateways{t: t, a: gateway(gwA), b: gateway(gwB), store: store, res: res, bus: bus, wl: wl}
}

func (g *gateways) tenant() string { return g.a.tenant.String() }

// online registers sip's presence socket on h and waits for its online fact.
func (g *gateways) online(h *callHarness, sip string) net.Conn {
	g.t.Helper()
	c := h.register(sip)
	waitOnline(g.t, h.srv, g.tenant(), sip)
	return c
}

// call puts a caller in a fresh room on B with a call row and routes target
// there, as B's IVR does. The outcome arrives on the returned channel.
func (g *gateways) call(target ivrdrive.Target) (room.RoomID, *room.Participant, uuid.UUID, <-chan string) {
	g.t.Helper()
	rid := room.RoomID(g.tenant() + "/call-" + uuid.NewString())
	caller, err := g.b.srv.rooms.Join(rid, "caller")
	if err != nil {
		g.t.Fatalf("join caller: %v", err)
	}
	id := g.wl.open(string(rid))
	out := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		o, _ := g.b.srv.agentRouter.RingNoHandoff(ctx, string(rid), target)
		out <- o
	}()
	g.t.Cleanup(func() {
		cancel()
		<-done
	})
	return rid, caller, id, out
}

// answerOnB answers the next ring on sip's presence socket by joining the
// room on B, as the widget's call socket does through the api's relay.
func (g *gateways) answerOnB(sip string, pres net.Conn) net.Conn {
	g.t.Helper()
	return g.b.answerAs(sip, pres)
}

// joinOnB answers a ring already read off the presence socket.
func (g *gateways) joinOnB(sip, roomName string) net.Conn {
	g.t.Helper()
	c := g.b.dialAs(sip)
	g.b.send(c, msg{Type: msgJoin, Room: roomName})
	g.b.readUntil(c, msgJoined)
	return c
}

func outcome(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(5 * time.Second):
		t.Fatal("the ring never finished")
		return ""
	}
}

// readWithin reads c until a message of type typ, for at most d: for waits
// longer than readMsg's two seconds, such as a ring attempt running out.
func readWithin(t *testing.T, c net.Conn, typ string, d time.Duration) msg {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	for {
		m, err := tryRead(c)
		if err != nil {
			t.Fatalf("no %s within %v: %v", typ, d, err)
		}
		if m.Type == typ {
			return m
		}
	}
}

func (g *gateways) reserved(sip string) bool {
	return g.res.Reserved(context.Background(), routing.ResKey(g.tenant(), sip))
}

func TestAgentOnOtherGatewayAnswers(t *testing.T) {
	t.Parallel()
	g := twoGateways(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, ring: 30}, nil)
	pres := g.online(g.a, "alice")

	rid, _, _, done := g.call(ivrdrive.Target{Team: "sales", Label: "Lead"})
	in := g.a.readUntil(pres, msgIncoming)
	if in.Room != strings.TrimPrefix(string(rid), g.tenant()+"/") || in.From != "Lead" {
		t.Fatalf("incoming on A %+v, want B's room %s", in, rid)
	}
	g.joinOnB("alice", in.Room)
	if o := outcome(t, done); o != "completed" {
		t.Fatalf("ring outcome %q, want completed", o)
	}

	ctx := context.Background()
	if got := g.store.Status(ctx, g.tenant(), "alice"); got != presence.StatusOnCall {
		t.Fatalf("alice %q, want on_call", got)
	}
	if !g.b.srv.agentOnCall(g.tenant(), "alice") {
		t.Fatal("B holds no leg for alice")
	}
	if g.a.srv.agentOnCall(g.tenant(), "alice") {
		t.Fatal("A holds a leg for alice")
	}
	if !g.reserved("alice") {
		t.Fatal("the answered call does not hold alice's claim")
	}
	// The on-call fact is B's: A's entry, if it had one, would go with this.
	_ = g.store.ClearOnCall(ctx, g.tenant(), "alice", gwA)
	if got := g.store.Status(ctx, g.tenant(), "alice"); got != presence.StatusOnCall {
		t.Fatalf("after clearing A's on-call entry alice is %q, want on_call (B's entry)", got)
	}
	_ = g.store.ClearOnCall(ctx, g.tenant(), "alice", gwB)
	if got := g.store.Status(ctx, g.tenant(), "alice"); got != presence.StatusOnline {
		t.Fatalf("after clearing B's on-call entry alice is %q, want online", got)
	}
}

func TestRingAllAcrossGateways(t *testing.T) {
	t.Parallel()
	g := twoGateways(t, gwTeams{}, nil)
	alice, bob := g.online(g.a, "alice"), g.online(g.a, "bob")
	carol := g.online(g.b, "carol")
	dave := g.online(g.a, "dave")
	g.store.SetAvailability(context.Background(), g.tenant(), "dave", false) // Away

	rid, _, _, done := g.call(ivrdrive.Target{Label: "Lead"}) // ring-all: the tenant's online agents
	name := strings.TrimPrefix(string(rid), g.tenant()+"/")
	for sip, c := range map[string]net.Conn{"alice": alice, "bob": bob, "carol": carol} {
		if in := g.a.readUntil(c, msgIncoming); in.Room != name {
			t.Fatalf("%s incoming %+v, want %s", sip, in, name)
		}
	}
	g.joinOnB("bob", name)
	if o := outcome(t, done); o != "completed" {
		t.Fatalf("ring outcome %q, want completed", o)
	}
	for sip, c := range map[string]net.Conn{"alice": alice, "carol": carol} {
		if m := g.a.readUntil(c, msgCancelRing); m.Room != name {
			t.Fatalf("%s cancel %+v, want %s", sip, m, name)
		}
	}
	nothingOf(t, dave, msgIncoming, 30*time.Millisecond)
}

func TestDeclineAcrossGateways(t *testing.T) {
	t.Parallel()
	// The ring time is far longer than the bound on bob's ring below, so only
	// alice's decline, carried from A to B on the bus, can advance it in time:
	// her ring running out would not.
	const ringTime = 5 * time.Second
	g := twoGateways(t, gwTeams{members: map[string][]string{"sales": {"alice", "bob"}}, strategy: "sequential", ring: int(ringTime / time.Second)}, nil)
	alice := g.online(g.a, "alice")
	bob := g.online(g.b, "bob")

	rid, _, _, _ := g.call(ivrdrive.Target{Team: "sales", Label: "Lead"})
	name := strings.TrimPrefix(string(rid), g.tenant()+"/")
	g.a.readUntil(alice, msgIncoming)
	t0 := time.Now()
	g.a.send(alice, msg{Type: msgDecline, Room: name})
	if m := readWithin(t, alice, msgCancelRing, 2*time.Second); m.Room != name {
		t.Fatalf("alice cancel %+v", m)
	}
	if in := readWithin(t, bob, msgIncoming, 2*time.Second); in.Room != name {
		t.Fatalf("bob's incoming %+v", in)
	}
	if d := time.Since(t0); d >= ringTime/2 {
		t.Fatalf("bob rung %v after the decline: the ring waited out its time instead of advancing", d)
	}
	// bob does not answer: the next round rings bob again, not the decliner.
	readWithin(t, bob, msgCancelRing, ringTime+5*time.Second)
	if in := readWithin(t, bob, msgIncoming, 5*time.Second); in.Room != name {
		t.Fatalf("bob's second incoming %+v", in)
	}
	nothingOf(t, alice, msgIncoming, 30*time.Millisecond)
}

func TestTransferToAgentOnOtherGateway(t *testing.T) {
	t.Parallel()
	g := twoGateways(t, gwTeams{members: map[string][]string{"sales": {"carol"}}, ring: 30}, nil)
	carolPres := g.online(g.b, "carol")
	bobPres := g.online(g.a, "bob")

	rid, caller, _, done := g.call(ivrdrive.Target{Team: "sales", Label: "Lead"})
	carol := g.answerOnB("carol", carolPres)
	if o := outcome(t, done); o != "completed" {
		t.Fatalf("ring outcome %q, want completed", o)
	}

	if !g.b.srv.targetReachable(context.Background(), g.tenant(), "bob", "") {
		t.Fatal("B finds bob unreachable while his socket is on A")
	}
	g.b.send(carol, msg{Type: msgTransfer, ToSip: "bob"})
	g.b.readUntil(carol, msgTransferOK)
	g.answerOnB("bob", bobPres)
	g.b.readUntil(carol, msgEnded)
	r, ok := g.b.srv.rooms.Get(rid)
	if !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("the caller left with the transfer")
	}
	if !g.b.srv.agentOnCall(g.tenant(), "bob") {
		t.Fatal("bob is not on the call on B")
	}
}

func TestWrapUpFormAcrossGateways(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"sales": 30}, true)
	g := twoGateways(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, ring: 30}, wl)
	pres := g.online(g.a, "alice")

	_, caller, callID, done := g.call(ivrdrive.Target{Team: "sales", Label: "Lead"})
	g.answerOnB("alice", pres)
	outcome(t, done)
	caller.Leave()
	m := g.a.readUntil(pres, msgWrapUp)
	if m.CallID != callID.String() || !m.RequireDisposition {
		t.Fatalf("wrap-up on A %+v, want call %s, required", m, callID)
	}
	if got := g.store.Status(context.Background(), g.tenant(), "alice"); got != presence.StatusWrapUp {
		t.Fatalf("alice %q, want wrap_up", got)
	}

	// The save reaches the gateway that holds the wrap-up (B).
	req := httptest.NewRequest(http.MethodPost, "/control/wrap-up-done",
		strings.NewReader(`{"sip":"alice","call_id":"`+callID.String()+`"}`))
	req.Header.Set("Authorization", "Bearer "+controlToken(t, authtoken.AudControl, g.a.tenant, time.Minute))
	rec := httptest.NewRecorder()
	g.b.srv.ControlHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("wrap-up-done on B: %d, want 204", rec.Code)
	}
	if end := g.a.readUntil(pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end on A %+v", end)
	}
	if got := g.store.Status(context.Background(), g.tenant(), "alice"); got != presence.StatusOnline {
		t.Fatalf("alice %q after the save, want online", got)
	}
}

func TestLostRingIsANoAnswer(t *testing.T) {
	t.Parallel()
	g := twoGateways(t, gwTeams{members: map[string][]string{"sales": {"alice", "bob"}}, strategy: "sequential", ring: 1}, nil)
	g.bus.setDrop(func(typ string, data any) bool { // every ring to alice is lost
		d, ok := data.(events.AgentDeliver)
		return ok && typ == events.TypeAgentDeliver && d.SIP == "alice" && d.Kind == events.KindRing
	})
	alice := g.online(g.a, "alice")
	bob := g.online(g.a, "bob")

	rid, _, _, _ := g.call(ivrdrive.Target{Team: "sales", Label: "Lead"})
	deadline := time.Now().Add(2 * time.Second)
	for !g.reserved("alice") { // the router claimed alice and rang her
		if time.Now().After(deadline) {
			t.Fatal("alice was never claimed")
		}
		time.Sleep(time.Millisecond)
	}
	if in := g.a.readUntil(bob, msgIncoming); in.Room != strings.TrimPrefix(string(rid), g.tenant()+"/") {
		t.Fatalf("bob incoming %+v", in)
	}
	if g.reserved("alice") {
		t.Fatal("alice's claim outlived her lost ring")
	}
	if !g.reserved("bob") {
		t.Fatal("bob is rung without a claim")
	}
	nothingOf(t, alice, msgIncoming, 30*time.Millisecond)
}
