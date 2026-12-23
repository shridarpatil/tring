package signaling

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/room"
)

// recordingHolder records every room it is told to hold.
type recordingHolder struct {
	mu    sync.Mutex
	rooms []string
	at    []time.Time
}

func (h *recordingHolder) Hold(r string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rooms = append(h.rooms, r)
	h.at = append(h.at, time.Now())
}

func (h *recordingHolder) holds(r string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.rooms, r)
}

// agentOn registers sip as an agent of tenant on a piped socket and returns a
// channel with the first incoming it receives.
func agentOn(t *testing.T, s *Server, tenant, sip string) <-chan msg {
	t.Helper()
	return firstIncoming(t, pipeSocket(t, s, tenant, sip))
}

// pipeSocket runs a presence socket for sip on s's holder, as a `register`
// on /rtc does, and returns its client end once it was told ready (it is
// registered). The cached Away flag and the online fact go in first
// (markOnline), so the greeting sends nothing more.
func pipeSocket(t *testing.T, s *Server, tenant, sip string) net.Conn {
	t.Helper()
	markOnline(s, tenant, sip)
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	go agentsOf(s).Serve(serverConn, uuid.MustParse(tenant), sip, "", false)
	if m := readMsg(t, clientConn); m.Type != msgReady {
		t.Fatalf("%s's first message = %+v, want ready", sip, m)
	}
	return clientConn
}

// awaitIncoming fails the test unless an incoming arrives.
func awaitIncoming(t *testing.T, got <-chan msg) msg {
	t.Helper()
	select {
	case m := <-got:
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("no incoming")
		return msg{}
	}
}

// ringOne starts a team ring of sip into rid and returns once it is running.
func ringOne(t *testing.T, s *Server, rid room.RoomID, sip string) {
	t.Helper()
	_, eff, cleanup := s.Prepare(context.Background(), string(rid), ivrdrive.Target{Label: "Customer"}, true, nil, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = eff.(*pionRing).Ring(ctx, []string{sip}, 2*time.Second)
	}()
	t.Cleanup(func() { cancel(); <-done; cleanup() })
}

// A joined room and a room that so far is only a ring invite are both held,
// each listed once.
func TestHeldRoomsListsRoomsAndInvites(t *testing.T) {
	t.Parallel()
	s := newHandoffServer(t)
	tenant := uuid.NewString()
	joined := room.RoomID(tenant + "/joined")
	if _, err := s.rooms.Join(joined, "alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	invited := room.RoomID(tenant + "/invited")
	got := agentOn(t, s, tenant, "bob")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ringCallAgent(ctx, invited, "invited", tenant, "bob", "Customer", nil)
	}()
	t.Cleanup(func() { cancel(); <-done })
	awaitIncoming(t, got)

	held := s.HeldRooms()
	slices.Sort(held)
	want := []string{string(invited), string(joined)}
	slices.Sort(want)
	if !slices.Equal(held, want) {
		t.Fatalf("HeldRooms = %v, want %v", held, want)
	}
}

// The room is announced before the agent's widget is rung, so an answer that
// reaches the api at once is relayed to this gateway.
func TestRingHoldsRoomBeforeRingIsSent(t *testing.T) {
	t.Parallel()
	s := newHandoffServer(t)
	h := &recordingHolder{}
	s.cfg.Rooms = h
	tenant := uuid.NewString()
	rid := room.RoomID(tenant + "/pstn-x")
	got := agentOn(t, s, tenant, "alice")
	ringOne(t, s, rid, "alice")
	awaitIncoming(t, got)
	if !h.holds(string(rid)) {
		t.Fatalf("ring sent before room %s was held", rid)
	}
}

// A click-to-call ring announces its room before ringing the agent.
func TestClickToCallHoldsRoom(t *testing.T) {
	t.Parallel()
	s := newHandoffServer(t)
	h := &recordingHolder{}
	s.cfg.Rooms = h
	tenant := uuid.NewString()
	rid := room.RoomID(tenant + "/call-x")
	got := agentOn(t, s, tenant, "alice")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ringCallAgent(ctx, rid, "call-x", tenant, "alice", "Customer", nil)
	}()
	t.Cleanup(func() { cancel(); <-done })
	awaitIncoming(t, got)
	if !h.holds(string(rid)) {
		t.Fatalf("click-to-call ring sent before room %s was held", rid)
	}
}

// Without a holder (no Redis) the ring goes out as before.
func TestNilRoomHolder(t *testing.T) {
	t.Parallel()
	s := newHandoffServer(t)
	tenant := uuid.NewString()
	rid := room.RoomID(tenant + "/pstn-y")
	got := agentOn(t, s, tenant, "alice")
	ringOne(t, s, rid, "alice")
	if m := awaitIncoming(t, got); m.Room != "pstn-y" {
		t.Fatalf("incoming room = %q, want pstn-y", m.Room)
	}
}

// A phone call with no participant and no ring (the caller in IVR, queued or
// on hold) exists only as an SFU port, and is held until the call ends.
func TestHeldRoomsListsPortOnlyRooms(t *testing.T) {
	t.Parallel()
	s := newOutboundServer(t, nil, nil)
	tenant := uuid.NewString()
	rid := room.RoomID(tenant + "/pstn-port")
	src := &fakeOutboundSource{id: "call-port", stop: make(chan struct{})}
	t.Cleanup(func() { _ = src.Close() })
	if err := s.sfu.AttachPort(rid, src, room.Opus, func(*rtp.Packet) error { return nil }); err != nil {
		t.Fatal(err)
	}
	pstnRoom(s, &hangupPlug{hangups: make(chan room.CallID, 1)}, rid, "call-port")

	if held := s.HeldRooms(); !slices.Equal(held, []string{string(rid)}) {
		t.Fatalf("HeldRooms = %v, want [%s]", held, rid)
	}

	s.endPstnRoom(rid)
	if held := s.HeldRooms(); slices.Contains(held, string(rid)) {
		t.Fatalf("HeldRooms = %v after the call ended", held)
	}
}

// A room with both a participant and a port is listed once.
func TestHeldRoomsListsEachRoomOnce(t *testing.T) {
	t.Parallel()
	s := newOutboundServer(t, nil, nil)
	rid := room.RoomID(uuid.NewString() + "/both")
	src := &fakeOutboundSource{id: "call-both", stop: make(chan struct{})}
	t.Cleanup(func() { _ = src.Close() })
	if err := s.sfu.AttachPort(rid, src, room.Opus, func(*rtp.Packet) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.rooms.Join(rid, "alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if held := s.HeldRooms(); !slices.Equal(held, []string{string(rid)}) {
		t.Fatalf("HeldRooms = %v, want [%s] once", held, rid)
	}
}
