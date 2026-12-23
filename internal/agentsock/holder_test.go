package agentsock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

const testHolder = "gw-test"

type fakeAvailability struct{ available bool }

func (f fakeAvailability) AgentAvailable(context.Context, uuid.UUID, string) (bool, error) {
	return f.available, nil
}

// captureSink records the agent.presence events published.
type captureSink struct {
	mu        sync.Mutex
	types     []string
	statuses  []string
	idleSince []any // per publish; nil when the event carried no idle_since
}

func (c *captureSink) Publish(_ context.Context, _, typ string, data any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.types = append(c.types, typ)
	if m, ok := data.(map[string]any); ok {
		if s, ok := m["status"].(string); ok {
			c.statuses = append(c.statuses, s)
		}
		c.idleSince = append(c.idleSince, m["idle_since"])
	}
}

func (c *captureSink) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.statuses...)
}

// waitStatuses waits until at least n statuses were published, and returns them.
func (c *captureSink) waitStatuses(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := c.snapshot(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("published %v, want %d statuses", c.snapshot(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// published is one message a recordingBus was asked to publish.
type published struct {
	tenant, typ string
	data        json.RawMessage
}

// recordingBus is an in-process bus that records every publish.
type recordingBus struct {
	*events.Local
	mu  sync.Mutex
	got []published
}

func newRecordingBus(t *testing.T) *recordingBus {
	b := &recordingBus{Local: events.NewLocal()}
	t.Cleanup(b.Close)
	return b
}

func (b *recordingBus) Publish(ctx context.Context, tenant, typ string, data any) {
	raw, _ := json.Marshal(data)
	b.mu.Lock()
	b.got = append(b.got, published{tenant, typ, raw})
	b.mu.Unlock()
	b.Local.Publish(ctx, tenant, typ, data)
}

func (b *recordingBus) of(typ string) []published {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []published
	for _, p := range b.got {
		if p.typ == typ {
			out = append(out, p)
		}
	}
	return out
}

// deliverData is an agent.deliver payload carrying m.
func deliverData(sip, kind string, m any, expires time.Time) json.RawMessage {
	raw, _ := json.Marshal(m)
	d := events.AgentDeliver{SIP: sip, Kind: kind, Msg: raw}
	if !expires.IsZero() {
		d.ExpiresMS = expires.UnixMilli()
	}
	b, _ := json.Marshal(d)
	return b
}

// fakeConn is a net.Conn that captures the frames written to it; reads end at
// once.
type fakeConn struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (f *fakeConn) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}
func (f *fakeConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (f *fakeConn) Close() error                     { return nil }
func (f *fakeConn) LocalAddr() net.Addr              { return nil }
func (f *fakeConn) RemoteAddr() net.Addr             { return nil }
func (f *fakeConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeConn) SetWriteDeadline(time.Time) error { return nil }

// readOnly adapts a Reader to the io.ReadWriter wsutil.ReadServerText wants.
type readOnly struct{ io.Reader }

func (readOnly) Write(p []byte) (int, error) { return len(p), nil }

// frames returns every frame written on f, raw.
func (f *fakeConn) frames() []json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := readOnly{bytes.NewReader(f.buf.Bytes())}
	var out []json.RawMessage
	for {
		data, err := wsutil.ReadServerText(r)
		if err != nil {
			return out
		}
		out = append(out, data)
	}
}

func (f *fakeConn) msgs() []wire.Msg {
	var out []wire.Msg
	for _, raw := range f.frames() {
		var m wire.Msg
		_ = json.Unmarshal(raw, &m)
		out = append(out, m)
	}
	return out
}

// waitFrames waits until f has at least n frames, and returns them.
func waitFrames(t *testing.T, f *fakeConn, n int) []wire.Msg {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := f.msgs(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d frames, want %d", len(f.msgs()), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitFrame waits until f has a frame of type typ for room rm.
func waitFrame(t *testing.T, f *fakeConn, typ, rm string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, m := range f.msgs() {
			if m.Type == typ && m.Room == rm {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s for %s in %+v", typ, rm, f.msgs())
		}
		time.Sleep(time.Millisecond)
	}
}

// env is a holder on an in-process store and bus (its Deliver wired), with
// a fresh tenant.
type env struct {
	t      *testing.T
	h      *Holder
	store  *presence.Store
	bus    *recordingBus
	sink   *captureSink
	tenant uuid.UUID
}

func newEnv(t *testing.T) *env {
	return newEnvOn(t, presence.NewMem(), fakeAvailability{true})
}

func newEnvOn(t *testing.T, store *presence.Store, avail AvailabilityResolver) *env {
	t.Helper()
	bus := newRecordingBus(t)
	sink := &captureSink{}
	h := New(Config{Presence: store, HolderID: testHolder, Events: sink, Bus: bus, Availability: avail})
	bus.On(events.TypeAgentDeliver, h.Deliver)
	return &env{t: t, h: h, store: store, bus: bus, sink: sink, tenant: uuid.New()}
}

func (e *env) ts() string { return e.tenant.String() }

func (e *env) status(sip string) string {
	return e.store.Status(context.Background(), e.ts(), sip)
}

// waitStatus polls the store until sip's derived status is want.
func (e *env) waitStatus(sip, want string) {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for e.status(sip) != want {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s status = %q, want %q", sip, e.status(sip), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// addSocket puts a fake presence socket for sip in the registry and writes
// its online fact, and returns what the holder writes on it.
func (e *env) addSocket(sip string) *fakeConn {
	f := &fakeConn{}
	e.addConn(sip, f)
	e.store.SetOnline(context.Background(), e.ts(), sip, testHolder)
	return f
}

// addConn makes nc the owning socket of sip.
func (e *env) addConn(sip string, nc net.Conn) *sock {
	c := &sock{Conn: NewConn(nc)}
	e.h.mu.Lock()
	e.h.owners[agentKey(e.ts(), sip)] = c
	e.h.mu.Unlock()
	return c
}

// owner is sip's owning socket on e's holder, nil when none.
func (e *env) owner(sip string) *sock {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.owners[agentKey(e.ts(), sip)]
}

// client is a presence socket the holder serves over a pipe: every message the
// holder sends on it is read in the background and kept.
type client struct {
	t    *testing.T
	cli  net.Conn
	done chan struct{} // Serve returned
	mu   sync.Mutex
	got  []wire.Msg
}

// open runs a presence socket for sip, as a register on /rtc does.
func (e *env) open(sip string, standby bool) *client {
	e.t.Helper()
	return e.openAs(sip, "", standby)
}

// openAs is open for a token naming user userID.
func (e *env) openAs(sip, userID string, standby bool) *client {
	e.t.Helper()
	srv, cli := net.Pipe()
	c := &client{t: e.t, cli: cli, done: make(chan struct{})}
	go func() { e.h.Serve(srv, e.tenant, sip, userID, standby); close(c.done) }()
	go func() {
		for {
			data, err := wsutil.ReadServerText(cli)
			if err != nil {
				return
			}
			var m wire.Msg
			if json.Unmarshal(data, &m) == nil {
				c.mu.Lock()
				c.got = append(c.got, m)
				c.mu.Unlock()
			}
		}
	}()
	e.t.Cleanup(func() { _ = cli.Close() })
	return c
}

func (c *client) msgs() []wire.Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wire.Msg(nil), c.got...)
}

func (c *client) count(typ string) int {
	n := 0
	for _, m := range c.msgs() {
		if m.Type == typ {
			n++
		}
	}
	return n
}

// waitN waits until c was sent n messages of type typ, and returns the last.
func (c *client) waitN(typ string, n int) wire.Msg {
	c.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var last wire.Msg
		k := 0
		for _, m := range c.msgs() {
			if m.Type == typ {
				k++
				last = m
			}
		}
		if k >= n {
			return last
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("%d %s messages in %+v, want %d", k, typ, c.msgs(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *client) wait(typ string) wire.Msg {
	c.t.Helper()
	return c.waitN(typ, 1)
}

// none fails if c is sent a message of type typ within d.
func (c *client) none(typ string, d time.Duration) {
	c.t.Helper()
	time.Sleep(d)
	if n := c.count(typ); n != 0 {
		c.t.Fatalf("got %d %s messages: %+v", n, typ, c.msgs())
	}
}

func (c *client) send(m wire.Msg) {
	c.t.Helper()
	b, _ := json.Marshal(m)
	if err := wsutil.WriteClientMessage(c.cli, ws.OpText, b); err != nil {
		c.t.Fatalf("send: %v", err)
	}
}

// close closes the client end and waits for Serve to return.
func (c *client) close() {
	c.t.Helper()
	_ = c.cli.Close()
	c.waitDone()
}

func (c *client) waitDone() {
	c.t.Helper()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		c.t.Fatal("presence socket handler did not exit")
	}
}

// testPresence is a presence store on a real Redis (TRING_TEST_REDIS or the dev
// default), skipping when none is reachable.
func testPresence(t *testing.T) *presence.Store {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	c, err := cache.New(addr, os.Getenv("TRING_TEST_REDIS_PASSWORD"))
	if err != nil || c == nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	return presence.New(c)
}

func TestRegisterSetsOnlineAndCloseClearsIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := e.open("alice", false)
	c.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)
	c.close()
	if got := e.status("alice"); got != presence.StatusOffline {
		t.Fatalf("status after close = %q, want offline", got)
	}
	if got := e.sink.snapshot(); got[len(got)-1] != presence.StatusOffline {
		t.Fatalf("published %v, want offline last", got)
	}
}

func TestSupersededSocketDoesNotClearOnline(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tab1 := e.open("alice", false)
	tab1.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)
	tab2 := e.open("alice", false)
	tab2.wait(wire.MsgReady)
	tab1.wait(wire.MsgSuperseded)
	tab1.close()
	if got := e.status("alice"); got != presence.StatusOnline {
		t.Fatalf("status after the superseded tab closed = %q, want online", got)
	}
	tab2.close()
	if got := e.status("alice"); got != presence.StatusOffline {
		t.Fatalf("status after the last tab closed = %q, want offline", got)
	}
}

// The old socket closes, and before its clear runs a new tab registers and
// sets online (same holder ID): the old socket's clear must not remove the
// new tab's online fact.
func TestOldSocketCloseKeepsNewTabOnline(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	gate, reached := make(chan struct{}), make(chan struct{})
	var once sync.Once // only the old socket's close waits
	e.h.onlineClearHook = func() { once.Do(func() { close(reached); <-gate }) }
	old := e.open("alice", false)
	old.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)
	_ = old.cli.Close()
	<-reached // the old socket has left the registry and is about to clear
	e.open("alice", false).wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)
	close(gate)
	old.waitDone()
	if got := e.status("alice"); got != presence.StatusOnline {
		t.Fatalf("after the old socket's close: status %q, want online", got)
	}
}

// gatedClear is a store whose ClearOnline, once armed, waits for release
// before it runs (as a slow Redis), closing entered as it starts.
type gatedClear struct {
	*presence.Store
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatedClear) ClearOnline(ctx context.Context, tenant, sip, holder string) error {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		select {
		case <-g.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return g.Store.ClearOnline(ctx, tenant, sip, holder)
}

// The closing socket has decided nobody owns the agent and its clear is in
// flight when a new tab registers: the new tab's online write must wait for
// that clear, so the clear (same holder ID) can never remove it.
func TestCloseDoesNotClearNewerSocket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	g := &gatedClear{Store: e.store, entered: make(chan struct{}), release: make(chan struct{})}
	e.h.store = g
	e.h.factTimeout = 10 * time.Second // only the release ends the clear
	old := e.open("alice", false)
	old.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)

	g.armed.Store(true)
	_ = old.cli.Close()
	<-g.entered // the old socket's clear is in flight, holding the online lock
	newer := e.open("alice", false)
	newer.none(wire.MsgReady, 30*time.Millisecond) // its online write waits for the clear
	close(g.release)
	newer.wait(wire.MsgReady)
	old.waitDone()
	if got := e.status("alice"); got != presence.StatusOnline {
		t.Fatalf("after the old socket's clear: status %q, want online (the newer socket's)", got)
	}
}

// Closing a superseded presence socket (the agent closes the older tab) must
// not mark the agent offline: the newer socket still owns their presence, and
// team routing reads this Redis status.
func TestSupersededSocketCloseKeepsAgentOnline(t *testing.T) {
	e := newEnvOn(t, testPresence(t), fakeAvailability{true})
	old := e.open("alice", false)
	old.wait(wire.MsgReady)
	newer := e.open("alice", false)
	old.wait(wire.MsgSuperseded)
	newer.wait(wire.MsgReady)

	old.close()
	if got := e.status("alice"); got != presence.StatusOnline {
		t.Fatalf("presence after closing the superseded socket = %q, want online", got)
	}
	for _, st := range e.sink.snapshot() {
		if st == presence.StatusOffline {
			t.Fatalf("published %v, want no offline", e.sink.snapshot())
		}
	}
	newer.close()
}

// If the newer socket closes first, the superseded one (kept open by an old
// SDK) owns nothing once it closes: closing it must still mark the agent
// offline, or they stay ghost-online in Redis and the console never hears
// `offline`.
func TestSupersededSocketCloseAfterNewerMarksOffline(t *testing.T) {
	e := newEnvOn(t, testPresence(t), fakeAvailability{true})
	old := e.open("alice", false)
	old.wait(wire.MsgReady)
	newer := e.open("alice", false)
	old.wait(wire.MsgSuperseded)
	newer.wait(wire.MsgReady)

	newer.close()
	n := len(e.sink.snapshot())
	old.close()

	if got := e.status("alice"); got != presence.StatusOffline {
		t.Fatalf("presence after both sockets closed = %q, want offline", got)
	}
	got := e.sink.snapshot()
	if len(got) == n || got[len(got)-1] != presence.StatusOffline {
		t.Fatalf("closing the last socket published %v, want offline", got[n:])
	}
}

// A reconnecting tab registers with standby:true: it is told superseded, the
// owner is left alone and the rings still go to the owner.
func TestStandbyRegisterDoesNotTakeRings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open("alice", false)
	a.wait(wire.MsgReady)
	b := e.open("alice", true)
	b.wait(wire.MsgSuperseded)
	a.none(wire.MsgSuperseded, 50*time.Millisecond)

	e.bus.Publish(context.Background(), e.ts(), events.TypeAgentDeliver,
		events.AgentDeliver{SIP: "alice", Kind: events.KindRing, Msg: mustJSON(wire.Msg{Type: wire.MsgIncoming, Room: "call"})})
	if inc := a.wait(wire.MsgIncoming); inc.Room != "call" {
		t.Fatalf("incoming room = %v, want call", inc.Room)
	}
	b.none(wire.MsgIncoming, 50*time.Millisecond)
	if b.count(wire.MsgReady) != 0 {
		t.Fatal("a standby behind a live owner was greeted")
	}
}

