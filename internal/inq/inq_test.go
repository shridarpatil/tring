package inq

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// testQueue is a queue in Redis DB 15, emptied first: the keys are fixed, so
// the tests keep off the DB other packages use. The freeswitch and signaling
// tests that use the queue take DBs 14 and 13, so the three can run in parallel.
func testQueue(t *testing.T) (*Queue, *redis.Client) {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		t.Skip("TRING_TEST_REDIS not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("TRING_TEST_REDIS_PASSWORD"), DB: 15})
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	if err := rdb.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rdb.FlushDB(ctx); rdb.Close() })
	return New(rdb), rdb
}

var parked = time.UnixMilli(1_700_000_000_000)

func call(id string) Call {
	return Call{ID: id, DID: "+91800" + id, From: "+91900" + id, Source: "whatsapp", ParkedAt: parked}
}

func enqueue(t *testing.T, q *Queue, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := q.Enqueue(context.Background(), call(id)); err != nil {
			t.Fatal(err)
		}
	}
}

func pull(t *testing.T, q *Queue, gw string) (Call, bool) {
	t.Helper()
	c, ok, err := q.Pull(context.Background(), gw, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return c, ok
}

func pullMissed(t *testing.T, q *Queue, gw string) (Missed, bool) {
	t.Helper()
	m, ok, err := q.PullMissed(context.Background(), gw, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return m, ok
}

// noKeys fails if the queue left anything in Redis.
func noKeys(t *testing.T, rdb *redis.Client) {
	t.Helper()
	keys, err := rdb.Keys(context.Background(), prefix+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("keys left behind: %v", keys)
	}
}

func sweepAll(t *testing.T, q *Queue, live func(string) bool) {
	t.Helper()
	if _, _, err := q.Sweep(context.Background(), live); err != nil {
		t.Fatal(err)
	}
}

func depth(t *testing.T, q *Queue) (int64, int64) {
	t.Helper()
	w, m, err := q.Depth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return w, m
}

func TestFIFOAndOnce(t *testing.T) {
	q, _ := testQueue(t)
	enqueue(t, q, "c1", "c2", "c1") // c1 parks again: no duplicate
	if w, _ := depth(t, q); w != 2 {
		t.Fatalf("waiting = %d, want 2", w)
	}
	if c, ok := pull(t, q, "a"); !ok || c != call("c1") {
		t.Fatalf("first pull = %+v %v, want %+v", c, ok, call("c1"))
	}
	if c, ok := pull(t, q, "b"); !ok || c.ID != "c2" {
		t.Fatalf("second pull = %q %v, want c2", c.ID, ok)
	}
	if _, ok := pull(t, q, "a"); ok {
		t.Fatal("pulled from an empty queue")
	}
}

// A caller who hangs up while waiting is never handed to a gateway: the call
// moves to the missed list with what is needed to write its record.
func TestHangupWhileWaitingBecomesMissed(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	ended := parked.Add(7 * time.Second)
	if missed, err := q.Hangup(ctx, "c1", ended); err != nil || !missed {
		t.Fatalf("Hangup = %v %v, want missed", missed, err)
	}
	if _, ok := pull(t, q, "a"); ok {
		t.Fatal("pulled a call that hung up")
	}
	m, ok := pullMissed(t, q, "a")
	if !ok || m.Call != call("c1") || !m.EndedAt.Equal(ended) {
		t.Fatalf("missed = %+v %v, want c1 ended %v", m, ok, ended)
	}
	if err := q.AckMissed(ctx, "a", "c1"); err != nil {
		t.Fatal(err)
	}
	if w, m := depth(t, q); w != 0 || m != 0 {
		t.Fatalf("depth = %d %d, want empty", w, m)
	}
	if missed, _ := q.Hangup(ctx, "c1", ended); missed {
		t.Fatal("a second hangup event made a second missed call")
	}
}

// A gateway that pulled the call but has not yet received its INVITE has no
// record of it: a hangup then is still a missed call, and that gateway must
// refuse the INVITE if it arrives late.
func TestHangupAfterPullBeforeDoneBecomesMissed(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	pull(t, q, "a")
	if missed, err := q.Hangup(ctx, "c1", parked.Add(time.Second)); err != nil || !missed {
		t.Fatalf("Hangup = %v %v, want missed", missed, err)
	}
	if ok, _ := q.Done(ctx, "a", "c1"); ok {
		t.Fatal("Done on a hung-up call = true")
	}
	if n, _ := rdb.LLen(ctx, inflightKey("a")).Result(); n != 0 {
		t.Fatalf("in-flight entry survived the hangup: %d", n)
	}
	if _, m := depth(t, q); m != 1 {
		t.Fatalf("missed = %d, want 1", m)
	}
}

// Once a gateway took the call it owns the record: the hangup that ends an
// answered call must not also make a missed one.
func TestHangupAfterDoneIsNotMissed(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	pull(t, q, "a")
	if ok, _ := q.Done(ctx, "a", "c1"); !ok {
		t.Fatal("Done = false for the gateway holding it")
	}
	if missed, _ := q.Hangup(ctx, "c1", parked.Add(time.Minute)); missed {
		t.Fatal("an answered call became a missed call")
	}
	if _, m := depth(t, q); m != 0 {
		t.Fatalf("missed = %d, want 0", m)
	}
}

// A pulled call whose INVITE never came goes back to the front; one that did
// is gone for good, and a stale gateway can't take a requeued call.
func TestRequeueAndDone(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1", "c2")
	pull(t, q, "a") // c1
	if ok, _ := q.Requeue(ctx, "a", "c1"); !ok {
		t.Fatal("requeue = false")
	}
	if ok, _ := q.Done(ctx, "a", "c1"); ok {
		t.Fatal("gateway a took a call it gave back")
	}
	if c, _ := pull(t, q, "b"); c.ID != "c1" {
		t.Fatalf("after requeue, next = %q, want c1 (front)", c.ID)
	}
	if ok, _ := q.Done(ctx, "b", "c1"); !ok {
		t.Fatal("Done = false for the gateway holding it")
	}
	if ok, _ := q.Requeue(ctx, "b", "c1"); ok {
		t.Fatal("requeued a call already taken")
	}
	if ok, _ := q.Enqueue(ctx, call("c1")); !ok {
		t.Fatal("a finished call's ID could not be queued again")
	}
}

// A pull is a move then a claim. If the claim never ran (a Redis error between
// the two), the call sits in the gateway's list unclaimed: the sweeper puts it
// back at the front even though that gateway is alive.
func TestSweepRequeuesUnclaimedPull(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1", "c2")
	if err := rdb.LMove(ctx, waitingKey, inflightKey("a"), "LEFT", "RIGHT").Err(); err != nil {
		t.Fatal(err)
	}
	requeued, _, err := q.Sweep(ctx, func(string) bool { return true })
	if err != nil || requeued != 1 {
		t.Fatalf("Sweep = %d %v, want 1 requeued", requeued, err)
	}
	if c, ok := pull(t, q, "b"); !ok || c.ID != "c1" {
		t.Fatalf("next = %q %v, want c1 at the front", c.ID, ok)
	}
}

// The sweeper returns a dead gateway's calls to the front, oldest first, and
// drops entries whose marker expired.
func TestSweep(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1", "c2", "c3", "c4")
	pull(t, q, "dead")
	pull(t, q, "dead")
	pull(t, q, "alive") // c3
	rdb.Del(ctx, markKey("c4"))
	requeued, dropped, err := q.Sweep(ctx, func(gw string) bool { return gw == "alive" })
	if err != nil {
		t.Fatal(err)
	}
	if requeued != 2 || dropped != 1 {
		t.Fatalf("requeued %d dropped %d, want 2 and 1", requeued, dropped)
	}
	for _, want := range []string{"c1", "c2"} {
		if c, _ := pull(t, q, "alive"); c.ID != want {
			t.Fatalf("next = %q, want %q", c.ID, want)
		}
	}
	if _, ok := pull(t, q, "alive"); ok {
		t.Fatal("queue not empty after the swept calls")
	}
	if ok, _ := q.Done(ctx, "alive", "c3"); !ok {
		t.Fatal("the sweep disturbed a live gateway's claimed call")
	}
}

// A gateway that died while writing a missed call's record leaves it in its
// own list: the sweeper gives it to the next gateway.
func TestSweepReturnsDeadGatewaysMissed(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	q.Hangup(ctx, "c1", parked.Add(time.Second))
	if _, ok := pullMissed(t, q, "dead"); !ok {
		t.Fatal("no missed call to pull")
	}
	if _, ok := pullMissed(t, q, "alive"); ok {
		t.Fatal("a missed call was handed out twice")
	}
	if _, _, err := q.Sweep(ctx, func(gw string) bool { return gw == "alive" }); err != nil {
		t.Fatal(err)
	}
	if m, ok := pullMissed(t, q, "alive"); !ok || m.ID != "c1" {
		t.Fatalf("after the sweep, missed = %q %v, want c1", m.ID, ok)
	}
}

// A missed call waits a day for a gateway, not forever.
func TestMissedExpires(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	q.Hangup(ctx, "c1", parked)
	ttl, err := rdb.TTL(ctx, missedKey("c1")).Result()
	if err != nil || ttl <= 23*time.Hour || ttl > 24*time.Hour {
		t.Fatalf("missed TTL = %v %v, want within the last hour of 24h", ttl, err)
	}
	rdb.Del(ctx, missedKey("c1"))
	if _, ok := pullMissed(t, q, "a"); ok {
		t.Fatal("pulled a missed call whose details expired")
	}
	if _, m := depth(t, q); m != 0 {
		t.Fatalf("expired missed entry left behind: %d", m)
	}
}

func TestBridgeRequests(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	want := Bridge{Call: "c1", Gateway: "g1", Target: "10.0.0.5:5090"}
	if err := q.RequestBridge(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := q.NextBridge(ctx, time.Second)
	if err != nil || !ok || got != want {
		t.Fatalf("NextBridge = %+v %v %v", got, ok, err)
	}
	if _, ok, _ := q.NextBridge(ctx, 50*time.Millisecond); ok {
		t.Fatal("a second bridge request appeared")
	}
}

// A bridge request crosses versions in a rolling deploy: add fields, never
// rename or drop them.
func TestBridgeContractFrozen(t *testing.T) {
	b, _ := json.Marshal(Bridge{Call: "c", Gateway: "g", Target: "t"})
	if got, want := string(b), `{"call":"c","gateway":"g","target":"t"}`; got != want {
		t.Fatalf("bridge = %s, want %s (contract drift)", got, want)
	}
}

// The caller hangs up in the instant a gateway is pulling: the ID has moved to
// the gateway's list but the claim has not run. The call is missed once, the
// gateway gets nothing, and no entry is left behind.
func TestHangupDuringPullIsMissedOnce(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	if err := rdb.LMove(ctx, waitingKey, inflightKey("a"), "LEFT", "RIGHT").Err(); err != nil {
		t.Fatal(err)
	}
	if missed, err := q.Hangup(ctx, "c1", parked.Add(time.Second)); err != nil || !missed {
		t.Fatalf("Hangup = %v %v, want missed", missed, err)
	}
	// The claim half of the pull now runs and must find nothing to take.
	if err := claimScript.Run(ctx, rdb, []string{markKey("c1"), inflightKey("a")}, "c1", "a").Err(); !isNil(err) {
		t.Fatalf("claim after hangup = %v, want nothing", err)
	}
	if n, _ := rdb.LLen(ctx, inflightKey("a")).Result(); n != 0 {
		t.Fatalf("in-flight entry left behind: %d", n)
	}
	if ok, _ := q.Done(ctx, "a", "c1"); ok {
		t.Fatal("Done on a hung-up call = true")
	}
	if w, m := depth(t, q); w != 0 || m != 1 {
		t.Fatalf("depth = %d waiting %d missed, want 0 and 1", w, m)
	}
}

// Whatever way a call leaves the queue, nothing of it stays in Redis.
func TestNoKeysLeftBehind(t *testing.T) {
	ctx := context.Background()
	alive := func(gw string) bool { return gw == "a" }
	later := parked.Add(time.Second)
	cases := map[string]func(t *testing.T, q *Queue, rdb *redis.Client){
		"answered": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1")
			pull(t, q, "a")
			q.RequestBridge(ctx, Bridge{Call: "c1", Gateway: "a", Target: "127.0.0.1:5090"})
			q.NextBridge(ctx, time.Second)
			q.Done(ctx, "a", "c1")
			q.Hangup(ctx, "c1", later) // the call's normal end, long after
		},
		"missed while waiting": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1")
			q.Hangup(ctx, "c1", later)
			pullMissed(t, q, "a")
			q.AckMissed(ctx, "a", "c1")
		},
		"missed after a pull, late requeue": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1")
			pull(t, q, "a")
			q.Hangup(ctx, "c1", later)
			q.Requeue(ctx, "a", "c1") // the gateway's timer fires afterwards
			pullMissed(t, q, "a")
			q.AckMissed(ctx, "a", "c1")
		},
		"hangup in the middle of a pull": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1")
			rdb.LMove(ctx, waitingKey, inflightKey("a"), "LEFT", "RIGHT")
			q.Hangup(ctx, "c1", later)
			sweepAll(t, q, alive) // the claim never ran: the sweeper clears the ID
			pullMissed(t, q, "a")
			q.AckMissed(ctx, "a", "c1")
		},
		"requeued then answered elsewhere": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1")
			pull(t, q, "dead")
			sweepAll(t, q, alive)
			pull(t, q, "a")
			q.Done(ctx, "a", "c1")
		},
		"missed record failed once": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1")
			q.Hangup(ctx, "c1", later)
			pullMissed(t, q, "a")
			q.RequeueMissed(ctx, "a", "c1")
			pullMissed(t, q, "a")
			q.AckMissed(ctx, "a", "c1")
		},
		"hangup never seen, marker expired": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1", "c2")
			pull(t, q, "a") // c1, never arrives
			rdb.Del(ctx, markKey("c1"), markKey("c2"))
			sweepAll(t, q, alive)
		},
		"missed never recorded, details expired": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1", "c2")
			q.Hangup(ctx, "c1", later)
			q.Hangup(ctx, "c2", later)
			pullMissed(t, q, "a") // c1 stuck with a live gateway
			rdb.Del(ctx, missedKey("c1"), missedKey("c2"))
			sweepAll(t, q, alive)
		},
		"gateway died holding a call and a missed call": func(t *testing.T, q *Queue, rdb *redis.Client) {
			enqueue(t, q, "c1", "c2")
			q.Hangup(ctx, "c2", later)
			pull(t, q, "dead")
			pullMissed(t, q, "dead")
			sweepAll(t, q, alive)
			pull(t, q, "a")
			q.Done(ctx, "a", "c1")
			pullMissed(t, q, "a")
			q.AckMissed(ctx, "a", "c2")
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			q, rdb := testQueue(t)
			run(t, q, rdb)
			noKeys(t, rdb)
		})
	}
}

