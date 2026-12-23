package signaling

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/trunkselect"
	"github.com/shridarpatil/tring/internal/wrapup"
)

// wrapCallLog is connectCallLog with a call row per room (CallID is Nil for a
// room no call was opened in, as callcdr's is) and recorded wrap-up calls.
type wrapCallLog struct {
	*connectCallLog
	wmu        sync.Mutex
	secs       map[string]int // team → wrap-up seconds; "" is the tenant default
	require    bool
	rooms      map[string]uuid.UUID
	teams      []string    // WrapUpSettings lookups, in order
	begins     []uuid.UUID // BeginWrapUp call ids
	beginTeams []string    // BeginWrapUp teams, in order
	beginEnds  []time.Time // BeginWrapUp deadlines, in order
	timeouts   []uuid.UUID // TimeoutWrapUp call ids
	closed     map[uuid.UUID]bool
	gate       chan struct{} // when set, WrapUpSettings blocks until it is closed
	// beginGate, when set, holds BeginWrapUp until it is closed; beginErr
	// makes it fail. onBegin, when set, runs as BeginWrapUp is entered.
	beginGate chan struct{}
	beginErr  error
	onBegin   func()
	// afterBegin, when set, runs once BeginWrapUp has answered: what the
	// api does right after the row was begun.
	afterBegin func(callID uuid.UUID)
}

// errRowClosed is the fake's BeginWrapUp answer for a closed row, as
// callcdr.ErrWrapUpClosed is the real one's.
var errRowClosed = errors.New("call already wrapped up")

func newWrapCallLog(secs map[string]int, require bool) *wrapCallLog {
	return &wrapCallLog{connectCallLog: newConnectCallLog(), secs: secs, require: require, rooms: map[string]uuid.UUID{}, closed: map[uuid.UUID]bool{}}
}

// open gives roomID a call row, as Started does for a real call.
func (w *wrapCallLog) open(roomID string) uuid.UUID {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	id := uuid.New()
	w.rooms[roomID] = id
	return id
}

func (w *wrapCallLog) StartedOutbound(ctx context.Context, tenant uuid.UUID, roomID, from, to, ref string, pid room.ParticipantID) room.TrackSink {
	w.wmu.Lock()
	w.rooms[roomID] = w.id
	w.wmu.Unlock()
	return w.connectCallLog.StartedOutbound(ctx, tenant, roomID, from, to, ref, pid)
}

func (w *wrapCallLog) CallID(roomID string) uuid.UUID {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	return w.rooms[roomID]
}

func (w *wrapCallLog) WrapUpSettings(_ context.Context, _ uuid.UUID, team string) (int, bool, error) {
	w.wmu.Lock()
	w.teams = append(w.teams, team)
	secs, ok := w.secs[team]
	if !ok {
		secs = w.secs[""]
	}
	gate := w.gate
	w.wmu.Unlock()
	if gate != nil {
		<-gate
	}
	return secs, w.require, nil
}

func (w *wrapCallLog) BeginWrapUp(_ context.Context, _, callID uuid.UUID, _ string, _ bool, team string, endsAt time.Time) error {
	w.wmu.Lock()
	gate, onBegin := w.beginGate, w.onBegin
	w.wmu.Unlock()
	if onBegin != nil {
		onBegin()
	}
	if gate != nil {
		<-gate
	}
	w.wmu.Lock()
	w.begins = append(w.begins, callID)
	w.beginTeams = append(w.beginTeams, team)
	w.beginEnds = append(w.beginEnds, endsAt)
	err := w.beginErr
	if w.closed[callID] {
		err = errRowClosed
	}
	after := w.afterBegin
	w.wmu.Unlock()
	if after != nil && err == nil {
		after(callID)
	}
	return err
}

// TimeoutWrapUp closes the row, winning only if it was open.
func (w *wrapCallLog) TimeoutWrapUp(_ context.Context, _, callID uuid.UUID) (bool, error) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	w.timeouts = append(w.timeouts, callID)
	won := !w.closed[callID]
	w.closed[callID] = true
	return won, nil
}

func (w *wrapCallLog) calls() (teams []string, begins, timeouts []uuid.UUID) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	return append([]string(nil), w.teams...), append([]uuid.UUID(nil), w.begins...), append([]uuid.UUID(nil), w.timeouts...)
}

// wrapHarness is a callHarness on a real presence store whose call log serves
// wrap-up settings, with team membership for team rings.
type wrapHarness struct {
	*callHarness
	wl   *wrapCallLog
	pstr *presence.Store
	sink *captureSink
}