// The standby becomes the owner when the owner closes, is greeted, and gets
// the next ring.
func TestStandbyRegisterTakesOverWhenOwnerCloses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open("alice", false)
	a.wait(wire.MsgReady)
	b := e.open("alice", true)
	b.wait(wire.MsgSuperseded)

	a.close()
	b.wait(wire.MsgReady)
	if got := e.status("alice"); got != presence.StatusOnline {
		t.Fatalf("status after the standby took over = %q, want online", got)
	}

	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "call"}, time.Time{}))
	if inc := b.wait(wire.MsgIncoming); inc.Room != "call" {
		t.Fatalf("incoming room = %v, want call", inc.Room)
	}
}

// With nobody registered, standby:true registers as the owner.
func TestStandbyRegisterWithNoOwnerBecomesOwner(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := e.open("alice", true)
	b.wait(wire.MsgReady)

	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "call"}, time.Time{}))
	if inc := b.wait(wire.MsgIncoming); inc.Room != "call" {
		t.Fatalf("incoming room = %v, want call", inc.Room)
	}
}

// Without the flag a second register still takes the rings, as before.
func TestPlainRegisterStillSupersedes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open("alice", false)
	a.wait(wire.MsgReady)
	b := e.open("alice", false)
	b.wait(wire.MsgReady)
	a.wait(wire.MsgSuperseded)

	e.h.Deliver(e.ts(), deliverData("alice", events.KindRing, wire.Msg{Type: wire.MsgIncoming, Room: "call"}, time.Time{}))
	b.wait(wire.MsgIncoming)
	a.none(wire.MsgIncoming, 30*time.Millisecond)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// The status published at register is the shared facts': an agent on a call
