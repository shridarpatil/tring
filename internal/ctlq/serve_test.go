package ctlq

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strconv"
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
		Serve(ctx, rdb, "gw-a", answer(200, ""), func(string) (func(), bool) { return func() {}, true }, slog.New(counter))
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
		}), func(string) (func(), bool) { return func() {}, true }, quietLog())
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
	take := func(string) (func(), bool) {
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
	}), take)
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

// slots is a take hook with a limit. A call with path "" is Serve's trial
// before a pop; one with a job's path is the real reservation after a pop.
// They are counted apart so a test can tell a refused trial (nothing popped)
// from a refused real reservation (a job in hand).
type slots struct {
	mu          sync.Mutex
	limit       int
	held        int
	trials      atomic.Int32
	realRefused atomic.Int32
}

func (s *slots) take(path string) (func(), bool) {
	if path == "" {
		s.trials.Add(1)
	}
	n := 1
	if path == "/control/connect" { // two legs, as signaling.ReserveCall
		n = 2
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held+n > s.limit {
		if path != "" {
			s.realRefused.Add(1)
		}
		return nil, false
	}
	s.held += n
	return sync.OnceFunc(func() { s.mu.Lock(); s.held -= n; s.mu.Unlock() }), true
}

func (s *slots) setLimit(n int) {
	s.mu.Lock()
	s.limit = n
	s.mu.Unlock()
}

// blockedPops counts the clients blocked in BLPOP on this test's Redis DB.
// CLIENT LIST shows every client's last command on the whole server, so a
// line counts only when it is in this DB and flagged blocked (b).
func blockedPops(rdb *redis.Client) int {
	db := "db=" + strconv.Itoa(rdb.Options().DB)
	n := 0
	for _, line := range strings.Split(rdb.ClientList(context.Background()).Val(), "\n") {
		var inDB, blocked, blpop bool
		for _, f := range strings.Fields(line) {
			switch {
			case f == db:
				inDB = true
			case strings.HasPrefix(f, "flags="):
				blocked = strings.Contains(strings.TrimPrefix(f, "flags="), "b")
			case f == "cmd=blpop":
				blpop = true
			}
		}
		if inDB && blocked && blpop {
			n++
		}
	}
	return n
}

// waitPopsBlocked returns once n pops are blocked on the test's DB.
func waitPopsBlocked(t *testing.T, rdb *redis.Client, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for blockedPops(rdb) < n {
		if time.Now().After(deadline) {
			t.Fatalf("fewer than %d pops ever blocked", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A pop that is only waiting holds no slot: with a limit of one, an inbound
// call can take it while the gateway waits for control jobs.
func TestIdlePullHoldsNoSlot(t *testing.T) {
	rdb := testRedis(t)
	sl := &slots{limit: 1}
	h, _ := never(t)
	serveWith(t, rdb, "gw-a", h, sl.take)
	waitPopsBlocked(t, rdb, 2) // gw-a's shared and own pops
	if sl.trials.Load() == 0 {
		t.Fatal("the shared pop blocked without asking for room")
	}
	release, ok := sl.take("/control/call")
	if !ok {
		t.Fatal("the idle shared pop is holding the only slot")
	}
	release()
}

// The slot goes while the pop is blocked (an inbound call took it, or a drain
// began): the job the pop then hands over goes back on the list unrun, and a
// gateway with room runs it.
func TestSlotTakenDuringPopHandsJobOn(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	sl := &slots{limit: 1}
	h, called := never(t)
	serveWith(t, rdb, "gw-a", h, sl.take)
	waitPopsBlocked(t, rdb, 2)
	if sl.trials.Load() == 0 {
		t.Fatal("the shared pop blocked without asking for room")
	}
	inbound, ok := sl.take("inbound") // an inbound call takes the only slot
	if !ok {
		t.Fatal("slot not free")
	}
	defer inbound()

	res := make(chan error, 1)
	var got Reply
	go func() {
		var err error
		got, err = NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
		res <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for sl.realRefused.Load() == 0 { // gw-a popped the job and found no slot
		if time.Now().After(deadline) {
			t.Fatal("gw-a never popped the job")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for { // and put it back: the job is on the list again, unrun
		if n, _ := rdb.LLen(ctx, CallsKey).Result(); n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gw-a never put the job back")
		}
		time.Sleep(5 * time.Millisecond)
	}
	serve(t, rdb, "gw-b", answer(http.StatusCreated, `{}`), yes)
	if err := <-res; err != nil || got.Status != http.StatusCreated {
		t.Fatalf("reply = %+v, %v; want 201 from gw-b", got, err)
	}
	if called.Load() != 0 {
		t.Fatal("the gateway with no slot ran the job")
	}
}

// Two gateways that each pass the room check but then fail to reserve (the
// slot keeps going elsewhere) hand one job back and forth no faster than one
// pause per put-back.
func TestFullGatewaysDoNotSpin(t *testing.T) {
	rdb := testRedis(t)
	var putBacks atomic.Int32
	flaky := func(path string) (func(), bool) {
		if path != "" { // every reservation after a pop fails
			putBacks.Add(1)
			return nil, false
		}
		return func() {}, true // every room check passes
	}
	h, called := never(t)
	serveWith(t, rdb, "gw-a", h, flaky)
	serveWith(t, rdb, "gw-b", h, flaky)
	pushJob(t, rdb, Job{ID: "hot", Path: "/control/call", Body: json.RawMessage(`{}`), Expires: redisNowMs(t, rdb) + 10000})
	time.Sleep(time.Second)
	// One put-back per gateway per fullPause (250 ms) at most, plus the first.
	if n := putBacks.Load(); n < 1 || n > 10 {
		t.Fatalf("put-backs in 1s = %d, want 1..10", n)
	}
	if called.Load() != 0 {
		t.Fatal("a gateway with no slot ran the job")
	}
}

// A job too big for this gateway (a connect, two slots, with one free) goes
// to the back of the list, so a click-to-call queued behind it that fits
// runs at once rather than waiting behind it; the connect runs once two
// slots are free.
func TestTooBigJobGoesToTheBack(t *testing.T) {
	rdb := testRedis(t)
	sl := &slots{limit: 1}
	ran := make(chan string, 2)
	serveWith(t, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran <- r.URL.Path
	}), sl.take)
	now := redisNowMs(t, rdb)
	pushJob(t, rdb, Job{ID: "connect", Path: "/control/connect", Body: json.RawMessage(`{}`), Expires: now + 10000})
	pushJob(t, rdb, Job{ID: "click", Path: "/control/call", Body: json.RawMessage(`{}`), Expires: now + 10000})
	select {
	case p := <-ran:
		if p != "/control/call" {
			t.Fatalf("ran %s first, want the click-to-call", p)
		}
	case <-time.After(700 * time.Millisecond):
		t.Fatal("the click-to-call waited behind a connect this gateway can't take")
	}
	select {
	case p := <-ran:
		t.Fatalf("ran %s with one slot", p)
	case <-time.After(100 * time.Millisecond):
	}
	sl.setLimit(2)
	select {
	case p := <-ran:
		if p != "/control/connect" {
			t.Fatalf("ran %s, want the connect", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the connect never ran once two slots were free")
	}
}

// A gateway that is full (not merely too small for the job) puts the job
// back at the head, so the next gateway takes jobs in their order.
func TestFullGatewayPutsJobBackAtHead(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	sl := &slots{limit: 1}
	h, called := never(t)
	serveWith(t, rdb, "gw-a", h, sl.take)
	waitPopsBlocked(t, rdb, 2)
	if sl.trials.Load() == 0 {
		t.Fatal("the shared pop blocked without asking for room")
	}
	inbound, ok := sl.take("inbound") // the only slot goes while the pop waits
	if !ok {
		t.Fatal("slot not free")
	}
	defer inbound()
	now := redisNowMs(t, rdb)
	first, _ := json.Marshal(Job{ID: "first", Path: "/control/call", Body: json.RawMessage(`{}`), Expires: now + 10000})
	second, _ := json.Marshal(Job{ID: "second", Path: "/control/call", Body: json.RawMessage(`{}`), Expires: now + 10000})
	rdb.RPush(ctx, CallsKey, first, second)
	deadline := time.Now().Add(3 * time.Second)
	for sl.realRefused.Load() == 0 || rdb.LLen(ctx, CallsKey).Val() != 2 {
		if time.Now().After(deadline) {
			t.Fatal("gw-a never popped and put back the first job")
		}
		time.Sleep(5 * time.Millisecond)
	}
	got := rdb.LRange(ctx, CallsKey, 0, -1).Val()
	if len(got) != 2 || got[0] != string(first) || got[1] != string(second) {
		t.Fatalf("list after the put-back = %q, want first then second", got)
	}
	if called.Load() != 0 {
		t.Fatal("the full gateway ran a job")
	}
}
