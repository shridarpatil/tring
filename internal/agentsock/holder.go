// Package agentsock holds agents' presence sockets: the long-lived /rtc
// WebSocket an agent's browser opens with `register`, over which the agent is
// rung. It keeps a registry of the sockets this process holds (the newest
// socket of an agent owns the rings, older ones stand by), writes the agent's
// online fact while one is open, greets a socket that takes over (ready, the
// Away flag, a call to resume, an open wrap-up form) and delivers to the
// owning socket the rings, ring cancels and wrap-up forms the bus carries for
// the agent (agent.deliver), and the backend's Away toggles (agent.status).
// A decline read from a socket goes back over the bus (agent.decline).
//
// What it tells an agent or the dashboard is read from the shared presence
// facts (internal/presence), never from a call: there is no call, room or
// media code here, so the package can run in a process that holds no calls.
package agentsock

import (
	"context"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

// Config wires a Holder to its dependencies.
type Config struct {
	// Presence is the shared store of agent facts: the holder writes the
	// online fact and reads everything it tells a socket from it. nil or
	// disabled → an in-process store, as a lone gateway without Redis has.
	Presence *presence.Store
	// HolderID names this process in the online facts it writes, so it only
	// ever clears its own. New on every process start; empty → New generates
	// one.
	HolderID string
	// Events publishes agent.presence for the dashboard. nil → not published.
	Events events.Sink
	// Bus carries an agent's declines (agent.decline) to the gateway ringing
	// them. Whoever builds the holder registers Deliver on the subscriber of
	// the same bus (agent.deliver). nil → declines go nowhere.
	Bus events.Sink
	// Availability reads an agent's backend Away flag on connect when it is
	// not cached. nil → an uncached flag is unknown: the socket is told
	// nothing on connect (the SDK shows Online), while rings, which read the
	// flag themselves, fail closed and skip the agent. A process that holds
	// agents' sockets for real should always pass a resolver; nil is for a
	// process without a database (and tests).
	Availability AvailabilityResolver
	// Directory resolves an agent's user id by SIP username. Every socket
	// served with a user id is checked against the database again every
	// directoryRecheck (at its own phase, RecheckAgentID), and the agent's
	// sockets whose user no longer has the SIP username are closed: the user
	// is gone, or it names someone else. That corrects a kick the bus lost. A
	// failed lookup closes nothing. nil → never rechecked (tests; a process
	// that holds agents' sockets for real always passes one).
	Directory AgentDirectory
	Logger    *slog.Logger
}

// AvailabilityResolver reads an agent's available_for_calls by SIP username.
type AvailabilityResolver = presence.AvailabilityResolver

// AgentDirectory resolves the user id behind an agent's SIP username,
// uuid.Nil when there is no such user. AgentID may answer from a cache (the
// register check); RecheckAgentID reads the database and corrects that cache
// (the periodic re-check), so a cache entry the api failed to drop is fixed
// for the register and join checks too.
type AgentDirectory interface {
	AgentID(ctx context.Context, tenantID uuid.UUID, sip string) (uuid.UUID, error)
	RecheckAgentID(ctx context.Context, tenantID uuid.UUID, sip string) (uuid.UUID, error)
}

// store is the presence reads and writes the holder makes (*presence.Store;
// tests put a failing one here).
type store interface {
	SetOnline(ctx context.Context, tenant, sip, holder string)
	ClearOnline(ctx context.Context, tenant, sip, holder string) error
	Status(ctx context.Context, tenant, sip string) string
	Available(ctx context.Context, tenant, sip string) bool
	ResumeFor(ctx context.Context, tenant, sip string) (presence.Resume, bool)
	RingFor(ctx context.Context, tenant, sip string) (presence.Ring, bool)
	WrapUpFor(ctx context.Context, tenant, sip string) (presence.WrapUpForm, bool)
	LookupAvailability(ctx context.Context, db presence.AvailabilityResolver, tenant, sip string) (available, ok bool, err error)
	MarkFreed(ctx context.Context, tenant, sip string) time.Time
	FreedAt(ctx context.Context, tenant, sip string) (time.Time, bool)
}

const (
	// factWriteTimeout bounds each online fact write (and the idle-clock
	// stamp). The writes are best-effort and heal at the next refresh, and
	// they are made holding the agent's online lock, so a stalled store costs
	// a register or a close this long at most.
	factWriteTimeout = 500 * time.Millisecond
	// readTimeout bounds each read of the facts (status, resume call, wrap-up
	// form, free or not).
	readTimeout = 500 * time.Millisecond
	// publishTimeout bounds publishing one event or decline: a stalled Redis
	// must not hold up a socket's delivery queue or its close.
	publishTimeout = 500 * time.Millisecond
	// lookupTimeout bounds the Away-flag lookup on connect, which may go to
	// the database. Nothing waits on it but the greeting.
	lookupTimeout = 3 * time.Second
	// readIdle is how long a presence socket may stay silent: the SDK pings
	// well within it.
	readIdle = 90 * time.Second
	// directoryRecheck is how often each socket's agent is looked up in the
	// directory again (Config.Directory). The lookup reads the database (it
	// must not trust the cache it corrects): one indexed query per socket per
	// interval.
	directoryRecheck = 60 * time.Second
	// closeWait bounds how long Close waits for the closed sockets' cleanup
	// (each clears its online fact and publishes offline, every store call and
	// publish bounded on its own). Past it Close returns and what is left
	// lapses with presence.TTL.
	closeWait = 3 * time.Second
	// onlineLockStripes is how many locks the agents' online fact writes are
	// spread over.
	onlineLockStripes = 64
)

// Holder is the registry of the presence sockets this process holds.
type Holder struct {
	cfg   Config
	log   *slog.Logger
	store store

	// mu guards the registry and the delivery queues. Nothing is written to
	// a socket, stored or published under it.
	mu       sync.Mutex
	owners   map[string]*sock   // "tenant|sip" → the socket that owns the agent's rings
	standbys map[string][]*sock // "tenant|sip" → superseded sockets still open, oldest first; the newest takes over when the owner closes
	outboxes map[*sock]*outbox  // socket → its ordered delivery queue (outbox.go)
	closed   bool               // Close ran: no socket registers any more

	// served counts the Serve calls running, so Close can wait for their
	// cleanup. Added to under mu while !closed only, so every Add happens
	// before Close's Wait.
	served sync.WaitGroup

	// onlineLocks order, per agent, the online fact's writes against the
	// registry state that decides them (onlineLock). Taken before mu, never
	// under it.
	onlineLocks [onlineLockStripes]sync.Mutex

	// refresh is how often an owning socket re-asserts the online fact
	// (presence.RefreshInterval; shortened by tests).
	refresh time.Duration
	// factTimeout, readTimeout and busTimeout are the bounds above (0 → the
	// constant; tests change them).
	factTimeout, readTimeout, busTimeout time.Duration
	// recheckEvery and closeTimeout are directoryRecheck and closeWait (0 →
	// the constant; tests shorten them).
	recheckEvery, closeTimeout time.Duration
	// onlineClearHook, when set, runs on a closing socket just before it
	// decides whether to clear the online fact (tests only).
	onlineClearHook func()
}

// sock is one presence socket.
type sock struct {
	*Conn
	// userID is the user the socket's token names ("" for a dev token): the
	// directory re-check closes the sockets whose user no longer has the SIP
	// username, not a new owner's.
	userID string
	// availMu orders the on-connect availability lookup against live pushes;
	// availPushed means a push has landed, so the (older) lookup result must
	// not overwrite it (greet.go).
	availMu     sync.Mutex
	availPushed bool
}

// New builds a Holder.
func New(cfg Config) *Holder {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if !cfg.Presence.Enabled() {
		cfg.Presence = presence.NewMem()
	}
	if cfg.HolderID == "" {
		cfg.HolderID = uuid.NewString()
	}
	return &Holder{
		cfg:      cfg,
		log:      cfg.Logger.With("component", "agentsock"),
		store:    cfg.Presence,
		owners:   make(map[string]*sock),
		standbys: make(map[string][]*sock),
		outboxes: make(map[*sock]*outbox),
		refresh:  presence.RefreshInterval,
	}
}

// agentKey is the registry key of an agent. A tenant is a UUID, so the first
// | splits it from the SIP username.
func agentKey(tenant, sip string) string { return tenant + "|" + sip }

// onlineLock returns the lock agent k's online fact writes hold from reading
// the registry state that decides them until the write lands: a socket
// registering sets the fact under it, and a closing socket decides whether it
// may clear the fact, and clears it, under it. So a closing socket's clear can
// never land after a newer socket's set. Striped, so agents rarely wait on
// each other.
func (h *Holder) onlineLock(k string) *sync.Mutex {
	f := fnv.New32a()
	_, _ = f.Write([]byte(k))
	return &h.onlineLocks[f.Sum32()%onlineLockStripes]
}

func bound(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// writeFact runs one fact write bounded by factWriteTimeout.
func (h *Holder) writeFact(write func(ctx context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), bound(h.factTimeout, factWriteTimeout))
	defer cancel()
	write(ctx)
}

// readCtx bounds one read of the facts.
func (h *Holder) readCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), bound(h.readTimeout, readTimeout))
}

