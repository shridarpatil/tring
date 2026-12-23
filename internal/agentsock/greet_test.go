package agentsock

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

// readMsg reads one server frame from c.
func readMsg(t *testing.T, c net.Conn) wire.Msg {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	data, err := wsutil.ReadServerText(c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m wire.Msg
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return m
}

// An agent the backend already marked Away is told so on connect; an available
// agent gets no message (the SDK assumes available).
func TestSendAvailabilityOnConnect(t *testing.T) {
	t.Parallel()
	for _, available := range []bool{false, true} {
		e := newEnvOn(t, presence.NewMem(), fakeAvailability{available})
		serverConn, clientConn := net.Pipe()
		c := e.addConn("alice", serverConn)
		go func() {
			e.h.sendAvailability(c, e.ts(), "alice")
			_ = serverConn.Close()
		}()
		_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if available {
			if _, err := clientConn.Read(make([]byte, 1)); err == nil {
				t.Fatal("available agent was sent a message")
			}
			continue
		}
		m := readMsg(t, clientConn)
		if m.Type != wire.MsgAvailability || m.Available == nil || *m.Available {
			t.Fatalf("got %+v, want availability=false", m)
		}
	}
}

// A backend toggle reaches the agent's presence socket, false included.
func TestPushAvailability(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	e.addConn("alice", serverConn)

	go e.h.PushAvailability(e.ts(), "alice", false)
	if m := readMsg(t, clientConn); m.Type != wire.MsgAvailability || m.Available == nil || *m.Available {
		t.Fatalf("got %+v, want availability=false", m)
	}
	go e.h.PushAvailability(e.ts(), "alice", true)
	if m := readMsg(t, clientConn); m.Available == nil || !*m.Available {
		t.Fatalf("got %+v, want availability=true", m)
	}
	e.h.PushAvailability(e.ts(), "bob", false) // not connected here: no-op
}

// Back from Away, the holder republishes the agent as online with the idle
// clock the api restarted (it stamps MarkFreed before it pushes), read back
// from the store. The holder stamps nothing itself, so a repeated "available"
// does not reset the clock.
func TestBecomingAvailableMarksFreed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	pres, ctx, tenant := e.store, context.Background(), e.ts()
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	e.addConn("alice", serverConn)
	pres.SetOnline(ctx, tenant, "alice", "gw")

	go e.h.PushAvailability(tenant, "alice", false)
	readMsg(t, clientConn)
	if _, ok := pres.FreedAt(ctx, tenant, "alice"); ok {
		t.Fatal("going Away stamped freed-at")
	}

	first := pres.MarkFreed(ctx, tenant, "alice") // the api, Away -> available
	go e.h.PushAvailability(tenant, "alice", true)
	readMsg(t, clientConn)
	e.sink.waitStatuses(t, 1)
	e.sink.mu.Lock()
	last := e.sink.idleSince[len(e.sink.idleSince)-1]
	e.sink.mu.Unlock()
	if ts, ok := last.(time.Time); !ok || !ts.Equal(first) {
		t.Fatalf("published idle_since = %v, want %v", last, first)
	}

	go e.h.PushAvailability(tenant, "alice", true) // already available
	readMsg(t, clientConn)
	e.sink.waitStatuses(t, 2)
	if again, _ := pres.FreedAt(ctx, tenant, "alice"); !again.Equal(first) {
		t.Fatalf("repeated available reset freed-at: %v -> %v", first, again)
	}
}