func newWrapHarness(t *testing.T, wl *wrapCallLog, members map[string][]string, results ...connectLeg) *wrapHarness {
	t.Helper()
	pstr := testPresence(t)
	sink := &captureSink{}
	h := &callHarness{t: t, tenant: uuid.New(), o: newConnectOriginator(results...), cl: wl.connectCallLog}
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	trunks := fakeTrunkResolver{trunks: []trunkselect.Trunk{{E164: "+912240000000", Name: "t_0a1b2c3d4e5f"}}}
	h.srv = New(Config{
		SFU: sf, Originator: h.o, Trunks: trunks, Calls: wl, JWTSecret: []byte(testControlSecret),
		Presence: pstr, Events: sink, Teams: queueTeams{members: members}, Availability: fakeAvailability{true},
	})
	ts := apiFront(t, h.srv)
	h.url = strings.Replace(ts.URL, "http://", "ws://", 1)
	wh := &wrapHarness{callHarness: h, wl: wl, pstr: pstr, sink: sink}
	h.pres = wh.online("alice")
	return wh
}

// online registers sip's presence socket and waits until the store has them
// online: ready is sent before that write, and a ring or click-to-call reads it.
func (h *wrapHarness) online(sip string) net.Conn {
	h.t.Helper()
	c := h.register(sip)
	h.waitStatus(sip, presence.StatusOnline)
	return c
}

// register opens sip's presence socket and reads past ready.
func (h *callHarness) register(sip string) net.Conn {
	h.t.Helper()
	c := h.dialAs(sip)
	h.send(c, msg{Type: msgRegister})
	if m := h.read(c); m.Type != msgReady {
		h.t.Fatalf("presence %s: got %+v, want ready", sip, m)
	}
	return c
}

// teamCall puts a caller in a fresh room with a call row and rings team for
// it, as the IVR's Transfer node does. It returns the room and its caller.
func (h *wrapHarness) teamCall(team string) (room.RoomID, *room.Participant, uuid.UUID) {
	h.t.Helper()
	rid := room.RoomID(h.tenant.String() + "/call-" + uuid.NewString())
	caller, err := h.srv.rooms.Join(rid, "caller")
	if err != nil {
		h.t.Fatalf("join caller: %v", err)
	}
	id := h.wl.open(string(rid))
	go func() {
		_, _ = h.srv.agentRouter.RingNoHandoff(context.Background(), string(rid), ivrdrive.Target{Team: team, Label: "Caller"})
	}()
	return rid, caller, id
}

// answerAs answers the ring on sip's presence socket the way the widget does.
func (h *callHarness) answerAs(sip string, pres net.Conn) net.Conn {
	h.t.Helper()
	in := h.readUntil(pres, msgIncoming)
	c := h.dialAs(sip)
	h.send(c, msg{Type: msgJoin, Room: in.Room})
	h.readUntil(c, msgJoined)
	return c
}

func (h *wrapHarness) status(sip string) string {
	return h.pstr.Status(context.Background(), h.tenant.String(), sip)
}

func (h *wrapHarness) waitStatus(sip, want string) {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for h.status(sip) != want {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s presence = %q, want %q", sip, h.status(sip), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// noWrapUp asserts that c receives no wrap-up message within d.
func noWrapUp(t *testing.T, c net.Conn, d time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	for {
		m, err := tryRead(c)
		if err != nil {
			return
		}
		if m.Type == msgWrapUp {
			t.Fatalf("got %+v, want no wrap-up", m)
		}
	}
}

// inWrapUp reports whether the shared facts have sip in a wrap-up: the only
// place a wrap-up is kept.
func inWrapUp(s *Server, tenant, sip string) bool {
	_, ok := s.cfg.Presence.WrapUpFor(context.Background(), tenant, sip)
	return ok
}

// apiEnd ends sip's wrap-up of callID the way the api does once it closed the
// row (a save, or its sweep at the deadline): wrapup.Ender over the shared
// store and bus. The gateway takes no part.
func apiEnd(s *Server, tenant, sip string, callID uuid.UUID) {
	e := &wrapup.Ender{Presence: s.cfg.Presence, Events: s.cfg.Events, Bus: s.cfg.Bus, Availability: s.cfg.Availability}
	e.End(context.Background(), uuid.MustParse(tenant), sip, callID.String(), wrapup.Ending{Won: true})
}

func TestWrapUpStartsAfterAnsweredCall(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"sales": 30}, true)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)

	caller.Leave()
	m := h.readUntil(h.pres, msgWrapUp)
	if m.CallID != callID.String() || !m.RequireDisposition {
		t.Fatalf("wrap-up %+v, want call_id %s and require_disposition", m, callID)
	}
	ends, err := time.Parse(time.RFC3339, m.EndsAt)
	if err != nil {
		t.Fatalf("ends_at %q: %v", m.EndsAt, err)
	}
	if d := time.Until(ends); d < 27*time.Second || d > 31*time.Second {
		t.Fatalf("ends_at is %v away, want ≈30s", d)
	}
	if got := h.status("alice"); got != presence.StatusWrapUp {
		t.Fatalf("presence = %q, want wrap_up", got)
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 0 {
		t.Fatalf("ring candidates = %v, want none during wrap-up", got)
	}
	teams, begins, _ := wl.calls()
	if len(teams) != 1 || teams[0] != "sales" {
		t.Fatalf("settings looked up for %v, want [sales]", teams)
	}
	if len(begins) != 1 || begins[0] != callID {
		t.Fatalf("BeginWrapUp calls %v, want [%s]", begins, callID)
	}
	// The row carries the deadline the form shows (to the second), for the
	// api's sweep.
	wl.wmu.Lock()
	rowEnds := wl.beginEnds[0]
	wl.wmu.Unlock()
	if rowEnds.UTC().Format(time.RFC3339) != m.EndsAt {
		t.Fatalf("row deadline %v, form ends_at %s: want the same", rowEnds, m.EndsAt)
	}
}

