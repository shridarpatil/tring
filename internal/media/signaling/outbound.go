package signaling

// outbound.go — agent-initiated OUTBOUND phone calls on the media plane (Task
// 4b). By the time a msgDial arrives, the agent is ALREADY a participant in a
// room (handleWS joins it before the read loop starts). This is the outbound
// mirror of pstn.go's inbound handler: instead of answering an inbound call,
// it ORIGINATES one and attaches the resulting leg into the agent's EXISTING
// room as a bidirectional port (sfu.AttachPort) — no new room is created.
// From there the call is exactly like any other: the agent's existing
// WebRTC peer hears/talks to the carrier leg. No FreeSWITCH concept crosses
// this file — only the room.Originator/HangupOutbound seam.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/dial"
	"github.com/shridarpatil/tring/internal/logging"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/trunkselect"
)

// Originator originates outbound PSTN calls and hangs them up. The gateway's
// fsplug plug implements it (room.Originator's Originate, plus
// HangupOutbound for the room-hangs-up-first direction).
type Originator interface {
	room.Originator
	HangupOutbound(pid room.ParticipantID) error
}

// TrunkResolver returns the ALREADY-SELECTED ordered outbound trunks for a
// tenant — the same selection internal/api's FreeSWITCH-path originate uses
// (internal/trunkselect). The first trunk's E164 is stamped as caller-ID; the
// ordered names ride as X-Tring-Trunk for carrier-side failover.
type TrunkResolver interface {
	OutboundTrunks(ctx context.Context, tenant uuid.UUID) ([]trunkselect.Trunk, error)
	// OwnsNumber reports whether e164 is one of the tenant's active numbers —
	// the gate on an explicit caller-ID override (masked calling).
	OwnsNumber(ctx context.Context, tenant uuid.UUID, e164 string) (bool, error)
}

// Why an outbound originate failed — handleAgentDial maps these to the error
// shown to the agent; the IVR dial reports any of them as no_answer.
var (
	errDialUnavailable   = errors.New("outbound calling not available")
	errDialInvalidNumber = errors.New("invalid destination number")
	errDialNoTrunk       = errors.New("no outbound trunk")
	errDialCallerID      = errors.New("caller id is not one of the tenant's numbers")
)

// originateOut normalizes `to`, resolves the tenant's outbound trunk(s) and
// places the call, blocking until it is answered, fails, or ctx ends. Shared
// by agent dials (handleAgentDial) and IVR transfer-to-number (dialFromIVR).
// callerID overrides the trunk's own DID when set, but only with a number the
// tenant holds. Returns the answered leg, the caller-ID presented, and the
// normalized number.
func (s *Server) originateOut(ctx context.Context, roomID room.RoomID, tenant uuid.UUID, to, callerID string, onProgress func(room.Progress)) (*room.Leg, string, string, error) {
	return s.originateOn(ctx, roomID, tenant, nil, to, callerID, onProgress)
}

// originateOn is originateOut over trunks the caller already selected (nil =
// select now). Selecting advances a round_robin tenant's rotation, so a path
// that had to select up front — to validate, or to stamp the CDR's "from" —
// dials on that same selection instead of selecting again. The leg negotiates
// roomID's codec, so it plugs into that room without a transcode.
func (s *Server) originateOn(ctx context.Context, roomID room.RoomID, tenant uuid.UUID, selected []trunkselect.Trunk, to, callerID string, onProgress func(room.Progress)) (*room.Leg, string, string, error) {
	if s.cfg.Originator == nil || s.cfg.Trunks == nil {
		return nil, "", to, errDialUnavailable
	}

	// India-primary normalization (dial.India).
	// Without this, a bare 10-digit or 0-/91-prefixed number sails straight
	// into room.OriginateRequest.To and gets rejected downstream instead of
	// here, with a much less useful error.
	//
	// FOLLOW-UP (not built here): this is India-specific. TrunkResolver
	// already surfaces provider_type per trunk, which is where a future
	// per-provider normalizer selection would hook in for international
	// trunks (Twilio/Plivo).
	normalized, err := dial.India(to)
	if err != nil {
		return nil, "", to, fmt.Errorf("%w: %v", errDialInvalidNumber, err)
	}
	to = normalized

	if selected == nil {
		tctx, tcancel := context.WithTimeout(ctx, 5*time.Second)
		selected, err = s.cfg.Trunks.OutboundTrunks(tctx, tenant)
		tcancel()
	}
	if err != nil || len(selected) == 0 {
		return nil, "", to, fmt.Errorf("%w: %v", errDialNoTrunk, err)
	}
	if callerID == "" {
		callerID = selected[0].E164
	} else {
		octx, ocancel := context.WithTimeout(ctx, 5*time.Second)
		owned, err := s.cfg.Trunks.OwnsNumber(octx, tenant, callerID)
		ocancel()
		if err != nil || !owned {
			return nil, "", to, fmt.Errorf("%w: %s (%v)", errDialCallerID, callerID, err)
		}
	}
	names := make([]string, len(selected))
	for i, t := range selected {
		names[i] = t.Name
	}
	if len(selected) > 1 {
		// Only names[0] ever rides as the bridge target (internal/fsplug's
		// Originate uses req.Trunks[0] alone; the pipe-joined
		// &bridge(t1|t2|t3) multi-trunk failover is deferred backlog). A
		// tenant on the default "failover" strategy with 2+ active trunks
		// would otherwise silently get manual (first-trunk-only) behavior
		// with no signal that carrier failover isn't actually happening.
		s.log.Warn("outbound: multi-trunk failover not yet wired, using first trunk only",
			"tenant", tenant, "trunk_count", len(selected), "trunk", names[0])
	}

	leg, err := s.cfg.Originator.Originate(ctx, room.OriginateRequest{
		To:           to,
		CallerID:     callerID,
		Trunks:       names,
		Codec:        s.sfu.RoomCodec(roomID),
		CarrierCodec: selected[0].CarrierCodec,
	}, onProgress)
	return leg, callerID, to, err
}

