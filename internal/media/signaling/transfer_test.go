package signaling

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"
	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/routing"
)

// fakeConn is a net.Conn that captures server-written WebSocket frames so a test
// can assert on what handleTransfer sent the agent, without a real socket.
type fakeConn struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (f *fakeConn) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}
func (f *fakeConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (f *fakeConn) Close() error                     { return nil }
func (f *fakeConn) LocalAddr() net.Addr              { return nil }
func (f *fakeConn) RemoteAddr() net.Addr             { return nil }
func (f *fakeConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeConn) SetWriteDeadline(time.Time) error { return nil }

// conn wraps the fake in the signaling *conn the handlers write through.
func (f *fakeConn) conn(pid room.ParticipantID) *conn { return &conn{Conn: f, pid: pid} }

// sawFailed reports whether a transfer-failed frame was written.
func (f *fakeConn) sawFailed() bool { return f.saw(msgTransferFailed) }

// readOnly adapts a Reader to the io.ReadWriter wsutil.ReadServerText wants
// (control-frame writes are discarded — the test never needs them).
type readOnly struct{ io.Reader }

func (readOnly) Write(p []byte) (int, error) { return len(p), nil }

func (f *fakeConn) saw(typ string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := readOnly{bytes.NewReader(f.buf.Bytes())}
	for {
		data, err := wsutil.ReadServerText(r)
		if err != nil {
			return false
		}
		var m msg
		if json.Unmarshal(data, &m) == nil && m.Type == typ {
			return true
		}
	}
}

// waitSaw polls until a frame of the given type has been written (the transfer
// runs in a goroutine, so the write may not have landed yet), or times out.
func waitSaw(t *testing.T, f *fakeConn, typ string) bool {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f.saw(typ) {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// isolationSpy records the deaf / audience hooks a transfer drives, so a test
// can see the waiting agent cut off from the call and restored.
type isolationSpy struct {
	mu   sync.Mutex
	deaf map[room.ParticipantID]bool
	all  map[room.ParticipantID]bool // audience: true = everyone hears them
}

func spyIsolation(s *Server) *isolationSpy {
	sp := &isolationSpy{deaf: map[room.ParticipantID]bool{}, all: map[room.ParticipantID]bool{}}
	s.setDeaf = func(_ room.RoomID, pid room.ParticipantID, on bool) {
		sp.mu.Lock()
		sp.deaf[pid] = on
		sp.mu.Unlock()
	}
	s.setAudience = func(_ room.RoomID, pid room.ParticipantID, all bool, _ []room.ParticipantID) {
		sp.mu.Lock()
		sp.all[pid] = all
		sp.mu.Unlock()
	}
	return sp
}

// isolated reports whether pid is cut off: deaf, and heard by nobody.
func (sp *isolationSpy) isolated(pid room.ParticipantID) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	all, set := sp.all[pid]
	return sp.deaf[pid] && set && !all
}

// The transferring agent stays on the call — cut off from it — until the
// target answers, and only then leaves with a terminal `ended` (so its SDK
// doesn't reconnect into the room and resolve the ring early).
func TestTransferKeepsAgentUntilAnswered(t *testing.T) {
	s := newHandoffServer(t)
	spy := spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/xfer")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	target := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"bob": target.conn("bob-pid")}
	markOnline(s, tenant.String(), "bob")
	s.mu.Unlock()

	fc := &fakeConn{}
	s.mu.Lock()
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()
	go s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "bob"})

	if !waitSaw(t, fc, msgTransferOK) {
		t.Fatal("agent was not told the transfer is ringing")
	}
	waitIncoming(t, target)
	if fc.saw(msgEnded) {
		t.Fatal("agent was dropped before anyone answered")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, agent.ID()) {
		t.Fatal("agent left the call while the target rang")
	}
	if !spy.isolated(agent.ID()) {
		t.Fatal("waiting agent still hears or is heard by the customer")
	}

	if _, err := s.rooms.Join(rid, "bob"); err != nil { // bob answers: joins the call…
		t.Fatalf("join bob: %v", err)
	}
	s.signalRing(rid) // …which resolves the ring (handleWS does this on his join)
	if !waitSaw(t, fc, msgEnded) {
		t.Fatal("agent was not sent a terminal `ended` once the target answered")
	}
	waitGone(t, s, rid, agent.ID())
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("caller was dropped by the answered transfer")
	}
	caller.Leave()
}

