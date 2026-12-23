package signaling

import (
	"context"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/brain"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/mask"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/routing"
)

// factWriter is the presence facts this server writes (*presence.Store). Each
// write is best-effort: a failed set heals at the next refresh, which
// re-asserts it, and a failed on-call or wrap-up clear is retried there too
// (pendingClear), so the clears report their error.
type factWriter interface {
	SetOnline(ctx context.Context, tenant, sip, holder string)
	ClearOnline(ctx context.Context, tenant, sip, holder string) error
	SetOnCall(ctx context.Context, tenant, sip, holder string)
	ClearOnCall(ctx context.Context, tenant, sip, holder string) error
	SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration)
	ClearWrapUp(ctx context.Context, tenant, sip, callID string) error
	SetResume(ctx context.Context, tenant, sip, holder string, r presence.Resume, ttl time.Duration)
	ClearResume(ctx context.Context, tenant, sip, holder, room string) error
}

// presenceFacts returns where the presence facts are written.
func (s *Server) presenceFacts() factWriter {
	if s.facts != nil {
		return s.facts
	}
	return s.cfg.Presence // a nil *presence.Store writes nothing
}

// factWriteTimeout bounds each presence fact write. The writes are
// best-effort and heal at the next refresh, and most are made holding an
// agent's fact lock, so a stalled store must cost a call path (and the agents
// sharing that lock stripe) this long at most, not the Redis client's own
// multi-second timeouts and retries.
const factWriteTimeout = 500 * time.Millisecond

// writeFact runs one fact write bounded by factWriteTimeout (or the shorter
// test value) and reports whether it ran out of time.
func (s *Server) writeFact(write func(ctx context.Context)) (timedOut bool) {
	d := s.factTimeout
	if d <= 0 {
		d = factWriteTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	write(ctx)
	return ctx.Err() != nil
}

// pendingClear names a fact clear that did not land: the agent ("tenant|sip")
// and, for a wrap-up, its call (uuid.Nil for this gateway's on-call entry; a
// wrap-up always has a call row). Once its writer's local entry is gone nothing
// else would clear the fact, so refreshFacts retries it until it lands or the
// fact lapses by itself, whichever is first.
type pendingClear struct {
	agent  string
	callID uuid.UUID
}

// clearFact runs one fact clear through writeFact and reports whether it is
// known to have landed: an error or a timeout means maybe not. Clears are
// idempotent, so retrying one that did land is harmless. stalled is the
// timeout alone.
func (s *Server) clearFact(clear func(ctx context.Context) error) (landed, stalled bool) {
	var err error
	stalled = s.writeFact(func(ctx context.Context) { err = clear(ctx) })
	return err == nil && !stalled, stalled
}

// noteClear records the outcome of clear pc: a clear that landed drops any
// earlier failure of the same clear; one that did not is kept for the refresh
// until lapses, when the fact expires on its own. The caller holds pc's fact
// lock (so no newer set for the agent can slip in between), not s.mu.
func (s *Server) noteClear(pc pendingClear, landed bool, lapses time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if landed {
		delete(s.clears, pc)
		return
	}
	if s.clears == nil {
		s.clears = map[pendingClear]time.Time{}
	}
	s.clears[pc] = lapses
}

// clearOnCall removes this gateway's on-call entry for the agent and keeps the
// clear for a retry when it did not land. The entry lapses presence.TTL after
// its last write, and none comes after this (a new leg's write drops the
// retry: refreshFacts), so that is as long as a retry can matter. The caller
// holds the agent's fact lock.
func (s *Server) clearOnCall(tenant, sip string) {
	facts := s.presenceFacts()
	landed, _ := s.clearFact(func(ctx context.Context) error { return facts.ClearOnCall(ctx, tenant, sip, s.cfg.HolderID) })
	s.noteClear(pendingClear{agent: tenant + "|" + sip}, landed, time.Now().Add(presence.TTL))
}

// factLockStripes is how many locks the agents' fact writes are spread over.
const factLockStripes = 64

// wrapUpFactSlack keeps the shared wrap-up fact a little past the local
// timer, so the timer's own clear (not the key's expiry) ends it.
const wrapUpFactSlack = 10 * time.Second

// factLock returns the lock agent k's on-call and wrap-up fact writes hold
// from reading the local state that decides them until the write lands. Without
// it a refresh that read "on a call" could land its write after the call's
// clear, bringing a finished call (or wrap-up) back for a whole TTL. Taken
// before s.mu, never under it; striped, so agents rarely wait on each other.
func (s *Server) factLock(k string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k))
	return &s.factLocks[h.Sum32()%factLockStripes]
}

// legCountLocked returns how many call legs this gateway holds for the
// agent: its entries in s.agentLegs, a leg whose end is still being decided
// (releaseAgentLeg) included. It is the count the on-call fact follows. The
// caller holds s.mu.
func (s *Server) legCountLocked(tenant, sip string) int {
	n := 0
	for _, leg := range s.agentLegs {
		if leg.tenant == tenant && leg.sip == sip {
			n++
		}
	}
	return n
}

// endAgentLeg drops an ended leg that starts no wrap-up and reflects what is
// left in the shared presence store the dashboard and every ring read: while
// the agent holds another leg here (e.g. a transfer overlap) they stay on a
// call; with the last one gone this gateway's on-call entry comes out and they
// are free again.
func (s *Server) endAgentLeg(pid room.ParticipantID, tenant, sip string) {
	k := tenant + "|" + sip
	fl := s.factLock(k)
	fl.Lock()
	s.mu.Lock()
	delete(s.agentLegs, pid)
	n := s.legCountLocked(tenant, sip)
	// A leg that never connected, ending while the agent still wraps up an
	// earlier call (they joined a room to dial, then didn't), returns them to
	// that wrap-up, not to available. Its wrap-up fact is already written.
	wrapping := s.wrapUps[k] != nil
	s.mu.Unlock()
	if sip == "" {
		fl.Unlock()
		return
	}
	if n > 0 {
		fl.Unlock()
		s.publishPresence(tenant, sip, presence.StatusOnCall, time.Time{})
		return
	}
	s.clearOnCall(tenant, sip)
	fl.Unlock()
	if wrapping {
		s.publishPresence(tenant, sip, presence.StatusWrapUp, time.Time{})
		return
	}
	s.publishPresence(tenant, sip, presence.StatusOnline, s.markFreed(tenant, sip))
}

// RunPresenceRefresh re-asserts, every presence.RefreshInterval until ctx
// ends, the facts this gateway owns: its on-call entry for every agent it
// holds a leg for, and every wrap-up it is running; and it retries the on-call
// and wrap-up clears that did not land (retryClears). Each fact write is
// best-effort, so one that failed heals within an interval; and the on-call
// entry lapses without it.
func (s *Server) RunPresenceRefresh(ctx context.Context) {
	every := s.presenceRefresh
	if every <= 0 {
		every = presence.RefreshInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.refreshFacts()
		}
	}
}