// maxAgentOutbound caps one agent's concurrent outbound calls (across rooms).
// An agent talks on one call at a time; the second slot covers a just-ended
// call that is still tearing down.
const maxAgentOutbound = 2

// beginDial reserves the room's single outbound slot and one of the agent's
// slots. false → a call is already being placed/up in this room, or the agent
// is at its cap. The returned func releases both.
func (s *Server) beginDial(roomID room.RoomID, agentKey string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dialing[roomID] || s.agentDials[agentKey] >= maxAgentOutbound {
		return nil, false
	}
	s.dialing[roomID] = true
	s.agentDials[agentKey]++
	return func() {
		s.mu.Lock()
		delete(s.dialing, roomID)
		if s.agentDials[agentKey]--; s.agentDials[agentKey] <= 0 {
			delete(s.agentDials, agentKey)
		}
		s.mu.Unlock()
	}, true
}

// handleAgentDial places an outbound call on behalf of an agent already in
// roomID and plugs the resulting leg into that SAME room. Run in its own
// goroutine by the read loop (msgDial) since Originate blocks until answered,
// failed, or the call ends. One outbound call per room at a time, and at most
// maxAgentOutbound per agent — repeated dials would otherwise each bill a
// carrier leg, with only the last one tracked for hangup.
func (s *Server) handleAgentDial(roomID room.RoomID, tenant uuid.UUID, sip string, agentPID room.ParticipantID, to string) {
	release, ok := s.beginDial(roomID, tenant.String()+"|"+sip)
	if !ok {
		s.sendError(agentPID, "a call is already in progress")
		return
	}
	defer release()
	// An agent placing a call is done wrapping up the last one.
	s.endWrapUpForCall(tenant.String(), sip)

	leg, callerID, to, err := s.originateOut(context.Background(), roomID, tenant, to, "", func(room.Progress) {
		if c := s.connFor(agentPID); c != nil {
			_ = c.send(msg{Type: msgRinging})
		}
	})
	switch {
	case errors.Is(err, errDialUnavailable):
		s.sendError(agentPID, "outbound calling not available")
		return
	case errors.Is(err, errDialInvalidNumber):
		s.log.Warn("outbound: invalid destination number", "room", roomID, "to", to, "err", err)
		s.sendError(agentPID, "invalid destination number")
		return
	case errors.Is(err, errDialNoTrunk):
		s.log.Warn("outbound: no trunk available", "room", roomID, "tenant", tenant, "err", err)
		s.sendError(agentPID, "no outbound trunk")
		return
	case err != nil:
		s.log.Warn("outbound: originate failed", "room", roomID, "to", to, "err", err)
		s.sendError(agentPID, "call failed")
		return
	}

	// The agent may have left (or the room emptied) while Originate was
	// blocking on the ring. hangupOutboundIfAbandoned found no outboundLegs
	// entry back then (the leg didn't exist yet) and no-op'd — so without this
	// recheck a now-answered carrier would get attached into a dead/empty room
	// and a CDR opened AFTER the room already ended: a lingering carrier dialog
	// plus a dangling, never-settled CDR row. Check without holding a lock
	// across HangupOutbound.
	if r, ok := s.rooms.Get(roomID); !ok || len(r.Participants()) == 0 {
		s.log.Warn("outbound: agent left during ring, hanging up carrier", "room", roomID)
		_ = s.cfg.Originator.HangupOutbound(leg.Source.ID())
		return
	}

	tagParticipant(leg.Source.ID(), "callee")
	if err := s.sfu.AttachPort(roomID, leg.Source, leg.Codec, leg.Write); err != nil {
		logging.ClearParticipant(string(leg.Source.ID()))
		s.log.Error("outbound: attach port failed", "room", roomID, "err", err)
		_ = s.cfg.Originator.HangupOutbound(leg.Source.ID())
		s.sendError(agentPID, "call failed")
		return
	}

	s.mu.Lock()
	s.outboundLegs[roomID] = leg.Source.ID()
	s.mu.Unlock()

	// Open the CDR (and the caller's recording leg when the tenant records) —
	// the same calls-table row a FreeSWITCH-path call gets. Our allocated DID
	// (callerID) is the "from"; the dialed destination is the "to" — mirrors
	// the outbound-trunk convention in internal/api's originate path.
	if s.cfg.Calls != nil {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		if sink := s.cfg.Calls.StartedOutbound(cctx, tenant, string(roomID), callerID, to, "", leg.Source.ID()); sink != nil {
			s.sfu.AddSink(roomID, leg.Source.ID(), sink)
		}
		ccancel()
	}
	s.markLegsConnected(roomID) // after the call row opened: the leg wraps up that call

	s.log.Info("outbound: call attached", "room", roomID, "to", to, "caller_id", callerID)

	<-leg.Done
	// If the agent hung up, their leave already settled the call as "agent";
	// otherwise the far end did.
	s.endOutboundRoom(roomID, "callee_hangup")
}