func TestNoWrapUpWhenOff(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"sales": 0}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, _ := h.teamCall("sales")
	h.answerAs("alice", h.pres)

	before := time.Now()
	caller.Leave()
	h.waitStatus("alice", presence.StatusOnline)
	// The online marker is written just before the freed-at stamp.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		freed, ok := h.pstr.FreedAt(context.Background(), h.tenant.String(), "alice")
		if ok && !freed.Before(before) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("freed-at = %v (ok=%v), want stamped at call end (after %v)", freed, ok, before)
		}
	}
	noWrapUp(t, h.pres, 200*time.Millisecond)
	if _, begins, _ := wl.calls(); len(begins) != 0 {
		t.Fatalf("BeginWrapUp called %v with wrap-up off", begins)
	}
}

// A call that never connected leaves nothing to wrap up: a click-to-call
// whose customer didn't answer, and the agent's own dial that failed.
func TestNoWrapUpWhenNotConnected(t *testing.T) {
	t.Run("click-to-call", func(t *testing.T) {
		wl := newWrapCallLog(map[string]int{"": 30}, false)
		h := newWrapHarness(t, wl, nil, connectLeg{err: errors.New("480 Temporarily Unavailable")})
		h.call()
		agent := h.answer()
		waitEnd(t, h.cl)
		h.readUntil(agent, msgEnded)
		h.waitStatus("alice", presence.StatusOnline)
		noWrapUp(t, h.pres, 200*time.Millisecond)
	})
	t.Run("dial", func(t *testing.T) {
		wl := newWrapCallLog(map[string]int{"": 30}, false)
		h := newWrapHarness(t, wl, nil, connectLeg{err: errors.New("480 Temporarily Unavailable")})
		c := h.dial()
		h.send(c, msg{Type: msgJoin, Room: "r1"})
		h.readUntil(c, msgJoined)
		h.send(c, msg{Type: msgDial, To: "9812345678"})
		h.readUntil(c, msgError)
		h.send(c, msg{Type: msgBye})
		h.waitStatus("alice", presence.StatusOnline)
		noWrapUp(t, h.pres, 200*time.Millisecond)
	})
}

// An agent who hands the call to someone else is done with it: no wrap-up.
func TestTransferAwaySkipsWrapUp(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}, "support": {}})
	_, caller, _ := h.teamCall("sales")
	agent := h.answerAs("alice", h.pres)

	h.send(agent, msg{Type: msgTransfer, ToTeam: "support"})
	h.readUntil(agent, msgEnded)
	h.waitStatus("alice", presence.StatusOnline)
	noWrapUp(t, h.pres, 200*time.Millisecond)
	if inWrapUp(h.srv, h.tenant.String(), "alice") {
		t.Fatal("transferring agent entered wrap-up")
	}
	caller.Leave()
}

// An agent on two legs at once wraps up only when the last one ends, for that
// leg's call.
func TestWrapUpWaitsForLastLeg(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, nil)
	tenant := h.tenant.String()
	leg := func(name string) (*room.Participant, uuid.UUID) {
		rid := room.RoomID(tenant + "/" + name)
		if _, err := h.srv.rooms.Join(rid, "caller"); err != nil {
			t.Fatal(err)
		}
		p, err := h.srv.rooms.Join(rid, "alice")
		if err != nil {
			t.Fatal(err)
		}
		id := wl.open(string(rid))
		h.srv.holdAgentLeg(p, tenant, "alice", nil, "")
		h.srv.markLegsConnected(rid)
		return p, id
	}
	p1, _ := leg("one")
	p2, id2 := leg("two")

	p1.Leave()
	noWrapUp(t, h.pres, 200*time.Millisecond)
	if got := h.status("alice"); got != presence.StatusOnCall {
		t.Fatalf("presence = %q with a leg still up, want on_call", got)
	}
	p2.Leave()
	if m := h.readUntil(h.pres, msgWrapUp); m.CallID != id2.String() {
		t.Fatalf("wrap-up for %s, want the last leg's call %s", m.CallID, id2)
	}
	h.waitStatus("alice", presence.StatusWrapUp)
}

