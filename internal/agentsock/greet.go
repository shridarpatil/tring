package agentsock

import (
	"context"
	"time"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/presence"
)

// takeOver runs when c becomes the agent's owning socket, on register or when
// a standby takes over from a closed owner: greet it, then settle the last
// ring (reconcileRing).
func (h *Holder) takeOver(c *sock, tenant, sip string, offerCall bool) {
	resumed := h.greet(c, tenant, sip, offerCall)
	h.reconcileRing(c, tenant, sip, resumed)
}

// reconcileRing settles the popup a socket that just took the agent over may
// still show from the agent's last ring: one whose cancel (or expiry) passed
// while no socket here received it (the holder restarted, a network blip) is
// withdrawn with an incoming-cancel; one still live gets its expiry armed, as
// if it had just been delivered here. The SDK treats a cancel for a room it
// shows no popup for as a no-op, and no incoming is re-sent: a socket only
// withdraws popups, never raises one.
//
// The room a resume-call just offered on c (resumed) is skipped: the SDK holds
// that offer as its pending popup for the room, and the call's ring, answered,
// may read cancelled or live; a cancel for it, now or at its expiry, would
// withdraw the offer.
//
// A promoted standby reconciles too: it may still show a popup from when it
// owned the rings, whose cancel went to the newer owner.
//
// It goes through c's delivery queue, so it runs after every delivery already
// queued for c and reads the fact then: every ring and cancel the gateway
// published before that read is in the fact (the gateway writes it first),
// so the fact is at least as new as anything c was sent. The read waits on
// the store there, never on the register path, so it holds up nothing but
// c's later deliveries.
func (h *Holder) reconcileRing(c *sock, tenant, sip, resumed string) {
	h.mu.Lock()
	var ob *outbox
	if h.owners[agentKey(tenant, sip)] == c {
		ob = h.outboxLocked(c)
	}
	h.mu.Unlock()
	if ob == nil {
		return // closed, or superseded already: the new owner reconciles
	}
	it := outboxItem{lastRing: func() (presence.Ring, bool) {
		ctx, cancel := h.readCtx()
		defer cancel()
		r, ok := h.store.RingFor(ctx, tenant, sip)
		if !ok || (resumed != "" && r.Room == resumed) {
			return presence.Ring{}, false
		}
		return r, true
	}}
	select {
	case ob.q <- it:
	default:
		h.log.Warn("agent bus: socket queue full, dropping a ring reconcile", "tenant", tenant)
	}
}

// greet tells a socket it now owns the agent's presence — on register, or
// when a standby takes over from a closed owner — and replays what a page that
// just became the active one needs: Away flag, a call to resume (only when
// offerCall), a wrap-up. The call and the wrap-up may be any gateway's, so
// both come from the shared facts. It returns the room a resume-call was sent
// for, "" when none.
func (h *Holder) greet(c *sock, tenant, sip string, offerCall bool) (resumed string) {
	_ = c.Send(wire.Msg{Type: wire.MsgReady})
	// Read after the caller registered c, so a change that lands meanwhile is
	// either in this read or pushed to the socket by PushAvailability.
	h.sendAvailability(c, tenant, sip)
	// A refreshed page has lost its call: name the room still holding the agent's
	// slot so the SDK rejoins it within the grace window.
	if offerCall {
		if m, ok := h.resumeOffer(tenant, sip); ok {
			_ = c.Send(m)
			resumed = m.Room
		}
	}
	// A refreshed page has lost its wrap-up form too: show it again with the
	// original deadline (the timer kept running).
	if m, ok := h.wrapUpOffer(tenant, sip); ok {
		_ = c.Send(m)
	}
	return resumed
}

// resumeOffer is the resume-call for a socket that just connected, from the
// resume fact, wherever the call is. A fact that can't be read offers nothing.
func (h *Holder) resumeOffer(tenant, sip string) (wire.Msg, bool) {
	ctx, cancel := h.readCtx()
	defer cancel()
	r, ok := h.store.ResumeFor(ctx, tenant, sip)
	if !ok {
		return wire.Msg{}, false
	}
	return wire.Msg{Type: wire.MsgResumeCall, Room: r.Room, Phone: r.Phone, Auto: r.Auto}, true
}

// wrapUpOffer is the wrap-up form for a socket that just connected, from the
// shared facts, wherever the wrap-up runs.
func (h *Holder) wrapUpOffer(tenant, sip string) (wire.Msg, bool) {
	ctx, cancel := h.readCtx()
	defer cancel()
	f, ok := h.store.WrapUpFor(ctx, tenant, sip)
	if !ok {
		return wire.Msg{}, false
	}
	return wire.Msg{Type: wire.MsgWrapUp, CallID: f.CallID, EndsAt: f.EndsAt.UTC().Format(time.RFC3339), RequireDisposition: f.Require}, true
}