// refreshFacts is one RunPresenceRefresh pass. It snapshots under s.mu and
// writes after unlocking, re-checking each agent under its fact lock so a
// call or wrap-up that ended since the snapshot is not written back. A write
// that times out ends the pass: the store is stalled, and walking on would
// hold one lock stripe after another for a timeout each. The next tick
// retries. The failed clears are retried last.
func (s *Server) refreshFacts() {
	type wrapping struct {
		k string
		w *wrapUp
	}
	s.mu.Lock()
	seen := make(map[string]bool, len(s.agentLegs))
	onCall := make([]string, 0, len(s.agentLegs))
	for _, leg := range s.agentLegs {
		if k := leg.tenant + "|" + leg.sip; leg.sip != "" && !seen[k] {
			seen[k] = true
			onCall = append(onCall, k)
		}
	}
	wraps := make([]wrapping, 0, len(s.wrapUps))
	for k, w := range s.wrapUps {
		wraps = append(wraps, wrapping{k, w})
	}
	s.mu.Unlock()

	facts := s.presenceFacts()
	for _, k := range onCall {
		tenant, sip, _ := strings.Cut(k, "|") // tenant is a UUID: the first | splits
		fl := s.factLock(k)
		fl.Lock()
		s.mu.Lock()
		still := s.legCountLocked(tenant, sip) > 0
		s.mu.Unlock()
		stalled := still && s.writeFact(func(ctx context.Context) { facts.SetOnCall(ctx, tenant, sip, s.cfg.HolderID) })
		fl.Unlock()
		if stalled {
			return
		}
	}
	for _, x := range wraps {
		tenant, sip, _ := strings.Cut(x.k, "|")
		fl := s.factLock(x.k)
		fl.Lock()
		s.mu.Lock()
		current := s.wrapUps[x.k] == x.w
		s.mu.Unlock()
		// A wrap-up past its end is the timer's to finish, not to extend.
		stalled := false
		if left := time.Until(x.w.endsAt); current && left > 0 {
			stalled = s.writeFact(func(ctx context.Context) {
				facts.SetWrapUp(ctx, tenant, sip, x.w.callID.String(), x.w.endsAt, x.w.require, left+wrapUpFactSlack)
			})
		}
		fl.Unlock()
		if stalled {
			return
		}
	}
	s.retryClears()
}

// retryClears is the part of a refresh pass that re-issues the on-call and
// wrap-up clears that did not land (pendingClear). Each one is re-checked under
// the agent's fact lock first: a retry whose fact lapsed by itself is dropped,
// and so is one whose fact this gateway has legitimately set again since: an
// on-call clear while it holds a leg for the agent, a wrap-up clear while it
// runs a wrap-up for them (for another call the compare-on-call clear would be
// a no-op anyway; for the same call, a rejoined call wrapped up again, it would
// end a live wrap-up). The new leg or wrap-up clears the fact itself when it
// ends. Like the sets above, a timed-out clear ends the pass.
func (s *Server) retryClears() {
	s.mu.Lock()
	pending := make([]pendingClear, 0, len(s.clears))
	for pc := range s.clears {
		pending = append(pending, pc)
	}
	s.mu.Unlock()

	facts := s.presenceFacts()
	for _, pc := range pending {
		tenant, sip, _ := strings.Cut(pc.agent, "|")
		fl := s.factLock(pc.agent)
		fl.Lock()
		s.mu.Lock()
		lapses, due := s.clears[pc] // gone: a newer clear of the same fact landed
		if due {
			setAgain := s.legCountLocked(tenant, sip) > 0
			if pc.callID != uuid.Nil {
				setAgain = s.wrapUps[pc.agent] != nil
			}
			if setAgain || !time.Now().Before(lapses) {
				delete(s.clears, pc)
				due = false
			}
		}
		s.mu.Unlock()
		stalled := false
		if due {
			var landed bool
			if pc.callID == uuid.Nil {
				landed, stalled = s.clearFact(func(ctx context.Context) error {
					return facts.ClearOnCall(ctx, tenant, sip, s.cfg.HolderID)
				})
			} else {
				landed, stalled = s.clearFact(func(ctx context.Context) error {
					return facts.ClearWrapUp(ctx, tenant, sip, pc.callID.String())
				})
			}
			s.noteClear(pc, landed, lapses)
		}
		fl.Unlock()
		if stalled {
			return
		}
	}
}

// agentLeg identifies the agent a call participant keeps on a call, and what
// its end needs to decide on a wrap-up. s.agentLegs holds one per leg; the
// on-call fact follows how many an agent has (legCountLocked).
type agentLeg struct {
	tenant, sip string
	p           *room.Participant
	claim       *routing.Claim
	// team is the team whose ring reached the agent ("" for a direct-agent or
	// ring-all ring, a click-to-call, or a plain join): its wrap-up settings
	// apply when the leg ends.
	team string
	// callID is the call row the leg connected to and connected is whether it
	// did (markLegsConnected); transferred is set when the agent handed the
	// call to someone else. Only a connected, kept call is wrapped up.
	callID      uuid.UUID
	connected   bool
	transferred bool
	// ending is set once the participant left and releaseAgentLeg is deciding
	// between wrap-up and available. The entry still counts until that lands
	// (endAgentLeg or startWrapUp removes it), so another of the agent's legs
	// ending meanwhile does not free them.
	ending bool
	// resumable is set while this gateway's resume fact for the leg may be in
	// the store: from the leg's drop until its rejoin or end clears it.
	resumable bool
}

// holdAgentLeg counts p as one of the agent's active call legs until
// releaseAgentLeg runs on p's terminal leave, and writes this gateway's
// on-call entry with the agent's first leg here. If p already left (the Left
// event fired before this registration), it is not counted at all.
//
// The entry goes in, and the count that decides the write is read, under the
// agent's fact lock, so of two legs starting together exactly one sees itself
// as the first.
func (s *Server) holdAgentLeg(p *room.Participant, tenant, sip string, claim *routing.Claim, team string) {
	fl := s.factLock(tenant + "|" + sip)
	fl.Lock()
	s.mu.Lock()
	gone := p.State() == room.StateLeft
	n := 0
	if !gone {
		s.agentLegs[p.ID()] = agentLeg{tenant: tenant, sip: sip, p: p, claim: claim, team: team}
		n = s.legCountLocked(tenant, sip)
	}
	s.mu.Unlock()
	if n == 1 && sip != "" {
		facts := s.presenceFacts()
		s.writeFact(func(ctx context.Context) { facts.SetOnCall(ctx, tenant, sip, s.cfg.HolderID) })
	}
	fl.Unlock()
	if gone {
		claim.Release()
		return
	}
	if sip != "" {
		s.publishPresence(tenant, sip, presence.StatusOnCall, time.Time{})
	}
	if claim != nil {
		// The agent is already on this call. Losing the reservation (a failed
		// Redis renewal) must not hang up a live conversation — it used to, and
		// dropped answered and transferred calls. The agent stays busy through
		// the on-call fact, so routing still skips them.
		go func() {
			select {
			case <-claim.Lost():
				s.log.Warn("agent reservation lost mid-call; keeping the call", "room", p.Room().ID(), "sip", sip)
			case <-claim.Done():
			}
		}()
	}
}