// The api ends a wrap-up the gateway started: its form closes, the agent is
// online and ringable again, and the gateway closes no row of its own.
func TestApiEndClosesFormAndFreesAgent(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	h.readUntil(h.pres, msgWrapUp)

	apiEnd(h.srv, h.tenant.String(), "alice", uuid.New()) // another call's: no effect
	if got := h.status("alice"); got != presence.StatusWrapUp {
		t.Fatalf("presence after another call's end = %q, want wrap_up", got)
	}
	apiEnd(h.srv, h.tenant.String(), "alice", callID)
	for {
		if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID == callID.String() {
			break
		}
	}
	if got := h.status("alice"); got != presence.StatusOnline {
		t.Fatalf("presence after the end = %q, want online", got)
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 1 {
		t.Fatalf("ring candidates = %v, want alice back", got)
	}
	if _, _, timeouts := wl.calls(); len(timeouts) != 0 {
		t.Fatalf("the gateway closed rows %v, want none", timeouts)
	}
}

// A ring, and a transfer to the agent by name, skip an agent in wrap-up: the
// shared fact says so, with nothing about it in the gateway's memory.
func TestRingSkipsAgentInWrapUp(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, _ := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	h.readUntil(h.pres, msgWrapUp)

	tenant := h.tenant.String()
	if got := ringAllCandidates(t, h.srv, tenant); len(got) != 0 {
		t.Fatalf("ring-all candidates = %v, want none during wrap-up", got)
	}
	cands, _, cleanup := h.srv.Prepare(context.Background(), tenant+"/probe", ivrdrive.Target{Team: "sales"}, false,
		func(context.Context) []string { return []string{"alice"} }, "", "")
	defer cleanup()
	if got := cands(context.Background()); len(got) != 0 {
		t.Fatalf("team ring candidates = %v, want none during wrap-up", got)
	}
	if h.srv.targetReachable(context.Background(), tenant, "alice", "") {
		t.Fatal("transfer target alice reachable during wrap-up")
	}
}

// A page refresh mid-wrap-up keeps the timer and shows the form again with
// the original deadline.
func TestWrapUpResentOnReconnect(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, true)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	first := h.readUntil(h.pres, msgWrapUp)

	_ = h.pres.Close()
	h.waitStatus("alice", presence.StatusOffline)
	pres := h.register("alice")
	again := h.readUntil(pres, msgWrapUp)
	if again.CallID != callID.String() || again.EndsAt != first.EndsAt || !again.RequireDisposition {
		t.Fatalf("re-sent wrap-up %+v, want %+v", again, first)
	}
	h.waitStatus("alice", presence.StatusWrapUp)
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 0 {
		t.Fatalf("ring candidates = %v after reconnect, want none during wrap-up", got)
	}
}

// Placing a call ends the agent's wrap-up first (as a timeout, closing its
// row), so they are never in both states.
func TestDialDuringWrapUpEndsIt(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}}, connectLeg{err: errors.New("486 Busy")})
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	h.readUntil(h.pres, msgWrapUp)

	c := h.dial()
	h.send(c, msg{Type: msgJoin, Room: "next"})
	h.readUntil(c, msgJoined)
	h.send(c, msg{Type: msgDial, To: "9812345678"})
	select {
	case <-h.o.dialed:
	case <-time.After(2 * time.Second):
		t.Fatal("the dial was never placed")
	}
	if inWrapUp(h.srv, h.tenant.String(), "alice") {
		t.Fatal("wrap-up still active when the call was placed")
	}
	if _, _, timeouts := wl.calls(); len(timeouts) != 1 || timeouts[0] != callID {
		t.Fatalf("TimeoutWrapUp calls %v, want [%s]", timeouts, callID)
	}
	h.readUntil(h.pres, msgWrapUpEnd)
}

