package signaling

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/inq"
	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

// missedSpy is a call log that records missed calls, failing the first fail
// attempts as a database outage would.
type missedSpy struct {
	CallLog // only Missed is called
	mu      sync.Mutex
	fail    int
	got     []room.MissedCall
}

func (m *missedSpy) Missed(_ context.Context, c room.MissedCall) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail > 0 {
		m.fail--
		return false, errors.New("database down")
	}
	m.got = append(m.got, c)
	return true, nil
}

func (m *missedSpy) calls() []room.MissedCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]room.MissedCall(nil), m.got...)
}

var (
	missedTenant = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	missedHook   = uuid.MustParse("22222222-2222-2222-2222-222222222222")
)

// oneDID knows a single number; any other is unknown, as flowstore reports it.
type oneDID struct{ did string }

func (o oneDID) ResolveDID(_ context.Context, did string) (uuid.UUID, string, error) {
	if did != o.did {
		return uuid.Nil, "", fmt.Errorf("resolve DID %s: %w", did, pgx.ErrNoRows)
	}
	return missedTenant, "flow-1", nil
}

type hookFlows struct{}

func (hookFlows) Load(context.Context, string, string) (*ivr.Flow, error) {
	return &ivr.Flow{EntryNode: "s", Nodes: []ivr.Node{{ID: "s", Type: ivr.NodeStart}}, EndWebhookID: missedHook.String()}, nil
}
func (hookFlows) FlowName(context.Context, string, string) (string, error) { return "f", nil }

