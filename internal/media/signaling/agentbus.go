package signaling

// agentbus.go — rings, ring cancels and wrap-up forms reach an agent's
// presence socket over the events bus. The gateway running the call publishes
// an agent.deliver addressed to the agent (toAgent); whichever process holds
// the agent's owning socket delivers it (DeliverAgent), also when that is the
// same gateway: there is one path. A decline read from a presence socket goes
// back the same way (agent.decline → DeclineFromBus on the ringing gateway).
//
// The bus handlers run on one goroutine shared by every message (the hub's
// read loop, or the in-process bus's drain goroutine), so they only validate
// and enqueue. Each presence socket has its own queue and writer goroutine
// (agentOutbox): messages for one agent keep their publish order, and a stalled
// socket holds up only itself.

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/room"
)

// busPublishTimeout bounds publishing one batch of bus messages. A publish is
// best-effort (a lost ring is a no-answer, a lost cancel is covered by the
// ring's expiry), and the ring path must not stall on a slow Redis.
const busPublishTimeout = 500 * time.Millisecond

// ringExpirySlack is how long past its own ring time a delivered ring may stay
// up before the socket holder withdraws it by itself: long enough that the
// ringing gateway's own cancel normally arrives first.
const ringExpirySlack = 5 * time.Second

// agentOutboxSize is how many messages one presence socket may have waiting.
// A socket that far behind is not reading; what overflows is dropped, as a
// lost pub/sub message would be.
const agentOutboxSize = 64

// publishTimeout returns busPublishTimeout, or the test value.
func (s *Server) publishTimeout() time.Duration {
	if s.busTimeout > 0 {
		return s.busTimeout
	}
	return busPublishTimeout
}

// agentOut is one message for one agent's socket.
type agentOut struct {
	sip     string
	kind    string // events.Kind*
	m       msg
	expires time.Time // rings only: when the socket holder withdraws it by itself
}

// toAgent publishes m for sip's presence socket, wherever it is. Never call
// it with s.mu held.
func (s *Server) toAgent(tenant, sip, kind string, m msg, expires time.Time) {
	s.toAgents(tenant, []agentOut{{sip: sip, kind: kind, m: m, expires: expires}})
}

// toAgents publishes outs in order under one busPublishTimeout: a stalled bus
// costs the batch that long at most, and what is left of it is lost. Never call
// it with s.mu held.
func (s *Server) toAgents(tenant string, outs []agentOut) {
	if len(outs) == 0 {
		return
	}
	bus := s.cfg.Bus
	ctx, cancel := context.WithTimeout(context.Background(), s.publishTimeout())
	defer cancel()
	for _, o := range outs {
		raw, err := json.Marshal(o.m)
		if err != nil {
			continue
		}
		d := events.AgentDeliver{SIP: o.sip, Kind: o.kind, Msg: raw}
		// expires_ms is this host's wall clock, read on the socket holder's.
		// It is the ring time plus ringExpirySlack, so the holder withdraws a
		// popup before its ring ends only when its clock is ahead of this
		// host's by more than the slack (and later when it is behind).
		if !o.expires.IsZero() {
			d.ExpiresMS = o.expires.UnixMilli()
		}
		bus.Publish(ctx, tenant, events.TypeAgentDeliver, d)
	}
}

// DeliverAgent handles an agent.deliver bus message: wired to the hub's (or
// the in-process bus's) On(events.TypeAgentDeliver). It hands the message to
// the agent's owning presence socket on this process, if there is one, and
// does nothing otherwise. The bus is not trusted: the message is decoded into
// the one /rtc message its kind allows and re-encoded, never forwarded as is.
// It only enqueues: it runs on the bus's one handler goroutine.
func (s *Server) DeliverAgent(tenant string, data json.RawMessage) {
	d, err := events.DecodeAgentDeliver(data)
	if err != nil {
		s.log.Warn("agent bus: dropped a malformed delivery", "tenant", tenant)
		return
	}
	m, ok := deliverable(d.Kind, d.Msg)
	if !ok {
		s.log.Warn("agent bus: dropped a delivery that does not match its kind", "tenant", tenant, "kind", d.Kind)
		return
	}
	s.mu.Lock()
	var ob *agentOutbox
	if c := s.agents[tenant][d.SIP]; c != nil {
		ob = s.outboxLocked(c)
	}
	s.mu.Unlock()
	if ob == nil {
		return // the agent's socket is not here
	}
	it := outboxItem{m: m}
	if d.Kind == events.KindRing && d.ExpiresMS > 0 {
		it.expires = time.UnixMilli(d.ExpiresMS)
	}
	select {
	case ob.q <- it:
	default:
		s.log.Warn("agent bus: socket queue full, dropping a delivery", "tenant", tenant, "kind", d.Kind)
	}
}