// Bridge requests nobody reads (the api is down) do not pile up for ever, and
// one read late is not acted on once its gateway no longer holds the call.
func TestBridgeRequestsExpireAndHolds(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	enqueue(t, q, "c1")
	pull(t, q, "a")
	q.RequestBridge(ctx, Bridge{Call: "c1", Gateway: "a", Target: "127.0.0.1:5090"})
	if ttl, _ := rdb.TTL(ctx, bridgeKey).Result(); ttl <= 0 || ttl > bridgeTTL {
		t.Fatalf("bridge list TTL = %v, want within %v", ttl, bridgeTTL)
	}
	if ok, _ := q.Holds(ctx, "a", "c1"); !ok {
		t.Fatal("Holds = false for the gateway that pulled the call")
	}
	if ok, _ := q.Holds(ctx, "b", "c1"); ok {
		t.Fatal("Holds = true for another gateway")
	}
	q.Requeue(ctx, "a", "c1")
	if ok, _ := q.Holds(ctx, "a", "c1"); ok {
		t.Fatal("Holds = true after the gateway gave the call back")
	}
	pull(t, q, "b")
	q.Done(ctx, "b", "c1")
	if ok, _ := q.Holds(ctx, "b", "c1"); ok {
		t.Fatal("Holds = true for a call already taken")
	}
}