// waitIncoming blocks until the target agent has been rung.
func waitIncoming(t *testing.T, target *fakeConn) {
	t.Helper()
	if !waitSaw(t, target, msgIncoming) {
		t.Fatal("transfer target was never rung")
	}
}

// hasParticipant reports whether pid is a current member of the room.
func hasParticipant(r *room.Room, pid room.ParticipantID) bool {
	for _, p := range r.Participants() {
		if p.ID() == pid {
			return true
		}
	}
	return false
}

// waitGone blocks until pid has been removed from the room (or times out).
func waitGone(t *testing.T, s *Server, rid room.RoomID, pid room.ParticipantID) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, pid) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("participant was not removed in time")
}

// An answered transfer of an IVR-routed call hands the paused IVR handoff to the
// answering agent: the transferring agent leaving must NOT resume it (the flow
// would walk on and tear the caller down mid-call), but the target leaving later,
// with the caller still there, does — so the flow's post-call step runs.
func TestAnsweredTransferPassesIVRHandoffToTarget(t *testing.T) {
	s := newHandoffServer(t)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/v-ivr")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	s.setCaller(rid, caller.ID())

	// The IVR is paused in a handoff-wait after routing this call to the agent.
	resume := make(chan struct{})
	target := &fakeConn{}
	s.mu.Lock()
	s.handoffs[rid] = &handoff{caller: caller.ID(), resume: resume}
	s.agents[tenant.String()] = map[string]*conn{"bob": target.conn("bob-pid")}
	markOnline(s, tenant.String(), "bob")
	s.mu.Unlock()

	fc := &fakeConn{}
	go s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "bob"})

	waitIncoming(t, target)
	bob, err := s.rooms.Join(rid, "bob") // bob answers: joins the call…
	if err != nil {
		t.Fatalf("join bob: %v", err)
	}
	s.signalRing(rid)               // …which resolves the ring
	waitGone(t, s, rid, agent.ID()) // only now does the transferring agent leave

	select {
	case <-resume:
		t.Fatal("the transferring agent leaving resumed the IVR while bob is on the call")
	default:
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("caller was removed during the transfer")
	}

	bob.Leave() // bob hangs up with the caller still there → post-call flow
	select {
	case <-resume:
	case <-time.After(time.Second):
		t.Fatal("the IVR handoff was not resumed when the answering agent hung up")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("caller was ended instead of handed back to the IVR")
	}
	caller.Leave()
}

// A self-transfer and a both/neither target are rejected without starting a ring.
func TestHandleTransferValidation(t *testing.T) {
	s := newHandoffServer(t)
	rid := room.RoomID("t/v")
	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	_ = caller
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}

	// self-transfer
	fc := &fakeConn{}
	s.handleTransfer(fc.conn(agent.ID()), agent, uuid.New(), "alice", msg{Type: msgTransfer, ToSip: "alice"})
	if !fc.sawFailed() {
		t.Fatal("self-transfer should be rejected")
	}
	if s.transferActive(rid) {
		t.Fatal("no transfer should be active after a rejected request")
	}
	if r, ok := s.rooms.Get(rid); !ok || len(r.Participants()) != 2 {
		t.Fatalf("agent should not be stranded after a rejected transfer; ok=%v room=%v", ok, r)
	}

	// both targets
	fc2 := &fakeConn{}
	s.handleTransfer(fc2.conn(agent.ID()), agent, uuid.New(), "alice", msg{Type: msgTransfer, ToSip: "bob", ToTeam: "sales"})
	if !fc2.sawFailed() {
		t.Fatal("both-target transfer should be rejected")
	}

	// neither target
	fc3 := &fakeConn{}
	s.handleTransfer(fc3.conn(agent.ID()), agent, uuid.New(), "alice", msg{Type: msgTransfer})
	if !fc3.sawFailed() {
		t.Fatal("empty transfer should be rejected")
	}
	if s.transferActive(rid) {
		t.Fatal("no transfer should be active after rejected requests")
	}
}

