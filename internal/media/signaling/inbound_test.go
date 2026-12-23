package signaling

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/inq"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

// pullPlug is a phone plug that records how calls were turned away.
type pullPlug struct {
	inbound func(room.InboundCall)
	refused chan string // "reject:<id>" or "retry:<id>"
}

func (p *pullPlug) OnInbound(fn func(room.InboundCall)) { p.inbound = fn }
func (p *pullPlug) Answer(room.CallID) (*room.Leg, error) {
	return nil, errors.New("not answered in these tests")
}
func (p *pullPlug) Reject(id room.CallID) error      { p.refused <- "reject:" + string(id); return nil }
func (p *pullPlug) RejectRetry(id room.CallID) error { p.refused <- "retry:" + string(id); return nil }
func (p *pullPlug) Hangup(room.CallID) error         { return nil }

type noFlowDIDs struct{}

func (noFlowDIDs) ResolveDID(context.Context, string) (uuid.UUID, string, error) {
	return uuid.Nil, "", errors.New("no such number")
}

func pullQueue(t *testing.T) *inq.Queue {
	t.Helper()
	return inq.New(testRedis(t))
}

// testRedis returns a client on the signaling tests' Redis DB (13), flushed
// before and after the test. Tests sharing it must not run in parallel with
// each other.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		t.Skip("TRING_TEST_REDIS not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("TRING_TEST_REDIS_PASSWORD"), DB: 13})
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	rdb.FlushDB(ctx)
	t.Cleanup(func() { rdb.FlushDB(ctx); rdb.Close() })
	return rdb
}

func parkedCall(id string) inq.Call {
	return inq.Call{ID: id, DID: "+918000000001", From: "+919000000001", ParkedAt: time.Now()}
}

func pullServer(t *testing.T, q *inq.Queue, wait time.Duration) (*Server, *pullPlug) {
	t.Helper()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Inbound: &Inbound{Queue: q, Gateway: "gw1", Target: "10.0.0.5:5090", Max: 4, InviteWait: wait}})
	plug := &pullPlug{refused: make(chan string, 4)}
	s.AttachPstn(plug, noFlowDIDs{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunInbound(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return s, plug
}

func nextRefusal(t *testing.T, p *pullPlug) string {
	t.Helper()
	select {
	case r := <-p.refused:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("call not refused")
		return ""
	}
}

// The gateway pulls a queued call, asks for it to be bridged here, and admits
// its INVITE, which takes it out of the queue; an INVITE for a call it didn't
// pull is refused as retryable, so FreeSWITCH parks it for its real gateway.
func TestPullAdmitsOnlyWhatItPulled(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	_, plug := pullServer(t, q, time.Minute)
	if _, err := q.Enqueue(ctx, parkedCall("fs-uuid-1")); err != nil {
		t.Fatal(err)
	}
	b, ok, err := q.NextBridge(ctx, 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("no bridge request: %v", err)
	}
	if b != (inq.Bridge{Call: "fs-uuid-1", Gateway: "gw1", Target: "10.0.0.5:5090"}) {
		t.Fatalf("bridge = %+v", b)
	}

	plug.inbound(room.InboundCall{CallID: "sip-x", To: "+918000000002", Pulled: "someone-else"})
	if got := nextRefusal(t, plug); got != "retry:sip-x" {
		t.Fatalf("foreign pulled call: %s, want retry", got)
	}

	// Admitted (then refused for the unknown number, a plain reject): the
	// call has left the queue for good.
	plug.inbound(room.InboundCall{CallID: "sip-1", To: "+918000000001", Pulled: "fs-uuid-1"})
	if got := nextRefusal(t, plug); got != "reject:sip-1" {
		t.Fatalf("pulled call: %s, want admitted (then rejected for its DID)", got)
	}
	if ok, _ := q.Requeue(ctx, "gw1", "fs-uuid-1"); ok {
		t.Fatal("admitted call was still in flight")
	}
}

// A pulled call whose INVITE never comes goes back to the front of the queue.
func TestPulledCallWithoutInviteIsRequeued(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	s, _ := pullServer(t, q, 200*time.Millisecond)
	q.Enqueue(ctx, parkedCall("fs-uuid-1"))
	if _, ok, _ := q.NextBridge(ctx, 5*time.Second); !ok {
		t.Fatal("no bridge request")
	}
	// The same gateway pulls it again once requeued: a second bridge request.
	if b, ok, _ := q.NextBridge(ctx, 5*time.Second); !ok || b.Call != "fs-uuid-1" {
		t.Fatalf("requeued call not pulled again: %+v %v", b, ok)
	}
	_ = s
}

// A gateway at its phone-call capacity leaves calls in the queue for one with
// room, and pulls again when a slot frees.
func TestFullGatewayDoesNotPull(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	s, _ := pullServer(t, q, time.Minute)
	s.portCalls.Add(4) // Max is 4: four phone calls in progress
	q.Enqueue(ctx, parkedCall("fs-uuid-1"))
	if b, ok, _ := q.NextBridge(ctx, 3*time.Second); ok {
		t.Fatalf("full gateway pulled %+v", b)
	}
	if s.CanTakeCall() {
		t.Fatal("CanTakeCall = true at capacity")
	}
	s.portCalls.Add(-1)
	if b, ok, _ := q.NextBridge(ctx, 5*time.Second); !ok || b.Call != "fs-uuid-1" {
		t.Fatalf("call not pulled once a slot freed: %+v %v", b, ok)
	}
}

// A pull blocks for up to pullWait, so the gateway can fill while it waits. A
// call that lands in that pull goes back to the front of the queue instead of
// being bridged to a gateway with no port for it.
func TestGatewayFilledDuringPullGivesCallBack(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	s, _ := pullServer(t, q, time.Minute)
	waitPullBlocked(t)
	s.portCalls.Add(4) // Max is 4: four phone calls in progress
	q.Enqueue(ctx, parkedCall("fs-uuid-1"))
	if b, ok, _ := q.NextBridge(ctx, 3*time.Second); ok {
		t.Fatalf("gateway that filled during its pull bridged %+v", b)
	}
	// Given back, not lost: it is pulled once a slot frees.
	s.portCalls.Add(-1)
	if b, ok, _ := q.NextBridge(ctx, 5*time.Second); !ok || b.Call != "fs-uuid-1" {
		t.Fatalf("call not pulled once a slot freed: %+v %v", b, ok)
	}
}

// waitPullBlocked returns once a connection on the test Redis is blocked in
// the queue's pull, so the test acts while the gateway's pull is in flight.
func waitPullBlocked(t *testing.T) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: os.Getenv("TRING_TEST_REDIS"), Password: os.Getenv("TRING_TEST_REDIS_PASSWORD"), DB: 13})
	defer rdb.Close()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		list, err := rdb.ClientList(context.Background()).Result()
		if err != nil {
			t.Fatalf("client list: %v", err)
		}
		if strings.Contains(list, "cmd=blmove") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the gateway's pull never blocked on the queue")
}