// An availability push runs on the bus's handler goroutine too, like a ring:
// with alice's socket stalled, her push must not hold up bob's ring.
func TestStalledAvailabilityPushDelaysOnlyItsAgent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	stuck := &blockingConn{release: make(chan struct{})}
	defer close(stuck.release)
	e.addConn("alice", stuck)
	bob := e.addSocket("bob")

	loop := make(chan struct{}) // the bus's one handler goroutine
	go func() {
		defer close(loop)
		e.h.PushAvailability(e.ts(), "alice", false)
		e.h.PushAvailability(e.ts(), "alice", true)
		e.h.Deliver(e.ts(), deliverData("bob", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "r-b"}, time.Time{}))
	}()
	select {
	case <-loop:
	case <-time.After(time.Second):
		t.Fatal("the bus's handler goroutine is stuck on alice's stalled socket")
	}
	waitFrame(t, bob, wire.MsgIncoming, "r-b")
}

// Availability pushes reach the agent in the order they were published, also
// mixed with rings.
func TestAvailabilityPushesKeepTheirOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	alice := e.addSocket("alice")

	const n = 20
	for i := range n {
		e.h.PushAvailability(e.ts(), "alice", i%2 == 1)
		if i == n/2 {
			e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "mid"}, time.Time{}))
		}
	}
	got := waitFrames(t, alice, n+1)
	var avail []bool
	for i, m := range got {
		switch m.Type {
		case wire.MsgAvailability:
			avail = append(avail, m.Available != nil && *m.Available)
		case wire.MsgIncoming:
			if i != n/2+1 {
				t.Fatalf("ring at frame %d, want %d", i, n/2+1)
			}
		}
	}
	if len(avail) != n {
		t.Fatalf("%d availability frames, want %d", len(avail), n)
	}
	for i, a := range avail {
		if a != (i%2 == 1) {
			t.Fatalf("availability frame %d = %v, want %v: %v", i, a, i%2 == 1, avail)
		}
	}
}

// The greeting replays the call to resume and the open wrap-up form from the
// shared facts, wherever the call or wrap-up is: the resume-call to a socket
// that owns the agent (not to a standby register), the wrap-up form to any
// greeted socket, and nothing when there is neither.
func TestGreetReadsFacts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()

	// A call on another gateway holds alice's dropped slot.
	e.store.SetResume(ctx, e.ts(), "alice", "gw-other", presence.Resume{Room: "r9", Phone: true, Auto: true}, time.Minute)
	alice := e.open("alice", false)
	alice.wait(wire.MsgReady)
	if m := alice.wait(wire.MsgResumeCall); m.Room != "r9" || !m.Phone || !m.Auto {
		t.Fatalf("resume-call %+v, want r9, phone, auto", m)
	}

	// A standby register (no owner) is greeted, but is not offered the call.
	e.store.SetResume(ctx, e.ts(), "bob", "gw-other", presence.Resume{Room: "r8"}, time.Minute)
	bob := e.open("bob", true)
	bob.wait(wire.MsgReady)
	bob.none(wire.MsgResumeCall, 50*time.Millisecond)

	// A wrap-up on another gateway.
	callID := uuid.NewString()
	endsAt := time.Now().Add(time.Minute)
	e.store.SetWrapUp(ctx, e.ts(), "carol", callID, endsAt, true, time.Minute)
	carol := e.open("carol", false)
	m := carol.wait(wire.MsgWrapUp)
	if m.CallID != callID || m.EndsAt != endsAt.UTC().Format(time.RFC3339) || !m.RequireDisposition {
		t.Fatalf("wrap-up %+v, want call %s ending %s, required", m, callID, endsAt.UTC().Format(time.RFC3339))
	}

	// Neither: ready, and nothing else.
	dave := e.open("dave", false)
	dave.wait(wire.MsgReady)
	time.Sleep(50 * time.Millisecond)
	if got := dave.msgs(); len(got) != 1 {
		t.Fatalf("dave was sent %+v, want only ready", got)
	}
}

// setRing records sip's last ring as the ringing gateway does.
func (e *env) setRing(sip string, r presence.Ring) {
	e.t.Helper()
	if err := e.store.SetRing(context.Background(), e.ts(), sip, r, time.Minute); err != nil {
		e.t.Fatalf("SetRing: %v", err)
	}
}