// While a transfer is active, an agent leaving must NOT end the lone caller:
// routeEvent's endIfAlone branch must be suppressed so the caller stays on the
// line while the transfer target rings (or the no-answer message plays).
func TestTransferGuardSuppressesAloneTeardown(t *testing.T) {
	s := newHandoffServer(t)
	rid := room.RoomID("t/guard")
	if _, err := s.rooms.Join(rid, "caller"); err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}

	if _, ok := s.beginTransfer(rid); !ok {
		t.Fatal("beginTransfer should succeed")
	}
	agent.Leave() // fires routeEvent EventParticipantLeft synchronously

	// The room must still hold the caller (guard prevented endIfAlone).
	r, ok := s.rooms.Get(rid)
	if !ok || len(r.Participants()) != 1 {
		t.Fatalf("caller should remain during transfer; ok=%v room=%v", ok, r)
	}
}

// failXferMsg counts how many times the blind-transfer no-answer prompt is
// resolved — i.e. how many failed transfers reached playTransferFailMessage. It
// returns "" so the play itself is a no-op; we only assert the fail path RAN.
type failXferMsg struct {
	mu    sync.Mutex
	calls int
}

func (r *failXferMsg) TenantTransferFailedAudio(context.Context, uuid.UUID) (string, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return "", nil
}

func (r *failXferMsg) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// shortTeams resolves a team to fixed members with a 1s ring/wait, so a
// never-answered transfer target times out fast (a to_sip target would use the
// 30s router default).
type shortTeams struct{ members map[string][]string }

func (s shortTeams) TeamSIPs(_ context.Context, _ uuid.UUID, team string) ([]string, error) {
	return s.members[team], nil
}

func (s shortTeams) TeamConfig(_ context.Context, _ uuid.UUID, team string) (routing.TeamConfig, bool, error) {
	if _, ok := s.members[team]; !ok {
		return routing.TeamConfig{}, false, nil
	}
	return routing.TeamConfig{Name: team, RingSeconds: 1, MaxWait: 1}, true, nil
}

// A team transfer whose queue times out must, WITH the caller still on the line,
// resolve + play the tenant's no-answer prompt before hanging the caller up.
// This is the branch the "message not played" report is about. It must run every
// time a transfer fails while the caller is present — the real-world "2nd transfer"
// failure was the caller having already dropped during a SILENT ring (fixed by the
// hold-music fallback), NOT this branch being skipped. Guards that the fail path
// itself is intact.
func TestFailedTransferPlaysNoAnswerMessage(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	xm := &failXferMsg{}
	s := New(Config{
		SFU:             sf,
		Teams:           shortTeams{members: map[string][]string{"sales": {"carol"}}},
		TransferMessage: xm,
	})
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/call")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	s.setCaller(rid, caller.ID())
	agent, err := s.rooms.Join(rid, "agent") // the transferring agent, already on the call
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}

	// carol is reachable at pre-flight (registered) but never joins → the ring times out.
	target := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"carol": target.conn("carol-pid")}
	markOnline(s, tenant.String(), "carol")
	s.mu.Unlock()

	fc := &fakeConn{}
	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "agent", msg{Type: msgTransfer, ToTeam: "sales"})
		close(done)
	}()
	// A team transfer hands the call to the queue and releases the agent, so
	// when the queue times out there is nobody to give the call back to.
	waitIncoming(t, target)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleTransfer did not return (the ring never timed out)")
	}

	if got := xm.count(); got != 1 {
		t.Fatalf("no-answer message resolved %d times, want 1 (a failed transfer did not play its message)", got)
	}
}