// lookupAvailability reads the agent's backend Away flag, cached or from the
// database (presence.LookupAvailability). ok=false when it can't be known in
// ctx's time.
func (h *Holder) lookupAvailability(ctx context.Context, tenant, sip string) (available, ok bool) {
	available, ok, err := h.store.LookupAvailability(ctx, h.cfg.Availability, tenant, sip)
	if err != nil {
		h.log.Warn("agent availability lookup failed", "tenant", tenant, "sip", sip, "err", err)
	}
	return available, ok
}

// factsFree reports whether the facts alone (online, not on a call, not in
// wrap-up) say the agent is free, ignoring the Away flag. A store that cannot
// answer in time means no.
func (h *Holder) factsFree(tenant, sip string) bool {
	ctx, cancel := h.readCtx()
	defer cancel()
	return h.store.Available(ctx, tenant, sip)
}

// markFreed stamps the agent's idle clock (presence.MarkFreed), bounded like
// a fact write.
func (h *Holder) markFreed(tenant, sip string) (freed time.Time) {
	h.writeFact(func(ctx context.Context) { freed = h.store.MarkFreed(ctx, tenant, sip) })
	return freed
}

// sendAvailability tells a just-connected agent their backend Away/Break flag.
// Only Away is worth a message (the SDK assumes available), and a failed lookup
// (or a holder with no database to look in) leaves the agent showing Online
// rather than blocking the connect. Ringing does not wait for this: every ring
// reads the flag itself, and one that can't skips the agent.
//
// A live push that arrives while the lookup is in flight is newer than what
// the lookup read, so the lookup then yields to it.
func (h *Holder) sendAvailability(c *sock, tenant, sip string) {
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	available, ok := h.lookupAvailability(ctx, tenant, sip)
	cancel()
	if !ok {
		available = true // unknown: shown Online, as before the Away flag reached the gateway
	}
	c.availMu.Lock()
	defer c.availMu.Unlock()
	if c.availPushed || !h.owns(c, tenant, sip) {
		return
	}
	if !available {
		_ = c.Send(wire.Msg{Type: wire.MsgAvailability, Available: &available})
		return
	}
	// Connecting as available starts the idle clock. A busy agent's starts
	// when the call (or its wrap-up) ends, wherever it is: the facts say which.
	if h.factsFree(tenant, sip) {
		h.publish(tenant, sip, presence.StatusOnline, h.markFreed(tenant, sip))
	}
}

// PushAvailability forwards a backend availability change (the api's
// agent.status event, POST /v1/agents/{id}/availability) to the agent's
// presence socket on this holder, if they're connected here.
//
// It runs on the bus's one handler goroutine, so it only enqueues: the push
// goes through the socket's delivery queue, behind whatever was delivered to
// that agent before it, and its socket write and presence reads happen there.
// A stalled socket or a slow Redis then holds up only this agent, never a ring
// for another.
func (h *Holder) PushAvailability(tenant, sip string, available bool) {
	h.mu.Lock()
	var ob *outbox
	c := h.owners[agentKey(tenant, sip)]
	if c != nil {
		ob = h.outboxLocked(c)
	}
	h.mu.Unlock()
	if ob == nil {
		return
	}
	it := outboxItem{run: func() { h.pushAvailability(c, tenant, sip, available) }}
	select {
	case ob.q <- it:
	default:
		h.log.Warn("agent bus: socket queue full, dropping an availability push", "tenant", tenant)
	}
}

// pushAvailability does PushAvailability's work on the socket's delivery
// goroutine: tell c, if it still owns the agent's rings, and republish a free
// agent who is back to available.
//
// Back to available, a free agent's dashboard row is republished as online
// with the idle clock the api restarted (it stamps MarkFreed before pushing),
// read back with FreedAt. Whether they were Away before is the api's to know;
// a repeated "available" republishes the same stamp.
func (h *Holder) pushAvailability(c *sock, tenant, sip string, available bool) {
	c.availMu.Lock()
	defer c.availMu.Unlock()
	c.availPushed = true
	if !h.owns(c, tenant, sip) {
		return
	}
	_ = c.Send(wire.Msg{Type: wire.MsgAvailability, Available: &available})
	if !available {
		return
	}
	ctx, cancel := h.readCtx()
	defer cancel()
	if !h.store.Available(ctx, tenant, sip) {
		return // on a call or wrapping up: the clock starts when that ends
	}
	freed, _ := h.store.FreedAt(ctx, tenant, sip)
	h.publish(tenant, sip, presence.StatusOnline, freed)
}