// publish emits an agent.presence event, bounded. Called only on actual
// transitions (connect, disconnect, back from Away), never on the refresh
// tick. A non-zero idleSince restarts the dashboard's idle timer.
func (h *Holder) publish(tenant, sip, status string, idleSince time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), bound(h.busTimeout, publishTimeout))
	defer cancel()
	presence.Publish(ctx, h.cfg.Events, tenant, sip, status, idleSince)
}

// owns reports whether c owns the agent's rings.
func (h *Holder) owns(c *sock, tenant, sip string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.owners[agentKey(tenant, sip)] == c
}

// Serve runs one presence socket until it closes. nc is an upgraded
// WebSocket whose register message has already been read; the caller has
// authenticated the agent and checked them against the directory. userID is
// the user id the agent's token names: the socket is checked against the
// directory again under it (Config.Directory); "" (a dev token, which names
// no user) is never rechecked.
//
// The socket registers the agent: it becomes the owner of the agent's rings
// and the older owner, if any, is told it was superseded and stands by. A
// standby register marks a reconnect that must not take the rings: an SDK
// re-registering after a socket drop asks to join behind the current owner,
// so a tab that merely lost its socket doesn't steal the rings from the tab
// that has them. With no owner it registers normally.
func (h *Holder) Serve(nc net.Conn, tenantID uuid.UUID, sip, userID string, standby bool) {
	c := &sock{Conn: NewConn(nc), userID: userID}
	tenant := tenantID.String()
	k := agentKey(tenant, sip)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = nc.Close()
		return
	}
	h.served.Add(1)
	// Runs last, after the cleanup below: Close waits on it.
	defer h.served.Done()
	prev := h.owners[k]
	// Its delivery queue first: from the moment it is in the registry, bus
	// messages for the agent may be handed to it.
	h.outboxLocked(c)
	// Joining behind a live owner: queue as a standby and leave the owner and
	// presence alone.
	behind := standby && prev != nil
	if behind {
		h.standbys[k] = append(h.standbys[k], c)
	} else {
		h.owners[k] = c
		// The socket this one replaces stays open as a standby: if this one
		// closes (the agent shut the newer tab), the standby takes the rings
		// back instead of the agent silently going offline with a tab still open.
		if prev != nil {
			h.standbys[k] = append(h.standbys[k], prev)
		}
	}
	h.mu.Unlock()
	// The newest socket (another tab/device) owns ringing. Tell the old one so
	// it shows that and doesn't reconnect to steal it back — two sockets doing
	// that would flap forever. A standby is told it never owned the rings. Sent
	// outside h.mu as a write can block on a slow peer.
	if behind {
		_ = c.Send(wire.Msg{Type: wire.MsgSuperseded})
	} else if prev != nil {
		_ = prev.Send(wire.Msg{Type: wire.MsgSuperseded})
	}
	if !behind {
		// The online fact goes in before the greeting: with rings decided from
		// the facts, a page that saw ready can be called at once (a CRM's
		// click-to-call right after the widget connects).
		ol := h.onlineLock(k)
		ol.Lock()
		h.writeFact(func(ctx context.Context) { h.store.SetOnline(ctx, tenant, sip, h.cfg.HolderID) })
		ol.Unlock()
		h.log.Info("agent online", "tenant", tenant, "sip", sip)
		// A standby register is a live tab whose socket dropped, not a
		// refreshed page: it has no call to resume, and the agent's call is
		// another tab's, rejoining on its own. Offering it here would let this
		// tab auto-accept and take that tab's media.
		h.takeOver(c, tenant, sip, !standby)
		// A presence socket can reconnect mid-call (network blip, token
		// refresh) or mid-wrap-up, on whichever gateway: the dashboard keeps
		// showing that.
		h.publish(tenant, sip, h.registerStatus(tenant, sip), time.Time{})
	}

	// superseded is set on disconnect when this socket no longer owns the
	// agent (a newer tab/device does, or a kick or Close took it out of the
	// registry): this one must not mark them offline (deregister).
	// Deferred funcs run LIFO, so the registry defer below sets it before the
	// online defer reads it.
	var superseded bool
	stopRefresh, refreshDone := make(chan struct{}), make(chan struct{})
	go h.refreshOnline(c, tenant, sip, stopRefresh, refreshDone)
	defer func() {
		close(stopRefresh)
		// A refresh mid-write must land before the clear, or it would bring
		// the agent back online for a whole TTL.
		<-refreshDone
		if !superseded {
			h.clearOnline(tenant, sip)
		}
	}()
	defer func() { superseded = h.deregister(c, tenant, sip) }()
	if h.cfg.Directory != nil && userID != "" {
		stopRecheck := make(chan struct{})
		defer close(stopRecheck)
		go h.recheckDirectory(tenantID, sip, userID, stopRecheck)
	}

	for {
		_ = c.SetReadDeadline(time.Now().Add(readIdle))
		m, err := c.ReadMsg()
		if err != nil {
			return
		}
		// The presence socket carries keepalives and one call-control message: a
		// decline, which advances the router to the next agent immediately (the
		// answer happens on a separate join socket). The ring may be any
		// gateway's: the decline goes over the bus to whichever one rings it.
		if m.Type == wire.MsgDecline {
			h.publishDecline(tenant, sip, m.Room)
		}
	}
}