// Nobody answers while the transferring agent still waits: the call goes back
// to them — un-muted, hearing the caller again, told "no answer" — and the
// caller keeps the call (no failure message, no hangup). An IVR handoff set
// aside for the ring is restored, so the post-call flow still runs later.
func TestTransferNoAnswerReturnsCallToAgent(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	xm := &failXferMsg{}
	s := New(Config{
		SFU:              sf,
		TransferMessage:  xm,
		TransferTimeouts: fixedTimeout(300 * time.Millisecond),
	})
	spy := spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/back")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	resume := make(chan struct{})
	h := &handoff{caller: caller.ID(), resume: resume}
	target := &fakeConn{}
	fc := &fakeConn{}
	s.mu.Lock()
	s.handoffs[rid] = h
	s.agents[tenant.String()] = map[string]*conn{"carol": target.conn("carol-pid")}
	markOnline(s, tenant.String(), "carol")
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "carol"})
		close(done)
	}()
	waitIncoming(t, target)
	if !spy.isolated(agent.ID()) {
		t.Fatal("waiting agent was not cut off from the call while the target rang")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the ring never timed out")
	}

	if !fc.saw(msgTransferFailed) || fc.saw(msgEnded) {
		t.Fatal("agent was not handed the call back (want transfer-failed, no ended)")
	}
	if spy.isolated(agent.ID()) {
		t.Fatal("agent got the call back but is still deaf / unheard")
	}
	r, ok := s.rooms.Get(rid)
	if !ok || !hasParticipant(r, agent.ID()) || !hasParticipant(r, caller.ID()) {
		t.Fatal("agent and caller should both still be on the call")
	}
	if got := xm.count(); got != 0 {
		t.Fatalf("no-answer message played %d times to a caller who is back with the agent", got)
	}
	s.mu.Lock()
	restored := s.handoffs[rid] == h
	s.mu.Unlock()
	if !restored {
		t.Fatal("the IVR handoff set aside for the ring was not restored")
	}
	select {
	case <-resume:
		t.Fatal("the IVR handoff was resumed by the failed transfer")
	default:
	}
	caller.Leave()
}

// A web caller who hangs up while the agent waits on their transfer stops the
// ring and ends the agent's call, instead of leaving the agent alone in a
// room that is still ringing someone.
func TestCallerHangupDuringFallbackTransferEndsCall(t *testing.T) {
	s := newHandoffServer(t)
	spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/gone")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	target := &fakeConn{}
	fc := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"bob": target.conn("bob-pid")}
	markOnline(s, tenant.String(), "bob")
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()

	go s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "bob"})
	waitIncoming(t, target)

	caller.Leave()
	if s.transferActive(rid) {
		t.Fatal("transfer kept ringing after the caller hung up")
	}
	waitGone(t, s, rid, agent.ID())
	if !waitSaw(t, fc, msgEnded) {
		t.Fatal("agent was not told the call ended")
	}
}

// fixedTimeout is a tenant transfer timeout that every tenant shares.
type fixedTimeout time.Duration

func (f fixedTimeout) TenantTransferTimeout(context.Context, uuid.UUID) (time.Duration, error) {
	return time.Duration(f), nil
}