// releaseAgentLeg ends a left participant's hold on its agent's on-call count.
// No-op for participants that never held one (callers, supervisors, reattaches).
// The end of a connected call the agent kept puts them in wrap-up when their
// team (or tenant) has one; otherwise they are available again.
//
// The decision reads the DB, so it runs off the call-end path: the caller
// runs this from the room's leave event, ahead of hanging up the other party
// and settling the CDR, which must not wait on it. Until it lands the leg
// stays in s.agentLegs (marked ending) and the agent still counts as on the
// call, so no ring sees them free in between. A leg that can't wrap up needs
// no lookup and is released at once.
func (s *Server) releaseAgentLeg(pid room.ParticipantID) {
	s.mu.Lock()
	leg, ok := s.agentLegs[pid]
	if ok && leg.ending {
		ok = false // already being released
	}
	resumable := false
	if ok {
		leg.ending = true
		resumable, leg.resumable = leg.resumable, false
		s.agentLegs[pid] = leg
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	if resumable {
		// The grace window ended (or the call did) with the slot still
		// dropped: nothing is left to rejoin.
		fl := s.factLock(leg.tenant + "|" + leg.sip)
		fl.Lock()
		s.clearResume(leg)
		fl.Unlock()
	}
	if !s.mayWrapUp(leg) {
		s.endAgentLeg(pid, leg.tenant, leg.sip)
		leg.claim.Release()
		return
	}
	go func() {
		if d, require := s.wrapUpSettings(leg); d > 0 {
			s.startWrapUp(pid, leg, d, require)
		} else {
			s.endAgentLeg(pid, leg.tenant, leg.sip)
		}
		leg.claim.Release()
	}()
}

// droppedAgentLeg returns the agent's call participant whose socket dropped and
// whose slot is still held in the reconnect grace window (a page refresh), or
// nil. Only a dropped slot qualifies: a call still live on another socket (a
// second tab) can't be taken over, and an expired one has left agentLegs.
func (s *Server) droppedAgentLeg(tenant, sip string) *room.Participant {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, leg := range s.agentLegs {
		if leg.tenant == tenant && leg.sip == sip && leg.p.State() == room.StateReconnecting {
			return leg.p
		}
	}
	return nil
}

// legDropped writes the resume fact for an agent leg that entered the
// reconnect grace window (or whose reattached socket closed before its media
// came back, which opens no new window: readLoop), so a reloaded page is offered the call whichever
// process holds its new presence socket. The fact lives for the grace time
// (a leg the window ends leaves, and its clear may fail: the fact must not
// outlive the slot by more than that) and is not refreshed. The state is
// re-read under the agent's fact lock, which the rejoin's clear also takes,
// so a set can never land after the clear of a rejoin that came first.
func (s *Server) legDropped(pid room.ParticipantID) {
	s.mu.Lock()
	leg, ok := s.agentLegs[pid]
	s.mu.Unlock()
	if !ok || leg.sip == "" {
		return
	}
	roomID := leg.p.Room().ID()
	r := s.resumeOf(roomID, leg.tenant) // before the locks: it reads the SFU
	fl := s.factLock(leg.tenant + "|" + leg.sip)
	fl.Lock()
	defer fl.Unlock()
	s.mu.Lock()
	leg, ok = s.agentLegs[pid]
	still := ok && !leg.ending && leg.p.State() == room.StateReconnecting
	if still {
		leg.resumable = true
		s.agentLegs[pid] = leg
	}
	s.mu.Unlock()
	if !still {
		return
	}
	facts := s.presenceFacts()
	s.writeFact(func(ctx context.Context) {
		facts.SetResume(ctx, leg.tenant, leg.sip, s.cfg.HolderID, r, s.graceTime())
	})
}

// legBack clears the resume fact of an agent leg whose media reconnected: the
// agent is back in the call, and another page must not be sent to it. Not on
// a mere reattach: until the media is up the new page may still be lost (a
// second reload), and the slot must stay offered to whichever page comes
// next. The leg must still be connected under the fact lock: a drop right
// after the connect wrote the fact for the new window.
func (s *Server) legBack(pid room.ParticipantID) {
	s.mu.Lock()
	leg, ok := s.agentLegs[pid]
	s.mu.Unlock()
	if !ok || !leg.resumable {
		return
	}
	fl := s.factLock(leg.tenant + "|" + leg.sip)
	fl.Lock()
	defer fl.Unlock()
	s.mu.Lock()
	leg, ok = s.agentLegs[pid]
	clear := ok && leg.resumable && leg.p.State() == room.StateConnected
	if clear {
		leg.resumable = false
		s.agentLegs[pid] = leg
	}
	s.mu.Unlock()
	if clear {
		s.clearResume(leg)
	}
}

// clearResume removes leg's resume fact, if it is still this gateway's and
// for leg's room. Not retried: the fact lapses with the grace time it was
// written for. The caller holds the agent's fact lock.
func (s *Server) clearResume(leg agentLeg) {
	facts := s.presenceFacts()
	name := strings.TrimPrefix(string(leg.p.Room().ID()), leg.tenant+"/")
	s.writeFact(func(ctx context.Context) {
		_ = facts.ClearResume(ctx, leg.tenant, leg.sip, s.cfg.HolderID, name)
	})
}

// graceTime is the room reconnect window.
func (s *Server) graceTime() time.Duration {
	if s.cfg.Grace > 0 {
		return s.cfg.Grace
	}
	return room.DefaultGrace
}

// agentCallLeg returns the agent's live call participant in room rid and its
// current socket (nil while the agent reconnects), or a nil participant when
// the agent has no leg there. Matching the tenant too means a control request
// can only reach its own tenant's calls.
func (s *Server) agentCallLeg(tenant, sip string, rid room.RoomID) (*room.Participant, *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for pid, leg := range s.agentLegs {
		if leg.tenant == tenant && leg.sip == sip && leg.p.Room().ID() == rid && leg.p.State() != room.StateLeft {
			return leg.p, s.conns[pid]
		}
	}
	return nil, nil
}

// publishPresence emits an agent.presence event for the dashboard live feed.
// Called only on actual transitions (connect / on_call flip / disconnect /
// back from Away), never on the TTL refresh tick. A non-zero idleSince (the
// freed-at stamp) restarts the dashboard's idle timer. Frontend matches agents
// by sip_username.
func (s *Server) publishPresence(tenant, sip, status string, idleSince time.Time) {
	if s.cfg.Events == nil || sip == "" {
		return
	}
	data := map[string]any{
		"sip_username": sip,
		"status":       status,
	}
	if !idleSince.IsZero() {
		data["idle_since"] = idleSince
	}
	// Bounded like every other publish: a stalled Redis must not hold up the
	// socket's delivery queue or a call's teardown.
	ctx, cancel := context.WithTimeout(context.Background(), s.publishTimeout())
	defer cancel()
	s.cfg.Events.Publish(ctx, tenant, events.TypeAgentPresence, data)
}

// agentOnCall reports whether this gateway holds a call leg for the agent
// (what a reconnecting presence socket publishes, and wrap-up's "already on a
// new call").
func (s *Server) agentOnCall(tenant, sip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.legCountLocked(tenant, sip) > 0
}

// handleAgentPresence runs an agent's presence socket: it registers the agent as
// available, then blocks reading (keepalive / close) while it can receive
// `incoming` pushes from a transfer ring. The agent answers by opening a normal
// `join` on another socket. Deregisters on disconnect.
//
// handleAgentPresence's standby flag marks a reconnect that must not take the
// rings: an SDK re-registering after a socket drop asks to join behind the
// current owner, so a tab that merely lost its socket doesn't steal the rings
// from the tab that has them. With no owner it registers normally.
func (s *Server) handleAgentPresence(c *conn, tenant, sip string, standby bool) {
	s.mu.Lock()
	if s.agents[tenant] == nil {
		s.agents[tenant] = make(map[string]*conn)
	}
	prev := s.agents[tenant][sip]
	// Its delivery queue first: from the moment it is in the registry, bus
	// messages for the agent may be handed to it.
	s.outboxLocked(c)
	// Joining behind a live owner: queue as a standby and leave the owner and
	// presence alone.
	behind := standby && prev != nil && prev != c
	if behind {
		if s.standbys == nil {
			s.standbys = map[string][]*conn{}
		}
		s.standbys[tenant+"|"+sip] = append(s.standbys[tenant+"|"+sip], c)
	} else {
		s.agents[tenant][sip] = c
		// The socket this one replaces stays open as a standby: if this one
		// closes (the agent shut the newer tab), the standby takes the rings
		// back instead of the agent silently going offline with a tab still open.
		if prev != nil && prev != c {
			if s.standbys == nil {
				s.standbys = map[string][]*conn{}
			}
			s.standbys[tenant+"|"+sip] = append(s.standbys[tenant+"|"+sip], prev)
		}
	}
	s.mu.Unlock()
	// The newest socket (another tab/device) owns ringing. Tell the old one so
	// it shows that and doesn't reconnect to steal it back — two sockets doing
	// that would flap forever. A standby is told it never owned the rings. Sent
	// outside s.mu as a write can block on a slow peer.
	if behind {
		_ = c.send(msg{Type: msgSuperseded})
	} else if prev != nil && prev != c {
		_ = prev.send(msg{Type: msgSuperseded})
	}
	// The online fact goes in before the greeting: with rings decided from the
	// facts, a page that saw ready can be called at once (a CRM's click-to-call
	// right after the widget connects). Under the agent's fact lock, ordered
	// against an older socket's close: that close clears online only while no
	// socket is registered, so its clear can never land after this set.
	// Read once, before the fact that says this agent is online lands.
	facts := s.presenceFacts()
	if s.cfg.Presence != nil && !behind {
		fl := s.factLock(tenant + "|" + sip)
		fl.Lock()
		s.writeFact(func(ctx context.Context) { facts.SetOnline(ctx, tenant, sip, s.cfg.HolderID) })
		fl.Unlock()
	}
	if !behind {
		s.log.Info("agent online", "tenant", tenant, "sip", sip)
		// A standby register is a live tab whose socket dropped, not a
		// refreshed page: it has no call to resume, and the agent's call is
		// another tab's, rejoining on its own. Offering it here would let this
		// tab auto-accept and take that tab's media.
		s.greetAgent(c, tenant, sip, !standby)
	}
	// superseded is set on disconnect when a newer, still-live socket (another
	// tab/device) replaced this one: that socket owns the agent's presence, so
	// this one must not mark them offline. Deferred funcs run LIFO, so the
	// registry defer below sets it before the presence defer reads it.
	var superseded bool
	// Publish to the shared presence store the API + admin console read, and
	// refresh its TTL while the socket is up. Only the online fact is this
	// socket's: on-call and wrap-up belong to the calls, whose writers keep
	// them across a presence reconnect.
	if pres := s.cfg.Presence; pres != nil {
		if !behind {
			// A presence socket can reconnect mid-call (network blip, token
			// refresh) or mid-wrap-up: the dashboard keeps showing that.
			if s.agentOnCall(tenant, sip) {
				s.publishPresence(tenant, sip, presence.StatusOnCall, time.Time{})
			} else if _, ok := s.agentWrapUp(tenant, sip); ok {
				s.publishPresence(tenant, sip, presence.StatusWrapUp, time.Time{})
			} else {
				s.publishPresence(tenant, sip, presence.StatusOnline, time.Time{})
			}
		}
		stopRefresh, refreshDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(refreshDone)
			t := time.NewTicker(presence.RefreshInterval)
			defer t.Stop()
			for {
				select {
				case <-stopRefresh:
					return
				case <-t.C:
					// A superseded socket (kept open by an old SDK) must not
					// re-assert presence: if the newer socket has since closed,
					// that would hold an unringable agent online.
					s.mu.Lock()
					owner := s.agents[tenant][sip] == c
					s.mu.Unlock()
					if owner {
						s.writeFact(func(ctx context.Context) { facts.SetOnline(ctx, tenant, sip, s.cfg.HolderID) })
					}
				}
			}
		}()
		defer func() {
			close(stopRefresh)
			// A refresh mid-write must land before the clear, or it would
			// bring the agent back online for a whole TTL.
			<-refreshDone
			if superseded {
				return
			}
			if s.onlineClearHook != nil {
				s.onlineClearHook()
			}
			// A new socket may have registered since this one left the
			// registry: it owns the agent now, and the online fact (same
			// holder ID) is its. Deciding that and clearing under the fact
			// lock its SetOnline takes keeps the two ordered.
			fl := s.factLock(tenant + "|" + sip)
			fl.Lock()
			s.mu.Lock()
			taken := s.agents[tenant][sip] != nil
			s.mu.Unlock()
			if !taken {
				// Not retried when it fails: the online fact lapses in
				// presence.TTL without its refresh. Until then a ring may be
				// published to an agent no process holds a socket for: nobody
				// delivers it, and it times out as a no-answer.
				s.writeFact(func(ctx context.Context) { _ = facts.ClearOnline(ctx, tenant, sip, s.cfg.HolderID) })
			}
			fl.Unlock()
			if !taken {
				s.publishPresence(tenant, sip, presence.StatusOffline, time.Time{})
			}
		}()
	}

	defer func() {
		s.mu.Lock()
		k := tenant + "|" + sip
		var next *conn
		if s.agents[tenant][sip] == c {
			// The owner closed: its newest standby (the tab superseded last)
			// takes over, so presence carries on under that socket.
			if sb := s.standbys[k]; len(sb) > 0 {
				next = sb[len(sb)-1]
				s.standbys[k] = sb[:len(sb)-1]
				s.agents[tenant][sip] = next
				superseded = true
			} else {
				delete(s.agents[tenant], sip)
			}
		} else {
			if sb := s.standbys[k]; len(sb) > 0 {
				s.standbys[k] = slices.DeleteFunc(sb, func(o *conn) bool { return o == c })
			}
			// Only a live replacement owns presence. If it has already gone,
			// nobody does: mark offline here.
			superseded = s.agents[tenant][sip] != nil
		}
		if len(s.standbys[k]) == 0 {
			delete(s.standbys, k)
		}
		s.stopOutboxLocked(c)
		s.mu.Unlock()
		if next != nil {
			s.log.Info("agent standby took over", "tenant", tenant, "sip", sip)
			// Off this goroutine: the availability lookup can take seconds and
			// must not hold up closing this socket.
			go s.greetAgent(next, tenant, sip, true)
		}
		_ = c.Close()
		s.log.Info("agent offline", "tenant", tenant, "sip", sip)
	}()

	for {
		_ = c.SetReadDeadline(time.Now().Add(90 * time.Second))
		m, err := c.read()
		if err != nil {
			return
		}
		// The presence socket carries keepalives and one call-control message: a
		// decline, which advances the router to the next agent immediately (the
		// answer happens on a separate join socket). The ring may be another
		// gateway's: the decline goes over the bus to whichever one rings it.
		if m.Type == msgDecline {
			s.publishDecline(tenant, sip, m.Room)
		}
	}
}