// registerStatus is the status a socket that just took the agent over
// publishes: the shared facts' (on a call, in wrap-up or online, wherever the
// call is). Facts that read offline (the online write or the read failed) are
// published as online: a deliberate guess for a degraded store, so the
// dashboard has a row for an agent whose tab is open here. The next refresh
// writes the fact, and if the agent is in fact busy, the call code's next
// transition (on_call, wrap_up, online) corrects the row.
func (h *Holder) registerStatus(tenant, sip string) string {
	ctx, cancel := h.readCtx()
	defer cancel()
	if st := h.store.Status(ctx, tenant, sip); st != presence.StatusOffline {
		return st
	}
	return presence.StatusOnline
}

// refreshOnline re-asserts the online fact every refresh interval while c
// owns the agent. A superseded socket (kept open by an old SDK) must not: if
// the newer socket has since closed, that would hold an unringable agent
// online.
//
// The write takes no online lock: a stalled store would otherwise hold the
// lock stripe for a write timeout every tick, and registers and closes on the
// stripe would queue behind it. The ordering does not need it: a closing
// socket clears only when no socket here owns the agent, a socket's own
// refresh is drained before its own clear, and a newer socket's refresh starts
// only after its locked first write.
func (h *Holder) refreshOnline(c *sock, tenant, sip string, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(h.refresh)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if h.owns(c, tenant, sip) {
				h.writeFact(func(ctx context.Context) { h.store.SetOnline(ctx, tenant, sip, h.cfg.HolderID) })
			}
		}
	}
}