// A transfer rings for the tenant's transfer timeout at most, not the target's
// max_wait (2 minutes for a single agent by default): the waiting agent gets
// the call back when it runs out.
func TestTransferTimeoutReturnsCallToAgent(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	s := New(Config{SFU: sf, TransferTimeouts: fixedTimeout(300 * time.Millisecond)})
	spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/slow")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	target := &fakeConn{}
	fc := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"bob": target.conn("bob-pid")}
	markOnline(s, tenant.String(), "bob")
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "bob"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer rang past its timeout")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("transfer rang for %v, want about the 300ms timeout", d)
	}
	if !fc.saw(msgTransferFailed) {
		t.Fatal("agent was not handed the call back when the transfer timed out")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("caller was dropped by a timed-out transfer")
	}
	caller.Leave()
}

func TestTransferGuardLifecycle(t *testing.T) {
	s := &Server{transfers: map[room.RoomID]context.CancelFunc{}}
	rid := room.RoomID("t/r")

	if s.transferActive(rid) {
		t.Fatal("no transfer should be active initially")
	}
	ctx, ok := s.beginTransfer(rid)
	if !ok || ctx == nil {
		t.Fatal("beginTransfer should start a transfer")
	}
	if !s.transferActive(rid) {
		t.Fatal("transfer should be active after begin")
	}
	if _, ok := s.beginTransfer(rid); ok {
		t.Fatal("a second beginTransfer must be rejected (double transfer)")
	}
	s.endTransfer(rid)
	if s.transferActive(rid) {
		t.Fatal("transfer should be inactive after end")
	}
	if ctx.Err() == nil {
		t.Fatal("endTransfer must cancel the transfer context")
	}
}

// A phone caller is the room's port, not a participant, so the transferring
// agent leaving empties the room. That must not cancel the ring or hang up the
// phone leg: the caller waits for the transfer target.
func TestPhoneTransferKeepsCallerWhileRinging(t *testing.T) {
	s := newHandoffServer(t)
	rid := room.RoomID("t/pstn-guard")
	plug := &hangupPlug{hangups: make(chan room.CallID, 1)}
	pstnRoom(s, plug, rid, "call-guard")
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}

	ctx, ok := s.beginTransfer(rid)
	if !ok {
		t.Fatal("beginTransfer should succeed")
	}
	agent.Leave()

	if ctx.Err() != nil || !s.transferActive(rid) {
		t.Fatal("the transfer ring was cancelled when the transferring agent left")
	}
	select {
	case id := <-plug.hangups:
		t.Fatalf("phone leg %q was hung up during the transfer ring", id)
	default:
	}
}

// A phone caller who hangs up while the transfer rings stops the ring.
func TestPhoneCallerHangupEndsTransferRing(t *testing.T) {
	s := newHandoffServer(t)
	rid := room.RoomID("t/pstn-guard-2")
	pstnRoom(s, &hangupPlug{hangups: make(chan room.CallID, 1)}, rid, "call-guard-2")
	ctx, ok := s.beginTransfer(rid)
	if !ok {
		t.Fatal("beginTransfer should succeed")
	}

	s.endPstnRoom(rid)

	if ctx.Err() == nil || s.transferActive(rid) {
		t.Fatal("the transfer ring kept going after the phone caller hung up")
	}
}

// A team transfer of a phone call whose queue times out plays the no-answer
// message and then hangs up the phone leg (endIfAlone can't: the caller is a
// port).
func TestFailedPhoneTransferHangsUpCaller(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	xm := &failXferMsg{}
	s := New(Config{
		SFU:             sf,
		Teams:           shortTeams{members: map[string][]string{"sales": {"carol"}}},
		TransferMessage: xm,
	})
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/pstn-fail")
	plug := &hangupPlug{hangups: make(chan room.CallID, 1)}
	pstnRoom(s, plug, rid, "call-fail")
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	target := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"carol": target.conn("carol-pid")}
	markOnline(s, tenant.String(), "carol")
	s.mu.Unlock()

	fc := &fakeConn{}
	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "agent", msg{Type: msgTransfer, ToTeam: "sales"})
		close(done)
	}()
	// A team transfer hands the call to the queue and releases the agent, so
	// when the queue times out there is nobody to give the call back to.
	waitIncoming(t, target)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleTransfer did not return (the ring never timed out)")
	}

	if got := xm.count(); got != 1 {
		t.Fatalf("no-answer message resolved %d times, want 1", got)
	}
	select {
	case id := <-plug.hangups:
		if id != "call-fail" {
			t.Fatalf("hung up %q, want call-fail", id)
		}
	case <-time.After(time.Second):
		t.Fatal("the phone caller was not hung up after the failed transfer")
	}
}