// greetAgent tells a socket it now owns the agent's presence — on register, or
// when a standby takes over from a closed owner — and replays what a page that
// just became the active one needs: Away flag, a call to resume (only when
// offerCall), a wrap-up. The call and the wrap-up may be another gateway's, so
// both come from the shared facts first.
func (s *Server) greetAgent(c *conn, tenant, sip string, offerCall bool) {
	_ = c.send(msg{Type: msgReady})
	// Read after the caller registered c, so a change that lands meanwhile is
	// either in this read or pushed to the socket by PushAvailability.
	s.sendAvailability(c, tenant, sip)
	// A refreshed page has lost its call: name the room still holding the agent's
	// slot so the SDK rejoins it within the grace window (handleWS reattaches it).
	if offerCall {
		if m, ok := s.resumeOffer(tenant, sip); ok {
			_ = c.send(m)
		}
	}
	// A refreshed page has lost its wrap-up form too: show it again with the
	// original deadline (the timer kept running).
	if m, ok := s.wrapUpOffer(tenant, sip); ok {
		_ = c.send(m)
	}
}

// resumeOffer is the resume-call for a socket that just connected: the
// resume fact, wherever the call is, or this gateway's own dropped leg when
// the fact is missing or could not be read, so a Redis blip during a reload
// does not cost a call this gateway holds.
func (s *Server) resumeOffer(tenant, sip string) (msg, bool) {
	ctx, cancel := s.ringCtx(context.Background())
	r, ok := s.cfg.Presence.ResumeFor(ctx, tenant, sip)
	cancel()
	if ok {
		return msg{Type: msgResumeCall, Room: r.Room, Phone: r.Phone, Auto: r.Auto}, true
	}
	p := s.droppedAgentLeg(tenant, sip)
	if p == nil {
		return msg{}, false
	}
	r = s.resumeOf(p.Room().ID(), tenant)
	return msg{Type: msgResumeCall, Room: r.Room, Phone: r.Phone, Auto: r.Auto}, true
}

