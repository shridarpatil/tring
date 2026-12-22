package signaling

import (
	"context"
	"log/slog"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/presence"
)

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

// testLeg gives sip a call leg on s in a fresh room, as answering a ring does.
func testLeg(t *testing.T, s *Server, rooms *room.Manager, tenant, sip string) *room.Participant {
	t.Helper()
	p, err := rooms.Join(room.RoomID(tenant+"/call-"+uuid.NewString()), sip)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	s.holdAgentLeg(p, tenant, sip, nil, "")
	return p
}

func TestAgentLegPublishesPresence(t *testing.T) {
	sink := &captureSink{}
	s := &Server{
		cfg:       Config{Events: sink},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
	}
	rooms := room.NewManager(room.Options{})
	p := testLeg(t, s, rooms, "tenant-1", "alice")
	s.releaseAgentLeg(p.ID())

	if len(sink.types) != 2 {
		t.Fatalf("got %d publishes, want 2: %+v", len(sink.types), sink.types)
	}
	for _, ty := range sink.types {
		if ty != events.TypeAgentPresence {
			t.Fatalf("unexpected type %q", ty)
		}
	}
	if sink.statuses[0] != "on_call" || sink.statuses[1] != "online" {
		t.Fatalf("statuses = %+v, want [on_call online]", sink.statuses)
	}
}

// The longest_wait ring strategy orders agents by presence.FreedAt, so the
// moment an agent's last call leg ends must be stamped — and only then, not
// while a transfer overlap still holds a second leg.
func TestAgentLegEndMarksFreed(t *testing.T) {
	pres := testPresence(t)
	ctx := context.Background()
	tenant := "test-" + uuid.NewString()
	sink := &captureSink{}

	s := &Server{
		cfg:       Config{Presence: pres, Events: sink},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
	}
	rooms := room.NewManager(room.Options{})
	p1 := testLeg(t, s, rooms, tenant, "alice")
	p2 := testLeg(t, s, rooms, tenant, "alice") // transfer overlap: two legs
	s.releaseAgentLeg(p1.ID())
	if _, ok := pres.FreedAt(ctx, tenant, "alice"); ok {
		t.Fatal("freed-at stamped while the agent still holds a call leg")
	}

	before := time.Now()
	s.releaseAgentLeg(p2.ID())
	got, ok := pres.FreedAt(ctx, tenant, "alice")
	if !ok {
		t.Fatal("freed-at not stamped when the agent's last call ended")
	}
	if got.Before(before) {
		t.Fatalf("freed-at %v predates the call ending (%v)", got, before)
	}
	// The dashboard's idle timer starts from the online event's idle_since.
	last := sink.idleSince[len(sink.idleSince)-1]
	if ts, ok := last.(time.Time); !ok || !ts.Equal(got) {
		t.Fatalf("online event idle_since = %v, want %v", last, got)
	}
}

// Back from Away, the gateway republishes the agent as online with the idle
// clock the api restarted (it stamps MarkFreed before it pushes), read back
// from the store. The gateway stamps nothing itself, so a repeated
// "available" does not reset the clock.
func TestBecomingAvailableMarksFreed(t *testing.T) {
	pres := presence.NewMem()
	ctx := context.Background()
	tenant := "test-" + uuid.NewString()
	sink := &captureSink{}
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	c := &conn{Conn: serverConn}
	s := &Server{
		cfg:       Config{Presence: pres, Events: sink},
		agents:    map[string]map[string]*conn{tenant: {"alice": c}},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
	}
	pres.SetOnline(ctx, tenant, "alice", "gw")

	go s.PushAvailability(tenant, "alice", false)
	readMsg(t, clientConn)
	if _, ok := pres.FreedAt(ctx, tenant, "alice"); ok {
		t.Fatal("going Away stamped freed-at")
	}

	first := pres.MarkFreed(ctx, tenant, "alice") // the api, Away -> available
	go s.PushAvailability(tenant, "alice", true)
	readMsg(t, clientConn)
	waitPublished := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			sink.mu.Lock()
			got := len(sink.idleSince)
			sink.mu.Unlock()
			if got >= n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d events published, want %d", got, n)
			}
		}
	}
	waitPublished(1)
	sink.mu.Lock()
	last := sink.idleSince[len(sink.idleSince)-1]
	sink.mu.Unlock()
	if ts, ok := last.(time.Time); !ok || !ts.Equal(first) {
		t.Fatalf("published idle_since = %v, want %v", last, first)
	}

	go s.PushAvailability(tenant, "alice", true) // already available
	readMsg(t, clientConn)
	waitPublished(2)
	if again, _ := pres.FreedAt(ctx, tenant, "alice"); !again.Equal(first) {
		t.Fatalf("repeated available reset freed-at: %v -> %v", first, again)
	}
}

