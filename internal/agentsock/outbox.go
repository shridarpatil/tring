package agentsock

import (
	"time"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/presence"
)

// The bus handlers run on one goroutine shared by every message (the hub's
// read loop, or the in-process bus's drain goroutine), so they only validate
// and enqueue. Each presence socket has its own queue and writer goroutine
// (outbox): messages for one agent keep their publish order, and a stalled
// socket holds up only itself.

// outboxSize is how many messages one presence socket may have waiting. A
// socket that far behind is not reading; what overflows is dropped, as a lost
// pub/sub message would be.
const outboxSize = 64

// outbox is one presence socket's queue of bus deliveries and the goroutine
// writing them, in order, to that socket.
type outbox struct {
	q    chan outboxItem
	stop chan struct{}
}

type outboxItem struct {
	m       wire.Msg
	expires time.Time // a ring's: when to withdraw it if no cancel came
	// run, when set, is done in m's place: work for this socket that writes to
	// it or waits on Redis (an availability push), kept in order with the
	// deliveries and off the bus's handler goroutine.
	run func()
	// lastRing, when set, is done in m's place: it reads the agent's last
	// ring, which the queue then withdraws or arms (Holder.reconcileRing).
	lastRing func() (presence.Ring, bool)
}

// outboxLocked returns c's delivery queue, starting it if c has none yet (a
// socket gets one when it registers; this covers any other way into the
// registry). The caller holds h.mu.
func (h *Holder) outboxLocked(c *sock) *outbox {
	if ob := h.outboxes[c]; ob != nil {
		return ob
	}
	ob := &outbox{q: make(chan outboxItem, outboxSize), stop: make(chan struct{})}
	h.outboxes[c] = ob
	go runOutbox(c, ob)
	return ob
}

// stopOutboxLocked ends c's delivery queue: the socket closed. What is still
// queued for it is dropped. The caller holds h.mu, and has taken c out of the
// registry in the same hold, so no delivery starts a new one.
func (h *Holder) stopOutboxLocked(c *sock) {
	if ob := h.outboxes[c]; ob != nil {
		close(ob.stop)
		delete(h.outboxes, c)
	}
}

// runOutbox writes ob's messages to c in order. It also keeps every ring it
// delivered until a cancel for that room goes out: when a ring's expiry passes
// first (its cancel was lost), it withdraws the popup itself, once. The expiry
// is the ringing gateway's wall clock compared with this host's, set at the
// ring time plus the ringing gateway's slack: a popup goes before its ring
// ends only when this host's clock is ahead of the ringing gateway's by more
// than the slack.
func runOutbox(c *sock, ob *outbox) {
	rings := map[string]time.Time{} // room → when this socket withdraws its ring itself
	for {
		var expire <-chan time.Time
		var timer *time.Timer
		if len(rings) > 0 {
			next := time.Time{}
			for _, at := range rings {
				if next.IsZero() || at.Before(next) {
					next = at
				}
			}
			timer = time.NewTimer(time.Until(next))
			expire = timer.C
		}
		select {
		case <-ob.stop:
			if timer != nil {
				timer.Stop()
			}
			return
		case it := <-ob.q:
			if it.run != nil {
				it.run()
				break
			}
			if it.lastRing != nil {
				r, ok := it.lastRing()
				if !ok {
					break
				}
				if r.Cancelled || time.Now().UnixMilli() >= r.ExpiresMS {
					delete(rings, r.Room)
					_ = c.Send(wire.Msg{Type: wire.MsgCancelRing, Room: r.Room})
				} else {
					rings[r.Room] = time.UnixMilli(r.ExpiresMS)
				}
				break
			}
			switch it.m.Type {
			case wire.MsgIncoming:
				if !it.expires.IsZero() {
					rings[it.m.Room] = it.expires
				}
			case wire.MsgCancelRing:
				delete(rings, it.m.Room)
			}
			_ = c.Send(it.m)
		case now := <-expire:
			for rm, at := range rings {
				if !now.Before(at) {
					delete(rings, rm)
					_ = c.Send(wire.Msg{Type: wire.MsgCancelRing, Room: rm})
				}
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
