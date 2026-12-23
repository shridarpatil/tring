package wrapup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

// sent is one publish a sink saw.
type sent struct {
	tenant, typ string
	data        any
}

// captureSink records every publish, in order.
type captureSink struct {
	mu  sync.Mutex
	got []sent
}

func (c *captureSink) Publish(_ context.Context, tenant, typ string, data any) {
	c.mu.Lock()
	c.got = append(c.got, sent{tenant, typ, data})
	c.mu.Unlock()
}

func (c *captureSink) all() []sent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]sent(nil), c.got...)
}

// presences returns the agent.presence events published, as their data maps.
func (c *captureSink) presences() []map[string]any {
	var out []map[string]any
	for _, s := range c.all() {
		if s.typ == events.TypeAgentPresence {
			out = append(out, s.data.(map[string]any))
		}
	}
	return out
}

// ends returns the call ids of the wrap-up-end deliveries published.
func (c *captureSink) ends(t *testing.T, sip string) []string {
	t.Helper()
	var out []string
	for _, s := range c.all() {
		if s.typ != events.TypeAgentDeliver {
			continue
		}
		d := s.data.(events.AgentDeliver)
		if d.Kind != events.KindWrapUpEnd || d.SIP != sip {
			t.Fatalf("delivery %+v, want wrap-up-end for %s", d, sip)
		}
		var m wire.Msg
		if err := json.Unmarshal(d.Msg, &m); err != nil || m.Type != wire.MsgWrapUpEnd {
			t.Fatalf("delivery msg %s (%v), want a wrap-up-end", d.Msg, err)
		}
		out = append(out, m.CallID)
	}
	return out
}

type fixedAvailability bool

func (a fixedAvailability) AgentAvailable(context.Context, uuid.UUID, string) (bool, error) {
	return bool(a), nil
}

type enderEnv struct {
	e      *Ender
	store  *presence.Store
	dash   *captureSink
	bus    *captureSink
	tenant uuid.UUID
	t      string
	ctx    context.Context
}

func newEnderEnv(t *testing.T) *enderEnv {
	t.Helper()
	store := presence.NewMem()
	dash, bus := &captureSink{}, &captureSink{}
	tenant := uuid.New()
	return &enderEnv{
		e:     &Ender{Presence: store, Events: dash, Bus: bus, Availability: fixedAvailability(true)},
		store: store, dash: dash, bus: bus, tenant: tenant, t: tenant.String(),
		ctx: context.Background(),
	}
}

// wrapping puts alice online and in wrap-up for callID.
func (v *enderEnv) wrapping(callID string) {
	v.store.SetOnline(v.ctx, v.t, "alice", "api-1")
	v.store.SetWrapUp(v.ctx, v.t, "alice", callID, time.Now().Add(time.Minute), false, time.Minute)
}

func TestEndFreesOnlineAgent(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	before := time.Now()
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})

	if got := v.store.Status(v.ctx, v.t, "alice"); got != presence.StatusOnline {
		t.Fatalf("status %q, want online", got)
	}
	ps := v.dash.presences()
	if len(ps) != 1 || ps[0]["status"] != presence.StatusOnline || ps[0]["idle_since"] == nil {
		t.Fatalf("presence events %v, want one online with idle_since", ps)
	}
	if freed, ok := v.store.FreedAt(v.ctx, v.t, "alice"); !ok || freed.Before(before) {
		t.Fatalf("freed-at %v (ok=%v), want stamped at the end", freed, ok)
	}
	if ends := v.bus.ends(t, "alice"); len(ends) != 1 || ends[0] != "call-1" {
		t.Fatalf("wrap-up-ends %v, want [call-1]", ends)
	}
}

// A newer wrap-up of the same agent survives an older one ending: its fact
// stays and nobody is published online, but the older call's form is still
// told to close (the SDK closes only a form showing that call).
func TestEndClearsOnlyItsOwnCall(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	v.store.SetWrapUp(v.ctx, v.t, "alice", "call-2", time.Now().Add(time.Minute), true, time.Minute)
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})

	if f, ok := v.store.WrapUpFor(v.ctx, v.t, "alice"); !ok || f.CallID != "call-2" {
		t.Fatalf("open wrap-up %+v (ok=%v), want call-2's", f, ok)
	}
	if ps := v.dash.presences(); len(ps) != 0 {
		t.Fatalf("presence events %v, want none", ps)
	}
	if ends := v.bus.ends(t, "alice"); len(ends) != 1 || ends[0] != "call-1" {
		t.Fatalf("wrap-up-ends %v, want [call-1]", ends)
	}
}

func TestEndSkipsOnlineWhenOnAnotherCall(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	v.store.SetOnCall(v.ctx, v.t, "alice", "gw-1")
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})

	if _, ok := v.store.WrapUpFor(v.ctx, v.t, "alice"); ok {
		t.Fatal("wrap-up fact still there")
	}
	if got := v.store.Status(v.ctx, v.t, "alice"); got != presence.StatusOnCall {
		t.Fatalf("status %q, want on_call", got)
	}
	if ps := v.dash.presences(); len(ps) != 0 {
		t.Fatalf("presence events %v, want none (the call's own publish stands)", ps)
	}
	if _, ok := v.store.FreedAt(v.ctx, v.t, "alice"); ok {
		t.Fatal("idle clock stamped for an agent on a call")
	}
	if ends := v.bus.ends(t, "alice"); len(ends) != 1 {
		t.Fatalf("wrap-up-ends %v, want one", ends)
	}
}

