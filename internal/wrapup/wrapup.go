// Package wrapup ends agents' after-call wrap-ups. A wrap-up is open while its
// call row has no wrapped_up_at; whoever closes the row (the api on a save, the
// api's sweep once the row's deadline passes, a gateway when the agent places a
// new call) then runs Ender.End, the one way a wrap-up's end reaches the
// presence facts, the dashboard and the agent's socket. No process keeps a
// wrap-up timer or a map of open wrap-ups: the deadline is on the row.
package wrapup

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

// ErrRowClosed is what a wrap-up begin answers for a call row already wrapped
// up (or gone): whoever closed it has ended the wrap-up.
var ErrRowClosed = errors.New("call already wrapped up")

// opTimeout bounds each store call and publish End makes: it runs on a save's
// response path and once per swept row, and a stalled Redis must cost each
// step this long at most, not the client's own timeouts and retries.
const opTimeout = 500 * time.Millisecond

const (
	// clearTries is how many times End tries the fact clear before leaving it
	// to the sweep (RetryPending); clearTryTimeout bounds each try and
	// clearBackoff is the pause after the first failure (doubled after the
	// second). All tries together stay well under 2 s.
	clearTries      = 3
	clearTryTimeout = 400 * time.Millisecond
	clearBackoff    = 50 * time.Millisecond
	// maxPending bounds the clears kept for a retry; the oldest goes first.
	maxPending = 1024
	// FactSlack is how long a wrap-up fact outlives its deadline (the gateway
	// writes it with this much TTL to spare): a pending clear is pointless
	// after the deadline plus this, when the fact has expired by itself.
	FactSlack = 10 * time.Second
	// maxWrapUp is the longest wrap-up the settings allow (600 s): the
	// deadline assumed for a clear whose caller does not know it.
	maxWrapUp = 600 * time.Second
)

// Ender ends a closed wrap-up for its agent. Its zero value plus a store and
// sinks is ready; share one per process, so the clears it could not make are
// retried (RetryPending: the api's sweep, a gateway's presence refresh).
type Ender struct {
	Presence *presence.Store
	Events   events.Sink // agent.presence, the dashboard feed
	Bus      events.Sink // agent.deliver kind wrap-up-end, for the agent's socket
	// Availability reads an agent's Away flag when it is not cached
	// (internal/flowstore implements it). nil: an uncached flag counts as not
	// Away.
	Availability interface {
		AgentAvailable(ctx context.Context, tenant uuid.UUID, sip string) (bool, error)
	}
	Logger *slog.Logger
	// Clear clears the wrap-up fact; nil = Presence.ClearWrapUp. A gateway
	// routes it through the writer its other fact writes go through.
	Clear func(ctx context.Context, tenant, sip, callID string) (bool, error)

	// now is time.Now; tests replace it.
	now func() time.Time

	mu sync.Mutex
	// pending are the fact clears End could not make, for RetryPending. Retry
	// bookkeeping only: nothing reads it to decide a ring, and losing it (a
	// restart) leaves the fact to expire by its TTL.
	pending []pendingClear
}

// pendingClear is a wrap-up fact clear still to make, until the fact expires
// by itself; online is whether the agent may still be published online once
// it lands (their row's close freed them and nobody published it yet).
type pendingClear struct {
	tenant      uuid.UUID
	sip, callID string
	until       time.Time
	online      bool
}

// Ending is what End's caller knows about the wrap-up it ends.
type Ending struct {
	// Won is set when the caller closed the row itself: a save's commit, a
	// sweep's returned row, a gateway's TimeoutWrapUp that won. Exactly one
	// process wins a row, so the winner's End is the one that frees the
	// agent, whether or not the fact was still there to clear.
	Won bool
	// Deadline is the wrap-up's deadline, when known: a clear that cannot be
	// made is retried until Deadline + FactSlack. Zero: the longest a
	// wrap-up can run is assumed.
	Deadline time.Time
}

