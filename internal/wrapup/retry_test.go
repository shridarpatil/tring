package wrapup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shridarpatil/tring/internal/presence"
)

// ringable reports whether the facts let alice be rung.
func (v *enderEnv) ringable(t *testing.T) bool {
	t.Helper()
	r, ok := v.store.Ringable(v.ctx, v.t, []string{"alice"})
	if !ok {
		t.Fatal("ringable read failed")
	}
	return r["alice"]
}

// wantFreed checks alice was published online exactly once and can be rung.
func (v *enderEnv) wantFreed(t *testing.T) {
	t.Helper()
	ps := v.dash.presences()
	if len(ps) != 1 || ps[0]["status"] != presence.StatusOnline {
		t.Fatalf("presence events %v, want exactly one online", ps)
	}
	if !v.ringable(t) {
		t.Fatal("alice not ringable after her wrap-up ended")
	}
}

// failClears makes the Ender's clear fail its next n tries, then go to the
// store; it returns the count of tries made.
func (v *enderEnv) failClears(n int32) *atomic.Int32 {
	var tries atomic.Int32
	v.e.Clear = func(ctx context.Context, tenant, sip, callID string) (bool, error) {
		if tries.Add(1) <= n {
			return false, errors.New("redis: down")
		}
		return v.store.ClearWrapUp(ctx, tenant, sip, callID)
	}
	return &tries
}

// Path (b): the fact lapsed before the row's winner (the sweep, a save) got
// to it. Nothing is cleared, but the winner still frees the agent.
func TestEndWinnerFreesAgentWhoseFactLapsed(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.store.SetOnline(v.ctx, v.t, "alice", "api-1") // no wrap-up fact left
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})
	v.wantFreed(t)
	if ends := v.bus.ends(t, "alice"); len(ends) != 1 {
		t.Fatalf("wrap-up-ends %v, want one", ends)
	}
}

// An End that neither won the row nor cleared a fact (a gateway that lost
// the row to a save) publishes no online: the winner does.
func TestEndLoserWithNoFactPublishesNoOnline(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.store.SetOnline(v.ctx, v.t, "alice", "api-1")
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{})
	if ps := v.dash.presences(); len(ps) != 0 {
		t.Fatalf("presence events %v, want none", ps)
	}
}

// The winner that also cleared the fact publishes one online, not two.
func TestEndWonAndClearedIsOneOnline(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})
	v.wantFreed(t)
}

// A clear that fails once is retried inside End: the agent is freed at once.
func TestEndRetriesClearImmediately(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	tries := v.failClears(1)
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})
	if n := tries.Load(); n != 2 {
		t.Fatalf("%d clear tries, want 2", n)
	}
	v.wantFreed(t)
	if n := v.e.RetryPending(v.ctx); n != 0 {
		t.Fatalf("%d clears pending, want none", n)
	}
}

// Path (a): a save's clear fails every immediate try. The agent stays in
// wrap-up (their fact is there) until a sweep pass retries the clear, which
// then frees them.
func TestFailedClearRetriedOnLaterPass(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	v.failClears(clearTries + 1) // End's tries, and the first retry
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true, Deadline: time.Now().Add(time.Minute)})
	if ps := v.dash.presences(); len(ps) != 0 {
		t.Fatalf("presence events %v, want none while the fact stands", ps)
	}
	if v.ringable(t) {
		t.Fatal("alice ringable with her wrap-up fact still there")
	}
	if n := v.e.RetryPending(v.ctx); n != 1 {
		t.Fatalf("%d pending after a failed retry, want 1", n)
	}
	s := &Sweeper{Ender: v.e, DB: emptyDB{}, Query: "q"}
	s.Pass(v.ctx) // retries the pending clear first
	v.wantFreed(t)
	if n := v.e.RetryPending(v.ctx); n != 0 {
		t.Fatalf("%d pending after the clear landed, want none", n)
	}
}

