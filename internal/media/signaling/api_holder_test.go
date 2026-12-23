package signaling

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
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

// apiTopology is the production topology: the api holds the agents' presence
// sockets (an agentsock.Holder behind the api's /rtc, which relays every call
// socket on) and a gateway runs the calls and holds no presence socket. The
// two are separate objects sharing only the bus and the presence store.
type apiTopology struct {
	t     *testing.T
	gw    *callHarness // its url is the api's /rtc
	api   *agentsock.Holder
	store *presence.Store
	bus   *events.Local
	sink  *captureSink // the dashboard feed both roles publish on
	teams gwTeams
	wl    *wrapCallLog
}

func newAPITopology(t *testing.T, teams gwTeams, wl *wrapCallLog) *apiTopology {
	t.Helper()
	if wl == nil {
		wl = newWrapCallLog(map[string]int{"": 0}, false)
	}
	a := &apiTopology{t: t, store: presence.NewMem(), bus: events.NewLocal(), sink: &captureSink{}, teams: teams, wl: wl}
	t.Cleanup(a.bus.Close)
	a.gw = &callHarness{t: t, tenant: uuid.New(), srv: a.gateway("gw-1")}
	a.startAPI()
	return a
}

// gateway is a gateway process on the topology's bus and store, its bus
// handler (agent.decline) wired as cmd/tring wires it.
func (a *apiTopology) gateway(id string) *Server {
	a.t.Helper()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		a.t.Fatalf("sfu.New: %v", err)
	}
	s := New(Config{SFU: sf, Presence: a.store, HolderID: id, Bus: a.bus, Events: a.sink, Calls: a.wl,
		Teams: a.teams, JWTSecret: []byte(testControlSecret), Availability: fakeAvailability{true}})
	res := routing.NewMemReservations()
	s.reservations = res
	s.router = routing.NewRouter(routing.NewMemQueue(), res, routing.NewMemRR(), a.store, nil, nil, s.log)
	s.agentRouter = brain.NewAgentRouter(a.teams, s.router, s, nil, s.log)
	a.bus.On(events.TypeAgentDecline, s.DeclineFromBus)
	return s
}

// startAPI starts an api process: a new holder (a new ID, as on every start)
// with its bus handlers (agent.deliver, agent.kick) wired as cmd/tring wires
// them, and /rtc served in front of the gateway.
func (a *apiTopology) startAPI() {
	a.t.Helper()
	a.api = agentsock.New(agentsock.Config{Presence: a.store, HolderID: "api-" + uuid.NewString(),
		Events: a.sink, Bus: a.bus, Availability: fakeAvailability{true}})
	a.bus.On(events.TypeAgentDeliver, a.api.Deliver)
	a.bus.On(events.TypeAgentKick, a.api.KickFromBus)
	front := apiFrontWith(a.t, a.gw.srv, a.api)
	a.gw.url = strings.Replace(front.URL, "http://", "ws://", 1)
}

func (a *apiTopology) tenant() string { return a.gw.tenant.String() }

// online registers sip's presence socket on the api and waits for its online
// fact.
func (a *apiTopology) online(sip string) net.Conn {
	a.t.Helper()
	c := a.gw.register(sip)
	waitOnline(a.t, a.gw.srv, a.tenant(), sip)
	return c
}

// call puts a caller in a fresh room on gateway s and routes target there, as
// its IVR does. The ring's outcome arrives on the returned channel.
func (a *apiTopology) call(s *Server, target ivrdrive.Target) (room.RoomID, *room.Participant, uuid.UUID, <-chan string) {
	a.t.Helper()
	rid := room.RoomID(a.tenant() + "/call-" + uuid.NewString())
	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		a.t.Fatalf("join caller: %v", err)
	}
	id := a.wl.open(string(rid))
	out := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		o, _ := s.agentRouter.RingNoHandoff(ctx, string(rid), target)
		out <- o
	}()
	a.t.Cleanup(func() {
		cancel()
		<-done
	})
	return rid, caller, id, out
}

// statuses is every agent.presence status published on c so far.
func statuses(c *captureSink) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.statuses...)
}

