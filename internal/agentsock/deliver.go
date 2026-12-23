package agentsock

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
)

// Deliver handles an agent.deliver bus message: wired to the hub's (or the
// in-process bus's) On(events.TypeAgentDeliver). It hands the message to the
// agent's owning presence socket on this holder, if there is one, and does
// nothing otherwise. The bus is not trusted: the message is decoded into the
// one /rtc message its kind allows and re-encoded, never forwarded as is, and
// the tenant is the bus channel's. It only enqueues: it runs on the bus's one
// handler goroutine.
func (h *Holder) Deliver(tenant string, data json.RawMessage) {
	d, err := events.DecodeAgentDeliver(data)
	if err != nil {
		h.log.Warn("agent bus: dropped a malformed delivery", "tenant", tenant)
		return
	}
	m, ok := deliverable(d.Kind, d.Msg)
	if !ok {
		h.log.Warn("agent bus: dropped a delivery that does not match its kind", "tenant", tenant, "kind", d.Kind)
		return
	}
	h.mu.Lock()
	var ob *outbox
	if c := h.owners[agentKey(tenant, d.SIP)]; c != nil {
		ob = h.outboxLocked(c)
	}
	h.mu.Unlock()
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
		h.log.Warn("agent bus: socket queue full, dropping a delivery", "tenant", tenant, "kind", d.Kind)
	}
}

// deliverable decodes raw as the /rtc message kind allows and rebuilds it from
// that message's own fields only, so nothing else the bus carried reaches the
// browser. ok=false for an empty message, another type, or a missing field.
func deliverable(kind string, raw json.RawMessage) (wire.Msg, bool) {
	var in wire.Msg
	if len(raw) == 0 || json.Unmarshal(raw, &in) != nil {
		return wire.Msg{}, false
	}
	switch kind {
	case events.KindRing:
		if in.Type != wire.MsgIncoming || in.Room == "" {
			return wire.Msg{}, false
		}
		return wire.Msg{Type: wire.MsgIncoming, Room: in.Room, From: in.From, Auto: in.Auto, Phone: in.Phone}, true
	case events.KindCancel:
		if in.Type != wire.MsgCancelRing || in.Room == "" {
			return wire.Msg{}, false
		}
		return wire.Msg{Type: wire.MsgCancelRing, Room: in.Room}, true
	case events.KindWrapUp:
		if in.Type != wire.MsgWrapUp || in.CallID == "" {
			return wire.Msg{}, false
		}
		return wire.Msg{Type: wire.MsgWrapUp, CallID: in.CallID, EndsAt: in.EndsAt, RequireDisposition: in.RequireDisposition}, true
	case events.KindWrapUpEnd:
		if in.Type != wire.MsgWrapUpEnd || in.CallID == "" {
			return wire.Msg{}, false
		}
		return wire.Msg{Type: wire.MsgWrapUpEnd, CallID: in.CallID}, true
	}
	return wire.Msg{}, false
}

// publishDecline sends an agent's decline, read from their presence socket,
// to whichever gateway is ringing them for roomName.
func (h *Holder) publishDecline(tenant, sip, roomName string) {
	if roomName == "" || h.cfg.Bus == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound(h.busTimeout, publishTimeout))
	defer cancel()
	h.cfg.Bus.Publish(ctx, tenant, events.TypeAgentDecline, events.AgentDecline{SIP: sip, Room: roomName})
}

// KickFromBus handles an agent.kick bus message: wired to the hub's (or the
// in-process bus's) On(events.TypeAgentKick). The api renamed or deleted the
// agent, so their sockets here, the owner and the standbys, are closed: each
// one's read then fails and its cleanup deregisters it, and the owner's marks
// the agent offline. Closing makes the SDK reconnect with a fresh token
// carrying the new name, an ordinary drop. A no-op on a holder without the
// agent's sockets; the tenant is the bus channel's.
//
// The closes run off the bus's handler goroutine, and not through the
// sockets' delivery queues: a socket that stopped reading has its writer stuck
// in a write to it, and the close is what unsticks that write. Closing can
// itself block (a TLS close writes an alert).
func (h *Holder) KickFromBus(tenant string, data json.RawMessage) {
	k, err := events.DecodeAgentKick(data)
	if err != nil {
		h.log.Warn("agent bus: dropped a malformed kick", "tenant", tenant)
		return
	}
	socks := h.takeForKick(tenant, k.SIP)
	if len(socks) == 0 {
		return
	}
	go func() {
		for _, c := range socks {
			_ = c.Close()
		}
		h.log.Info("agent kicked", "tenant", tenant, "sip", k.SIP)
	}()
}