// A pending clear is dropped once its fact has expired by itself (the
// deadline plus the fact's slack), without another try.
func TestPendingClearExpiresAtItsDeadline(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	now := time.Now()
	v.e.now = func() time.Time { return now }
	v.wrapping("call-1")
	tries := v.failClears(1 << 30)
	deadline := now.Add(time.Second)
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true, Deadline: deadline})
	before := tries.Load()

	now = deadline.Add(FactSlack - time.Millisecond)
	if n := v.e.RetryPending(v.ctx); n != 1 {
		t.Fatalf("%d pending before expiry, want 1", n)
	}
	now = deadline.Add(FactSlack)
	if n := v.e.RetryPending(v.ctx); n != 0 {
		t.Fatalf("%d pending at expiry, want 0", n)
	}
	if got := tries.Load() - before; got != 1 {
		t.Fatalf("%d retries, want 1 (none once expired)", got)
	}
}

// The pending list is bounded: the oldest go first.
func TestPendingClearsBounded(t *testing.T) {
	t.Parallel()
	e := &Ender{Logger: slog.New(slog.DiscardHandler)}
	for i := range maxPending + 5 {
		e.remember(pendingClear{callID: fmt.Sprint(i), until: time.Now().Add(time.Hour)})
	}
	if len(e.pending) != maxPending || e.pending[0].callID != "5" {
		t.Fatalf("%d pending starting at %q, want %d starting at \"5\"", len(e.pending), e.pending[0].callID, maxPending)
	}
}

// With the store failing, a retry pass stops at its first failed clear and
// keeps the rest: it must not cost every pending clear its timeout before the
// sweep's database work. Once the store is back, the next pass clears them all.
func TestRetryPendingStopsAtFirstFailure(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	var tries atomic.Int32
	var down atomic.Bool
	down.Store(true)
	v.e.Clear = func(ctx context.Context, tenant, sip, callID string) (bool, error) {
		tries.Add(1)
		if down.Load() {
			return false, errors.New("redis: i/o timeout")
		}
		return v.store.ClearWrapUp(ctx, tenant, sip, callID)
	}
	for i := range 5 {
		v.e.remember(pendingClear{tenant: v.tenant, sip: "alice", callID: fmt.Sprint(i), until: time.Now().Add(time.Hour)})
	}
	if n := v.e.RetryPending(v.ctx); n != 5 {
		t.Fatalf("%d pending after a failed pass, want all 5 kept", n)
	}
	if got := tries.Load(); got != 1 {
		t.Fatalf("%d clears tried with the store failing, want 1", got)
	}
	if v.e.pending[0].callID != "0" || v.e.pending[4].callID != "4" {
		t.Fatalf("pending %v, want the oldest first, order kept", v.e.pending)
	}
	down.Store(false)
	if n := v.e.RetryPending(v.ctx); n != 0 {
		t.Fatalf("%d pending once the store is back, want 0", n)
	}
	if got := tries.Load(); got != 6 {
		t.Fatalf("%d clears tried in all, want 6", got)
	}
}

// Ends that fail while a retry pass runs are merged behind the kept clears,
// and the list never grows past its bound: the oldest go first.
func TestRetryPendingMergeBounded(t *testing.T) {
	t.Parallel()
	e := &Ender{Logger: slog.New(slog.DiscardHandler)}
	for i := range maxPending {
		e.remember(pendingClear{callID: fmt.Sprint(i), until: time.Now().Add(time.Hour)})
	}
	e.Clear = func(context.Context, string, string, string) (bool, error) {
		for i := range 5 { // ends failing meanwhile
			e.remember(pendingClear{callID: fmt.Sprint("new-", i), until: time.Now().Add(time.Hour)})
		}
		return false, errors.New("redis: down")
	}
	if n := e.RetryPending(context.Background()); n != maxPending {
		t.Fatalf("%d pending, want the bound %d", n, maxPending)
	}
	if first, last := e.pending[0].callID, e.pending[maxPending-1].callID; first != "5" || last != "new-4" {
		t.Fatalf("pending runs %q..%q, want \"5\"..\"new-4\"", first, last)
	}
}