// resumeOf describes the call in roomID for a resume-call. phone/auto restore
// what the widget showed: a phone call hides screen share, and an outbound leg
// means the agent placed it (keeps the keypad). Not under s.mu: the SFU has
// its own lock.
func (s *Server) resumeOf(roomID room.RoomID, tenant string) presence.Resume {
	s.mu.Lock()
	_, outbound := s.outboundLegs[roomID]
	s.mu.Unlock()
	return presence.Resume{
		Room:  strings.TrimPrefix(string(roomID), tenant+"/"),
		Phone: s.sfu.HasPort(roomID),
		Auto:  outbound,
	}
}

// wrapUpOffer is the wrap-up form for a socket that just connected: from the
// shared facts, wherever the wrap-up runs, or from this gateway's own wrap-up
// when the facts are missing or could not be read.
func (s *Server) wrapUpOffer(tenant, sip string) (msg, bool) {
	ctx, cancel := s.ringCtx(context.Background())
	f, ok := s.cfg.Presence.WrapUpFor(ctx, tenant, sip)
	cancel()
	if ok {
		return msg{Type: msgWrapUp, CallID: f.CallID, EndsAt: f.EndsAt.UTC().Format(time.RFC3339), RequireDisposition: f.Require}, true
	}
	return s.agentWrapUp(tenant, sip)
}

// sendAvailability tells a just-connected agent their backend Away/Break flag.
// Only Away is worth a message (the SDK assumes available), and a failed lookup
// (or a gateway with no database to look in) leaves the agent showing Online
// rather than blocking the connect. Ringing does not wait for this: every ring
// reads the flag itself (ringable), and one that can't skips the agent.
//
// A live push that arrives while the lookup is in flight is newer than what
// the lookup read, so the lookup then yields to it.
func (s *Server) sendAvailability(c *conn, tenant, sip string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	available, ok := s.lookupAvailability(ctx, tenant, sip)
	cancel()
	if !ok {
		available = true // unknown: shown Online, as before the Away flag reached the gateway
	}
	c.availMu.Lock()
	defer c.availMu.Unlock()
	if c.availPushed {
		return
	}
	s.mu.Lock()
	owner := s.agents[tenant][sip] == c
	busy := s.busyHereLocked(tenant, sip)
	s.mu.Unlock()
	if !owner {
		return
	}
	if !available {
		_ = c.send(msg{Type: msgAvailability, Available: &available})
		return
	}
	// Connecting as available starts the idle clock. A busy agent's starts
	// when the call (or its wrap-up) ends.
	if !busy && s.cfg.Presence != nil {
		s.publishPresence(tenant, sip, presence.StatusOnline, s.markFreed(tenant, sip))
	}
}

// kickAgent closes the agent's presence socket; handleAgentPresence's read
// then fails and its deferred cleanup deregisters them and marks them offline.
func (s *Server) kickAgent(tenant, sip string) {
	s.mu.Lock()
	c := s.agents[tenant][sip]
	// Standbys go too, or one would take over under the stale identity. Dropped
	// from the list first so the owner's close can't promote one meanwhile.
	standbys := s.standbys[tenant+"|"+sip]
	delete(s.standbys, tenant+"|"+sip)
	s.mu.Unlock()
	for _, sb := range standbys {
		_ = sb.Close()
	}
	if c == nil {
		return
	}
	_ = c.Close()
	s.log.Info("agent kicked", "tenant", tenant, "sip", sip)
}