// (or in wrap-up) on another gateway reconnects as that, not online.
func TestRegisterStatusComesFromFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(e *env)
		want string
	}{
		{"on call elsewhere", func(e *env) {
			e.store.SetOnCall(context.Background(), e.ts(), "alice", "gw-other")
		}, presence.StatusOnCall},
		{"wrap-up elsewhere", func(e *env) {
			e.store.SetWrapUp(context.Background(), e.ts(), "alice", uuid.NewString(), time.Now().Add(time.Minute), false, time.Minute)
		}, presence.StatusWrapUp},
		{"free", func(*env) {}, presence.StatusOnline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			tc.set(e)
			c := e.open("alice", false)
			c.wait(wire.MsgReady)
			got := e.sink.waitStatuses(t, 1)
			time.Sleep(20 * time.Millisecond) // nothing else is published on register
			got = e.sink.snapshot()
			if tc.want != presence.StatusOnline {
				if len(got) != 1 || got[0] != tc.want {
					t.Fatalf("register published %v, want [%s]", got, tc.want)
				}
				return
			}
			// Free: the greeting starts the idle clock (online), then the
			// register status (online).
			for _, st := range got {
				if st != presence.StatusOnline {
					t.Fatalf("register published %v, want only online", got)
				}
			}
		})
	}
}