// A caller who hangs up after the gateway pulled the call, before its INVITE
// came, is a missed call: an INVITE arriving late is refused, so the gateway
// never starts a second record for it.
func TestLateInviteAfterHangupIsRefused(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	_, plug := pullServer(t, q, time.Minute)
	q.Enqueue(ctx, parkedCall("fs-uuid-1"))
	if _, ok, _ := q.NextBridge(ctx, 5*time.Second); !ok {
		t.Fatal("no bridge request")
	}
	if missed, err := q.Hangup(ctx, "fs-uuid-1", time.Now()); err != nil || !missed {
		t.Fatalf("Hangup = %v %v, want missed", missed, err)
	}
	plug.inbound(room.InboundCall{CallID: "sip-1", To: "+918000000001", Pulled: "fs-uuid-1"})
	if got := nextRefusal(t, plug); got != "retry:sip-1" {
		t.Fatalf("late INVITE: %s, want refused", got)
	}
}

// A call FreeSWITCH bridges straight here (no X-Tring-Call: an older
// FreeSWITCH image during an upgrade) is still taken.
func TestDirectCallStillAdmitted(t *testing.T) {
	q := pullQueue(t)
	_, plug := pullServer(t, q, time.Minute)
	plug.inbound(room.InboundCall{CallID: "sip-1", To: "+918000000001"})
	if got := nextRefusal(t, plug); got != "reject:sip-1" {
		t.Fatalf("direct call: %s, want admitted (then rejected for its DID)", got)
	}
}

// A draining gateway takes no calls, even when the drain begins while it is
// already waiting on the queue; a pulled call arriving while it drains is
// refused as retryable.
func TestDrainingGatewayDoesNotPull(t *testing.T) {
	q := pullQueue(t)
	ctx := context.Background()
	s, plug := pullServer(t, q, time.Minute)
	time.Sleep(200 * time.Millisecond) // the pull loop is now blocked in its first pull
	s.draining.Store(true)
	q.Enqueue(ctx, parkedCall("fs-uuid-1"))
	if b, ok, _ := q.NextBridge(ctx, 3*time.Second); ok {
		t.Fatalf("draining gateway pulled %+v", b)
	}
	// The call the blocked pull took went back to the queue for another gateway.
	if c, ok, err := q.Pull(ctx, "gw2", 3*time.Second); err != nil || !ok || c.ID != "fs-uuid-1" {
		t.Fatalf("call not back in the queue: %+v %v %v", c, ok, err)
	}
	plug.inbound(room.InboundCall{CallID: "sip-1", To: "+918000000001", Pulled: "fs-uuid-1"})
	if got := nextRefusal(t, plug); got != "retry:sip-1" {
		t.Fatalf("draining: %s, want retry", got)
	}
}

// ReserveCall shares the phone limit with calls in progress and inbound
// pulls on their way, frees a slot on release (once, however often release
// is called), and refuses while draining.
func TestReserveCallSharesThePhoneLimit(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Inbound: &Inbound{Max: 4}})
	s.portCalls.Add(1) // one call in progress
	s.pulled.mu.Lock()
	s.pulled.pending = map[string]*time.Timer{"pulled-1": nil} // one pull on its way
	s.pulled.mu.Unlock()

	r1, ok1 := s.ReserveCall("/control/call")
	r2, ok2 := s.ReserveCall("/control/call")
	if !ok1 || !ok2 {
		t.Fatalf("reservations with two of four slots used: %v %v", ok1, ok2)
	}
	if _, ok := s.ReserveCall("/control/call"); ok {
		t.Fatal("reserved a fifth slot of four")
	}
	if s.inboundSlot() || s.CanTakeCall() {
		t.Fatal("inbound pull allowed with every slot reserved")
	}
	r1()
	r1() // idempotent: frees one slot, not two
	r3, ok := s.ReserveCall("/control/call")
	if !ok {
		t.Fatal("no slot after a release")
	}
	if _, ok := s.ReserveCall("/control/call"); ok {
		t.Fatal("a second release of the same reservation freed another slot")
	}
	r2()
	r3()
	s.draining.Store(true)
	if _, ok := s.ReserveCall("/control/call"); ok {
		t.Fatal("reserved while draining")
	}

	free := New(Config{SFU: sf}) // no inbound queue: no phone limit known
	for range 10 {
		if _, ok := free.ReserveCall("/control/connect"); !ok {
			t.Fatal("no limit configured, yet a reservation was refused")
		}
	}
}