// emptyDB answers every sweep query with no rows.
type emptyDB struct{}

func (emptyDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return &fakeRows{}, nil }

// fakeRows serves Closed rows to CloseDue.
type fakeRows struct {
	rows []Closed
	i    int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) Next() bool                                   { r.i++; return r.i <= len(r.rows) }

func (r *fakeRows) Scan(dest ...any) error {
	c := r.rows[r.i-1]
	*dest[0].(*uuid.UUID) = c.Tenant
	*dest[1].(*uuid.UUID) = c.CallID
	*dest[2].(*string) = c.SIP
	*dest[3].(**uuid.UUID) = c.Webhook
	return nil
}

// flakyDB fails while down is set, and serves rows (once) otherwise.
type flakyDB struct {
	down atomic.Bool
	mu   sync.Mutex
	rows []Closed
}

func (d *flakyDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if d.down.Load() {
		return nil, errors.New("db: unavailable")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	r := &fakeRows{rows: d.rows}
	d.rows = nil
	return r, nil
}

// logRecorder keeps the messages logged at each level.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logRecorder) WithGroup(string) slog.Handler            { return l }

func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Level.String() + " " + r.Message)
	r.Attrs(func(a slog.Attr) bool { b.WriteString(" " + a.String()); return true })
	l.mu.Lock()
	l.msgs = append(l.msgs, b.String())
	l.mu.Unlock()
	return nil
}

func (l *logRecorder) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

// A database that stays down is logged when the sweep starts failing and when
// it recovers, not on every pass.
func TestSweepFailureLoggedOnChangeOnly(t *testing.T) {
	t.Parallel()
	rec := &logRecorder{}
	db := &flakyDB{}
	db.down.Store(true)
	s := &Sweeper{Ender: &Ender{}, DB: db, Query: "q", Logger: slog.New(rec)}
	for range 5 {
		s.Pass(context.Background())
	}
	db.down.Store(false)
	s.Pass(context.Background())
	s.Pass(context.Background())
	got := rec.all()
	if len(got) != 2 || !strings.HasPrefix(got[0], "WARN wrap-up sweep failing") || !strings.HasPrefix(got[1], "INFO wrap-up sweep recovered") {
		t.Fatalf("logged %q, want one failing warning then one recovered", got)
	}
}

// Once shutdown is asked for, the rows a pass already closed share one short
// grace: those not reached by then are counted in the log and left (closed,
// with no webhook or wrap-up-end).
func TestSweepFollowThroughBoundedAfterStop(t *testing.T) {
	t.Parallel()
	var rows []Closed
	hook := uuid.New()
	for range 5 {
		rows = append(rows, Closed{Tenant: uuid.New(), CallID: uuid.New(), Webhook: &hook})
	}
	rec := &logRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	var emits atomic.Int32
	s := &Sweeper{
		Ender: &Ender{}, DB: &flakyDB{rows: rows}, Query: "q", Logger: slog.New(rec),
		StopGrace: 50 * time.Millisecond,
		Emit: func(ctx context.Context, _, _ uuid.UUID, _ *uuid.UUID) {
			if emits.Add(1) == 1 {
				cancel() // shutdown asked for during the first row
			}
			<-ctx.Done() // a webhook stalled until its bound
		},
	}
	start := time.Now()
	if n := s.Pass(ctx); n != 5 {
		t.Fatalf("pass closed %d, want 5", n)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("pass took %v after shutdown, want about its 50ms grace", took)
	}
	if n := emits.Load(); n != 1 {
		t.Fatalf("%d rows followed through, want 1", n)
	}
	got := rec.all()
	if len(got) != 1 || !strings.Contains(got[0], "left without webhook") || !strings.Contains(got[0], "rows=4") {
		t.Fatalf("logged %q, want the 4 rows left", got)
	}
}