// downStore is a store whose every call fails at once while down, as a
// Redis that refuses connections.
type downStore struct {
	*presence.Store
	down atomic.Bool
}

var errDown = errors.New("redis: connection refused")

func (d *downStore) SetOnline(ctx context.Context, tenant, sip, holder string) {
	if !d.down.Load() {
		d.Store.SetOnline(ctx, tenant, sip, holder)
	}
}

func (d *downStore) ClearOnline(ctx context.Context, tenant, sip, holder string) error {
	if d.down.Load() {
		return errDown
	}
	return d.Store.ClearOnline(ctx, tenant, sip, holder)
}

func (d *downStore) Status(ctx context.Context, tenant, sip string) string {
	if d.down.Load() {
		return presence.StatusOffline
	}
	return d.Store.Status(ctx, tenant, sip)
}

func (d *downStore) Available(ctx context.Context, tenant, sip string) bool {
	return !d.down.Load() && d.Store.Available(ctx, tenant, sip)
}

func (d *downStore) ResumeFor(ctx context.Context, tenant, sip string) (presence.Resume, bool) {
	if d.down.Load() {
		return presence.Resume{}, false
	}
	return d.Store.ResumeFor(ctx, tenant, sip)
}

func (d *downStore) WrapUpFor(ctx context.Context, tenant, sip string) (presence.WrapUpForm, bool) {
	if d.down.Load() {
		return presence.WrapUpForm{}, false
	}
	return d.Store.WrapUpFor(ctx, tenant, sip)
}

