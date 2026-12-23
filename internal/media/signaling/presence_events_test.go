package signaling

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock"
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

// A presence socket that reconnects mid-call (network blip, token refresh)
// must not advertise the agent as available: team routing reads this Redis
// status, so "online" here rings a busy agent, and the dashboard keeps the
// published "online" until the call ends. The holder reads that from the
// on-call fact the leg wrote, not from the gateway's own legs.
func TestPresenceReconnectDuringCallStaysOnCall(t *testing.T) {
	pres := testPresence(t)
	ctx := context.Background()
	tenant := uuid.NewString() // a UUID: the holder serves the socket under it
	sink := &captureSink{}
	s := &Server{
		cfg:       Config{Presence: pres, Events: sink, Availability: fakeAvailability{true}},
		agentLegs: map[room.ParticipantID]agentLeg{},
		log:       slog.Default(),
		holder:    agentsock.New(agentsock.Config{Presence: pres, Events: sink, Availability: fakeAvailability{true}}),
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