// The wrap-up follows the team whose ring reached the agent who ends the
// call, not the team the call first queued in.
func TestTransferredTeamSettingsApply(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"A": 0, "B": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"A": {"alice"}, "B": {"bob"}})
	bobPres := h.online("bob")
	_, caller, callID := h.teamCall("A")
	alice := h.answerAs("alice", h.pres)

	h.send(alice, msg{Type: msgTransfer, ToTeam: "B"})
	h.readUntil(alice, msgEnded)
	h.answerAs("bob", bobPres)

	caller.Leave()
	m := h.readUntil(bobPres, msgWrapUp)
	if m.CallID != callID.String() {
		t.Fatalf("wrap-up %+v, want call_id %s", m, callID)
	}
	ends, _ := time.Parse(time.RFC3339, m.EndsAt)
	if d := time.Until(ends); d < 27*time.Second || d > 31*time.Second {
		t.Fatalf("ends_at is %v away, want ≈30s (team B)", d)
	}
	if teams, _, _ := wl.calls(); len(teams) != 1 || teams[0] != "B" {
		t.Fatalf("settings looked up for %v, want [B] (alice transferred away)", teams)
	}
	wl.wmu.Lock()
	beginTeams := append([]string(nil), wl.beginTeams...)
	wl.wmu.Unlock()
	if len(beginTeams) != 1 || beginTeams[0] != "B" {
		t.Fatalf("BeginWrapUp teams %v, want [B] (the labels follow team B)", beginTeams)
	}
	noWrapUp(t, h.pres, 200*time.Millisecond)
}

// An agent who went Away during wrap-up leaves it as Away: the dashboard reads
// that as online + unavailable, so the last publish must be online (with no
// idle clock restart), never a stale wrap_up.
func TestWrapUpEndWhileAwayPublishesOnline(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	h.readUntil(h.pres, msgWrapUp)
	// The api writes the cached flag (which rings and this read) before it pushes.
	h.pstr.SetAvailability(context.Background(), h.tenant.String(), "alice", false)
	go agentsOf(h.srv).PushAvailability(h.tenant.String(), "alice", false)
	h.readUntil(h.pres, msgAvailability)

	apiEnd(h.srv, h.tenant.String(), "alice", callID)
	h.readUntil(h.pres, msgWrapUpEnd)
	h.sink.mu.Lock()
	n := len(h.sink.statuses)
	last, idle := h.sink.statuses[n-1], h.sink.idleSince[len(h.sink.idleSince)-1]
	h.sink.mu.Unlock()
	if last != presence.StatusOnline || idle != nil {
		t.Fatalf("last publish = %q (idle_since %v), want online with no idle_since", last, idle)
	}
	if got := h.status("alice"); got != presence.StatusOnline {
		t.Fatalf("presence = %q, want online", got)
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 0 {
		t.Fatalf("ring candidates = %v, want none while Away", got)
	}
}

// A CRM click-to-call from an agent in wrap-up ends the wrap-up (as a
// timeout, closing its row) and places the call, instead of refusing them as
// busy.
func TestClickToCallDuringWrapUpEndsIt(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}}, newConnectLeg("out-client"))
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	h.readUntil(h.pres, msgWrapUp)

	req := httptest.NewRequest(http.MethodPost, "/control/call", strings.NewReader(`{"agent_sip":"alice","to":"9812345678","agent_label":"Lead 42"}`))
	req.Header.Set("Authorization", "Bearer "+controlToken(t, authtoken.AudControl, h.tenant, time.Minute))
	rec := httptest.NewRecorder()
	h.srv.ControlHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("control call: %d %s, want 201", rec.Code, rec.Body)
	}
	if inWrapUp(h.srv, h.tenant.String(), "alice") {
		t.Fatal("wrap-up still active after the call was placed")
	}
	if _, _, timeouts := wl.calls(); len(timeouts) != 1 || timeouts[0] != callID {
		t.Fatalf("TimeoutWrapUp calls %v, want [%s]", timeouts, callID)
	}
	h.readUntil(h.pres, msgWrapUpEnd)
	h.answer() // the call proceeds: alice is rung for it and joins
}