// recheckDirectory looks the socket's agent up in the directory every
// recheckEvery until stop closes, and when the SIP username no longer belongs
// to userID (the user is gone, or it now names another user) closes the
// agent's sockets served for a user it no longer names, owner and standbys:
// an api kick the bus lost is corrected within one interval, and a new
// owner's sockets on a reassigned SIP username stay. Each socket starts at a
// random point of the interval, so sockets opened together (every agent
// reconnecting after an api restart) do not all look up at once. A failed
// lookup closes nothing; the next one decides. A lookup that outlives its
// socket (stop closed meanwhile) closes nothing either.
func (h *Holder) recheckDirectory(tenantID uuid.UUID, sip, userID string, stop <-chan struct{}) {
	every := bound(h.recheckEvery, directoryRecheck)
	t := time.NewTimer(time.Duration(rand.Int64N(int64(every))) + time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		current, ok := h.directoryUser(tenantID, sip)
		if !ok || current == userID {
			t.Reset(every)
			continue
		}
		select {
		case <-stop:
			return // the socket closed while the lookup ran
		default:
		}
		h.log.Info("agent no longer in the directory, closing their sockets", "tenant", tenantID, "sip", sip)
		h.closeStale(tenantID.String(), sip, current)
		return
	}
}

// directoryUser reads which user has sip now, from the database: "" for
// none. ok is false when the lookup failed: only a definite answer closes
// sockets.
func (h *Holder) directoryUser(tenantID uuid.UUID, sip string) (userID string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	id, err := h.cfg.Directory.RecheckAgentID(ctx, tenantID, sip)
	if err != nil {
		h.log.Warn("agent directory recheck failed", "tenant", tenantID, "sip", sip, "err", err)
		return "", false
	}
	if id == uuid.Nil {
		return "", true
	}
	return id.String(), true
}