func (d *downStore) LookupAvailability(ctx context.Context, db presence.AvailabilityResolver, tenant, sip string) (bool, bool, error) {
	if d.down.Load() {
		return false, false, errDown
	}
	return d.Store.LookupAvailability(ctx, db, tenant, sip)
}

func (d *downStore) MarkFreed(ctx context.Context, tenant, sip string) time.Time {
	if d.down.Load() {
		return time.Time{}
	}
	return d.Store.MarkFreed(ctx, tenant, sip)
}

func (d *downStore) FreedAt(ctx context.Context, tenant, sip string) (time.Time, bool) {
	if d.down.Load() {
		return time.Time{}, false
	}
	return d.Store.FreedAt(ctx, tenant, sip)
}

// With the store down a register still gets ready at once, and the online
// fact is written by the first refresh once the store works again.
func TestRegisterWithStoreDown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	d := &downStore{Store: e.store}
	d.down.Store(true)
	e.h.store = d
	e.h.refresh = 20 * time.Millisecond

	start := time.Now()
	c := e.open("alice", false)
	c.wait(wire.MsgReady)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("ready took %v with the store down, want under 1s", took)
	}
	if e.store.IsOnline(context.Background(), e.ts(), "alice") {
		t.Fatal("online fact written while the store was down: the test proved nothing")
	}
	if got := e.sink.waitStatuses(t, 1); got[0] != presence.StatusOnline {
		t.Fatalf("register published %v with the facts unreadable, want online", got)
	}

	d.down.Store(false)
	e.waitStatus("alice", presence.StatusOnline)
}

