package signaling

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/wrapup"
)

// A wrap-up is an agent's timed after-call work. The gateway that ran the
// call starts it (startWrapUp): it writes the shared wrap-up fact, which keeps
// the agent out of every ring, begins the call row with its deadline and
// shows the form. It keeps no timer and no record of it: the row is the
// wrap-up, and whoever closes the row ends it with wrapup.Ender — the api on
// a save or once the deadline passes (its sweep), this gateway when the agent
// places a new call (endWrapUpForCall).

// wrapUpTimeout bounds each wrap-up DB call made on the call-end path.
const wrapUpTimeout = 3 * time.Second

// markLegsConnected records that roomID's call connected: every agent leg in
// it may wrap up when it ends, for the room's call row. Called where the call
// is answered — an agent's fresh join into a live call, or the far end
// picking up an outbound call the agent's leg was already in.
func (s *Server) markLegsConnected(roomID room.RoomID) {
	callID := uuid.Nil
	if s.cfg.Calls != nil {
		callID = s.cfg.Calls.CallID(string(roomID))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for pid, leg := range s.agentLegs {
		if leg.p.Room().ID() != roomID {
			continue
		}
		leg.connected = true
		if callID != uuid.Nil {
			leg.callID = callID
		}
		s.agentLegs[pid] = leg
	}
}

// setLegTransferred marks (or, when the call comes back to them, unmarks) an
// agent's leg as handed to someone else: an agent who transferred the call
// away has nothing to wrap up.
func (s *Server) setLegTransferred(pid room.ParticipantID, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if leg, ok := s.agentLegs[pid]; ok {
		leg.transferred = on
		s.agentLegs[pid] = leg
	}
}

// mayWrapUp reports whether leg's end could start a wrap-up — a connected
// call the agent kept, with a call row — before any settings lookup.
func (s *Server) mayWrapUp(leg agentLeg) bool {
	return leg.connected && !leg.transferred && leg.callID != uuid.Nil && s.cfg.Calls != nil
}

// wrapUpSettings resolves the wrap-up for a leg that just ended: its team's
// seconds and mandatory-disposition flag (the tenant's when the leg came from
// no team). 0 seconds — wrap-up off, a call that never connected, or a failed
// lookup — means the agent goes straight back to available. Never call it
// under s.mu: it reads the DB.
func (s *Server) wrapUpSettings(leg agentLeg) (time.Duration, bool) {
	if !s.mayWrapUp(leg) {
		return 0, false
	}
	tid, err := uuid.Parse(leg.tenant)
	if err != nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), wrapUpTimeout)
	defer cancel()
	secs, require, err := s.cfg.Calls.WrapUpSettings(ctx, tid, leg.team)
	if err != nil {
		s.log.Warn("wrap-up settings lookup failed; skipping wrap-up", "tenant", leg.tenant, "sip", leg.sip, "team", leg.team, "err", err)
		return 0, false
	}
	return time.Duration(secs) * time.Second, require
}

