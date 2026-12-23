package signaling

import (
	"context"
	"sync"
	"time"

	"github.com/shridarpatil/tring/internal/inq"
	"github.com/shridarpatil/tring/internal/media/room"
)

// The inbound queue (internal/inq), gateway side. FreeSWITCH parks each
// inbound carrier call ringing; this gateway pulls the oldest while it has a
// free phone slot and isn't draining, asks the api to bridge it here, and
// admits only the INVITE it asked for. A pulled call whose INVITE doesn't come
// within pullTimeout goes back to the front of the queue.
//
// The caller can hang up at any point. The queue decides who owns the call's
// record with one atomic step each side: the api's Hangup makes it a missed
// call unless this gateway's Done (in admitPulled) got there first, in which
// case the call is this gateway's like any answered one.

// pullTimeout bounds the wait between asking for a pulled call and its INVITE
// (Inbound.InviteWait overrides it).
const pullTimeout = 10 * time.Second

// pullWait is how long one pull blocks on an empty queue before re-checking
// whether this gateway may still pull (draining, shutting down).
const pullWait = 2 * time.Second

// Inbound configures pulling from the inbound queue (Config.Inbound).
type Inbound struct {
	Queue   *inq.Queue
	Gateway string // this gateway's ID
	Target  string // where FreeSWITCH reaches this gateway's SIP plug (host:port)
	Max     int    // phone calls this gateway takes at once (its plug's capacity)
	// InviteWait is how long a pulled call's INVITE may take before the call
	// goes back to the queue; 0 → pullTimeout.
	InviteWait time.Duration
}

// pulls tracks calls this gateway pulled and asked to be bridged here, and
// the slots held for new-call control jobs (ReserveCall). Both are counted
// under one lock, so the inbound queue and the control queue can't together
// take more calls than the gateway has ports for.
type pulls struct {
	mu       sync.Mutex
	pending  map[string]*time.Timer // queued call → requeue timer, until its INVITE comes
	reserved int                    // slots held by ReserveCall, not yet released
}

// RunInbound pulls queued calls until ctx ends. It blocks.
func (s *Server) RunInbound(ctx context.Context) {
	in := s.cfg.Inbound
	if in == nil || in.Queue == nil {
		return
	}
	for ctx.Err() == nil {
		if s.draining.Load() || !s.inboundSlot() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		c, ok, err := in.Queue.Pull(ctx, in.Gateway, pullWait)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("inbound queue: pull failed", "err", err)
				time.Sleep(time.Second)
			}
			continue
		}
		if !ok {
			continue
		}
		// The pull blocks for up to pullWait, so a drain can begin while it
		// waits. A call that lands then goes straight back to the front of the
		// queue for another gateway, rather than being bridged here and refused.
		// The same goes for a gateway whose last slot was taken meanwhile (a
		// click-to-call or a campaign call): it has no port for this one.
		if s.draining.Load() || !s.awaitPulled(c.ID) {
			if _, err := in.Queue.Requeue(ctx, in.Gateway, c.ID); err != nil {
				s.log.Warn("inbound queue: giving a pulled call back failed; the sweeper will", "call", c.ID, "err", err)
			}
			continue
		}
		if err := in.Queue.RequestBridge(ctx, inq.Bridge{Call: c.ID, Gateway: in.Gateway, Target: in.Target}); err != nil {
			s.log.Warn("inbound queue: bridge request failed; requeueing", "call", c.ID, "err", err)
			s.requeuePulled(c.ID)
		}
	}
}

// CanTakeCall reports whether this gateway takes a new phone call now: not
// draining, with a free phone slot.
func (s *Server) CanTakeCall() bool {
	return !s.draining.Load() && (s.cfg.Inbound == nil || s.inboundSlot())
}

