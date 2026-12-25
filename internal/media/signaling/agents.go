package signaling

import (
	"context"
	"hash/fnv"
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
	"github.com/shridarpatil/tring/internal/wrapup"
)

// factWriter is the presence facts this server's calls write (*presence.Store;
// the online fact is the presence-socket holder's, internal/agentsock). Each
// write is best-effort: a failed on-call set heals at the next refresh, which
// re-asserts it, and a failed on-call clear is retried there too
// (pendingClear), so the clears report their error. The wrap-up fact is
// written once, with a TTL past its deadline, and cleared by whoever ends the
// wrap-up (wrapup.Ender): on this gateway, s.ender clears it through this
// writer (ClearWrapUp).
type factWriter interface {
	SetOnCall(ctx context.Context, tenant, sip, holder string)
	ClearOnCall(ctx context.Context, tenant, sip, holder string) error
	SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) error
	ClearWrapUp(ctx context.Context, tenant, sip, callID string) (cleared bool, err error)
	SetResume(ctx context.Context, tenant, sip, holder string, r presence.Resume, ttl time.Duration)
	ClearResume(ctx context.Context, tenant, sip, holder, room string) error
	SetRings(ctx context.Context, tenant string, sips []string, r presence.Ring, ttl time.Duration) error
	CancelRings(ctx context.Context, tenant string, sips []string, room string) error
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

// pendingClear names an on-call clear that did not land: the agent
// ("tenant|sip"). Once this gateway's leg is gone nothing else would clear its
// entry, so refreshFacts retries it until it lands or the entry lapses by
// itself, whichever is first.
type pendingClear struct {
	agent string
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

// wrapUpFactSlack keeps the shared wrap-up fact a little past the wrap-up's
// deadline, so the api's sweep (once a second) normally ends it, not the
// key's expiry; the expiry is the backstop when no api ends it.
const wrapUpFactSlack = wrapup.FactSlack

// factLock returns the lock agent k's on-call and wrap-up fact writes hold
// from reading the local state that decides them until the write lands. Without
// it a refresh that read "on a call" could land its write after the call's
// clear, bringing a finished call back for a whole TTL. Taken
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
	// A leg that never connected, ending while the agent still wraps up an
	// earlier call (they joined a room to dial, then didn't), returns them to
	// that wrap-up, not to available: its fact says so.
	// A store that cannot say is not read as "not wrapping up": no online
	// claim and no idle-clock stamp then (the agent shows as they were until
	// their next change; the ring path reads the facts, not this event).
	callID, known := s.wrapUpFact(tenant, sip)
	if !known {
		s.log.Warn("wrap-up fact unreadable at leg end; agent not published online", "tenant", tenant, "sip", sip)
		return
	}
	if callID != "" {
		s.publishPresence(tenant, sip, presence.StatusWrapUp, time.Time{})
		return
	}
	s.publishPresence(tenant, sip, presence.StatusOnline, s.markFreed(tenant, sip))
}

// RunPresenceRefresh re-asserts, every presence.RefreshInterval until ctx
// ends, the facts this gateway owns: its on-call entry for every agent it
// holds a leg for; and it retries the on-call clears that did not land
// (retryClears) and the wrap-up fact clears its wrap-up ends did not make
// (s.ender's RetryPending). Each fact write is best-effort, so one that failed heals
// within an interval; and the on-call entry lapses without it.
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
// call that ended since the snapshot is not written back. A write that times
// out ends the pass: the store is stalled, and walking on would hold one lock
// stripe after another for a timeout each. The next tick retries. The failed
// clears are retried last: the on-call ones first, so a wrap-up clear that
// lands finds the agent off their call and publishes them online.
func (s *Server) refreshFacts() {
	s.mu.Lock()
	seen := make(map[string]bool, len(s.agentLegs))
	onCall := make([]string, 0, len(s.agentLegs))
	for _, leg := range s.agentLegs {
		if k := leg.tenant + "|" + leg.sip; leg.sip != "" && !seen[k] {
			seen[k] = true
			onCall = append(onCall, k)
		}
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
	s.retryClears()
	s.ender.RetryPending(context.Background())
}

// retryClears is the part of a refresh pass that re-issues the on-call clears
// that did not land (pendingClear). Each one is re-checked under the agent's
// fact lock first: a retry whose entry lapsed by itself is dropped, and so is
// one whose entry this gateway has legitimately set again since (it holds a
// leg for the agent): the new leg clears it itself when it ends. Like the sets
// above, a timed-out clear ends the pass.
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
			if setAgain || !time.Now().Before(lapses) {
				delete(s.clears, pc)
				due = false
			}
		}
		s.mu.Unlock()
		stalled := false
		if due {
			var landed bool
			landed, stalled = s.clearFact(func(ctx context.Context) error {
				return facts.ClearOnCall(ctx, tenant, sip, s.cfg.HolderID)
			})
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

// publishPresence emits an agent.presence event for the dashboard live feed
// (presence.Publish). Called only on actual transitions (on_call flip, back
// from a call or wrap-up), never on the refresh tick. A non-zero idleSince
// (the freed-at stamp) restarts the dashboard's idle timer.
func (s *Server) publishPresence(tenant, sip, status string, idleSince time.Time) {
	// Bounded like every other publish: a stalled Redis must not hold up a
	// call's teardown.
	ctx, cancel := context.WithTimeout(context.Background(), s.publishTimeout())
	defer cancel()
	presence.Publish(ctx, s.cfg.Events, tenant, sip, status, idleSince)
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
	// gone caches the last "only is logged out or Away" read, taken at goneAt
	// (see Exhausted). Guarded by s.mu.
	gone   bool
	goneAt time.Time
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

// goneCheckEvery spaces the "is the agent gone" reads of one waiting caller.
// The router asks on every hold tick; logging out or going Away does not need
// noticing faster than this.
const goneCheckEvery = time.Second

// Exhausted satisfies routing.Exhaustible: a direct transfer's only agent
// declined, logged out or is Away, so the caller stops waiting for them (the
// Transfer node's no_answer; an agent transfer goes back to the transferring
// agent). A busy agent is still waited for.
func (p *pionRing) Exhausted() bool {
	if p.only == "" {
		return false
	}
	p.s.mu.Lock()
	declined, fresh, gone := p.declined[p.only], time.Since(p.goneAt) < goneCheckEvery, p.gone
	p.s.mu.Unlock()
	if declined {
		return true
	}
	if fresh {
		return gone
	}
	gone = p.s.agentGone(p.tenant, p.only) // outside s.mu: it reads Redis
	p.s.mu.Lock()
	p.gone, p.goneAt = gone, time.Now()
	p.s.mu.Unlock()
	return gone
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