func roomName(rid room.RoomID) string {
	_, name, _ := strings.Cut(string(rid), "/")
	return name
}

// An agent whose presence socket is on the api is rung by the gateway over
// the bus and answers with a call socket the api relays to the gateway.
func TestAgentOnApiAnswersGatewayCall(t *testing.T) {
	t.Parallel()
	a := newAPITopology(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, ring: 30}, nil)
	pres := a.online("alice")

	rid, caller, _, done := a.call(a.gw.srv, ivrdrive.Target{Team: "sales", Label: "Lead"})
	in := a.gw.readUntil(pres, msgIncoming)
	if in.Room != roomName(rid) || in.From != "Lead" {
		t.Fatalf("incoming %+v, want room %s from Lead", in, roomName(rid))
	}
	c := a.gw.dialAs("alice")
	a.gw.send(c, msg{Type: msgJoin, Room: in.Room})
	a.gw.readUntil(c, msgJoined)
	if o := outcome(t, done); o != "completed" {
		t.Fatalf("ring outcome %q, want completed", o)
	}
	r, ok := a.gw.srv.rooms.Get(rid)
	if !ok || !hasParticipant(r, caller.ID()) || len(r.Participants()) != 2 {
		t.Fatal("the agent's call socket did not join the caller's room on the gateway")
	}
	if got := a.store.Status(context.Background(), a.tenant(), "alice"); got != presence.StatusOnCall {
		t.Fatalf("alice %q, want on_call", got)
	}
}

// A decline read on the api's socket reaches the gateway ringing the agent
// over the bus and advances its ring at once.
func TestAgentOnApiDeclines(t *testing.T) {
	t.Parallel()
	const ringTime = 5 * time.Second
	a := newAPITopology(t, gwTeams{members: map[string][]string{"sales": {"alice", "bob"}}, strategy: "sequential", ring: int(ringTime / time.Second)}, nil)
	alice, bob := a.online("alice"), a.online("bob")

	rid, _, _, _ := a.call(a.gw.srv, ivrdrive.Target{Team: "sales", Label: "Lead"})
	name := roomName(rid)
	a.gw.readUntil(alice, msgIncoming)
	t0 := time.Now()
	a.gw.send(alice, msg{Type: msgDecline, Room: name})
	if m := readWithin(t, alice, msgCancelRing, 2*time.Second); m.Room != name {
		t.Fatalf("alice cancel %+v", m)
	}
	if in := readWithin(t, bob, msgIncoming, 2*time.Second); in.Room != name {
		t.Fatalf("bob incoming %+v", in)
	}
	if d := time.Since(t0); d >= ringTime/2 {
		t.Fatalf("bob rung %v after the decline: it waited out alice's ring", d)
	}
}

// The wrap-up form of a call on the gateway reaches the agent's socket on the
// api.
func TestWrapUpFormReachesApiSocket(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"sales": 30}, true)
	a := newAPITopology(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, ring: 30}, wl)
	pres := a.online("alice")

	_, caller, callID, done := a.call(a.gw.srv, ivrdrive.Target{Team: "sales", Label: "Lead"})
	a.gw.answerAs("alice", pres)
	outcome(t, done)
	caller.Leave()
	m := a.gw.readUntil(pres, msgWrapUp)
	if m.CallID != callID.String() || !m.RequireDisposition {
		t.Fatalf("wrap-up %+v, want call %s, required", m, callID)
	}
	if got := a.store.Status(context.Background(), a.tenant(), "alice"); got != presence.StatusWrapUp {
		t.Fatalf("alice %q, want wrap_up", got)
	}
}

