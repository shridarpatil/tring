package signaling

import (
	"context"
	"time"
)

// factReader is the presence reads a ring decision makes (*presence.Store).
type factReader interface {
	Ringable(ctx context.Context, tenant string, sips []string) (map[string]bool, bool)
	CachedAvailabilityMany(ctx context.Context, tenant string, sips []string) (available, known map[string]bool, ok bool)
	OnlineAgents(ctx context.Context, tenant string) ([]string, bool)
	IsOnline(ctx context.Context, tenant, sip string) bool
	Offline(ctx context.Context, tenant, sip string) (offline, ok bool)
	WrapUpCall(ctx context.Context, tenant, sip string) (callID string, known bool)
}

// presenceReads returns where ring decisions read the presence facts.
func (s *Server) presenceReads() factReader {
	if s.reads != nil {
		return s.reads
	}
	return s.cfg.Presence // a nil *presence.Store answers nothing: nobody is rung
}

// ringReadTimeout bounds the shared reads behind one ring decision, the
// database fallback for an uncached Away flag included. A ring is retried
// every 250 ms while the caller waits, so an agent left out because the store
// was slow is only skipped for that attempt; a ring path stalled on Redis
// would hold the caller in silence.
const ringReadTimeout = 500 * time.Millisecond

// ringCtx bounds ctx by ringReadTimeout (or the shorter test value).
func (s *Server) ringCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := s.ringTimeout
	if d <= 0 {
		d = ringReadTimeout
	}
	return context.WithTimeout(ctx, d)
}

// ringable reports which of sips can be rung right now, from the shared facts
// and the Away flag. It reads Redis (and, for an agent whose Away flag is not
// cached, the database): never call it with s.mu held. An agent it cannot
// vouch for is left out.
//
// It does not look at this gateway's sockets, declines or reservations: the
// caller checks those under s.mu with the result in hand.
func (s *Server) ringable(ctx context.Context, tenant string, sips []string) map[string]bool {
	out := make(map[string]bool, len(sips))
	if len(sips) == 0 {
		return out
	}
	ctx, cancel := s.ringCtx(ctx)
	defer cancel()
	reads := s.presenceReads()
	free, ok := reads.Ringable(ctx, tenant, sips)
	if !ok {
		return out
	}
	cands := make([]string, 0, len(sips))
	for _, sip := range sips {
		if free[sip] {
			cands = append(cands, sip)
		}
	}
	if len(cands) == 0 {
		return out
	}
	available, known, ok := reads.CachedAvailabilityMany(ctx, tenant, cands)
	if !ok {
		return out
	}
	for _, sip := range cands {
		if known[sip] {
			if available[sip] {
				out[sip] = true
			}
			continue
		}
		// Not cached (expired, or never read): the database decides, within
		// the same bound. Unknown means not rung.
		if avail, ok := s.dbAvailability(ctx, tenant, sip); ok && avail {
			out[sip] = true
		}
	}
	return out
}

// onlineAgents lists the tenant's online agents, for a ring-all with no
// member list. Bounded like the other ring reads; a store that cannot answer
// means nobody. Never call it with s.mu held.
func (s *Server) onlineAgents(ctx context.Context, tenant string) []string {
	ctx, cancel := s.ringCtx(ctx)
	defer cancel()
	sips, ok := s.presenceReads().OnlineAgents(ctx, tenant)
	if !ok {
		return nil
	}
	return sips
}

// agentOnline reports whether the agent's online fact is live: some process
// holds their presence socket. A store that cannot answer in time means no.
func (s *Server) agentOnline(ctx context.Context, tenant, sip string) bool {
	ctx, cancel := s.ringCtx(ctx)
	defer cancel()
	return s.presenceReads().IsOnline(ctx, tenant, sip)
}

// agentGone reports that a named agent can't take a call however long the
// caller waits: logged out, or marked Away. Busy (on a call, wrapping up) is
// not gone. What can't be read in the ring bound counts as not gone, so a slow
// store keeps the caller waiting instead of routing them on a failed read.
// It reads Redis (and maybe the database): never call it with s.mu held.
func (s *Server) agentGone(tenant, sip string) bool {
	ctx, cancel := s.ringCtx(context.Background())
	defer cancel()
	if offline, ok := s.presenceReads().Offline(ctx, tenant, sip); !ok {
		return false
	} else if offline {
		return true
	}
	available, ok := s.lookupAvailability(ctx, tenant, sip)
	return ok && !available
}

// busyHereLocked reports whether this gateway itself holds a call leg for the
// agent. Rings check it on top of the shared facts, so an on-call write that
// failed (heals within a refresh) can't let a ring reach an agent this
// gateway knows is on a call. A wrap-up is only in the shared facts (every
// caller's ringable / factsFree read covers it). The caller holds s.mu.
func (s *Server) busyHereLocked(tenant, sip string) bool {
	return s.legCountLocked(tenant, sip) > 0
}

// factsFree reports whether the facts alone (online, not on a call, not in
// wrap-up) let sip take a call, ignoring the Away flag: an Away agent may still
// place their own. A store that cannot answer in time means no.
func (s *Server) factsFree(ctx context.Context, tenant, sip string) bool {
	ctx, cancel := s.ringCtx(ctx)
	defer cancel()
	free, ok := s.presenceReads().Ringable(ctx, tenant, []string{sip})
	return ok && free[sip]
}

// lookupAvailability reads an agent's available_for_calls through the Redis
// cache (the API rewrites it on update), falling back to the database and
// filling the cache (presence.LookupAvailability). ok=false when it can't be
// known in ctx's time.
func (s *Server) lookupAvailability(ctx context.Context, tenant, sip string) (available, ok bool) {
	available, ok, err := s.cfg.Presence.LookupAvailability(ctx, s.cfg.Availability, tenant, sip)
	if err != nil {
		s.log.Warn("agent availability lookup failed", "tenant", tenant, "sip", sip, "err", err)
	}
	return available, ok
}

// dbAvailability reads available_for_calls from the database, for an agent
// whose flag is known not to be cached, and fills the cache
// (presence.DBAvailability). ok=false when it can't be known in ctx's time,
// including on a gateway with no database to look in.
func (s *Server) dbAvailability(ctx context.Context, tenant, sip string) (available, ok bool) {
	available, ok, err := s.cfg.Presence.DBAvailability(ctx, s.cfg.Availability, tenant, sip)
	if err != nil {
		s.log.Warn("agent availability lookup failed", "tenant", tenant, "sip", sip, "err", err)
	}
	return available, ok
}

// awayFlag reports whether the backend has the agent Away, read like a ring
// reads it (bounded). For deciding the idle clock only: a flag that can't be
// read counts as not Away.
func (s *Server) awayFlag(tenant, sip string) bool {
	ctx, cancel := s.ringCtx(context.Background())
	defer cancel()
	available, ok := s.lookupAvailability(ctx, tenant, sip)
	return ok && !available
}

// markFreed stamps the agent's idle clock (presence.MarkFreed), bounded like a
// fact write: it runs on call-end paths.
func (s *Server) markFreed(tenant, sip string) (freed time.Time) {
	pres := s.cfg.Presence
	if pres == nil {
		return time.Time{}
	}
	s.writeFact(func(ctx context.Context) { freed = pres.MarkFreed(ctx, tenant, sip) })
	return freed
}