func TestEndSkipsIdleClockWhenAway(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	v.store.SetAvailability(v.ctx, v.t, "alice", false)
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})

	ps := v.dash.presences()
	if len(ps) != 1 || ps[0]["status"] != presence.StatusOnline || ps[0]["idle_since"] != nil {
		t.Fatalf("presence events %v, want one online with no idle_since", ps)
	}
	if _, ok := v.store.FreedAt(v.ctx, v.t, "alice"); ok {
		t.Fatal("idle clock stamped for an Away agent")
	}
}

func TestEndOfflineAgentPublishesNoOnline(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.store.SetWrapUp(v.ctx, v.t, "alice", "call-1", time.Now().Add(time.Minute), false, time.Minute)
	v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{Won: true})

	if _, ok := v.store.WrapUpFor(v.ctx, v.t, "alice"); ok {
		t.Fatal("wrap-up fact still there")
	}
	if ps := v.dash.presences(); len(ps) != 0 {
		t.Fatalf("presence events %v, want none for an offline agent", ps)
	}
	// Their socket may be reconnecting: the form is still told to close.
	if ends := v.bus.ends(t, "alice"); len(ends) != 1 {
		t.Fatalf("wrap-up-ends %v, want one", ends)
	}
}

// Two ends of the same wrap-up, neither of which won its row (two gateways
// placing calls, say): the one whose clear removed the fact publishes the
// online, and each sends a wrap-up-end.
func TestEndTwiceIsOneOnlineOneEnd(t *testing.T) {
	t.Parallel()
	v := newEnderEnv(t)
	v.wrapping("call-1")
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v.e.End(v.ctx, v.tenant, "alice", "call-1", Ending{})
		}()
	}
	wg.Wait()
	if ps := v.dash.presences(); len(ps) != 1 {
		t.Fatalf("presence events %v, want exactly one online", ps)
	}
	if ends := v.bus.ends(t, "alice"); len(ends) != 2 || ends[0] != "call-1" || ends[1] != "call-1" {
		t.Fatalf("wrap-up-ends %v, want call-1 twice", ends)
	}
}

func TestEndNilEnderIsNoop(t *testing.T) {
	t.Parallel()
	var e *Ender
	e.End(context.Background(), uuid.New(), "alice", "call-1", Ending{Won: true})
	if n := e.RetryPending(context.Background()); n != 0 {
		t.Fatalf("nil Ender has %d pending", n)
	}
}

// stalledRedis is a Redis that connects (answers PING, refuses the handshake
// extras) and then never answers a command, as a blackholed server does.
func stalledRedis(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns sync.WaitGroup
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = ln.Close(); conns.Wait() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer conns.Done()
				go func() { <-done; _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					cmd, err := readCommand(r)
					if err != nil {
						return
					}
					switch strings.ToUpper(cmd) {
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "HELLO", "CLIENT":
						_, _ = c.Write([]byte("-ERR unknown command\r\n"))
					default: // never answered
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// readCommand reads one RESP command array and returns its name.
func readCommand(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return "", err
	}
	var name string
	for i := range n {
		if _, err := r.ReadString('\n'); err != nil { // $len
			return "", err
		}
		arg, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		if i == 0 {
			name = strings.TrimSpace(arg)
		}
	}
	return name, nil
}

// With the store stalled End costs its bounded clear tries, publishes no
// online (nothing is known to be cleared) and still tells the form to close;
// the clear is kept for the sweep to retry.
func TestEndWithStoreDownIsBounded(t *testing.T) {
	t.Parallel()
	c, err := cache.New(stalledRedis(t), "")
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	dash, bus := &captureSink{}, &captureSink{}
	e := &Ender{Presence: presence.New(c), Events: dash, Bus: bus, Availability: fixedAvailability(true)}

	start := time.Now()
	e.End(context.Background(), uuid.New(), "alice", "call-1", Ending{Won: true})
	if took := time.Since(start); took > 2*time.Second+opTimeout {
		t.Fatalf("End took %v with the store stalled, want its clear tries (under 2 s) and one %v status read", took, opTimeout)
	}
	if n := len(e.pending); n != 1 {
		t.Fatalf("%d clears pending, want 1", n)
	}
	if ps := dash.presences(); len(ps) != 0 {
		t.Fatalf("presence events %v, want none", ps)
	}
	if ends := bus.ends(t, "alice"); len(ends) != 1 {
		t.Fatalf("wrap-up-ends %v, want one", ends)
	}
}

// blockingDB is a Querier whose queries block until released or their
// context ends, recording how many run at once.
type blockingDB struct {
	inflight, max, calls atomic.Int32
	release              chan struct{}
}

func (b *blockingDB) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	b.calls.Add(1)
	n := b.inflight.Add(1)
	defer b.inflight.Add(-1)
	for {
		m := b.max.Load()
		if n <= m || b.max.CompareAndSwap(m, n) {
			break
		}
	}
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil, errors.New("db: unavailable")
}

// A slow pass delays the next instead of running alongside it, and Run stops
// with its context.
func TestSweeperPassesNeverOverlapAndStop(t *testing.T) {
	t.Parallel()
	db := &blockingDB{release: make(chan struct{})}
	s := &Sweeper{DB: db, Query: "q", Interval: time.Millisecond, Ender: &Ender{}}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { s.Run(ctx); close(stopped) }()

	for range 3 {
		db.release <- struct{}{} // each pass waits here: the ticker fires meanwhile
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
	if m := db.max.Load(); m != 1 {
		t.Fatalf("%d sweep queries ran at once, want 1", m)
	}
	if n := db.calls.Load(); n < 3 {
		t.Fatalf("%d passes, want at least 3", n)
	}
}