// outboundRoom registers rid as a click-to-call room whose customer is the
// carrier leg pid (the port, not a participant), as clicktocall.go does.
func outboundRoom(s *Server, rid room.RoomID, pid room.ParticipantID) {
	s.mu.Lock()
	s.outboundLegs[rid] = pid
	s.mu.Unlock()
}

// A click-to-call customer is the room's port, like a phone caller: the
// transferring agent leaving empties the room, which must not cancel the ring
// or hang up the customer.
func TestOutboundTransferKeepsCustomerWhileRinging(t *testing.T) {
	orig := newFakeOriginator(nil)
	s := newOutboundServer(t, orig, nil)
	rid := room.RoomID("t/out-guard")
	outboundRoom(s, rid, "cust-guard")
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}

	ctx, ok := s.beginTransfer(rid)
	if !ok {
		t.Fatal("beginTransfer should succeed")
	}
	agent.Leave()

	if ctx.Err() != nil || !s.transferActive(rid) {
		t.Fatal("the transfer ring was cancelled when the transferring agent left")
	}
	select {
	case pid := <-orig.hangups:
		t.Fatalf("customer leg %q was hung up during the transfer ring", pid)
	default:
	}
}

// A click-to-call customer who hangs up while the transfer rings stops the ring.
func TestOutboundCustomerHangupEndsTransferRing(t *testing.T) {
	s := newOutboundServer(t, newFakeOriginator(nil), nil)
	rid := room.RoomID("t/out-guard-2")
	outboundRoom(s, rid, "cust-guard-2")
	ctx, ok := s.beginTransfer(rid)
	if !ok {
		t.Fatal("beginTransfer should succeed")
	}

	s.endOutboundRoom(rid, "callee_hangup")

	if ctx.Err() == nil || s.transferActive(rid) {
		t.Fatal("the transfer ring kept going after the customer hung up")
	}
}