// endOutboundRoom tears down everything room-side after the outbound leg
// ended (the carrier hung up, or HangupOutbound was called first): notify any
// remaining participant with a terminal `ended`, settle the CDR, and forget
// the leg. Mirrors pstn.go's endPstnRoom.
func (s *Server) endOutboundRoom(roomID room.RoomID, cause string) {
	s.mu.Lock()
	pid, hadLeg := s.outboundLegs[roomID]
	delete(s.outboundLegs, roomID)
	s.mu.Unlock()
	if hadLeg {
		// Prune the room's SFU-side port publication — otherwise r.ports/r.pubs
		// keep this leg's entry forever and the sfuRoom never gets pruned (a
		// per-call leak). endPstnRoom does the same for the inbound caller.
		s.sfu.DetachPort(roomID, pid)
	}
	// A click-to-call customer who hangs up while a blind transfer rings stops
	// the ring. Not for an IVR-dialed callee: the phone caller's port remains.
	if !s.sfu.HasPort(roomID) {
		s.endTransfer(roomID)
	}
	if s.cfg.Calls != nil {
		s.cfg.Calls.Ended(string(roomID), cause)
	}
	if r, ok := s.rooms.Get(roomID); ok {
		for _, p := range r.Participants() {
			if c := s.connFor(p.ID()); c != nil {
				_ = c.send(msg{Type: msgEnded, Reason: "call ended"}) // wire reason stays stable; cause goes to the CDR
			}
			s.removeParticipant(roomID, p.ID())
		}
	}
	// A callee the IVR dialed leaves the phone caller's port behind: that call
	// (and its supervisors) ends in endPstnRoom.
	if !s.sfu.HasPort(roomID) {
		s.closeSupervisors(roomID)
	}
	s.log.Info("outbound: room ended", "room", roomID)
}

// outboundLive reports whether roomID has an outbound carrier leg attached.
func (s *Server) outboundLive(roomID room.RoomID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.outboundLegs[roomID]
	return ok
}

// hangupOutboundIfAbandoned hangs up the outbound carrier leg when its room
// has no human participants left — the agent hung up (or dropped) with
// nobody else on the call. The leg's Done then fires and endOutboundRoom
// completes the teardown. No-op for rooms with no outbound leg attached.
func (s *Server) hangupOutboundIfAbandoned(roomID room.RoomID) {
	s.mu.Lock()
	pid, isOutbound := s.outboundLegs[roomID]
	s.mu.Unlock()
	if !isOutbound {
		return
	}
	if r, ok := s.rooms.Get(roomID); ok && len(r.Participants()) > 0 {
		return // an agent is (still) on the call
	}
	s.log.Info("outbound: no one left on the call, hanging up", "room", roomID)
	if s.cfg.Originator != nil {
		_ = s.cfg.Originator.HangupOutbound(pid)
	}
}

// sendError best-effort notifies a participant's socket of an error — the
// wire protocol's generic error envelope.
func (s *Server) sendError(pid room.ParticipantID, reason string) {
	if c := s.connFor(pid); c != nil {
		_ = c.send(msg{Type: msgError, Reason: reason})
	}
}