// The wrap-up decision reads the DB, so the call's end must not wait on it:
// the other party is hung up and the call settled while the lookup is still
// out, and meanwhile the agent stays on_call — never ringable — until it lands.
func TestCallEndDoesNotWaitForWrapUpLookup(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, callID := h.teamCall("sales")
	agent := h.answerAs("alice", h.pres)
	gate := make(chan struct{})
	wl.wmu.Lock()
	wl.gate = gate
	wl.wmu.Unlock()
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	h.send(agent, msg{Type: msgBye})
	if got := waitEnd(t, h.cl); !strings.HasPrefix(got, "ended:") {
		t.Fatalf("settled %q, want ended", got)
	}
	waitGone(t, h.srv, caller.Room().ID(), caller.ID())
	if !h.srv.agentOnCall(h.tenant.String(), "alice") {
		t.Fatal("agent read as free while the wrap-up decision is pending")
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 0 {
		t.Fatalf("ring candidates = %v while the wrap-up decision is pending, want none", got)
	}
	if got := h.status("alice"); got != presence.StatusOnCall {
		t.Fatalf("presence = %q while the decision is pending, want on_call", got)
	}

	close(gate)
	if m := h.readUntil(h.pres, msgWrapUp); m.CallID != callID.String() {
		t.Fatalf("wrap-up %+v, want call_id %s", m, callID)
	}
	h.waitStatus("alice", presence.StatusWrapUp)
	if h.srv.agentOnCall(h.tenant.String(), "alice") {
		t.Fatal("agent still on a call after entering wrap-up")
	}
}

// A dial placed while the wrap-up's row is still being written ends that
// wrap-up; the write finishing afterwards must not reopen the form over the
// new call or mark the agent wrap_up again. The ended leg holds no routing
// reservation here — as when its claim was lost or expired mid-call — since a
// held one refuses the dial's join until the release lands.
func TestDialDuringWrapUpBeginNoStaleWrapUp(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, nil, connectLeg{err: errors.New("486 Busy")})
	gate := make(chan struct{})
	wl.beginGate = gate
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	tenant := h.tenant.String()
	rid := room.RoomID(tenant + "/prev")
	if _, err := h.srv.rooms.Join(rid, "caller"); err != nil {
		t.Fatal(err)
	}
	p, err := h.srv.rooms.Join(rid, "alice")
	if err != nil {
		t.Fatal(err)
	}
	callID := wl.open(string(rid))
	h.srv.holdAgentLeg(p, tenant, "alice", nil, "")
	h.srv.markLegsConnected(rid)
	p.Leave()
	for deadline := time.Now().Add(2 * time.Second); !inWrapUp(h.srv, tenant, "alice"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("wrap-up never started")
		}
	}

	c := h.dial()
	h.send(c, msg{Type: msgJoin, Room: "next"})
	h.readUntil(c, msgJoined)
	h.send(c, msg{Type: msgDial, To: "9812345678"})
	select {
	case <-h.o.dialed:
	case <-time.After(2 * time.Second):
		t.Fatal("the dial was never placed")
	}
	if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end %+v, want call_id %s", end, callID)
	}

	close(gate)
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, begins, _ := wl.calls(); len(begins) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("BeginWrapUp never returned")
		}
	}
	noWrapUp(t, h.pres, 300*time.Millisecond)
	if got := h.status("alice"); got != presence.StatusOnCall {
		t.Fatalf("presence = %q, want on_call (still in the dial's room)", got)
	}
	if inWrapUp(h.srv, tenant, "alice") {
		t.Fatal("wrap-up reopened after the dial ended it")
	}
}

// A failed BeginWrapUp leaves no row to save the form into: the agent goes
// straight back online and never sees the form.
func TestWrapUpBeginFailureSkipsWrapUp(t *testing.T) {
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	wl.beginErr = errors.New("db down")
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	_, caller, _ := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, begins, _ := wl.calls(); len(begins) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("BeginWrapUp never called")
		}
	}
	h.waitStatus("alice", presence.StatusOnline)
	noWrapUp(t, h.pres, 300*time.Millisecond)
	if inWrapUp(h.srv, h.tenant.String(), "alice") {
		t.Fatal("agent still in wrap-up after BeginWrapUp failed")
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 1 {
		t.Fatalf("ring candidates = %v, want alice back", got)
	}
}

// The dashboard hears wrap_up before the row is begun: until then nothing but
// this gateway can end the wrap-up, so the online an api publishes when it
// ends it (save or sweep) can never arrive first.
func TestWrapUpShownOnDashboardBeforeRowBegun(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	var atBegin []string
	wl.onBegin = func() {
		h.sink.mu.Lock()
		atBegin = append([]string(nil), h.sink.statuses...)
		h.sink.mu.Unlock()
	}
	_, caller, _ := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	h.readUntil(h.pres, msgWrapUp)
	if n := len(atBegin); n == 0 || atBegin[n-1] != presence.StatusWrapUp {
		t.Fatalf("dashboard statuses when the row was begun: %v, want wrap_up last", atBegin)
	}
}

