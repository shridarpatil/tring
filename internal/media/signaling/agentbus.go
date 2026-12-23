package signaling

// agentbus.go — rings, ring cancels and wrap-up forms reach an agent's
// presence socket over the events bus. The gateway running the call publishes
// an agent.deliver addressed to the agent (toAgent); whichever process holds
// the agent's owning socket delivers it (agentsock.Holder.Deliver), also when
// that is the same gateway: there is one path. A decline read from a presence
// socket comes back the same way (agent.decline → DeclineFromBus on the
// ringing gateway).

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
