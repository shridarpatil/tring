package agentsock

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
)

// A delivery goes to the agent's owning socket only, never to the tab it
// superseded.
func TestDeliverOnlyToOwningSocket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	old := e.open("alice", false)
	old.wait(wire.MsgReady)
	newest := e.open("alice", false)
	newest.wait(wire.MsgReady)
	old.wait(wire.MsgSuperseded)

	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "r1", From: "x"}, time.Time{}))
	if m := newest.wait(wire.MsgIncoming); m.Room != "r1" {
		t.Fatalf("incoming %+v", m)
	}
	old.none(wire.MsgIncoming, 50*time.Millisecond)
}

func TestDeliverIgnoredWithoutSocket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	bob := e.addSocket("bob")

	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "r1"}, time.Time{}))
	e.h.mu.Lock()
	n := len(e.h.outboxes)
	e.h.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d delivery queues started for an agent with no socket here", n)
	}
	if len(bob.frames()) != 0 {
		t.Fatal("another agent's socket got the delivery")
	}
	// The tenant is the bus channel's: alice of another tenant is not here.
	e.addSocket("alice")
	e.h.Deliver("another-tenant", deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "r1"}, time.Time{}))
	e.h.mu.Lock()
	n = len(e.h.outboxes)
	e.h.mu.Unlock()
	if n != 0 {
		t.Fatal("a delivery on another tenant's channel reached this tenant's agent")
	}
}

func TestDeliverRejectsMismatchedMessage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	alice := e.addSocket("alice")
	ts := e.ts()

	e.h.Deliver(ts, deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgWrapUpEnd, CallID: "c1"}, time.Time{}))
	e.h.Deliver(ts, deliverData("alice", events.KindRing, map[string]any{"type": "frobnicate", "room": "r1"}, time.Time{}))
	e.h.Deliver(ts, deliverData("alice", events.KindRing, nil, time.Time{}))
	e.h.Deliver(ts, json.RawMessage(`{"sip":"alice","kind":"ring"}`))
	e.h.Deliver(ts, json.RawMessage(`not json`))
	e.h.Deliver(ts, deliverData("alice", events.KindRing,
		map[string]any{"type": wire.MsgIncoming, "room": "r2", "from": "Lead", "sdp": "v=0", "evil": "x"}, time.Time{}))
	e.h.Deliver(ts, deliverData("alice", events.KindCancel, wire.Msg{Type: wire.MsgCancelRing, Room: "r2"}, time.Time{}))

	got := waitFrames(t, alice, 2)
	if len(got) != 2 || got[0].Type != wire.MsgIncoming || got[0].Room != "r2" || got[0].From != "Lead" || got[1].Type != wire.MsgCancelRing {
		t.Fatalf("frames %+v, want the r2 incoming then its cancel", got)
	}
	raw := string(alice.frames()[0])
	if strings.Contains(raw, "evil") || strings.Contains(raw, "sdp") {
		t.Fatalf("forwarded fields the kind does not allow: %s", raw)
	}
}

// blockingConn is a socket whose writes block until release closes, as a
// peer that stopped reading.
type blockingConn struct {
	fakeConn
	release chan struct{}
}

func (b *blockingConn) Write(p []byte) (int, error) {
	<-b.release
	return len(p), nil
}

func TestStalledSocketDelaysOnlyItsAgent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	stuck := &blockingConn{release: make(chan struct{})}
	defer close(stuck.release)
	e.addConn("alice", stuck)
	bob := e.addSocket("bob")

	t0 := time.Now()
	for range outboxSize + 10 { // more than her queue holds: the rest are dropped
		e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "r-a"}, time.Time{}))
	}
	e.h.Deliver(e.ts(), deliverData("bob", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "r-b"}, time.Time{}))
	if d := time.Since(t0); d > 100*time.Millisecond {
		t.Fatalf("delivering with alice's socket stuck took %v", d)
	}
	waitFrame(t, bob, wire.MsgIncoming, "r-b")
}
