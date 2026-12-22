package signaling

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/media/ivrdrive"
)

type fakeAvailability struct{ available bool }

func (f fakeAvailability) AgentAvailable(context.Context, uuid.UUID, string) (bool, error) {
	return f.available, nil
}

// gatedAvailability holds the on-connect lookup until release is closed, so a
// test can act inside the window between registration and the lookup landing.
type gatedAvailability struct {
	release   chan struct{}
	available bool
	called    chan struct{} // when set (buffered), signalled as each lookup starts waiting
}

func (g gatedAvailability) AgentAvailable(ctx context.Context, _ uuid.UUID, _ string) (bool, error) {
	if g.called != nil {
		select {
		case g.called <- struct{}{}:
		default:
		}
	}
	select {
	case <-g.release:
		return g.available, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// An agent the backend already marked Away is told so on connect; an available
// agent gets no message (the SDK assumes available).
func TestSendAvailabilityOnConnect(t *testing.T) {
	tenant := uuid.NewString()
	for _, available := range []bool{false, true} {
		serverConn, clientConn := net.Pipe()
		c := &conn{Conn: serverConn}
		s := &Server{
			cfg:    Config{Availability: fakeAvailability{available}},
			agents: map[string]map[string]*conn{tenant: {"alice": c}},
			log:    slog.Default(),
		}
		go func() {
			s.sendAvailability(c, tenant, "alice")
			_ = serverConn.Close()
		}()
		_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if available {
			if _, err := clientConn.Read(make([]byte, 1)); err == nil {
				t.Fatal("available agent was sent a message")
			}
			continue
		}
		m := readMsg(t, clientConn)
		if m.Type != msgAvailability || m.Available == nil || *m.Available {
			t.Fatalf("got %+v, want availability=false", m)
		}
	}
}

// A backend toggle reaches the agent's presence socket, false included.
func TestPushAvailability(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	s := &Server{agents: map[string]map[string]*conn{"t1": {"alice": {Conn: serverConn}}}, log: slog.Default()}

	go s.PushAvailability("t1", "alice", false)
	if m := readMsg(t, clientConn); m.Type != msgAvailability || m.Available == nil || *m.Available {
		t.Fatalf("got %+v, want availability=false", m)
	}
	go s.PushAvailability("t1", "alice", true)
	if m := readMsg(t, clientConn); m.Available == nil || !*m.Available {
		t.Fatalf("got %+v, want availability=true", m)
	}
	s.PushAvailability("t1", "bob", false) // not connected here: no-op
}

// An agent the backend marked Away stays connected but is never a ring
// candidate — for ring-all (the live socket registry) and a direct-agent target
// alike — and becomes one again once marked available.
func TestRingCandidatesSkipAway(t *testing.T) {
	s := newHandoffServer(t)
	ctx := context.Background()
	s.agents["t"] = map[string]*conn{"alice": {}, "bob": {}}
	for _, sip := range []string{"alice", "bob"} {
		markOnline(s, "t", sip)
	}
	s.cfg.Presence.SetAvailability(ctx, "t", "bob", false)

	ringAll, _, cleanup := s.Prepare(ctx, "t/ring-all", ivrdrive.Target{}, true, nil, "", "")
	defer cleanup()
	if got := ringAll(ctx); len(got) != 1 || got[0] != "alice" {
		t.Fatalf("ring-all candidates = %v, want [alice]", got)
	}
	direct, _, cleanup2 := s.Prepare(ctx, "t/direct", ivrdrive.Target{AgentSIP: "bob"}, false, func(context.Context) []string { return []string{"bob"} }, "", "")
	defer cleanup2()
	if got := direct(ctx); len(got) != 0 {
		t.Fatalf("direct candidates for an Away agent = %v, want none", got)
	}

	s.cfg.Presence.SetAvailability(ctx, "t", "bob", true)
	if got := direct(ctx); len(got) != 1 || got[0] != "bob" {
		t.Fatalf("direct candidates after available = %v, want [bob]", got)
	}
}

// connectAgent runs alice's presence socket on s and reads past `ready`. The
// returned client end is closed at cleanup, which ends the handler.
func connectAgent(t *testing.T, s *Server, tenant string) net.Conn {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	go s.handleAgentPresence(&conn{Conn: serverConn}, tenant, "alice", false)
	t.Cleanup(func() { _ = clientConn.Close() })
	if m := readMsg(t, clientConn); m.Type != msgReady {
		t.Fatalf("first message = %+v, want ready", m)
	}
	return clientConn
}

func ringAllCandidates(t *testing.T, s *Server, tenant string) []string {
	t.Helper()
	cands, _, cleanup := s.Prepare(context.Background(), tenant+"/r-"+uuid.NewString(), ivrdrive.Target{}, true, nil, "", "")
	defer cleanup()
	return cands(context.Background())
}

func waitCandidates(t *testing.T, s *Server, tenant string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(ringAllCandidates(t, s, tenant)) != want {
		if time.Now().After(deadline) {
			t.Fatalf("ring-all candidates = %v, want %d", ringAllCandidates(t, s, tenant), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Between registering and the availability lookup landing, a just-connected
// agent is not ringable; once the lookup says available, they are.
func TestConnectNotRingableUntilLookup(t *testing.T) {
	tenant := uuid.NewString()
	gate := gatedAvailability{release: make(chan struct{}), available: true}
	s := newHandoffServer(t)
	s.cfg.Availability = gate
	connectAgent(t, s, tenant)

	if got := ringAllCandidates(t, s, tenant); len(got) != 0 {
		t.Fatalf("candidates before the lookup = %v, want none", got)
	}
	close(gate.release)
	waitCandidates(t, s, tenant, 1)
}

// A gateway with no way to read the flag from the database (its database
// connect failed) still honours a cached flag, but never takes a missing one
// as available: an Away agent would be rung once their cached flag expired.
// The agent is told nothing on connect (the SDK shows them Online).
func TestConnectRingableWithoutResolver(t *testing.T) {
	ctx := context.Background()
	for _, cached := range []bool{true, false} {
		tenant := uuid.NewString()
		s := newHandoffServer(t)
		s.cfg.Availability = nil
		if cached {
			s.cfg.Presence.SetAvailability(ctx, tenant, "alice", true)
		}
		client := connectAgent(t, s, tenant)
		waitOnline(t, s, tenant, "alice")
		_ = client.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := client.Read(make([]byte, 1)); err == nil {
			t.Fatalf("cached=%v: the agent was sent a message after ready", cached)
		}
		if !cached {
			if got := ringAllCandidates(t, s, tenant); len(got) != 0 {
				t.Fatalf("nothing cached, no resolver: candidates = %v, want none", got)
			}
			continue
		}
		waitCandidates(t, s, tenant, 1)
	}
}

// A push that lands while the on-connect lookup is in flight is newer than what
// the lookup read, so the stale lookup result neither overwrites the Away state
// nor sends the agent a second, contradicting message.
func TestPushDuringLookupWins(t *testing.T) {
	for _, pushed := range []bool{false, true} {
		tenant := uuid.NewString()
		gate := gatedAvailability{release: make(chan struct{}), available: !pushed, called: make(chan struct{}, 1)}
		s := newHandoffServer(t)
		s.cfg.Availability = gate
		client := connectAgent(t, s, tenant)
		<-gate.called // the on-connect lookup missed the cache and waits on the database

		// The api writes the cached flag before it pushes.
		s.cfg.Presence.SetAvailability(context.Background(), tenant, "alice", pushed)
		go s.PushAvailability(tenant, "alice", pushed)
		if m := readMsg(t, client); m.Type != msgAvailability || m.Available == nil || *m.Available != pushed {
			t.Fatalf("push message = %+v, want availability=%v", m, pushed)
		}
		close(gate.release)

		_ = client.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := client.Read(make([]byte, 1)); err == nil {
			t.Fatal("stale lookup sent a message after the push")
		}
		want := 0
		if pushed {
			want = 1
		}
		time.Sleep(20 * time.Millisecond) // let the lookup goroutine finish
		if got := ringAllCandidates(t, s, tenant); len(got) != want {
			t.Fatalf("pushed available=%v: candidates = %v, want %d", pushed, got, want)
		}
	}
}
