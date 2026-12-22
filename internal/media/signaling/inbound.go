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

// pulls tracks calls this gateway pulled and asked to be bridged here.
type pulls struct {
	mu      sync.Mutex
	pending map[string]*time.Timer // queued call → requeue timer, until its INVITE comes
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
		if s.draining.Load() || !s.inboundSlot() {
			if _, err := in.Queue.Requeue(ctx, in.Gateway, c.ID); err != nil {
				s.log.Warn("inbound queue: giving a pulled call back failed; the sweeper will", "call", c.ID, "err", err)
			}
			continue
		}
		s.awaitPulled(c.ID)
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

// inboundSlot reports whether this gateway can take one more phone call: live
// phone calls plus pulled ones on their way stay under the plug's capacity.
func (s *Server) inboundSlot() bool {
	s.mu.Lock()
	live := len(s.pstnCalls)
	s.mu.Unlock()
	s.pulled.mu.Lock()
	pending := len(s.pulled.pending)
	s.pulled.mu.Unlock()
	return live+pending < s.cfg.Inbound.Max
}

// awaitPulled arms the requeue of a pulled call whose INVITE doesn't come.
func (s *Server) awaitPulled(call string) {
	s.pulled.mu.Lock()
	defer s.pulled.mu.Unlock()
	if s.pulled.pending == nil {
		s.pulled.pending = map[string]*time.Timer{}
	}
	wait := s.cfg.Inbound.InviteWait
	if wait <= 0 {
		wait = pullTimeout
	}
	s.pulled.pending[call] = time.AfterFunc(wait, func() { s.requeuePulled(call) })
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