// kickData is an agent.kick payload for sip.
func kickData(sip string) json.RawMessage { return mustJSON(events.AgentKick{SIP: sip}) }

// A kick travels on the bus to every holder: the one with the agent's sockets
// closes the owner and the standby, and the agent goes offline once. Another
// holder, another agent and another tenant's agent of that name are left alone.
func TestKickReachesTheHolder(t *testing.T) {
	t.Parallel()
	bus := newRecordingBus(t)
	store := presence.NewMem()
	tenant := uuid.New()
	newHolder := func(id string) *env {
		sink := &captureSink{}
		h := New(Config{Presence: store, HolderID: id, Events: sink, Bus: bus, Availability: fakeAvailability{true}})
		bus.On(events.TypeAgentKick, h.KickFromBus)
		return &env{t: t, h: h, store: store, bus: bus, sink: sink, tenant: tenant}
	}
	a, b := newHolder("gw-a"), newHolder("gw-b")
	owner := a.open("alice", false)
	owner.wait(wire.MsgReady)
	standby := a.open("alice", true)
	standby.wait(wire.MsgSuperseded)
	carol := a.open("carol", false)
	carol.wait(wire.MsgReady)
	bob := b.open("bob", false)
	bob.wait(wire.MsgReady)

	bus.Publish(context.Background(), uuid.NewString(), events.TypeAgentKick, events.AgentKick{SIP: "alice"}) // another tenant's alice
	bus.Publish(context.Background(), tenant.String(), events.TypeAgentKick, json.RawMessage(`{"sip":""}`))   // malformed
	bus.Publish(context.Background(), tenant.String(), events.TypeAgentKick, events.AgentKick{SIP: "alice"})
	owner.waitDone()
	standby.waitDone()
	if owner.count(wire.MsgReady) != 1 || standby.count(wire.MsgReady) != 0 {
		t.Fatal("a kicked agent's standby took over")
	}
	a.waitStatus("alice", presence.StatusOffline)
	time.Sleep(30 * time.Millisecond) // a second offline would come from the standby's close
	offline := 0
	for _, st := range a.sink.snapshot() {
		if st == presence.StatusOffline {
			offline++
		}
	}
	if offline != 1 {
		t.Fatalf("published %v, want offline once", a.sink.snapshot())
	}
	for _, st := range b.sink.snapshot() {
		if st != presence.StatusOnline {
			t.Fatalf("the other holder published %v, want only bob online", b.sink.snapshot())
		}
	}
	for _, c := range []*client{carol, bob} {
		select {
		case <-c.done:
			t.Fatal("a kick for alice closed another agent's socket")
		default:
		}
	}
	if a.status("carol") != presence.StatusOnline || b.status("bob") != presence.StatusOnline {
		t.Fatal("a kick for alice took another agent offline")
	}
}

// stuckConn is a socket whose reads and writes block until it is closed, as
// a peer that stopped reading.
type stuckConn struct {
	fakeConn
	once   sync.Once
	closed chan struct{}
}

func (s *stuckConn) Write([]byte) (int, error) { <-s.closed; return 0, net.ErrClosed }
func (s *stuckConn) Read([]byte) (int, error)  { <-s.closed; return 0, io.EOF }
func (s *stuckConn) Close() error              { s.once.Do(func() { close(s.closed) }); return nil }

// A kick closes a socket that stopped reading, its delivery queue full and its
// writer stuck: the close does not wait behind the queue.
func TestKickClosesAStalledSocket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sc := &stuckConn{closed: make(chan struct{})}
	done := make(chan struct{})
	go func() { e.h.Serve(sc, e.tenant, "alice", "", false); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for e.owner("alice") == nil {
		if time.Now().After(deadline) {
			t.Fatal("alice never registered")
		}
		time.Sleep(time.Millisecond)
	}
	for range outboxSize + 5 {
		e.h.Deliver(e.ts(), deliverData("alice", events.KindCancel, wire.Msg{Type: wire.MsgCancelRing, Room: "r"}, time.Time{}))
	}
	e.h.KickFromBus(e.ts(), kickData("alice"))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a kicked socket that stopped reading stayed open")
	}
}