// deliverable decodes raw as the /rtc message kind allows and rebuilds it from
// that message's own fields only, so nothing else the bus carried reaches the
// browser. ok=false for an empty message, another type, or a missing field.
func deliverable(kind string, raw json.RawMessage) (msg, bool) {
	var in msg
	if len(raw) == 0 || json.Unmarshal(raw, &in) != nil {
		return msg{}, false
	}
	switch kind {
	case events.KindRing:
		if in.Type != msgIncoming || in.Room == "" {
			return msg{}, false
		}
		return msg{Type: msgIncoming, Room: in.Room, From: in.From, Auto: in.Auto, Phone: in.Phone}, true
	case events.KindCancel:
		if in.Type != msgCancelRing || in.Room == "" {
			return msg{}, false
		}
		return msg{Type: msgCancelRing, Room: in.Room}, true
	case events.KindWrapUp:
		if in.Type != msgWrapUp || in.CallID == "" {
			return msg{}, false
		}
		return msg{Type: msgWrapUp, CallID: in.CallID, EndsAt: in.EndsAt, RequireDisposition: in.RequireDisposition}, true
	case events.KindWrapUpEnd:
		if in.Type != msgWrapUpEnd || in.CallID == "" {
			return msg{}, false
		}
		return msg{Type: msgWrapUpEnd, CallID: in.CallID}, true
	}
	return msg{}, false
}

// DeclineFromBus handles an agent.decline bus message: wired to
// On(events.TypeAgentDecline). The gateway ringing that room for that agent
// advances its ring; every other process ignores it. The ring's own work (it
// publishes the decliner's cancel) runs off the bus's handler goroutine.
func (s *Server) DeclineFromBus(tenant string, data json.RawMessage) {
	d, err := events.DecodeAgentDecline(data)
	if err != nil {
		s.log.Warn("agent bus: dropped a malformed decline", "tenant", tenant)
		return
	}
	rid := room.RoomID(tenant + "/" + d.Room)
	s.mu.Lock()
	dec := s.declines[rid]
	ringing := s.invites[rid][d.SIP]
	s.mu.Unlock()
	if dec == nil || !ringing {
		return
	}
	go func() {
		s.declineTransfer(rid, d.SIP) // first: the ring may settle as soon as dec runs
		dec(d.SIP)
	}()
}

// publishDecline sends an agent's decline, read from their presence socket,
// to whichever gateway is ringing them for roomName.
func (s *Server) publishDecline(tenant, sip, roomName string) {
	if roomName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.publishTimeout())
	defer cancel()
	s.cfg.Bus.Publish(ctx, tenant, events.TypeAgentDecline, events.AgentDecline{SIP: sip, Room: roomName})
}

// agentOutbox is one presence socket's queue of bus deliveries and the
// goroutine writing them, in order, to that socket.
type agentOutbox struct {
	q    chan outboxItem
	stop chan struct{}
}

type outboxItem struct {
	m       msg
	expires time.Time // a ring's: when to withdraw it if no cancel came
	// run, when set, is done in m's place: work for this socket that writes to
	// it or waits on Redis (an availability push), kept in order with the
	// deliveries and off the bus's handler goroutine.
	run func()
}

// outboxLocked returns c's delivery queue, starting it if c has none yet (a
// socket gets one when it registers; this covers any other way into the
// registry). The caller holds s.mu.
func (s *Server) outboxLocked(c *conn) *agentOutbox {
	if ob := s.outboxes[c]; ob != nil {
		return ob
	}
	ob := &agentOutbox{q: make(chan outboxItem, agentOutboxSize), stop: make(chan struct{})}
	if s.outboxes == nil {
		s.outboxes = map[*conn]*agentOutbox{}
	}
	s.outboxes[c] = ob
	go runOutbox(c, ob)
	return ob
}

// stopOutboxLocked ends c's delivery queue: the socket closed. What is still
// queued for it is dropped. The caller holds s.mu, and has taken c out of the
// registry in the same hold, so no delivery starts a new one.
func (s *Server) stopOutboxLocked(c *conn) {
	if ob := s.outboxes[c]; ob != nil {
		close(ob.stop)
		delete(s.outboxes, c)
	}
}

// runOutbox writes ob's messages to c in order. It also keeps every ring it
// delivered until a cancel for that room goes out: when a ring's expiry passes
// first (its cancel was lost), it withdraws the popup itself, once. The expiry
// is the ringing gateway's wall clock compared with this host's, set at the
// ring time plus ringExpirySlack: a popup goes before its ring ends only when
// this host's clock is ahead of the ringing gateway's by more than the slack.
func runOutbox(c *conn, ob *agentOutbox) {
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
			switch it.m.Type {
			case msgIncoming:
				if !it.expires.IsZero() {
					rings[it.m.Room] = it.expires
				}
			case msgCancelRing:
				delete(rings, it.m.Room)
			}
			_ = c.send(it.m)
		case now := <-expire:
			for rm, at := range rings {
				if !now.Before(at) {
					delete(rings, rm)
					_ = c.send(msg{Type: msgCancelRing, Room: rm})
				}
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
