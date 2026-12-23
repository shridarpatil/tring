package ctlq

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/gwbeat"
)

func TestExpiredJobDropped(t *testing.T) {
	rdb := testRedis(t)
	pushJob(t, rdb, Job{ID: "old", Path: "/control/connect", Token: "tok", Body: json.RawMessage(`{}`), Expires: redisNowMs(t, rdb) - 1000})
	h, called := never(t)
	serve(t, rdb, "gw-a", h, yes)
	time.Sleep(500 * time.Millisecond)
	if called.Load() != 0 {
		t.Fatal("an expired job ran")
	}
	if n, _ := rdb.LLen(context.Background(), CallsKey).Result(); n != 0 {
		t.Fatalf("the expired job was never pulled")
	}
	if n, _ := rdb.Exists(context.Background(), replyKey("old")).Result(); n != 0 {
		t.Fatal("an expired job got a reply")
	}
}

func TestBadJobDropped(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	rdb.RPush(ctx, CallsKey, "not json")
	pushJob(t, rdb, Job{Path: "/control/call", Expires: redisNowMs(t, rdb) + 5000}) // no ID: nowhere to reply
	pushJob(t, rdb, Job{ID: "good", Path: "/control/call", Body: json.RawMessage(`{}`), Expires: redisNowMs(t, rdb) + 5000})
	serve(t, rdb, "gw-a", answer(http.StatusAccepted, `{}`), yes)
	res, err := rdb.BLPop(ctx, 3*time.Second, replyKey("good")).Result()
	if err != nil {
		t.Fatalf("no reply to the valid job: %v", err)
	}
	var rep Reply
	if err := json.Unmarshal([]byte(res[1]), &rep); err != nil || rep.Status != http.StatusAccepted {
		t.Fatalf("reply = %q (%v)", res[1], err)
	}
}

func TestBadPathReplies400(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	h, called := never(t)
	serve(t, rdb, "gw-a", h, yes)
	rep, err := NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/%zz", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusBadRequest {
		t.Fatalf("reply = %+v, %v; want 400", rep, err)
	}
	if called.Load() != 0 {
		t.Fatal("handler ran for a path that does not parse")
	}
}

func TestHandlerPanicReplies500(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	var n atomic.Int32
	serve(t, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			panic("boom")
		}
	}), yes)
	c := NewClient(rdb)
	rep, err := c.Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusInternalServerError {
		t.Fatalf("reply = %+v, %v; want 500", rep, err)
	}
	rep, err = c.Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusOK {
		t.Fatalf("after a panic: reply = %+v, %v; want 200", rep, err)
	}
}

// countErrors counts log records at Error level.
type countErrors struct{ n atomic.Int32 }

func (c *countErrors) Enabled(context.Context, slog.Level) bool { return true }
func (c *countErrors) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		c.n.Add(1)
	}
	return nil
}
func (c *countErrors) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *countErrors) WithGroup(string) slog.Handler      { return c }

// No Redis needed: the client points at a port nothing listens on.
func TestServeSurvivesRedisError(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: freeAddr(t)})
	defer rdb.Close()
	counter := &countErrors{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Serve(ctx, rdb, "gw-a", answer(200, ""), func() (func(), bool) { return func() {}, true }, nil, slog.New(counter))
		close(done)
	}()
	time.Sleep(2500 * time.Millisecond)
	n := counter.n.Load()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after its context ended")
	}
	if n < 1 || n >= 5 {
		t.Fatalf("logged %d errors in 2.5s, want 1..4 (no spinning)", n)
	}
}

func TestServeWaitsForRunningJob(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Serve(ctx, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusCreated)
		}), func() (func(), bool) { return func() {}, true }, nil, quietLog())
		close(done)
	}()
	type result struct {
		rep Reply
		err error
	}
	res := make(chan result, 1)
	go func() {
		rep, err := NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
		res <- result{rep, err}
	}()
	<-started
	cancel()
	select {
	case <-done:
		close(release)
		t.Fatal("Serve returned while a job was still running")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after the job finished")
	}
	r := <-res
	if r.err != nil || r.rep.Status != http.StatusCreated {
		t.Fatalf("reply = %+v, %v; want 201", r.rep, r.err)
	}
}