func missedServer(t *testing.T, q *inq.Queue, log CallLog) *Server {
	t.Helper()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Calls: log, Flows: hookFlows{},
		Inbound: &Inbound{Queue: q, Gateway: "gw1", Target: "10.0.0.5:5090", Max: 4}})
	s.AttachPstn(&pullPlug{refused: make(chan string, 4)}, oneDID{did: "+918000000001"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunMissed(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return s
}

func waitMissed(t *testing.T, q *inq.Queue, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, m, _ := q.Depth(context.Background()); m == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("missed list never reached %d", want)
}

func missCall(t *testing.T, q *inq.Queue, c inq.Call, ended time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := q.Enqueue(ctx, c); err != nil {
		t.Fatal(err)
	}
	if missed, err := q.Hangup(ctx, c.ID, ended); err != nil || !missed {
		t.Fatalf("Hangup = %v %v, want missed", missed, err)
	}
}

// A missed call from the queue gets a record with the caller, the number, the
// times it rang and its flow's webhook, and leaves the queue.
func TestMissedCallIsRecorded(t *testing.T) {
	q := pullQueue(t)
	spy := &missedSpy{}
	parked := time.UnixMilli(1_700_000_000_000)
	ended := parked.Add(9 * time.Second)
	missCall(t, q, inq.Call{ID: "fs-uuid-1", DID: "+918000000001", From: "+919000000001", ParkedAt: parked}, ended)
	missedServer(t, q, spy)
	deadline := time.Now().Add(5 * time.Second)
	for len(spy.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	got := spy.calls()
	want := room.MissedCall{Tenant: missedTenant, LegID: "fs-uuid-1", From: "+919000000001", To: "+918000000001",
		Source: "phone", StartedAt: parked, EndedAt: ended, EndWebhook: missedHook}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("recorded %+v, want one %+v", got, want)
	}
	waitMissed(t, q, 0)
	if m, ok, _ := q.PullMissed(context.Background(), "other", 100*time.Millisecond); ok {
		t.Fatalf("recorded call still on the missed list: %+v", m)
	}
}

// A call the database refused is tried again, not lost.
func TestMissedCallRetriedAfterFailure(t *testing.T) {
	q := pullQueue(t)
	spy := &missedSpy{fail: 1}
	now := time.Now()
	missCall(t, q, inq.Call{ID: "fs-uuid-1", DID: "+918000000001", From: "+919000000001", ParkedAt: now}, now)
	missedServer(t, q, spy)
	deadline := time.Now().Add(10 * time.Second)
	for len(spy.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := spy.calls(); len(got) != 1 {
		t.Fatalf("recorded %d times after one failure, want 1", len(got))
	}
}

// A call to a number that is not ours is dropped, so it cannot block the list.
func TestMissedUnknownNumberIsDropped(t *testing.T) {
	q := pullQueue(t)
	spy := &missedSpy{}
	now := time.Now()
	missCall(t, q, inq.Call{ID: "fs-uuid-x", DID: "+910000000000", ParkedAt: now}, now)
	missCall(t, q, inq.Call{ID: "fs-uuid-1", DID: "+918000000001", ParkedAt: now}, now)
	missedServer(t, q, spy)
	waitMissed(t, q, 0)
	deadline := time.Now().Add(5 * time.Second)
	for len(spy.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := spy.calls(); len(got) != 1 || got[0].LegID != "fs-uuid-1" {
		t.Fatalf("recorded %+v, want only fs-uuid-1", got)
	}
}

// A gateway that is full or stopping still records missed calls: they need no
// call slot.
func TestMissedRecordedWhileDrainingAndFull(t *testing.T) {
	q := pullQueue(t)
	spy := &missedSpy{}
	s := missedServer(t, q, spy)
	s.draining.Store(true)
	s.mu.Lock()
	for _, r := range []room.RoomID{"r1", "r2", "r3", "r4"} {
		s.pstnCalls[r] = room.CallID(r)
	}
	s.mu.Unlock()
	now := time.Now()
	missCall(t, q, inq.Call{ID: "fs-uuid-1", DID: "+918000000001", ParkedAt: now}, now)
	deadline := time.Now().Add(5 * time.Second)
	for len(spy.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := spy.calls(); len(got) != 1 {
		t.Fatalf("recorded %d, want 1 while draining and full", len(got))
	}
}

// A caller who hangs up just as this gateway takes the call makes the answer
// fail. The call has left the queue by then, so the gateway records it as
// missed itself.
func TestAnswerFailureRecordsMissedCall(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	spy := &missedSpy{}
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Calls: spy, Flows: hookFlows{},
		Inbound: &Inbound{Queue: q, Gateway: "gw1", Target: "10.0.0.5:5090", Max: 4, InviteWait: time.Minute}})
	plug := &pullPlug{refused: make(chan string, 4)} // its Answer always fails
	s.AttachPstn(plug, oneDID{did: "+918000000001"})
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { s.RunInbound(rctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	q.Enqueue(ctx, inq.Call{ID: "fs-uuid-1", DID: "+918000000001", From: "+919000000001", ParkedAt: time.Now()})
	if _, ok, _ := q.NextBridge(ctx, 5*time.Second); !ok {
		t.Fatal("no bridge request")
	}
	before := time.Now()
	plug.inbound(room.InboundCall{CallID: "sip-1", From: "+919000000001", To: "+918000000001", Pulled: "fs-uuid-1"})
	deadline := time.Now().Add(5 * time.Second)
	for len(spy.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	got := spy.calls()
	if len(got) != 1 {
		t.Fatalf("recorded %d missed calls, want 1", len(got))
	}
	m := got[0]
	if m.Tenant != missedTenant || m.LegID != "fs-uuid-1" || m.From != "+919000000001" || m.To != "+918000000001" || m.EndWebhook != missedHook {
		t.Fatalf("recorded %+v", m)
	}
	if m.StartedAt.Before(before) || m.EndedAt.Before(m.StartedAt) {
		t.Fatalf("times %v to %v, want from the INVITE to now", m.StartedAt, m.EndedAt)
	}
	// The hangup event that follows finds the call gone: no second record.
	if missed, _ := q.Hangup(ctx, "fs-uuid-1", time.Now()); missed {
		t.Fatal("the same call also became a queue missed call")
	}
}