// An api ending the wrap-up right after its row is written (the sweep, its
// deadline already past) wins over the form still to go out: the gateway
// sends no form for a wrap-up whose fact is gone, and the agent is not put
// back in wrap-up.
func TestNoFormAfterApiEndedWrapUp(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, nil)
	gate := make(chan struct{})
	wl.beginGate = gate
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	tenant := h.tenant.String()
	rid := room.RoomID(tenant + "/prev")
	if _, err := h.srv.rooms.Join(rid, "caller"); err != nil {
		t.Fatal(err)
	}
	p, err := h.srv.rooms.Join(rid, "alice")
	if err != nil {
		t.Fatal(err)
	}
	callID := wl.open(string(rid))
	h.srv.holdAgentLeg(p, tenant, "alice", nil, "")
	h.srv.markLegsConnected(rid)
	p.Leave()
	for deadline := time.Now().Add(2 * time.Second); !inWrapUp(h.srv, tenant, "alice"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("wrap-up never started")
		}
	}

	// The row is begun; at once the api closes it (its deadline passed) and
	// ends the wrap-up, before the gateway checks the fact.
	ended := make(chan struct{})
	wl.wmu.Lock()
	wl.afterBegin = func(id uuid.UUID) {
		wl.wmu.Lock()
		wl.closed[id] = true
		wl.wmu.Unlock()
		apiEnd(h.srv, tenant, "alice", id)
		close(ended)
	}
	wl.wmu.Unlock()
	close(gate)
	<-ended
	if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end %+v, want call_id %s", end, callID)
	}
	// Finding the fact gone, the gateway tries the row (lost: the api closed
	// it) and ends the wrap-up itself, sending a second wrap-up-end: no form
	// may come before it.
	for {
		m := h.read(h.pres)
		if m.Type == msgWrapUp {
			t.Fatalf("got %+v, want no wrap-up", m)
		}
		if m.Type == msgWrapUpEnd {
			break
		}
	}
	if got := h.status("alice"); got != presence.StatusOnline {
		t.Fatalf("presence = %q, want online", got)
	}
	if _, _, timeouts := wl.calls(); len(timeouts) != 1 || timeouts[0] != callID {
		t.Fatalf("timeouts %v, want the row tried once", timeouts)
	}
	if st := lastStatus(h.sink); st != presence.StatusOnline {
		t.Fatalf("last dashboard status %q, want online", st)
	}
}

// wrapUpFactFault is a fact writer whose wrap-up write fails (err) or is
// lost on the way (lost: it answers success and writes nothing).
type wrapUpFactFault struct {
	*presence.Store
	err  error
	lost bool
}

func (f *wrapUpFactFault) SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) error {
	if f.err != nil || f.lost {
		return f.err
	}
	return f.Store.SetWrapUp(ctx, tenant, sip, callID, endsAt, require, ttl)
}

// endedCall answers a team call as alice and ends it, returning its call id.
func (h *wrapHarness) endedCall() uuid.UUID {
	h.t.Helper()
	_, caller, callID := h.teamCall("sales")
	h.answerAs("alice", h.pres)
	caller.Leave()
	return callID
}

// A wrap-up fact write that fails means no wrap-up: no row is begun, no form
// goes out, and the agent is back online and ringable.
func TestFailedWrapUpFactBeginsNoRow(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	h.srv.facts = &wrapUpFactFault{Store: h.pstr, err: errors.New("redis: down")}
	callID := h.endedCall()
	if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end %+v, want call_id %s", end, callID)
	}
	h.waitStatus("alice", presence.StatusOnline)
	if _, begins, _ := wl.calls(); len(begins) != 0 {
		t.Fatalf("rows begun %v, want none", begins)
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 1 {
		t.Fatalf("ring candidates = %v, want alice", got)
	}
	if st := lastStatus(h.sink); st != presence.StatusOnline {
		t.Fatalf("last dashboard status %q, want online", st)
	}
}

// Path (c): the wrap-up fact write is lost (answered, not stored). The
// gateway finds no fact once the row is begun, closes the row as timeout and
// ends the wrap-up, so the dashboard's wrap_up does not stand with no form,
// no fact and nobody to end it.
func TestLostWrapUpFactEndsWrapUp(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	h.srv.facts = &wrapUpFactFault{Store: h.pstr, lost: true}
	callID := h.endedCall()
	for {
		m := h.read(h.pres)
		if m.Type == msgWrapUp {
			t.Fatalf("got %+v, want no form", m)
		}
		if m.Type == msgWrapUpEnd {
			break
		}
	}
	if _, begins, timeouts := wl.calls(); len(begins) != 1 || len(timeouts) != 1 || timeouts[0] != callID {
		t.Fatalf("begins %v timeouts %v, want the row begun and closed", begins, timeouts)
	}
	if st := lastStatus(h.sink); st != presence.StatusOnline {
		t.Fatalf("last dashboard status %q, want online", st)
	}
	if got := ringAllCandidates(t, h.srv, h.tenant.String()); len(got) != 1 {
		t.Fatalf("ring candidates = %v, want alice", got)
	}
}

func lastStatus(c *captureSink) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.statuses) == 0 {
		return ""
	}
	return c.statuses[len(c.statuses)-1]
}

// stalledWrapUpFacts is a fact writer whose wrap-up writes stall while down
// is set: SetWrapUp lands but answers a timeout (its reply was lost), and
// every ClearWrapUp fails, as a stalled Redis's do.
type stalledWrapUpFacts struct {
	*presence.Store
	down atomic.Bool
}

func (f *stalledWrapUpFacts) SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) error {
	err := f.Store.SetWrapUp(ctx, tenant, sip, callID, endsAt, require, ttl)
	if f.down.Load() {
		return context.DeadlineExceeded
	}
	return err
}