// PushAvailability forwards a backend availability change (the API's
// agent.status event, POST /v1/agents/{id}/availability) to the agent's
// presence socket on this gateway, if they're connected here.
//
// It runs on the bus's one handler goroutine, so it only enqueues: the push
// goes through the socket's delivery queue (agentOutbox), behind whatever was
// delivered to that agent before it, and its socket write and presence reads
// happen there. A stalled socket or a slow Redis then holds up only this
// agent, never a ring for another.
func (s *Server) PushAvailability(tenant, sip string, available bool) {
	s.mu.Lock()
	var ob *agentOutbox
	c := s.agents[tenant][sip]
	if c != nil {
		ob = s.outboxLocked(c)
	}
	s.mu.Unlock()
	if ob == nil {
		return
	}
	it := outboxItem{run: func() { s.pushAvailability(c, tenant, sip, available) }}
	select {
	case ob.q <- it:
	default:
		s.log.Warn("agent bus: socket queue full, dropping an availability push", "tenant", tenant)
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
func (s *Server) pushAvailability(c *conn, tenant, sip string, available bool) {
	c.availMu.Lock()
	defer c.availMu.Unlock()
	c.availPushed = true
	s.mu.Lock()
	owner := s.agents[tenant][sip] == c
	s.mu.Unlock()
	if !owner {
		return
	}
	_ = c.send(msg{Type: msgAvailability, Available: &available})
	if !available || s.cfg.Presence == nil {
		return
	}
	ctx, cancel := s.ringCtx(context.Background())
	defer cancel()
	if !s.factsFree(ctx, tenant, sip) {
		return // on a call or wrapping up: the clock starts when that ends
	}
	freed, _ := s.cfg.Presence.FreedAt(ctx, tenant, sip)
	s.publishPresence(tenant, sip, presence.StatusOnline, freed)
}

// TeamMembersChanged makes this gateway's queued callers in tenant re-read
// their team, so an agent added (or made available) mid-wait is rung.
func (s *Server) TeamMembersChanged(tenant string) {
	s.agentRouter.MembersChanged(tenant)
}

// Prepare satisfies brain.RingTransport: it wires the pion ring transport for
// one transfer — candidates from the shared facts + the pionRing Effects + a
// cleanup that withdraws popups and deregisters the pending-ring channel. An
// agent's presence socket may be on any gateway: rings reach it over the bus.
// team resolution + the routing.Router queue/ring loop live in brain.AgentRouter.
func (s *Server) Prepare(ctx context.Context, roomID string, t ivrdrive.Target, ringAll bool, members func(context.Context) []string, strategy, moh string) (func(context.Context) []string, routing.Effects, func()) {
	tenant, name, _ := strings.Cut(roomID, "/")
	rid := room.RoomID(roomID)
	ring := make(chan struct{})
	eff := &pionRing{
		s: s, tenant: tenant, roomID: rid, roomName: name, label: t.Label, maskedLabel: t.MaskedLabel,
		strategy: strategy, moh: moh, ring: ring, only: t.AgentSIP, team: t.Team,
		rung: map[string]bool{}, active: map[string]bool{}, declined: map[string]bool{},
		declineCh: make(chan struct{}, 1),
	}

	// candidates offers the router the agents it may ring: ringable by the
	// shared facts and the Away flag (so a busy, wrapping-up, Away or offline
	// agent is never offered, whichever gateway knows it), not declined for
	// this call (so the router never re-rings a decliner and the queue/hold
	// logic sees the true remaining pool), and not busy here. A ring-all with
	// no member list rings the tenant's online agents.
	candidates := func(ctx context.Context) []string {
		var sips []string
		if ringAll {
			sips = s.onlineAgents(ctx, tenant) // before s.mu: it reads Redis
		} else if members != nil {
			sips = members(ctx) // before s.mu: it may hit the DB
		}
		free := s.ringable(ctx, tenant, sips) // before s.mu: it reads Redis
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []string
		for _, sip := range sips {
			if free[sip] && !eff.declined[sip] && !s.busyHereLocked(tenant, sip) {
				out = append(out, sip)
			}
		}
		return out
	}

	s.mu.Lock()
	s.rings[rid] = ring
	s.declines[rid] = eff.decline
	s.mu.Unlock()

	// Surface "ringing → <target>" on the live dashboard for the whole routing
	// window (queue-hold + ring). Team/agent naming is resolved by callcdr.
	if s.cfg.Calls != nil {
		s.cfg.Calls.RingStart(ctx, roomID, t.Team, t.AgentSIP)
	}

	cleanup := func() {
		// Stop the queue/ring hold music (no-op if it never started). An agent who
		// answered has joined, but their audio only flows once their WebRTC
		// connection is up — keep the music until then so the caller isn't left in
		// silence for that gap.
		select {
		case <-ring:
			go func() {
				s.waitMediaUp(rid, answerMediaWait)
				eff.stopHold()
			}()
		default:
			eff.stopHold()
		}
		eff.cancelRung()
		if s.cfg.Calls != nil {
			s.cfg.Calls.RingStop(roomID) // no-op if answered — reverts to the IVR phase on no-answer
		}
		s.mu.Lock()
		if s.rings[rid] == ring {
			delete(s.rings, rid)
		}
		delete(s.declines, rid)
		delete(s.invites, rid) // ring over: a late answer can no longer join
		delete(s.inviteTeams, rid)
		s.mu.Unlock()
	}
	return candidates, eff, cleanup
}

// pionRing is the pion-plane routing.Effects adapter: it rings agents by
// publishing msgIncoming to their presence sockets over the bus (wherever they
// are) and learns of an answer when an agent joins the room (signalRing closes
// `ring`).
type pionRing struct {
	s        *Server
	tenant   string
	roomID   room.RoomID // full "<tenant>/<name>" — where hold music is injected
	roomName string      // un-namespaced name agents join
	label    string      // caller label shown to the agent
	// maskedLabel is label as a masked agent sees it ("" → mask.Number(label)).
	maskedLabel string
	strategy    string          // team strategy; "" / ring_all → all at once, else one at a time
	moh         string          // resolved team hold music played to the caller while waiting
	ring        <-chan struct{} // closed on a room join
	rung        map[string]bool // sips popped at least once this transfer (suppresses re-pop within a round)
	active      map[string]bool // sips whose popup is currently showing (guarded by s.mu)
	declined    map[string]bool // sips that rejected this call — excluded from candidates (guarded by s.mu)
	// only is the one agent a direct transfer rings ("" for a team / ring-all):
	// once they decline, nobody is left to answer (Exhausted).
	only string
	// team is the team this ring is for ("" for a direct agent / ring-all); the
	// answering agent's leg carries it, for its wrap-up settings.
	team string

	declineCh chan struct{} // buffered(1) notify: an agent declined; Ring re-checks `active`

	// claims are owned by this ring attempt and retained by the answering agent.
	claims map[string]*routing.Claim

	// labels memoizes the caller label as each agent may see it (masked or not),
	// so the router's repeated Ring calls look an agent up once. Only Ring
	// touches it, and the router calls Ring serially.
	labels map[string]string

	holdOnce sync.Once // starts hold music at most once per transfer
	holdStop func()    // stops it; set by ensureHold, called by stopHold/cleanup
}

func (p *pionRing) BindClaims(claims map[string]*routing.Claim) { p.claims = claims }

// ensureHold starts the caller's hold music the first time the caller is rung or
// held, and keeps it playing for the rest of the transfer (across ring/hold
// iterations). Idempotent — safe to call every Ring/Hold pass.
func (p *pionRing) ensureHold() {
	// An agent-first outbound campaign has no customer yet. Its caller rings
	// only after the agent accepts; that stage manages the agent's hold music.
	if p.s.outboundPending(p.roomID) {
		return
	}
	p.holdOnce.Do(func() { p.holdStop = p.s.playHold(p.roomID, p.effectiveMOH()) })
}

// effectiveMOH resolves what the waiting caller should hear. The team MOH wins
// when it's a playable file; otherwise (no team config — e.g. a direct-agent
// transfer where moh is always "" — or a stream sentinel pion can't play) it
// falls back to the tenant's system hold music so the caller hears ringback, not
// silence. Mirrors the agent-initiated hold path (holdParty → tenantHoldMusic).
func (p *pionRing) effectiveMOH() string {
	if holdFile(p.moh) != "" {
		return p.moh
	}
	return p.s.tenantHoldMusic(p.roomID)
}

// stopHold ends the caller's hold music (once an agent answers, the wait times
// out, or the transfer is torn down). Safe if hold never started.
func (p *pionRing) stopHold() {
	if p.holdStop != nil {
		p.holdStop()
	}
}

// Exhausted satisfies routing.Exhaustible: a direct transfer's only agent
// declined, so the caller stops waiting for them (the Transfer node's
// no_answer; an agent transfer goes back to the transferring agent).
func (p *pionRing) Exhausted() bool {
	if p.only == "" {
		return false
	}
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.declined[p.only]
}

// Answered backstops the async case: an agent joined mid-hold (outside a Ring).
func (p *pionRing) Answered() (bool, string) {
	select {
	case <-p.ring:
		return true, ""
	default:
		return false, ""
	}
}

// CallerAlive: the pion plane relies on the IVR driver's ctx, cancelled when the
// call ends; the caller is a room participant, not polled here.
func (p *pionRing) CallerAlive(ctx context.Context) bool { return ctx.Err() == nil }

// Ring pops the incoming-call UI per the team strategy and waits up to perAttempt
// for an agent to join the room. ring_all (or no strategy) pops ALL available
// agents at once; the ordered strategies (round_robin / sequential / longest_wait)
// pop exactly ONE — the Router already picked and reserved the next agent of the
// round, so `ordered` holds just that one —
// mirroring the FreeSWITCH plane's '|' one-at-a-time bridge. On no-answer the
// single rung agent's popup is withdrawn so only one agent ever rings at a time;
// the Router's next iteration re-orders and Ring advances to the next.
func (p *pionRing) Ring(ctx context.Context, ordered []string, perAttempt time.Duration) (routing.RingOutcome, error) {
	// Withdraw every outstanding popup before the router releases its claims:
	// the invites go at once, and the cancels are published (in order after
	// the rings) before this returns. Keeping ring-all popups alive across
	// attempts would expose an unclaimed ringing agent to another caller.
	defer p.cancelSips(ordered)
	p.ensureHold() // caller hears hold music from the first ring, not just once queued
	oneAtATime := routing.OneAtATime(p.strategy)

	// A carrier caller is the room's SFU port: tell the widget it's a phone call
	// (no screen share). Read before p.s.mu — the SFU has its own lock.
	phone := p.s.sfu.HasPort(p.roomID) || p.s.outboundPending(p.roomID)
	// Resolve each agent's view of the caller label before p.s.mu: the masking
	// verdict may need a Redis/DB read.
	if p.labels == nil {
		p.labels = map[string]string{}
	}
	for _, sip := range ordered {
		if _, ok := p.labels[sip]; !ok {
			p.labels[sip] = p.s.callerLabelFor(p.tenant, sip, p.label, p.maskedLabel)
		}
	}
	// Re-check the agents against the shared facts right before popping:
	// the router's pick may be a moment old. Read before p.s.mu (it is
	// Redis), used under it.
	free := p.s.ringable(ctx, p.tenant, ordered)
	// Announce the room before any popup goes out (and before p.s.mu: it is a
	// Redis write), so an agent answering at once is relayed to this gateway.
	p.s.holdRoom(p.roomID)
	p.s.mu.Lock()
	inSet := make(map[string]bool, len(ordered))
	for _, sip := range ordered {
		inSet[sip] = true
	}
	for sip := range p.rung { // forget agents no longer available so they re-pop if freed
		if !inSet[sip] {
			delete(p.rung, sip)
		}
	}

	// An agent popped is invited and counted as rung here; the ring itself is
	// published once p.s.mu is released. Whether a socket received it is not
	// known: a lost ring is a no-answer.
	var poppedNow []string // agents actually rung this call — published and recorded on the timeline below
	pop := func(sip string) {
		if !free[sip] || p.s.busyHereLocked(p.tenant, sip) || ctx.Err() != nil {
			return
		}
		if p.s.invites[p.roomID] == nil {
			p.s.invites[p.roomID] = map[string]bool{}
		}
		p.s.invites[p.roomID][sip] = true
		if p.s.inviteClaims[p.roomID] == nil {
			p.s.inviteClaims[p.roomID] = map[string]*routing.Claim{}
		}
		p.s.inviteClaims[p.roomID][sip] = p.claims[sip]
		if p.s.inviteTeams[p.roomID] == nil {
			p.s.inviteTeams[p.roomID] = map[string]string{}
		}
		p.s.inviteTeams[p.roomID][sip] = p.team
		p.rung[sip] = true
		p.active[sip] = true
		poppedNow = append(poppedNow, sip)
	}

	if oneAtATime {
		next := ""
		for _, sip := range ordered {
			if !p.rung[sip] {
				next = sip
				break
			}
		}
		if next == "" && len(ordered) > 0 { // all tried, none answered → new round
			p.rung = map[string]bool{}
			next = ordered[0]
		}
		if next != "" {
			pop(next)
		}
	} else {
		for _, sip := range ordered {
			pop(sip)
		}
	}
	p.s.mu.Unlock()

	// The popups go out after the lock: a publish may wait on Redis. A cancel
	// for any of these (the deferred cancelSips, a decline) is published later
	// on this ring's path, so it follows its ring on the bus.
	// Wall clock, compared on the socket holder's host (clocks must agree to
	// within a few seconds; see runOutbox).
	expires := time.Now().Add(perAttempt + ringExpirySlack)
	outs := make([]agentOut, 0, len(poppedNow))
	for _, sip := range poppedNow {
		outs = append(outs, agentOut{sip: sip, kind: events.KindRing, expires: expires,
			m: msg{Type: msgIncoming, Room: p.roomName, From: p.labels[sip], Phone: phone}})
	}
	p.s.toAgents(p.tenant, outs)

	// Record each agent actually rung on the durable timeline (id + name resolved
	// by callcdr), off the lock. ring_all pops several at once; a one-at-a-time
	// strategy pops one per attempt, so these land in the order agents were tried.
	if p.s.cfg.Calls != nil {
		for _, sip := range poppedNow {
			p.s.cfg.Calls.RingAgent(string(p.roomID), sip)
		}
	}

	timer := time.NewTimer(perAttempt)
	defer timer.Stop()
	for {
		select {
		case <-p.ring:
			return routing.RingOutcome{Answered: true}, nil
		case <-timer.C:
			return routing.RingOutcome{}, nil // deferred withdrawal precedes claim release
		case <-p.declineCh:
			// An agent rejected. decline() already withdrew that popup and dropped it
			// from `active` (+ marked it declined so it won't be re-rung). If nobody
			// we rang is still ringing, advance to the next agent NOW; otherwise
			// (ring_all with others still ringing) keep waiting out the window.
			p.s.mu.Lock()
			stillRinging := len(p.active)
			p.s.mu.Unlock()
			if stillRinging == 0 {
				return routing.RingOutcome{}, nil
			}
		case <-ctx.Done():
			return routing.RingOutcome{}, ctx.Err()
		}
	}
}

// cancelSips withdraws the incoming-call UI on the given agents (best-effort) and
// clears their active-popup flag. Only an agent whose popup this ring still has
// up is sent a cancel, published after p.s.mu is released; the invites are
// revoked at once.
func (p *pionRing) cancelSips(sips []string) {
	var outs []agentOut
	p.s.mu.Lock()
	for _, sip := range sips {
		if p.active[sip] {
			outs = append(outs, agentOut{sip: sip, kind: events.KindCancel, m: msg{Type: msgCancelRing, Room: p.roomName}})
		}
		delete(p.active, sip)
		// Revoke the invite with the popup: a late (auto-)answer from an agent
		// the ring has moved on from must not join the call.
		delete(p.s.invites[p.roomID], sip)
		delete(p.s.inviteClaims[p.roomID], sip)
		if len(p.s.inviteClaims[p.roomID]) == 0 {
			delete(p.s.inviteClaims, p.roomID)
		}
		delete(p.s.inviteTeams[p.roomID], sip)
		if len(p.s.inviteTeams[p.roomID]) == 0 {
			delete(p.s.inviteTeams, p.roomID)
		}
	}
	p.s.mu.Unlock()
	p.s.toAgents(p.tenant, outs)
}

// decline records an agent's rejection of the current ring: it withdraws that
// agent's popup, marks the agent as declined for this call (so candidates drops
// it and the router won't re-ring it), and wakes Ring so it advances to the next
// agent immediately instead of waiting out the ring window. Registered per active
// ring as s.declines[roomID] by Prepare.
func (p *pionRing) decline(sip string) {
	p.s.mu.Lock()
	p.declined[sip] = true
	wasActive := p.active[sip]
	p.s.mu.Unlock()
	if wasActive {
		p.cancelSips([]string{sip}) // withdraw the ringing popup on the decliner (and drop it from active)
	}
	// Nudge Ring to re-evaluate (buffered(1) → coalesces concurrent declines).
	select {
	case p.declineCh <- struct{}{}:
	default:
	}
}

// cancelRung withdraws the popup on every agent rung this transfer — used as the
// catch-all teardown (answered elsewhere, timed out, or caller hung up) so no
// stale "incoming call" UI is left ringing on the losers.
func (p *pionRing) cancelRung() {
	p.s.mu.Lock()
	sips := make([]string, 0, len(p.rung))
	for sip := range p.rung {
		sips = append(sips, sip)
	}
	p.rung = map[string]bool{}
	p.s.mu.Unlock()
	p.cancelSips(sips)
}

// Hold waits up to maxDur, returning early when ready() goes true or an agent
// joins. The caller hears the team's hold music (started here / on the first
// Ring, stopped when the transfer tears down) for the whole wait.
func (p *pionRing) Hold(ctx context.Context, maxDur time.Duration, ready func() bool) {
	p.ensureHold()
	tk := time.NewTicker(250 * time.Millisecond)
	defer tk.Stop()
	timeout := time.After(maxDur)
	for {
		select {
		case <-p.ring:
			return
		case <-ctx.Done():
			return
		case <-timeout:
			return
		case <-tk.C:
			if ready() {
				return
			}
		}
	}
}

// signalRing completes a pending transfer ring for a room (an agent joined).
func (s *Server) signalRing(roomID room.RoomID) {
	s.mu.Lock()
	ring := s.rings[roomID]
	if ring != nil {
		delete(s.rings, roomID)
	}
	s.mu.Unlock()
	if ring != nil {
		close(ring)
	}
}

// roomOccupied reports whether roomID is a live call: it has participants or a
// phone/outbound leg attached.
func (s *Server) roomOccupied(roomID room.RoomID) bool {
	if r, ok := s.rooms.Get(roomID); ok && len(r.Participants()) > 0 {
		return true
	}
	return s.sfu.HasPort(roomID)
}

// takeInvite consumes the room's ring invitations if sip is one of the agents
// rung for it. The first answer takes them all, so with ring_all only one agent
// gets in. team is the team whose ring reached sip ("" when none did).
func (s *Server) takeInvite(roomID room.RoomID, sip string) (bool, *routing.Claim, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.invites[roomID][sip] {
		return false, nil, ""
	}
	original := s.inviteClaims[roomID][sip]
	claim := original.Retain()
	if original != nil && claim == nil {
		return false, nil, ""
	}
	team := s.inviteTeams[roomID][sip]
	delete(s.invites, roomID)
	delete(s.inviteClaims, roomID)
	delete(s.inviteTeams, roomID)
	return true, claim, team
}

// ensure the server satisfies the brain's ring-transport + handoff-wait seams.
var _ brain.RingTransport = (*Server)(nil)
var _ brain.HandoffWaiter = (*Server)(nil)

// callerLabelFor returns the caller label as sip may see it: masked (the
// flow-rendered masked label, else mask.Number of the label) when the tenant
// masks numbers for sip's role, so the full number never reaches a masked
// agent's widget. It fails closed — masks — when the verdict can't be read,
// including a gateway started without a DB (nil NumberMask). A label with no
// number in it is returned as is without a lookup.
func (s *Server) callerLabelFor(tenant, sip, label, masked string) string {
	if masked == "" {
		masked = mask.Number(label)
	}
	if masked == label || s.cfg.NumberMask == nil {
		return masked
	}
	tid, err := uuid.Parse(tenant)
	if err != nil {
		return masked
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	on, err := s.cfg.NumberMask.MaskNumbers(ctx, tid, sip)
	if err != nil {
		s.log.Warn("number mask lookup failed; masking", "tenant", tenant, "sip", sip, "err", err)
		return masked
	}
	if on {
		return masked
	}
	return label
}