// A socket that registers after its ring was cancelled (the cancel went out
// while no socket was here, say the holding process restarted) is told to
// withdraw that popup, after ready and without a new incoming. So is one whose
// ring's expiry has passed with no cancel recorded.
func TestReconnectMidRingWithdrawsCancelledRing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.setRing("alice", presence.Ring{Room: "r-cancelled", ExpiresMS: time.Now().Add(time.Minute).UnixMilli()})
	if err := e.store.CancelRing(context.Background(), e.ts(), "alice", "r-cancelled"); err != nil {
		t.Fatal(err)
	}
	e.setRing("bob", presence.Ring{Room: "r-expired", ExpiresMS: time.Now().Add(-time.Second).UnixMilli()})

	alice := e.open("alice", false)
	if m := alice.wait(wire.MsgCancelRing); m.Room != "r-cancelled" {
		t.Fatalf("alice cancel %+v, want r-cancelled", m)
	}
	// A reconnect after a socket drop registers as a standby; with no owner
	// left it owns the agent and reconciles too.
	bob := e.open("bob", true)
	if m := bob.wait(wire.MsgCancelRing); m.Room != "r-expired" {
		t.Fatalf("bob cancel %+v, want r-expired", m)
	}
	for _, c := range []*client{alice, bob} {
		if got := c.msgs(); got[0].Type != wire.MsgReady {
			t.Fatalf("first message %+v, want ready", got[0])
		}
		if c.count(wire.MsgIncoming) != 0 || c.count(wire.MsgCancelRing) != 1 {
			t.Fatalf("messages %+v, want one cancel and no incoming", c.msgs())
		}
	}
	// A standby joining behind a live owner takes no rings and reconciles
	// nothing.
	behind := e.open("alice", true)
	behind.wait(wire.MsgSuperseded)
	behind.none(wire.MsgCancelRing, 30*time.Millisecond)
	if alice.count(wire.MsgCancelRing) != 1 {
		t.Fatalf("the owner was reconciled again: %+v", alice.msgs())
	}
}

// A socket that registers while its ring is still live keeps the SDK's popup
// (no cancel now, no incoming re-sent) and withdraws it at the ring's expiry,
// as if the ring had just been delivered to it.
func TestReconnectMidRingArmsExpiry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	expires := time.Now().Add(300 * time.Millisecond)
	e.setRing("alice", presence.Ring{Room: "r-live", ExpiresMS: expires.UnixMilli()})

	alice := e.open("alice", false)
	alice.wait(wire.MsgReady)
	m := alice.wait(wire.MsgCancelRing)
	if m.Room != "r-live" {
		t.Fatalf("cancel %+v, want r-live", m)
	}
	if now := time.Now(); now.Before(expires) {
		t.Fatalf("withdrew the live ring %v before its expiry", expires.Sub(now))
	}
	if alice.count(wire.MsgIncoming) != 0 {
		t.Fatalf("re-sent the ring: %+v", alice.msgs())
	}
}

// A standby that takes over from a closed owner reconciles: it may still show
// a popup from when it owned the rings, whose cancel went to the newer owner.
func TestPromotedStandbyWithdrawsCancelledRing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open("alice", false)
	a.wait(wire.MsgReady)
	b := e.open("alice", false)
	b.wait(wire.MsgReady)
	a.wait(wire.MsgSuperseded)
	e.setRing("alice", presence.Ring{Room: "r1", ExpiresMS: time.Now().Add(time.Minute).UnixMilli()})
	if err := e.store.CancelRing(context.Background(), e.ts(), "alice", "r1"); err != nil {
		t.Fatal(err)
	}
	a.none(wire.MsgCancelRing, 0)

	b.close()
	a.waitN(wire.MsgReady, 2)
	if m := a.wait(wire.MsgCancelRing); m.Room != "r1" {
		t.Fatalf("cancel %+v, want r1", m)
	}
}