// Many gateways pulling at once never get the same call: every queued call
// goes to exactly one of them, and only that one can take it.
func TestConcurrentPullsNeverShareACall(t *testing.T) {
	q, rdb := testQueue(t)
	ctx := context.Background()
	const calls, gateways = 200, 8
	for i := range calls {
		enqueue(t, q, "c"+strconv.Itoa(i))
	}
	type got struct{ gw, call string }
	out := make(chan got, calls*2)
	var wg sync.WaitGroup
	for g := range gateways {
		gw := "gw" + strconv.Itoa(g)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, ok, err := q.Pull(ctx, gw, 200*time.Millisecond)
				if err != nil {
					t.Error(err)
					return
				}
				if !ok {
					return // queue drained
				}
				out <- got{gw, c.ID}
			}
		}()
	}
	wg.Wait()
	close(out)
	owner := map[string]string{}
	for g := range out {
		if prev, dup := owner[g.call]; dup {
			t.Fatalf("call %s pulled by both %s and %s", g.call, prev, g.gw)
		}
		owner[g.call] = g.gw
	}
	if len(owner) != calls {
		t.Fatalf("%d calls pulled, want %d", len(owner), calls)
	}
	// Only the gateway that pulled a call can take it; every other is refused.
	for call, gw := range owner {
		for g := range gateways {
			other := "gw" + strconv.Itoa(g)
			if other == gw {
				continue
			}
			if ok, _ := q.Done(ctx, other, call); ok {
				t.Fatalf("%s took call %s that %s pulled", other, call, gw)
			}
		}
		if ok, _ := q.Done(ctx, gw, call); !ok {
			t.Fatalf("%s could not take its own call %s", gw, call)
		}
	}
	noKeys(t, rdb)
}