// End runs the steps every end of a wrap-up takes, in this order, for callID's
// wrap-up by sip, once its row is closed:
//
//  1. clear the agent's wrap-up fact, only if it is still callID's (a newer
//     wrap-up of the same agent survives an old one ending), with a few quick
//     retries; a clear that still fails is kept for RetryPending;
//  2. if the caller won the row or this clear removed the fact, and the
//     agent's status read after the clear is online (online, on no call, in no
//     other wrap-up): stamp their idle clock unless they are Away, and
//     publish them online — once per End;
//  3. publish wrap-up-end for callID to the agent's socket, always: a form for
//     that call closes, a form for another call stays (the SDK matches the id).
//
// It is safe to call twice and from two processes: of a save racing a sweep
// only one wins the row, and a loser that finds no fact publishes no online;
// its wrap-up-end is a no-op for a form already closed. Every store call and
// publish is bounded. A nil Ender does nothing.
func (e *Ender) End(ctx context.Context, tenant uuid.UUID, sip, callID string, how Ending) {
	if e == nil || sip == "" || callID == "" {
		return
	}
	t := tenant.String()
	cleared, err := e.clearWithRetries(ctx, t, sip, callID)
	if err != nil {
		e.log().Warn("wrap-up fact clear failed; retrying it later", "tenant", t, "sip", sip, "call", callID, "err", err)
	}
	published := false
	if how.Won || cleared {
		published = e.freeIfOnline(ctx, t, sip)
	}
	if err != nil {
		until := how.Deadline
		if until.IsZero() {
			until = e.clock().Add(maxWrapUp)
		}
		e.remember(pendingClear{tenant: tenant, sip: sip, callID: callID, until: until.Add(FactSlack), online: how.Won && !published})
	}
	e.publishEnd(ctx, t, sip, callID)
}

// clearWithRetries clears the fact, trying again on a short backoff when the
// store fails. cleared reports whether a try removed it.
func (e *Ender) clearWithRetries(ctx context.Context, tenant, sip, callID string) (cleared bool, err error) {
	if e.Presence == nil && e.Clear == nil {
		return false, nil
	}
	pause := clearBackoff
	for try := range clearTries {
		if try > 0 {
			select {
			case <-ctx.Done():
				return false, err
			case <-time.After(pause):
			}
			pause *= 2
		}
		cleared, err = e.clearOnce(ctx, tenant, sip, callID)
		if err == nil {
			return cleared, nil
		}
	}
	return false, err
}

func (e *Ender) clearOnce(ctx context.Context, tenant, sip, callID string) (bool, error) {
	c, cancel := context.WithTimeout(ctx, clearTryTimeout)
	defer cancel()
	if e.Clear != nil {
		return e.Clear(c, tenant, sip, callID)
	}
	return e.Presence.ClearWrapUp(c, tenant, sip, callID)
}

// freeIfOnline publishes the agent online, stamping their idle clock unless
// they are Away, when the facts now show them online, on no call and in no
// wrap-up. It reports whether it published.
func (e *Ender) freeIfOnline(ctx context.Context, tenant, sip string) bool {
	if e.Presence == nil || !e.freeNow(ctx, tenant, sip) {
		return false
	}
	// Away is reported as it always is: online, which the dashboard and the
	// API show as away from available_for_calls. Their idle clock restarts
	// only when they come back (the api stamps it then).
	var freed time.Time
	if !e.away(ctx, tenant, sip) {
		c, cancel := context.WithTimeout(ctx, opTimeout)
		freed = e.Presence.MarkFreed(c, tenant, sip)
		cancel()
	}
	c, cancel := context.WithTimeout(ctx, opTimeout)
	presence.Publish(c, e.Events, tenant, sip, presence.StatusOnline, freed)
	cancel()
	return true
}

// publishEnd tells the agent's socket the wrap-up of callID is over. Published
// even when the agent looks offline: their socket may be reconnecting, and a
// form left open would only close at its own deadline.
func (e *Ender) publishEnd(ctx context.Context, tenant, sip, callID string) {
	if e.Bus == nil {
		return
	}
	raw, err := json.Marshal(wire.Msg{Type: wire.MsgWrapUpEnd, CallID: callID})
	if err != nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, opTimeout)
	e.Bus.Publish(c, tenant, events.TypeAgentDeliver, events.AgentDeliver{SIP: sip, Kind: events.KindWrapUpEnd, Msg: raw})
	cancel()
}

// remember keeps a failed clear for RetryPending, dropping the oldest beyond
// maxPending.
func (e *Ender) remember(p pendingClear) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = append(e.pending, p)
	e.trimPendingLocked()
}

