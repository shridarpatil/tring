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
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

// opTimeout bounds each store call and publish End makes: it runs on a save's
// response path and once per swept row, and a stalled Redis must cost each
// step this long at most, not the client's own timeouts and retries.
const opTimeout = 500 * time.Millisecond

// Ender ends a closed wrap-up for its agent.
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
}

// End runs the steps every end of a wrap-up takes, in this order, for callID's
// wrap-up by sip, once its row is closed:
//
//  1. clear the agent's wrap-up fact, only if it is still callID's (a newer
//     wrap-up of the same agent survives an old one ending);
//  2. only if that clear removed it and the agent is now online and on no call
//     (and in no other wrap-up): stamp their idle clock unless they are Away,
//     and publish them online;
//  3. publish wrap-up-end for callID to the agent's socket, always: a form for
//     that call closes, a form for another call stays (the SDK matches the id).
//
// It is safe to call twice and from two processes: the second finds no fact,
// publishes no second online, and its wrap-up-end is a no-op for a form
// already closed. Every store call and publish is bounded at 500 ms. A nil
// Ender does nothing.
func (e *Ender) End(ctx context.Context, tenant uuid.UUID, sip, callID string) {
	if e == nil || sip == "" || callID == "" {
		return
	}
	t := tenant.String()
	cleared := false
	if e.Presence != nil {
		c, cancel := context.WithTimeout(ctx, opTimeout)
		var err error
		cleared, err = e.Presence.ClearWrapUp(c, t, sip, callID)
		cancel()
		if err != nil {
			// Not retried: the fact lapses on its own, at most its slack past the
			// wrap-up's deadline.
			e.log().Warn("wrap-up fact clear failed", "tenant", t, "sip", sip, "call", callID, "err", err)
		}
	}
	if cleared && e.freeNow(ctx, t, sip) {
		// Away is reported as it always is: online, which the dashboard and the
		// API show as away from available_for_calls. Their idle clock restarts
		// only when they come back (the api stamps it then).
		var freed time.Time
		if !e.away(ctx, t, sip) {
			c, cancel := context.WithTimeout(ctx, opTimeout)
			freed = e.Presence.MarkFreed(c, t, sip)
			cancel()
		}
		c, cancel := context.WithTimeout(ctx, opTimeout)
		presence.Publish(c, e.Events, t, sip, presence.StatusOnline, freed)
		cancel()
	}
	if e.Bus == nil {
		return
	}
	raw, err := json.Marshal(wire.Msg{Type: wire.MsgWrapUpEnd, CallID: callID})
	if err != nil {
		return
	}
	// Published even when the agent looks offline: their socket may be
	// reconnecting, and a form left open would only close at its own deadline.
	c, cancel := context.WithTimeout(ctx, opTimeout)
	e.Bus.Publish(c, t, events.TypeAgentDeliver, events.AgentDeliver{SIP: sip, Kind: events.KindWrapUpEnd, Msg: raw})
	cancel()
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

// Pass closes the wrap-ups due now, a batch at a time, and for each sends its
// webhook and Ends it; it returns how many it closed. A row it closed is
// always followed through, even if ctx ends meanwhile: its close is committed,
// and nobody else will end it.
func (s *Sweeper) Pass(ctx context.Context) int {
	now, batch := time.Now, s.Batch
	if s.Now != nil {
		now = s.Now
	}
	if batch <= 0 {
		batch = defaultBatch
	}
	n := 0
	for range maxBatchesPerPass {
		if ctx.Err() != nil {
			return n
		}
		qctx, cancel := context.WithTimeout(ctx, queryTimeout)
		closed, err := CloseDue(qctx, s.DB, s.Query, now(), batch)
		cancel()
		if err != nil {
			s.log().Warn("wrap-up sweep failed", "err", err)
			return n
		}
		for _, c := range closed {
			s.follow(c)
		}
		n += len(closed)
		if len(closed) < batch {
			return n
		}
	}
	return n
}

// follow sends a closed row's webhook and ends its wrap-up for the agent,
// bounded on its own (not by the sweep's ctx: see Pass).
func (s *Sweeper) follow(c Closed) {
	ctx, cancel := context.WithTimeout(context.Background(), rowTimeout)
	defer cancel()
	if s.Emit != nil && c.Webhook != nil {
		s.Emit(ctx, c.Tenant, c.CallID, c.Webhook)
	}
	// A deleted agent has no socket or facts to update; the row is closed.
	if c.SIP != "" {
		s.Ender.End(ctx, c.Tenant, c.SIP, c.CallID.String())
	}
}

func (s *Sweeper) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}