// A page refreshed mid-call registers on the api, which offers the call to
// resume from the fact the gateway holding the call wrote.
func TestResumeOfferedFromFactOnApi(t *testing.T) {
	t.Parallel()
	a := newAPITopology(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, ring: 30}, nil)
	pres := a.online("alice")
	rid, _, _, done := a.call(a.gw.srv, ivrdrive.Target{Team: "sales", Label: "Lead"})
	call := a.gw.answerAs("alice", pres)
	outcome(t, done)

	// The refresh drops both sockets; the call socket's drop leaves the
	// gateway holding alice's slot.
	_ = call.Close()
	_ = pres.Close()
	waitState(a.gw, roomName(rid), room.StateReconnecting)

	again := a.gw.dialAs("alice")
	a.gw.send(again, msg{Type: msgRegister})
	if m := a.gw.readUntil(again, msgResumeCall); m.Room != roomName(rid) {
		t.Fatalf("resume-call %+v, want room %s", m, roomName(rid))
	}
}

// The api restarting mid-ring drops the agent's socket; the SDK's reconnect
// lands on the new api process, and the ring it was shown is still withdrawn,
// by the gateway's cancel or at the ring's expiry (read from the last-ring
// fact), never left up.
func TestApiRestartMidRing(t *testing.T) {
	t.Parallel()
	a := newAPITopology(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, strategy: "sequential", ring: 1}, nil)
	pres := a.online("alice")
	rid, _, _, _ := a.call(a.gw.srv, ivrdrive.Target{Team: "sales", Label: "Lead"})
	if in := a.gw.readUntil(pres, msgIncoming); in.Room != roomName(rid) {
		t.Fatalf("incoming %+v", in)
	}

	a.api.Close() // the api stops: its sockets close, the agent goes offline
	_ = pres.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		if _, err := tryRead(pres); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("the stopped api kept the socket open")
			}
			break
		}
	}
	a.startAPI()
	again := a.gw.register("alice")
	if m := readWithin(t, again, msgCancelRing, 5*time.Second); m.Room != roomName(rid) {
		t.Fatalf("cancel %+v, want room %s", m, roomName(rid))
	}
}

// A register that reaches a gateway (an old api relaying it) is refused with
// an error and closed: the gateway serves no presence socket.
func TestGatewayRefusesRegister(t *testing.T) {
	t.Parallel()
	a := newAPITopology(t, gwTeams{}, nil)
	ts := httptest.NewServer(a.gw.srv.Handler()) // the gateway's own listener
	t.Cleanup(ts.Close)
	direct := &callHarness{t: t, tenant: a.gw.tenant, srv: a.gw.srv, url: strings.Replace(ts.URL, "http://", "ws://", 1)}

	c := direct.dialAs("alice")
	direct.send(c, msg{Type: msgRegister})
	if m := direct.read(c); m.Type != msgError || m.Reason != reasonRegisterOnAPI {
		t.Fatalf("got %+v, want error %q", m, reasonRegisterOnAPI)
	}
	if _, err := tryRead(c); err == nil {
		t.Fatal("the gateway kept a register's socket open")
	}
	if a.store.IsOnline(context.Background(), a.tenant(), "alice") {
		t.Fatal("a register on the gateway put the agent online")
	}
}

// A gateway stopping leaves the agents on the api alone: the online fact
// stays, nobody is published offline, and another gateway rings them.
func TestGatewayStopKeepsAgentOnline(t *testing.T) {
	t.Parallel()
	a := newAPITopology(t, gwTeams{members: map[string][]string{"sales": {"alice"}}, ring: 30}, nil)
	pres := a.online("alice")
	before := len(statuses(a.sink))

	// The gateway stops: it drains (nothing is live) and its listener goes.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if left := a.gw.srv.Drain(ctx); left != 0 {
		t.Fatalf("drain left %d calls", left)
	}
	nothingOf(t, pres, msgSuperseded, 30*time.Millisecond)
	if !a.store.IsOnline(context.Background(), a.tenant(), "alice") {
		t.Fatal("alice went offline with the gateway")
	}
	for _, st := range statuses(a.sink)[before:] {
		if st == presence.StatusOffline {
			t.Fatal("offline published when the gateway stopped")
		}
	}

	second := a.gateway("gw-2")
	rid, _, _, _ := a.call(second, ivrdrive.Target{Team: "sales", Label: "Lead"})
	if in := a.gw.readUntil(pres, msgIncoming); in.Room != roomName(rid) {
		t.Fatalf("incoming from the second gateway %+v, want %s", in, roomName(rid))
	}
}