// A team transfer of a click-to-call whose queue times out plays the no-answer
// message and then hangs up the customer's carrier leg.
func TestFailedOutboundTransferHangsUpCustomer(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	orig := newFakeOriginator(nil)
	xm := &failXferMsg{}
	s := New(Config{
		SFU:             sf,
		Originator:      orig,
		Teams:           shortTeams{members: map[string][]string{"sales": {"carol"}}},
		TransferMessage: xm,
	})
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/out-fail")
	outboundRoom(s, rid, "cust-fail")
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	target := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"carol": target.conn("carol-pid")}
	markOnline(s, tenant.String(), "carol")
	s.mu.Unlock()

	fc := &fakeConn{}
	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "agent", msg{Type: msgTransfer, ToTeam: "sales"})
		close(done)
	}()
	// A team transfer hands the call to the queue and releases the agent, so
	// when the queue times out there is nobody to give the call back to.
	waitIncoming(t, target)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleTransfer did not return (the ring never timed out)")
	}

	if got := xm.count(); got != 1 {
		t.Fatalf("no-answer message resolved %d times, want 1", got)
	}
	select {
	case pid := <-orig.hangups:
		if pid != "cust-fail" {
			t.Fatalf("hung up %q, want cust-fail", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("the customer was not hung up after the failed transfer")
	}
}

// queueTeams is shortTeams with a wait long enough for a member to come free.
type queueTeams struct{ members map[string][]string }

func (q queueTeams) TeamSIPs(_ context.Context, _ uuid.UUID, team string) ([]string, error) {
	return q.members[team], nil
}

func (q queueTeams) TeamConfig(_ context.Context, _ uuid.UUID, team string) (routing.TeamConfig, bool, error) {
	if _, ok := q.members[team]; !ok {
		return routing.TeamConfig{}, false, nil
	}
	return routing.TeamConfig{Name: team, RingSeconds: 5, MaxWait: 10}, true, nil
}

// A team transfer goes to the team's queue even when no member is free: the
// agent is released at once (transfer-ok, then a terminal ended), the caller
// waits, and a member who comes online later is rung and takes the call.
func TestTeamTransferQueuesCaller(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	s := New(Config{SFU: sf, Teams: queueTeams{members: map[string][]string{"sales": {"carol"}}}})
	spy := spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/queue")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	fc := &fakeConn{}
	s.mu.Lock()
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToTeam: "sales"})
		close(done)
	}()

	if !waitSaw(t, fc, msgTransferOK) || !waitSaw(t, fc, msgEnded) {
		t.Fatal("agent was not released to the queue (want transfer-ok then ended)")
	}
	if fc.saw(msgTransferFailed) {
		t.Fatal("a team with no free member refused the transfer instead of queueing")
	}
	waitGone(t, s, rid, agent.ID())
	if spy.isolated(agent.ID()) {
		t.Fatal("an agent handing off to a queue should not be isolated")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("caller was dropped when the agent handed the call to the queue")
	}
	if !s.transferActive(rid) {
		t.Fatal("the caller is not waiting in the team queue")
	}

	// carol comes online while the caller waits: she is rung and answers.
	target := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"carol": target.conn("carol-pid")}
	markOnline(s, tenant.String(), "carol")
	s.mu.Unlock()
	waitIncoming(t, target)
	if _, err := s.rooms.Join(rid, "carol"); err != nil {
		t.Fatalf("join carol: %v", err)
	}
	s.signalRing(rid)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued transfer never completed")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, caller.ID()) {
		t.Fatal("caller was dropped when the team answered")
	}
	caller.Leave()
}

// A transfer to a team that doesn't exist is refused up front, and the agent
// keeps the call.
func TestTransferToUnknownTeamRefused(t *testing.T) {
	s := New(Config{Teams: queueTeams{members: map[string][]string{"sales": {"carol"}}}})
	rid := room.RoomID("t/noteam")
	if _, err := s.rooms.Join(rid, "caller"); err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	fc := &fakeConn{}
	s.handleTransfer(fc.conn(agent.ID()), agent, uuid.New(), "alice", msg{Type: msgTransfer, ToTeam: "nope"})
	if !fc.sawFailed() || fc.saw(msgEnded) {
		t.Fatal("a transfer to an unknown team should be refused with the agent kept on the call")
	}
	if s.transferActive(rid) {
		t.Fatal("no transfer should be active after a refused request")
	}
}

// reason returns the reason on the first frame of type typ ("" if none).
func (f *fakeConn) reason(typ string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := readOnly{bytes.NewReader(f.buf.Bytes())}
	for {
		data, err := wsutil.ReadServerText(r)
		if err != nil {
			return ""
		}
		var m msg
		if json.Unmarshal(data, &m) == nil && m.Type == typ {
			return m.Reason
		}
	}
}