func (f *stalledWrapUpFacts) ClearWrapUp(ctx context.Context, tenant, sip, callID string) (bool, error) {
	if f.down.Load() {
		return false, context.DeadlineExceeded
	}
	return f.Store.ClearWrapUp(ctx, tenant, sip, callID)
}

func countStatus(c *captureSink, status string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.statuses {
		if s == status {
			n++
		}
	}
	return n
}

// wantFreedByRefresh checks that alice's wrap-up fact outlived the failed
// clears with no online published, and that one presence refresh, the store
// back, clears it and publishes her online exactly once.
func (h *wrapHarness) wantFreedByRefresh(f *stalledWrapUpFacts) {
	h.t.Helper()
	tenant := h.tenant.String()
	if !inWrapUp(h.srv, tenant, "alice") {
		h.t.Fatal("wrap-up fact gone, want it left by the failed clears")
	}
	onlines := countStatus(h.sink, presence.StatusOnline)
	if got := ringAllCandidates(h.t, h.srv, tenant); len(got) != 0 {
		h.t.Fatalf("ring candidates = %v, want none while the fact stands", got)
	}
	f.down.Store(false)
	h.srv.refreshFacts()
	if inWrapUp(h.srv, tenant, "alice") {
		h.t.Fatal("wrap-up fact still there after a refresh with the store back")
	}
	if got := countStatus(h.sink, presence.StatusOnline) - onlines; got != 1 {
		h.t.Fatalf("%d online published by the refresh, want 1", got)
	}
	if st := lastStatus(h.sink); st != presence.StatusOnline {
		h.t.Fatalf("last dashboard status %q, want online", st)
	}
	if got := ringAllCandidates(h.t, h.srv, tenant); len(got) != 1 {
		h.t.Fatalf("ring candidates = %v, want alice", got)
	}
	h.srv.refreshFacts()
	if got := countStatus(h.sink, presence.StatusOnline) - onlines; got != 1 {
		h.t.Fatalf("%d online published after two refreshes, want 1", got)
	}
}

// A Redis stall when a call ends: the wrap-up fact write lands but times out,
// so the gateway skips the wrap-up and ends it, and the clears fail too. The
// clear is kept and retried by the gateway's presence refresh, which then
// frees the agent: they are not left unringable, and on_call on the
// dashboard, until the fact expires.
func TestStalledWrapUpClearRetriedByRefresh(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	f := &stalledWrapUpFacts{Store: h.pstr}
	f.down.Store(true)
	h.srv.facts = f
	callID := h.endedCall()
	if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end %+v, want call_id %s", end, callID)
	}
	if _, begins, _ := wl.calls(); len(begins) != 0 {
		t.Fatalf("rows begun %v, want none", begins)
	}
	h.wantFreedByRefresh(f)
}

// The same on the new-call path: the agent places a call during wrap-up, the
// row is closed here and the fact clear fails; the refresh retries it.
func TestNewCallFailedWrapUpClearRetriedByRefresh(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	f := &stalledWrapUpFacts{Store: h.pstr}
	h.srv.facts = f
	callID := h.endedCall()
	h.readUntil(h.pres, msgWrapUp)
	f.down.Store(true)
	h.srv.endWrapUpForCall(h.tenant.String(), "alice")
	if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end %+v, want call_id %s", end, callID)
	}
	if _, _, timeouts := wl.calls(); len(timeouts) != 1 || timeouts[0] != callID {
		t.Fatalf("timeouts %v, want the row closed here", timeouts)
	}
	h.wantFreedByRefresh(f)
}

// A begin that fails with anything but a closed row may still have
// committed (its reply lost): the gateway closes the row itself as timed out,
// so the sweep never fires call.wrapped_up for a wrap-up the agent never saw,
// and frees the agent as the row's winner.
func TestWrapUpBeginErrorClosesRow(t *testing.T) {
	t.Parallel()
	wl := newWrapCallLog(map[string]int{"": 30}, false)
	wl.beginErr = errors.New("conn reset after commit")
	h := newWrapHarness(t, wl, map[string][]string{"sales": {"alice"}})
	callID := h.endedCall()
	if end := h.readUntil(h.pres, msgWrapUpEnd); end.CallID != callID.String() {
		t.Fatalf("wrap-up-end %+v, want call_id %s", end, callID)
	}
	if _, begins, timeouts := wl.calls(); len(begins) != 1 || len(timeouts) != 1 || timeouts[0] != callID {
		t.Fatalf("begins %v timeouts %v, want the row begun, then closed here", begins, timeouts)
	}
	h.waitStatus("alice", presence.StatusOnline)
	if st := lastStatus(h.sink); st != presence.StatusOnline {
		t.Fatalf("last dashboard status %q, want online", st)
	}
}