// freeAddr returns a local address with nothing listening on it.
func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// A job with less than minLeft to go is dropped unrun: it would dial just as
// the api gives up.
func TestJobNearDeadlineDropped(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	pushJob(t, rdb, Job{ID: "late", Path: "/control/call", Body: json.RawMessage(`{}`), Expires: redisNowMs(t, rdb) + 900})
	h, called := never(t)
	serve(t, rdb, "gw-a", h, yes)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if n, _ := rdb.LLen(ctx, CallsKey).Result(); n == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // still before its deadline
	if called.Load() != 0 {
		t.Fatal("a job with under minLeft to go ran")
	}
	if n, _ := rdb.Exists(ctx, replyKey("late")).Result(); n != 0 {
		t.Fatal("a dropped job got a reply")
	}
}

// The recorder takes the final status, not an informational one.
func TestInformationalStatusIgnored(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	serve(t, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusCreated)
	}), yes)
	rep, err := NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusCreated {
		t.Fatalf("reply = %+v, %v; want 201", rep, err)
	}
}

// With a slot hook allowing K jobs at once and more queued, the gateway runs
// at most K together and leaves the rest for a gateway with room.
func TestReservationCapsPulls(t *testing.T) {
	rdb := testRedis(t)
	const k, n = 2, 5
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	var mu sync.Mutex
	held, running, peak := 0, 0, 0
	take := func() (func(), bool) {
		mu.Lock()
		defer mu.Unlock()
		if held >= k {
			return nil, false
		}
		held++
		return func() { mu.Lock(); held--; mu.Unlock() }, true
	}
	started, release := make(chan struct{}, n), make(chan struct{})
	serveWith(t, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		started <- struct{}{}
		<-release
		mu.Lock()
		running--
		mu.Unlock()
	}), take, nil)
	defer close(release)

	results := make(chan Reply, n)
	c := NewClient(rdb)
	for range n {
		go func() {
			rep, _ := c.Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
			results <- rep
		}()
	}
	for range k {
		<-started
	}
	select {
	case <-started:
		t.Fatalf("gateway ran more than %d jobs at once", k)
	case <-time.After(200 * time.Millisecond):
	}
	var tookB atomic.Int32
	serve(t, rdb, "gw-b", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tookB.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}), yes)
	for range n - k {
		if rep := <-results; rep.Status != http.StatusAccepted {
			t.Fatalf("reply = %+v, want 202 from the gateway with room", rep)
		}
	}
	if tookB.Load() != n-k {
		t.Fatalf("second gateway ran %d, want %d", tookB.Load(), n-k)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > k {
		t.Fatalf("peak = %d, want at most %d", peak, k)
	}
}

// A drain that begins while the shared pop is blocked: the job the pop then
// hands over goes back for another gateway, unrun, instead of being refused.
func TestDrainDuringPopHandsJobOn(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	var openA atomic.Bool
	openA.Store(true)
	var checks atomic.Int32
	h, called := never(t)
	serveWith(t, rdb, "gw-a", h,
		func() (func(), bool) { return func() {}, openA.Load() },
		func() bool { checks.Add(1); return openA.Load() })
	// Both of gw-a's loops are blocked in their pops.
	deadline := time.Now().Add(3 * time.Second)
	for strings.Count(rdb.ClientList(ctx).Val(), "cmd=blpop") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("gw-a's pops never blocked")
		}
		time.Sleep(5 * time.Millisecond)
	}
	openA.Store(false) // the drain begins

	res := make(chan error, 1)
	var got Reply
	go func() {
		var err error
		got, err = NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
		res <- err
	}()
	for checks.Load() == 0 {
		if time.Now().After(deadline.Add(2 * time.Second)) {
			t.Fatal("gw-a never popped the job")
		}
		time.Sleep(5 * time.Millisecond)
	}
	serve(t, rdb, "gw-b", answer(http.StatusCreated, `{}`), yes)
	if err := <-res; err != nil || got.Status != http.StatusCreated {
		t.Fatalf("reply = %+v, %v; want 201 from gw-b", got, err)
	}
	if called.Load() != 0 {
		t.Fatal("the draining gateway ran the job")
	}
}