// deregister takes closed socket c out of the registry and stops its delivery
// queue in the same lock hold. When c owned the agent, its newest standby (the
// tab superseded last) takes over and is greeted. It reports whether a live
// socket still owns the agent, in which case c must not clear the online fact.
func (h *Holder) deregister(c *sock, tenant, sip string) (superseded bool) {
	k := agentKey(tenant, sip)
	var next *sock
	h.mu.Lock()
	if h.owners[k] == c {
		if sb := h.standbys[k]; len(sb) > 0 {
			next = sb[len(sb)-1]
			h.standbys[k] = sb[:len(sb)-1]
			h.owners[k] = next
			superseded = true
		} else {
			delete(h.owners, k)
		}
	} else {
		if sb := h.standbys[k]; len(sb) > 0 {
			h.standbys[k] = slices.DeleteFunc(sb, func(o *sock) bool { return o == c })
		}
		// A socket that does not own the agent never clears their online
		// fact: while it stood by, an owner was registered (an owner closing
		// promotes a standby), and a standby a kick or Close took out of the
		// registry closes with its owner, whose own close clears the fact.
		// Clearing here too would publish the agent offline twice.
		superseded = true
	}
	if len(h.standbys[k]) == 0 {
		delete(h.standbys, k)
	}
	h.stopOutboxLocked(c)
	h.mu.Unlock()
	if next != nil {
		h.log.Info("agent standby took over", "tenant", tenant, "sip", sip)
		// Off this goroutine: the availability lookup can take seconds and
		// must not hold up closing this socket.
		go h.takeOver(next, tenant, sip, true)
	}
	_ = c.Close()
	h.log.Info("agent offline", "tenant", tenant, "sip", sip)
	return superseded
}

