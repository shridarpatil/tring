package agentsock

import (
	"context"
	"testing"
	"time"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
)

// Rings and their cancels published on the bus reach the socket in publish
// order.
func TestCancelFollowsRingInOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	alice := e.addSocket("alice")
	ctx := context.Background()

	for i := range 50 {
		rm := "r" + string(rune('A'+i%26)) + string(rune('a'+i/26))
		e.bus.Publish(ctx, e.ts(), events.TypeAgentDeliver, events.AgentDeliver{SIP: "alice", Kind: events.KindRing,
			Msg: mustJSON(wire.Msg{Type: wire.MsgIncoming, Room: rm}), ExpiresMS: time.Now().Add(time.Minute).UnixMilli()})
		e.bus.Publish(ctx, e.ts(), events.TypeAgentDeliver, events.AgentDeliver{SIP: "alice", Kind: events.KindCancel,
			Msg: mustJSON(wire.Msg{Type: wire.MsgCancelRing, Room: rm})})
		got := waitFrames(t, alice, 2*i+2)
		if len(got) != 2*i+2 || got[2*i].Type != wire.MsgIncoming || got[2*i+1].Type != wire.MsgCancelRing ||
			got[2*i].Room != rm || got[2*i+1].Room != rm {
			t.Fatalf("round %d: %d frames, last two %s/%s %s/%s: want %s's ring then its cancel", i, len(got),
				got[len(got)-2].Type, got[len(got)-2].Room, got[len(got)-1].Type, got[len(got)-1].Room, rm)
		}
	}
}

func TestRingExpiresWithoutCancel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	alice := e.addSocket("alice")

	// The ringing gateway's cancel is lost: the holder withdraws the popup.
	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "lost"}, time.Now().Add(30*time.Millisecond)))
	waitFrame(t, alice, wire.MsgCancelRing, "lost")

	// The cancel arrives first: no second one. The expiry leaves the cancel,
	// enqueued right behind the ring, ample time to land before it even on a
	// loaded CI host.
	keptExpiry := time.Now().Add(300 * time.Millisecond)
	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "kept"}, keptExpiry))
	e.h.Deliver(e.ts(), deliverData("alice", events.KindCancel, wire.Msg{Type: wire.MsgCancelRing, Room: "kept"}, time.Time{}))
	waitFrame(t, alice, wire.MsgCancelRing, "kept")
	time.Sleep(time.Until(keptExpiry) + 50*time.Millisecond) // past the expiry
	cancels := 0
	for _, m := range alice.msgs() {
		if m.Type == wire.MsgCancelRing && m.Room == "kept" {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("%d cancels for a ring cancelled before its expiry, want 1", cancels)
	}
}