// The one agent a transfer rings declining hands the call straight back to the
// waiting agent (reason "declined"), instead of after the transfer timeout. A
// decline from anyone else doesn't stop the ring.
func TestTransferTargetDeclineReturnsCallAtOnce(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	s := New(Config{SFU: sf, TransferTimeouts: fixedTimeout(30 * time.Second)})
	spy := spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/decline")

	caller, err := s.rooms.Join(rid, "caller")
	if err != nil {
		t.Fatalf("join caller: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	target := &fakeConn{}
	fc := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"bob": target.conn("bob-pid")}
	markOnline(s, tenant.String(), "bob")
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "bob"})
		close(done)
	}()
	waitIncoming(t, target)

	s.DeclineFromBus(tenant.String(), declineData("carol", "decline")) // not the target
	select {
	case <-done:
		t.Fatal("a decline from an agent the transfer doesn't ring ended it")
	case <-time.After(100 * time.Millisecond):
	}

	s.DeclineFromBus(tenant.String(), declineData("bob", "decline"))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the call did not come back when the target declined")
	}
	if got := fc.reason(msgTransferFailed); got != "declined" {
		t.Fatalf("transfer-failed reason = %q, want declined", got)
	}
	if fc.saw(msgEnded) || spy.isolated(agent.ID()) {
		t.Fatal("agent should have the call back, un-muted")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, agent.ID()) || !hasParticipant(r, caller.ID()) {
		t.Fatal("agent and caller should both still be on the call")
	}
	caller.Leave()
}

// A phone caller is the room's port, so the agent who answers a transfer sees
// the transferring agent as their only peer. That agent leaving must not reach
// them as peer-left: the SDK ends a call whose last peer left, which hung up
// every phone call the moment its transfer to an agent was answered.
func TestAnsweredPhoneTransferKeepsTargetOnCall(t *testing.T) {
	s := newHandoffServer(t)
	spyIsolation(s)
	tenant := uuid.New()
	rid := room.RoomID(tenant.String() + "/pstn-xfer")
	plug := &hangupPlug{hangups: make(chan room.CallID, 1)}
	pstnRoom(s, plug, rid, "call-xfer")
	// The real thing attaches the phone leg as the room's port, which is what
	// keeps a lone agent from being ended as "alone" (endIfAlone).
	if err := s.sfu.AttachPort(rid, idlePhoneLeg{}, room.Opus, func(*rtp.Packet) error { return nil }); err != nil {
		t.Fatalf("attach port: %v", err)
	}
	agent, err := s.rooms.Join(rid, "agent")
	if err != nil {
		t.Fatalf("join agent: %v", err)
	}
	ringing := &fakeConn{}
	s.mu.Lock()
	s.agents[tenant.String()] = map[string]*conn{"bob": ringing.conn("bob-pid")}
	markOnline(s, tenant.String(), "bob")
	s.mu.Unlock()

	fc := &fakeConn{}
	s.mu.Lock()
	s.conns[agent.ID()] = fc.conn(agent.ID())
	s.mu.Unlock()
	go s.handleTransfer(fc.conn(agent.ID()), agent, tenant, "alice", msg{Type: msgTransfer, ToSip: "bob"})
	waitIncoming(t, ringing)

	bob, err := s.rooms.Join(rid, "bob") // bob answers: joins the call…
	if err != nil {
		t.Fatalf("join bob: %v", err)
	}
	bobConn := &fakeConn{}
	s.mu.Lock()
	s.conns[bob.ID()] = bobConn.conn(bob.ID())
	s.mu.Unlock()
	s.signalRing(rid) // …which resolves the ring (handleWS does this on his join)
	waitGone(t, s, rid, agent.ID())

	if bobConn.saw(msgPeerLeft) {
		t.Fatal("the answering agent was told their last peer left, which ends the call in the SDK")
	}
	if r, ok := s.rooms.Get(rid); !ok || !hasParticipant(r, bob.ID()) {
		t.Fatal("the answering agent was dropped by the answered transfer")
	}
	select {
	case id := <-plug.hangups:
		t.Fatalf("phone leg %q was hung up by the answered transfer", id)
	default:
	}
	bob.Leave()
}

// idlePhoneLeg is a phone leg that never sends audio.
type idlePhoneLeg struct{}

func (idlePhoneLeg) ID() room.ParticipantID        { return "phone-leg" }
func (idlePhoneLeg) Close() error                  { return nil }
func (idlePhoneLeg) ReadRTP() (*rtp.Packet, error) { select {} }