// clearOnline removes this holder's online fact for the agent when no socket
// here owns them any more, and publishes them offline. A new socket may have
// registered since the closing one left the registry: it owns the agent now,
// and the online fact (same holder ID) is its. Deciding that and clearing
// under the online lock its set takes keeps the two ordered.
func (h *Holder) clearOnline(tenant, sip string) {
	if h.onlineClearHook != nil {
		h.onlineClearHook()
	}
	k := agentKey(tenant, sip)
	ol := h.onlineLock(k)
	ol.Lock()
	h.mu.Lock()
	taken := h.owners[k] != nil
	h.mu.Unlock()
	if !taken {
		// Not retried when it fails: the online fact lapses in presence.TTL
		// without its refresh. Until then a ring may be published to an agent
		// no process holds a socket for: nobody delivers it, and it times out
		// as a no-answer.
		h.writeFact(func(ctx context.Context) { _ = h.store.ClearOnline(ctx, tenant, sip, h.cfg.HolderID) })
	}
	ol.Unlock()
	if !taken {
		h.publish(tenant, sip, presence.StatusOffline, time.Time{})
	}
}

// takeForKick returns the agent's sockets for a kick to close, the owner
// first (it is the one that gets rung, so a close blocking on a stalled
// standby must not delay it), and drops the standbys from the registry: one
// must not take over under the stale identity when the owner's close would
// promote it.
func (h *Holder) takeForKick(tenant, sip string) []*sock {
	k := agentKey(tenant, sip)
	h.mu.Lock()
	defer h.mu.Unlock()
	var socks []*sock
	if c := h.owners[k]; c != nil {
		socks = append(socks, c)
	}
	socks = append(socks, h.standbys[k]...)
	delete(h.standbys, k)
	return socks
}

// takeStale returns the agent's sockets served for a user other than current
// ("" = the SIP username names nobody now), for the re-check to close, the
// owner first; a dev-token socket (no user) is never among them. The stale
// standbys leave the registry, so none takes over when a stale owner closes;
// a current one does.
func (h *Holder) takeStale(tenant, sip, current string) []*sock {
	k := agentKey(tenant, sip)
	stale := func(c *sock) bool { return c.userID != "" && c.userID != current }
	h.mu.Lock()
	defer h.mu.Unlock()
	var socks []*sock
	if c := h.owners[k]; c != nil && stale(c) {
		socks = append(socks, c)
	}
	if sb := h.standbys[k]; len(sb) > 0 {
		for _, c := range sb {
			if stale(c) {
				socks = append(socks, c)
			}
		}
		h.standbys[k] = slices.DeleteFunc(sb, stale)
		if len(h.standbys[k]) == 0 {
			delete(h.standbys, k)
		}
	}
	return socks
}

// closeStale closes the agent's sockets served for a user the SIP username no
// longer names (takeStale), off the caller's goroutine.
func (h *Holder) closeStale(tenant, sip, current string) {
	closeAll(h.takeStale(tenant, sip, current))
}

// closeAll closes socks in order, off the caller's goroutine: each one's read
// then fails and its cleanup deregisters it.
func closeAll(socks []*sock) {
	if len(socks) == 0 {
		return
	}
	go func() {
		for _, c := range socks {
			_ = c.Close()
		}
	}()
}

// closeAgent closes the agent's sockets here, the owner first, off the
// caller's goroutine: each one's read then fails and its cleanup deregisters
// it, and the owner's marks the agent offline. A no-op when there are none.
func (h *Holder) closeAgent(tenant, sip string) bool {
	socks := h.takeForKick(tenant, sip)
	closeAll(socks)
	return len(socks) > 0
}

// Close closes every socket this holder has, refuses new ones, and waits for
// the closed sockets' cleanup: each owner's clears its online fact and
// publishes the agent offline. The wait is bounded by closeWait, so a stalled
// store cannot hold up a process exit for long; what is not cleared by then
// lapses with presence.TTL.
func (h *Holder) Close() {
	h.mu.Lock()
	h.closed = true
	var all []*sock
	// Standbys first, and out of the registry, so no owner's close promotes one.
	for k, sb := range h.standbys {
		all = append(all, sb...)
		delete(h.standbys, k)
	}
	for _, c := range h.owners {
		all = append(all, c)
	}
	h.mu.Unlock()
	for _, c := range all {
		_ = c.Close()
	}
	done := make(chan struct{})
	go func() {
		h.served.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(bound(h.closeTimeout, closeWait)):
		h.log.Warn("presence sockets still cleaning up at close; their online facts lapse by themselves")
	}
}