// A presence socket that reconnects mid-call (network blip, token refresh)
// must not advertise the agent as available: team routing reads this Redis
// status, so "online" here rings a busy agent, and the dashboard keeps the
// published "online" until the call ends.
func TestPresenceReconnectDuringCallStaysOnCall(t *testing.T) {
	pres := testPresence(t)
	ctx := context.Background()
	tenant := "test-" + uuid.NewString()
	sink := &captureSink{}
	s := &Server{
		cfg:       Config{Presence: pres, Events: sink, Availability: fakeAvailability{true}},
		agents:    map[string]map[string]*conn{},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
	}
	testLeg(t, s, room.NewManager(room.Options{}), tenant, "alice") // call leg up before the presence socket returns
	sink.mu.Lock()
	sink.statuses = nil
	sink.mu.Unlock()
	connectAgent(t, s, tenant)

	// The connect publishes once it has written presence; wait for that.
	var published []string
	for deadline := time.Now().Add(2 * time.Second); len(published) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("reconnect published no presence")
		}
		time.Sleep(5 * time.Millisecond)
		sink.mu.Lock()
		published = append([]string(nil), sink.statuses...)
		sink.mu.Unlock()
	}
	if published[0] != presence.StatusOnCall {
		t.Fatalf("reconnect published %v, want on_call", published)
	}
	if got := pres.Status(ctx, tenant, "alice"); got != presence.StatusOnCall {
		t.Fatalf("presence after reconnect = %q, want on_call", got)
	}
}

// Closing a superseded presence socket (the agent closes the older tab) must
// not mark the agent offline: the newer socket still owns their presence, and
// team routing reads this Redis status.
func TestSupersededSocketCloseKeepsAgentOnline(t *testing.T) {
	pres := testPresence(t)
	ctx := context.Background()
	tenant := "test-" + uuid.NewString()
	sink := &captureSink{}
	s := &Server{
		cfg:       Config{Presence: pres, Events: sink, Availability: fakeAvailability{true}},
		agents:    map[string]map[string]*conn{},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
	}
	open := func() (net.Conn, chan struct{}) {
		srv, cli := net.Pipe()
		done := make(chan struct{})
		go func() { s.handleAgentPresence(&conn{Conn: srv}, tenant, "alice", false); close(done) }()
		t.Cleanup(func() { _ = cli.Close() })
		return cli, done
	}
	old, oldDone := open()
	if m := readMsg(t, old); m.Type != msgReady {
		t.Fatalf("first message = %+v, want ready", m)
	}
	newer, _ := open()
	for m := readMsg(t, old); m.Type != msgSuperseded; m = readMsg(t, old) {
	}
	if m := readMsg(t, newer); m.Type != msgReady {
		t.Fatalf("newer first message = %+v, want ready", m)
	}
	go func() { // keep the newer socket's writes from blocking the pipe
		for {
			if _, err := wsutil.ReadServerText(newer); err != nil {
				return
			}
		}
	}()

	_ = old.Close()
	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatal("old presence handler did not exit")
	}
	if got := pres.Status(ctx, tenant, "alice"); got != presence.StatusOnline {
		t.Fatalf("presence after closing the superseded socket = %q, want online", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, st := range sink.statuses {
		if st == presence.StatusOffline {
			t.Fatalf("published %v, want no offline", sink.statuses)
		}
	}
}

// If the newer socket closes first, the superseded one (kept open by an old
// SDK) owns nothing: closing it must still mark the agent offline, or they stay
// ghost-online in Redis and the console never hears `offline`.
func TestSupersededSocketCloseAfterNewerMarksOffline(t *testing.T) {
	pres := testPresence(t)
	ctx := context.Background()
	tenant := "test-" + uuid.NewString()
	sink := &captureSink{}
	s := &Server{
		cfg:       Config{Presence: pres, Events: sink, Availability: fakeAvailability{true}},
		agents:    map[string]map[string]*conn{},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
	}
	open := func() (net.Conn, chan struct{}) {
		srv, cli := net.Pipe()
		done := make(chan struct{})
		go func() { s.handleAgentPresence(&conn{Conn: srv}, tenant, "alice", false); close(done) }()
		t.Cleanup(func() { _ = cli.Close() })
		return cli, done
	}
	wait := func(done chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("presence handler did not exit")
		}
	}
	old, oldDone := open()
	if m := readMsg(t, old); m.Type != msgReady {
		t.Fatalf("first message = %+v, want ready", m)
	}
	newer, newerDone := open()
	for m := readMsg(t, old); m.Type != msgSuperseded; m = readMsg(t, old) {
	}
	if m := readMsg(t, newer); m.Type != msgReady {
		t.Fatalf("newer first message = %+v, want ready", m)
	}
	go func() { // drain the newer socket so its writes can't block the pipe
		for {
			if _, err := wsutil.ReadServerText(newer); err != nil {
				return
			}
		}
	}()

	_ = newer.Close()
	wait(newerDone)
	sink.mu.Lock()
	sink.statuses = nil
	sink.mu.Unlock()
	_ = old.Close()
	wait(oldDone)

	if got := pres.Status(ctx, tenant, "alice"); got != presence.StatusOffline {
		t.Fatalf("presence after both sockets closed = %q, want offline", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if n := len(sink.statuses); n == 0 || sink.statuses[n-1] != presence.StatusOffline {
		t.Fatalf("closing the last socket published %v, want offline", sink.statuses)
	}
}