// startWrapUp releases ended agent leg pid into wrap-up for d. Like
// endAgentLeg it drops the leg from s.agentLegs, and a leg that still leaves
// the agent on another call here starts nothing: only the last leg's call is
// wrapped up. The wrap-up fact is written before this gateway's on-call entry
// is cleared, under the agent's fact lock, so no ring, here or anywhere, sees
// the agent free in between.
//
// The dashboard is told wrap_up before the row is begun: until then nothing
// can end the wrap-up but this gateway, so the online an api publishes when
// it ends it always comes after. A fact write that fails means no wrap-up:
// the agent is freed and no row begun. The form goes out after the row is
// begun (its options and save read the row), unless the wrap-up has already
// ended by then (its fact is gone), in which case the row is closed and the
// wrap-up ended here if nobody else did. Should a sweep still end it between that check
// and the form going out (the row's deadline passing meanwhile), the agent's
// SDK drops a form for a call whose wrap-up-end it already had.
func (s *Server) startWrapUp(pid room.ParticipantID, leg agentLeg, d time.Duration, require bool) {
	tenant, sip, callID := leg.tenant, leg.sip, leg.callID.String()
	endsAt := time.Now().Add(d)
	fl := s.factLock(tenant + "|" + sip)
	fl.Lock()
	s.mu.Lock()
	delete(s.agentLegs, pid)
	if s.legCountLocked(tenant, sip) > 0 {
		s.mu.Unlock()
		fl.Unlock()
		s.publishPresence(tenant, sip, presence.StatusOnCall, time.Time{})
		return
	}
	s.mu.Unlock()
	facts := s.presenceFacts()
	var setErr error
	if s.writeFact(func(ctx context.Context) {
		setErr = facts.SetWrapUp(ctx, tenant, sip, callID, endsAt, require, d+wrapUpFactSlack)
	}) && setErr == nil {
		setErr = context.DeadlineExceeded
	}
	s.clearOnCall(tenant, sip)
	fl.Unlock()
	tid, _ := uuid.Parse(tenant) // valid: wrapUpSettings parsed it
	if setErr != nil {
		// No fact, no wrap-up: a wrap-up the facts may not show would leave
		// the dashboard and the ring path disagreeing, so the agent is freed
		// as on a call without wrap-up, and no row is begun. The End clears
		// whatever part of the fact did land (this gateway is the only one
		// that knows of it, so it counts as the row's winner).
		s.log.Warn("wrap-up fact write failed; skipping wrap-up", "tenant", tenant, "sip", sip, "call", callID, "err", setErr)
		s.ender.End(context.Background(), tid, sip, callID, wrapup.Ending{Won: true, Deadline: endsAt})
		return
	}
	s.publishPresence(tenant, sip, presence.StatusWrapUp, time.Time{})

	ctx, cancel := context.WithTimeout(context.Background(), wrapUpTimeout)
	err := s.cfg.Calls.BeginWrapUp(ctx, tid, leg.callID, sip, require, leg.team, endsAt)
	cancel()
	if err != nil {
		// Without its row the form could never be saved, and nothing would
		// end the wrap-up at its deadline: skip it. A row already closed (the
		// agent placed a call meanwhile) lands here too; whoever closed it
		// has freed the agent. Any other error may still have committed the
		// begin (its reply lost): close that row here, so this gateway is its
		// one closer and the sweep does not end the wrap-up a second time at
		// its deadline. Should this close fail too, the sweep does, and may
		// announce the agent free once more.
		s.log.Warn("wrap-up begin write failed; skipping wrap-up", "tenant", tenant, "sip", sip, "call", callID, "err", err)
		// The timeout closes only a row whose wrap-up was begun, so a begin
		// that never landed leaves the call alone; either way nobody else
		// ends this wrap-up, so this is the End that frees the agent.
		won := !errors.Is(err, wrapup.ErrRowClosed)
		if won {
			s.timeoutWrapUpRow(tid, leg.callID)
		}
		s.ender.End(context.Background(), tid, sip, callID, wrapup.Ending{Won: won, Deadline: endsAt})
		return
	}
	if cur, known := s.wrapUpFact(tenant, sip); known && cur != callID {
		// The fact is gone (or another call's) before the form went out.
		// Whoever ended it closed the row first and ran End; if nobody did
		// (the fact lapsed or was lost), close it here and End it, so wrap_up
		// is never left on the dashboard with no form, no fact and no end.
		// A store that cannot answer sends the form: the row is open, so a
		// save or the sweep ends it.
		won := s.timeoutWrapUpRow(tid, leg.callID)
		s.ender.End(context.Background(), tid, sip, callID, wrapup.Ending{Won: won, Deadline: endsAt})
		return
	}
	// The form goes to wherever the agent's socket is. With none anywhere it is
	// lost, and the next socket to connect is shown it from the facts.
	s.toAgent(tenant, sip, events.KindWrapUp, msg{
		Type: msgWrapUp, CallID: callID, EndsAt: endsAt.UTC().Format(time.RFC3339), RequireDisposition: require,
	}, time.Time{})
}

// wrapUpFact reads which call the agent is wrapping up from the shared facts,
// bounded like a ring read: callID "" for none. known is false when the store
// could not answer, which a caller must not read as "not in wrap-up".
func (s *Server) wrapUpFact(tenant, sip string) (callID string, known bool) {
	ctx, cancel := s.ringCtx(context.Background())
	defer cancel()
	return s.presenceReads().WrapUpCall(ctx, tenant, sip)
}

// newWrapUpEnder builds the gateway's one wrapup.Ender, which ends wrap-ups
// the way the api does: one implementation for every end. Its fact clears go
// through the same writer as this gateway's other fact writes, and a clear
// that fails End's immediate tries is retried by the presence refresh
// (RunPresenceRefresh), which publishes the agent online once it lands.
func (s *Server) newWrapUpEnder() *wrapup.Ender {
	e := &wrapup.Ender{Presence: s.cfg.Presence, Events: s.cfg.Events, Bus: s.cfg.Bus, Logger: s.log}
	if s.cfg.Availability != nil {
		e.Availability = s.cfg.Availability
	}
	e.Clear = func(ctx context.Context, tenant, sip, callID string) (bool, error) {
		return s.presenceFacts().ClearWrapUp(ctx, tenant, sip, callID)
	}
	return e
}

// endWrapUpForCall ends the agent's wrap-up, if the facts show one, as timed
// out: they are placing a new call, and are never in wrap-up and on a call at
// once. The row is closed first (its webhook fires if this closed it), then
// the wrap-up ended; End frees the agent only if this closed the row or
// cleared the fact. A row a save or the sweep closed first is ended again:
// the end is idempotent.
func (s *Server) endWrapUpForCall(tenant, sip string) {
	callID, _ := s.wrapUpFact(tenant, sip)
	if callID == "" {
		return
	}
	tid, err := uuid.Parse(tenant)
	if err != nil {
		return
	}
	won := false
	if id, err := uuid.Parse(callID); err == nil && s.cfg.Calls != nil {
		won = s.timeoutWrapUpRow(tid, id)
	}
	s.ender.End(context.Background(), tid, sip, callID, wrapup.Ending{Won: won})
}

// timeoutWrapUpRow closes an unsaved wrap-up's call row and reports whether
// this closed it (best-effort: the api's sweep closes it at its deadline
// otherwise).
func (s *Server) timeoutWrapUpRow(tenant, callID uuid.UUID) bool {
	if s.cfg.Calls == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), wrapUpTimeout)
	defer cancel()
	won, err := s.cfg.Calls.TimeoutWrapUp(ctx, tenant, callID)
	if err != nil {
		s.log.Warn("wrap-up timeout write failed", "tenant", tenant, "call", callID, "err", err)
	}
	return won
}