// trimPendingLocked drops the oldest pending clears beyond maxPending.
func (e *Ender) trimPendingLocked() {
	if n := len(e.pending) - maxPending; n > 0 {
		e.pending = append(e.pending[:0:0], e.pending[n:]...)
		e.log().Warn("too many wrap-up fact clears pending; dropped the oldest (their facts expire by TTL)", "dropped", n)
	}
}

// RetryPending retries the wrap-up fact clears End could not make, oldest
// first, each bounded, dropping those whose fact has expired by itself. A
// clear that lands frees the agent as End would have. The first clear that
// fails ends the pass and keeps the rest: the store is failing or stalled, and
// walking on would cost each one its timeout (the api's sweep runs this before
// its database work). It returns how many are still pending. The api's sweep
// runs it every pass, a gateway every presence refresh.
func (e *Ender) RetryPending(ctx context.Context) int {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	todo := e.pending
	e.pending = nil
	e.mu.Unlock()
	var keep []pendingClear
	now := e.clock()
	for i, p := range todo {
		if ctx.Err() != nil {
			keep = append(keep, todo[i:]...)
			break
		}
		if !now.Before(p.until) {
			continue // the fact has expired by itself
		}
		t := p.tenant.String()
		cleared, err := e.clearOnce(ctx, t, p.sip, p.callID)
		if err != nil {
			keep = append(keep, todo[i:]...)
			break
		}
		if p.online || cleared {
			e.freeIfOnline(ctx, t, p.sip)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// Ends that failed meanwhile were added behind the kept (older) ones.
	e.pending = append(keep, e.pending...)
	e.trimPendingLocked()
	return len(e.pending)
}

// freeNow reports whether the facts now show the agent online, on no call and
// in no wrap-up. A store that cannot answer in time means no.
func (e *Ender) freeNow(ctx context.Context, tenant, sip string) bool {
	c, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return e.Presence.Status(c, tenant, sip) == presence.StatusOnline
}

// away reports whether the backend has the agent Away. For the idle clock
// only: a flag that can't be read in time counts as not Away.
func (e *Ender) away(ctx context.Context, tenant, sip string) bool {
	c, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	var db presence.AvailabilityResolver
	if e.Availability != nil {
		db = e.Availability
	}
	available, ok, err := e.Presence.LookupAvailability(c, db, tenant, sip)
	if err != nil {
		e.log().Warn("agent availability lookup failed", "tenant", tenant, "sip", sip, "err", err)
	}
	return ok && !available
}

func (e *Ender) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func (e *Ender) log() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}

// Closed is one wrap-up the sweep closed as timed out.
type Closed struct {
	Tenant uuid.UUID
	CallID uuid.UUID
	// SIP is the wrapping agent's, "" when the agent was deleted since.
	SIP string
	// Webhook is the one the flow picked for call.wrapped_up, nil for none.
	Webhook *uuid.UUID
}

// Querier runs a query (*pgxpool.Pool).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// CloseDue closes, as timed out, up to limit wrap-ups across every tenant
// whose deadline is at or before now, and returns them. query is
// timeout-due-wrap-ups: each row is closed by exactly one caller, however many
// run at once.
func CloseDue(ctx context.Context, db Querier, query string, now time.Time, limit int) ([]Closed, error) {
	rows, err := db.Query(ctx, query, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Closed
	for rows.Next() {
		var c Closed
		if err := rows.Scan(&c.Tenant, &c.CallID, &c.SIP, &c.Webhook); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const (
	// DefaultInterval is how often the sweep looks for overdue wrap-ups: a
	// timed-out wrap-up ends at most this long after its deadline.
	DefaultInterval = time.Second
	// defaultBatch bounds the rows one query closes.
	defaultBatch = 100
	// maxBatchesPerPass bounds one pass, so a backlog (an api that was down)
	// is worked off over a few passes instead of one long one.
	maxBatchesPerPass = 10
	// queryTimeout bounds one sweep query; rowTimeout bounds the webhook and
	// End of one closed row.
	queryTimeout = 5 * time.Second
	rowTimeout   = 5 * time.Second
	// stopGrace bounds, together, the follow-through of the rows a pass had
	// already closed when shutdown was asked for.
	stopGrace = 3 * time.Second
)

// Sweeper closes overdue wrap-ups and Ends each. The api role runs it; every
// api instance may, since each row is closed by one of them only.
type Sweeper struct {
	Ender *Ender
	DB    Querier
	// Query is timeout-due-wrap-ups.
	Query string
	// Emit sends call.wrapped_up for a closed row to the webhook the flow
	// picked (nil = none): the api's own emit, the one a save uses.
	Emit func(ctx context.Context, tenant, callID uuid.UUID, webhook *uuid.UUID)
	// Interval between passes; 0 = DefaultInterval.
	Interval time.Duration
	// Now is the clock deadlines are compared with; nil = time.Now.
	Now func() time.Time
	// Batch bounds the rows one query closes; 0 = 100.
	Batch  int
	Logger *slog.Logger
	// StopGrace overrides stopGrace (tests).
	StopGrace time.Duration

	// failing is set while the sweep query fails, so a down database is
	// logged when it starts failing and when it recovers, not every pass.
	// Only the Run goroutine touches it (passes never overlap).
	failing bool
}

// Run sweeps once at once (wrap-ups that fell due while no api ran), then
// every Interval until ctx ends. Passes never overlap: a slow pass makes the
// next start late, not run alongside.
func (s *Sweeper) Run(ctx context.Context) {
	every := s.Interval
	if every <= 0 {
		every = DefaultInterval
	}
	s.Pass(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Pass(ctx)
		}
	}
}

// Pass retries the fact clears the Ender could not make, then closes the
// wrap-ups due now, a batch at a time, and for each sends its webhook and
// Ends it; it returns how many it closed. A row it closed is followed
// through even if ctx ends meanwhile, since its close is committed and
// nobody else will end it — but only within one shared stopGrace after ctx
// ends: rows not reached by then stay closed (as timeout) with no webhook
// and no wrap-up-end sent; their fact expires by its TTL and the agent's SDK
// closes its form at its own deadline. Their count is logged.
func (s *Sweeper) Pass(ctx context.Context) int {
	now, batch := time.Now, s.Batch
	if s.Now != nil {
		now = s.Now
	}
	if batch <= 0 {
		batch = defaultBatch
	}
	s.Ender.RetryPending(ctx)
	// follow runs on its own context so a shutdown does not cut a row's
	// follow-through short; once ctx ends, stop is the one deadline left.
	grace := s.StopGrace
	if grace <= 0 {
		grace = stopGrace
	}
	stop, cancelStop := context.WithCancel(context.Background())
	defer cancelStop()
	go func() {
		select {
		case <-ctx.Done():
			t := time.NewTimer(grace)
			defer t.Stop()
			select {
			case <-t.C:
				cancelStop()
			case <-stop.Done():
			}
		case <-stop.Done():
		}
	}()
	n := 0
	for range maxBatchesPerPass {
		if ctx.Err() != nil {
			return n
		}
		qctx, cancel := context.WithTimeout(ctx, queryTimeout)
		at := now()
		closed, err := CloseDue(qctx, s.DB, s.Query, at, batch)
		cancel()
		if err != nil {
			if ctx.Err() == nil && !s.failing {
				s.failing = true
				s.log().Warn("wrap-up sweep failing; overdue wrap-ups wait until it recovers", "err", err)
			}
			return n
		}
		if s.failing {
			s.failing = false
			s.log().Info("wrap-up sweep recovered")
		}
		for i, c := range closed {
			if stop.Err() != nil {
				s.log().Warn("shutting down: closed wrap-ups left without webhook or wrap-up-end", "rows", len(closed)-i)
				return n + len(closed)
			}
			s.follow(stop, c, at)
		}
		n += len(closed)
		if len(closed) < batch {
			return n
		}
	}
	return n
}

// follow sends a closed row's webhook and ends its wrap-up for the agent,
// bounded on its own and by stop (see Pass). The sweep won the row, so End
// frees the agent even if the fact has already lapsed.
func (s *Sweeper) follow(stop context.Context, c Closed, deadline time.Time) {
	ctx, cancel := context.WithTimeout(stop, rowTimeout)
	defer cancel()
	if s.Emit != nil && c.Webhook != nil {
		s.Emit(ctx, c.Tenant, c.CallID, c.Webhook)
	}
	// A deleted agent has no socket or facts to update; the row is closed.
	if c.SIP != "" {
		s.Ender.End(ctx, c.Tenant, c.SIP, c.CallID.String(), Ending{Won: true, Deadline: deadline})
	}
}

func (s *Sweeper) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}