// ReserveCall holds the phone slots a new-call control job (internal/ctlq)
// will need: two for a connect call (path /control/connect: two phone legs),
// one for anything else; ctlq calls it with path "" as a trial, released at
// once, to decide whether to pull at all (any job needs one), and for real
// with the job's path as soon as the job is in hand. ok is false while
// draining or without enough free slots. The limit is the one inbound pulls
// count against: phone ports in use by calls in progress in either direction
// (so outbound calls count as much as inbound ones, a connect call as two),
// inbound calls pulled and on their way, and these reservations. With no
// phone limit configured (no inbound queue) it always succeeds while not
// draining.
//
// The job's handler takes no slot of its own: it counts its call with
// startPortCall(s), which refuses only while draining, so a reservation never
// makes its own job's handler refuse. ctlq releases the reservation when the
// handler returns, by which time a placed call is in portCalls and keeps its
// slots taken for as long as it runs. release may be called more than once.
func (s *Server) ReserveCall(path string) (release func(), ok bool) {
	if s.draining.Load() {
		return nil, false
	}
	if s.cfg.Inbound == nil {
		return func() {}, true
	}
	n := 1
	if path == "/control/connect" {
		n = connectPorts
	}
	s.pulled.mu.Lock()
	defer s.pulled.mu.Unlock()
	if s.usedSlotsLocked()+n > s.cfg.Inbound.Max {
		return nil, false
	}
	s.pulled.reserved += n
	return sync.OnceFunc(func() {
		s.pulled.mu.Lock()
		s.pulled.reserved -= n
		s.pulled.mu.Unlock()
	}), true
}

// inboundSlot reports whether this gateway can take one more phone call.
func (s *Server) inboundSlot() bool {
	s.pulled.mu.Lock()
	defer s.pulled.mu.Unlock()
	return s.usedSlotsLocked() < s.cfg.Inbound.Max
}

// usedSlotsLocked counts the phone slots in use: ports held by phone calls
// in progress in either direction (portCalls, counted from the call's start,
// two for a connect call; pstnCalls would not do: it lists a call only once
// it is answered and never lists connect or click-to-call ones), pulled
// calls on their way, and control-job reservations. Callers hold
// s.pulled.mu. A pulled call is counted twice for the moment between its
// INVITE starting a port call and admitPulled taking it off pending: the
// safe side.
func (s *Server) usedSlotsLocked() int {
	return int(s.portCalls.Load()) + len(s.pulled.pending) + s.pulled.reserved
}

// awaitPulled takes a slot for a pulled call and arms its requeue for when
// the INVITE doesn't come. false: no slot is free (a click-to-call, campaign
// call or reservation took the last one during the pull), and nothing is
// armed. The check and the take are one step under the lock, so a
// reservation can't take the same slot in between.
func (s *Server) awaitPulled(call string) bool {
	s.pulled.mu.Lock()
	defer s.pulled.mu.Unlock()
	if s.usedSlotsLocked() >= s.cfg.Inbound.Max {
		return false
	}
	if s.pulled.pending == nil {
		s.pulled.pending = map[string]*time.Timer{}
	}
	wait := s.cfg.Inbound.InviteWait
	if wait <= 0 {
		wait = pullTimeout
	}
	s.pulled.pending[call] = time.AfterFunc(wait, func() { s.requeuePulled(call) })
	return true
}

// requeuePulled gives a pulled call back to the front of the queue.
func (s *Server) requeuePulled(call string) {
	s.pulled.mu.Lock()
	if t := s.pulled.pending[call]; t != nil {
		t.Stop()
	}
	delete(s.pulled.pending, call)
	s.pulled.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ok, err := s.cfg.Inbound.Queue.Requeue(ctx, s.cfg.Inbound.Gateway, call); err != nil {
		s.log.Warn("inbound queue: requeue failed; the sweeper will", "call", call, "err", err)
	} else if ok {
		s.log.Warn("inbound queue: pulled call never arrived; requeued", "call", call)
	}
	// Not ok: the caller hung up meanwhile (now a missed call) or the sweeper
	// already gave it back. Either way it is no longer this gateway's.
}

// admitPulled decides an INVITE. A call bridged straight here (Pulled "": a
// FreeSWITCH that doesn't queue, as during an upgrade) is admitted; a pulled
// call only while this gateway still holds it, which also takes it out of the
// queue for good and makes its record this gateway's. Refused, FreeSWITCH
// parks it again for another gateway, or drops it if the caller has gone.
func (s *Server) admitPulled(ic room.InboundCall) bool {
	if ic.Pulled == "" || s.cfg.Inbound == nil {
		return ic.Pulled == "" // a pulled call reaching a gateway that doesn't pull is foreign
	}
	s.pulled.mu.Lock()
	t := s.pulled.pending[ic.Pulled]
	if t != nil {
		t.Stop()
	}
	delete(s.pulled.pending, ic.Pulled)
	s.pulled.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ok, err := s.cfg.Inbound.Queue.Done(ctx, s.cfg.Inbound.Gateway, ic.Pulled)
	if err != nil {
		s.log.Warn("inbound queue: claim failed; refusing", "call", ic.Pulled, "err", err)
		return false
	}
	return ok
}