// slowCloseConn is a socket whose Close blocks until release (a TLS close
// stuck writing its alert to a peer that stopped reading); reads block until
// then, writes succeed.
type slowCloseConn struct {
	fakeConn
	release chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (s *slowCloseConn) Write(p []byte) (int, error) { return len(p), nil }
func (s *slowCloseConn) Read([]byte) (int, error)    { <-s.closed; return 0, io.EOF }
func (s *slowCloseConn) Close() error {
	<-s.release
	s.once.Do(func() { close(s.closed) })
	return nil
}

// A kick closes the owner, the socket that gets rung, without waiting on a
// standby whose close blocks.
func TestKickClosesTheOwnerFirst(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.open("alice", false)
	owner.wait(wire.MsgReady)
	sc := &slowCloseConn{release: make(chan struct{}), closed: make(chan struct{})}
	standbyDone := make(chan struct{})
	go func() { e.h.Serve(sc, e.tenant, "alice", "", true); close(standbyDone) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.h.mu.Lock()
		n := len(e.h.standbys[agentKey(e.ts(), "alice")])
		e.h.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the standby never registered")
		}
		time.Sleep(time.Millisecond)
	}
	e.h.KickFromBus(e.ts(), kickData("alice"))
	owner.waitDone()
	close(sc.release)
	select {
	case <-standbyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the standby stayed open after the kick")
	}
}

// Close closes every socket, each agent goes offline, and a later register
// is refused.
func TestCloseClosesEverySocket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open("alice", false)
	a.wait(wire.MsgReady)
	sb := e.open("alice", true)
	sb.wait(wire.MsgSuperseded)
	b := e.open("bob", false)
	b.wait(wire.MsgReady)

	e.h.Close()
	a.waitDone()
	sb.waitDone()
	b.waitDone()
	e.waitStatus("alice", presence.StatusOffline)
	e.waitStatus("bob", presence.StatusOffline)

	late := e.open("carol", false)
	late.waitDone()
	if late.count(wire.MsgReady) != 0 || e.status("carol") != presence.StatusOffline {
		t.Fatal("a socket registered after Close")
	}
}

// A decline read from the socket goes on the bus, for whichever gateway
// rings the agent; one without a room does not.
func TestDeclineIsPublishedOnTheBus(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := e.open("alice", false)
	c.wait(wire.MsgReady)
	c.send(wire.Msg{Type: wire.MsgDecline})
	c.send(wire.Msg{Type: wire.MsgDecline, Room: "call-d"})
	deadline := time.Now().Add(2 * time.Second)
	for len(e.bus.of(events.TypeAgentDecline)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no decline published")
		}
		time.Sleep(time.Millisecond)
	}
	got := e.bus.of(events.TypeAgentDecline)
	want := mustJSON(events.AgentDecline{SIP: "alice", Room: "call-d"})
	if len(got) != 1 || got[0].tenant != e.ts() || string(got[0].data) != string(want) {
		t.Fatalf("declines published %+v, want one for call-d", got)
	}
}

// stalledSet is a store whose next SetOnline, once armed, blocks until
// release or its context ends (a stalled Redis honours the deadline),
// closing entered as it starts.
type stalledSet struct {
	*presence.Store
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *stalledSet) SetOnline(ctx context.Context, tenant, sip, holder string) {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return
		}
	}
	s.Store.SetOnline(ctx, tenant, sip, holder)
}

// An owner's refresh write stuck in a stalled store holds no lock a register
// needs: the agent's new tab (same online lock stripe) is told ready while the
// old tab's refresh is still blocked.
func TestStalledRefreshDoesNotDelayRegister(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	st := &stalledSet{Store: e.store, entered: make(chan struct{}), release: make(chan struct{})}
	defer close(st.release)
	e.h.store = st
	e.h.factTimeout = 10 * time.Second // only the release ends the stalled write
	e.h.refresh = 10 * time.Millisecond
	old := e.open("alice", false)
	old.wait(wire.MsgReady)

	st.armed.Store(true)
	select {
	case <-st.entered: // the old owner's refresh is in its write
	case <-time.After(2 * time.Second):
		t.Fatal("the owner's refresh never wrote")
	}
	newer := e.open("alice", false)
	deadline := time.Now().Add(time.Second)
	for newer.count(wire.MsgReady) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a new tab's register waited on the old tab's stalled refresh")
		}
		time.Sleep(time.Millisecond)
	}
	old.wait(wire.MsgSuperseded)
}
