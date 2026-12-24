package ctlq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/gwbeat"
)

// testRedis returns a client on DB 11, which no other package's tests use,
// flushed before and after the test.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		t.Skip("TRING_TEST_REDIS not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("TRING_TEST_REDIS_PASSWORD"), DB: 11})
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	rdb.FlushDB(ctx)
	t.Cleanup(func() { rdb.FlushDB(ctx); rdb.Close() })
	return rdb
}

// beat announces gateway info until the test ends and returns once
// gwbeat.Live lists it.
func beat(t *testing.T, rdb *redis.Client, info gwbeat.Info) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		gwbeat.Run(ctx, rdb, func() gwbeat.Info { return info }, func() []string { return nil })
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		live, _ := gwbeat.Live(context.Background(), rdb)
		for _, l := range live {
			if l.ID == info.ID {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("gateway %s never listed", info.ID)
}

// serve runs Serve until the test ends with a gateway that has room while
// canTake says so (and never drains).
func serve(t *testing.T, rdb *redis.Client, id string, h http.Handler, canTake func() bool) {
	t.Helper()
	serveWith(t, rdb, id, h, func(string) (func(), bool) { return func() {}, canTake() })
}

// serveWith runs Serve with take until the test ends, and waits for it to
// return so a leftover gateway can't take the next test's jobs.
func serveWith(t *testing.T, rdb *redis.Client, id string, h http.Handler, take func(string) (func(), bool)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Serve(ctx, rdb, id, h, take, quietLog()); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func yes() bool { return true }

// answer replies status with body to every request.
func answer(status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

// never returns a handler that counts its calls, for jobs that must not run.
func never(t *testing.T) (http.Handler, *atomic.Int32) {
	var n atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1) }), &n
}

func ctxFor(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func redisNowMs(t *testing.T, rdb *redis.Client) int64 {
	now, err := rdb.Time(context.Background()).Result()
	if err != nil {
		t.Fatal(err)
	}
	return now.UnixMilli()
}

func pushJob(t *testing.T, rdb *redis.Client, j Job) {
	raw, _ := json.Marshal(j)
	if err := rdb.RPush(context.Background(), CallsKey, raw).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestAnyRoundTrip(t *testing.T) {
	rdb := testRedis(t)
	type seen struct{ path, auth, ctype, body string }
	got := make(chan seen, 1)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	serve(t, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"call_id":"x"}`)
	}), yes)

	rep, err := NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/connect", "tok", []byte(`{"to":"+100"}`))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != http.StatusCreated || string(rep.Body) != `{"call_id":"x"}` {
		t.Fatalf("reply = %d %q", rep.Status, rep.Body)
	}
	s := <-got
	if s.path != "/control/connect" || s.auth != "Bearer tok" || s.body != `{"to":"+100"}` || s.ctype != "application/json" {
		t.Fatalf("handler saw %+v", s)
	}
}

func TestAnyNoGateway(t *testing.T) {
	rdb := testRedis(t)
	_, err := NewClient(rdb).Any(ctxFor(t, time.Second), "/control/connect", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoGateway) {
		t.Fatalf("err = %v, want ErrNoGateway", err)
	}
	if n, _ := rdb.LLen(context.Background(), CallsKey).Result(); n != 0 {
		t.Fatalf("LLEN %s = %d, want 0", CallsKey, n)
	}
}

func TestAnyOnlyDrainingGateway(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a", Draining: true})
	_, err := NewClient(rdb).Any(ctxFor(t, time.Second), "/control/connect", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoGateway) {
		t.Fatalf("err = %v, want ErrNoGateway", err)
	}
	if n, _ := rdb.LLen(context.Background(), CallsKey).Result(); n != 0 {
		t.Fatalf("LLEN %s = %d, want 0", CallsKey, n)
	}
}

func TestAnyTimeoutRemovesJob(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	start := time.Now()
	_, err := NewClient(rdb).Any(ctxFor(t, 300*time.Millisecond), "/control/connect", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("Any took %v, want within 1s", el)
	}
	if n, _ := rdb.LLen(context.Background(), CallsKey).Result(); n != 0 {
		t.Fatalf("LLEN %s = %d, want 0: the abandoned job is still queued", CallsKey, n)
	}
}

func TestFullGatewayPullsNothing(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	h, called := never(t)
	serve(t, rdb, "gw-a", h, func() bool { return false })
	_, err := NewClient(rdb).Any(ctxFor(t, 300*time.Millisecond), "/control/connect", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
	if called.Load() != 0 {
		t.Fatal("a gateway with no room ran a new call")
	}
}

func TestJobGoesToGatewayWithRoom(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	ha, calledA := never(t)
	serve(t, rdb, "gw-a", ha, func() bool { return false })
	serve(t, rdb, "gw-b", answer(http.StatusOK, `{}`), yes)
	rep, err := NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusOK {
		t.Fatalf("reply = %+v, %v", rep, err)
	}
	if calledA.Load() != 0 {
		t.Fatal("the full gateway ran the job")
	}
}

func TestLateReplyExpires(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	returned := make(chan struct{})
	serve(t, rdb, "gw-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		time.Sleep(1600 * time.Millisecond)
	}), yes)
	// Over minLeft, so the gateway starts it; the handler outlasts it.
	_, err := NewClient(rdb).Any(ctxFor(t, 1300*time.Millisecond), "/control/call", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
	<-returned
	deadline := time.Now().Add(2 * time.Second)
	var keys []string
	for len(keys) == 0 && time.Now().Before(deadline) {
		keys, _ = rdb.Keys(ctx, replyKey("*")).Result()
		time.Sleep(10 * time.Millisecond)
	}
	if len(keys) != 1 {
		t.Fatalf("reply keys = %v, want one", keys)
	}
	if ttl, _ := rdb.TTL(ctx, keys[0]).Result(); ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("reply key TTL = %v, want within 30s", ttl)
	}
}

func TestAllOneGatewayAnswers(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-a", answer(http.StatusNotFound, `{"error":"x"}`), yes)
	serve(t, rdb, "gw-b", answer(http.StatusAccepted, `{"ok":true}`), yes)
	rep, err := NewClient(rdb).All(ctxFor(t, 5*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusAccepted || string(rep.Body) != `{"ok":true}` {
		t.Fatalf("reply = %d %q, %v; want 202", rep.Status, rep.Body, err)
	}
}

func TestAllEveryone404(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-a", answer(http.StatusNotFound, `{"error":"x"}`), yes)
	serve(t, rdb, "gw-b", answer(http.StatusNotFound, `{"error":"x"}`), yes)
	rep, err := NewClient(rdb).All(ctxFor(t, 5*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusNotFound || string(rep.Body) != `{"error":"x"}` {
		t.Fatalf("reply = %d %q, %v; want 404", rep.Status, rep.Body, err)
	}
}

func TestAllNoGateway(t *testing.T) {
	rdb := testRedis(t)
	_, err := NewClient(rdb).All(ctxFor(t, time.Second), "/control/transfer", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoGateway) {
		t.Fatalf("err = %v, want ErrNoGateway", err)
	}
}

// A draining gateway still holds its calls, so it is still asked about them,
// even though it takes no new ones.
func TestAllDrainingGatewayStillAsked(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a", Draining: true})
	serve(t, rdb, "gw-a", answer(http.StatusAccepted, `{}`), func() bool { return false })
	rep, err := NewClient(rdb).All(ctxFor(t, 5*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusAccepted {
		t.Fatalf("reply = %+v, %v; want 202", rep, err)
	}
}

// One gateway answers while another (say, a dead one whose heartbeat is
// still listed) stays silent: the answer comes back at once, not at the
// deadline, the silent gateway's job is off its list by then, and the waits
// left behind end within one waitChunk.
func TestAllSilentGatewayButAnswerFound(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-b", answer(http.StatusAccepted, `{}`), yes)
	start := time.Now()
	rep, err := NewClient(rdb).All(ctxFor(t, 5*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusAccepted {
		t.Fatalf("reply = %+v, %v; want 202", rep, err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("All returned after %v: it waited for the silent gateway", el)
	}
	if n, _ := rdb.LLen(context.Background(), GatewayKey("gw-a")).Result(); n != 0 {
		t.Fatalf("LLEN gw-a = %d, want 0: the unread job is still queued", n)
	}
	deadline := time.Now().Add(waitChunk + time.Second)
	for clientWaits() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d reply waits still running %v after All returned", clientWaits(), waitChunk+time.Second)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAllSilentGatewayNoAnswer(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-b", answer(http.StatusNotFound, `{}`), yes)
	_, err := NewClient(rdb).All(ctxFor(t, 1300*time.Millisecond), "/control/transfer", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
	if n, _ := rdb.LLen(context.Background(), GatewayKey("gw-a")).Result(); n != 0 {
		t.Fatalf("LLEN gw-a = %d, want 0: the unread job is still queued", n)
	}
}

func TestGatewayQueueExpires(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	done := make(chan error, 1)
	go func() {
		_, err := NewClient(rdb).All(ctxFor(t, time.Second), "/control/transfer", "tok", []byte(`{}`))
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if n, _ := rdb.LLen(ctx, GatewayKey("gw-a")).Result(); n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ttl, _ := rdb.TTL(ctx, GatewayKey("gw-a")).Result(); ttl <= 0 || ttl > 60*time.Second {
		t.Fatalf("gateway list TTL = %v, want within 60s", ttl)
	}
	if err := <-done; !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
}

// faultHook makes a client's Redis calls fail on cue.
type faultHook struct {
	failBlpop   atomic.Int32 // fail this many reply waits, as a dropped connection would
	loseExec    atomic.Int32 // run this many pushes, then report an error as if the answer was lost
	refuseKey   string       // fail, unsent, any push to this key
	failedPops  atomic.Int32
	refusedPush atomic.Int32
}

func (h *faultHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *faultHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "blpop" && h.failBlpop.Add(-1) >= 0 {
			h.failedPops.Add(1)
			err := errors.New("test: connection reset")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}

func (h *faultHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		push := false // only pushes: the connection's own setup runs as a pipeline too
		for _, c := range cmds {
			if c.Name() != "rpush" {
				continue
			}
			push = true
			if a := c.Args(); h.refuseKey != "" && len(a) > 1 && a[1] == h.refuseKey {
				h.refusedPush.Add(1)
				err := errors.New("test: push refused")
				for _, c := range cmds {
					c.SetErr(err)
				}
				return err
			}
		}
		err := next(ctx, cmds)
		if push && err == nil && h.loseExec.Add(-1) >= 0 {
			err = errors.New("test: EXEC answer lost")
			for _, c := range cmds {
				c.SetErr(err)
			}
		}
		return err
	}
}

// faultyClient is an api-side client on rdb's Redis with h installed.
func faultyClient(t *testing.T, rdb *redis.Client, h *faultHook) *Client {
	o := *rdb.Options()
	f := redis.NewClient(&o)
	f.AddHook(h)
	t.Cleanup(func() { f.Close() })
	return NewClient(f)
}

// A push whose EXEC landed but whose answer was lost is an error to the
// caller, so the job must not stay queued for a gateway to run.
func TestPushErrorLeavesNoJob(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	h := &faultHook{}
	h.loseExec.Store(1)
	_, err := faultyClient(t, rdb, h).Any(ctxFor(t, 2*time.Second), "/control/call", "tok", []byte(`{}`))
	if err == nil || errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want the push error", err)
	}
	if n, _ := rdb.LLen(context.Background(), CallsKey).Result(); n != 0 {
		t.Fatalf("LLEN %s = %d, want 0: a job the caller was told failed is still queued", CallsKey, n)
	}
}

// A Redis error while waiting (a dropped connection) is not the end of the
// wait: once Redis answers again the reply is still collected.
func TestWaitSurvivesDroppedConnection(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	serve(t, rdb, "gw-a", answer(http.StatusCreated, `{"call_id":"x"}`), yes)
	h := &faultHook{}
	h.failBlpop.Store(2)
	rep, err := faultyClient(t, rdb, h).Any(ctxFor(t, 3*time.Second), "/control/call", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusCreated {
		t.Fatalf("reply = %+v, %v; want 201 after the connection came back", rep, err)
	}
	if h.failedPops.Load() != 2 {
		t.Fatalf("failed waits = %d, want 2", h.failedPops.Load())
	}
}

// A context already past its deadline queues nothing.
func TestPastDeadlineQueuesNothing(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	c := NewClient(rdb)
	if _, err := c.Any(ctx, "/control/call", "tok", []byte(`{}`)); !errors.Is(err, ErrNoReply) {
		t.Fatalf("Any err = %v, want ErrNoReply", err)
	}
	if _, err := c.All(ctx, "/control/transfer", "tok", []byte(`{}`)); !errors.Is(err, ErrNoReply) {
		t.Fatalf("All err = %v, want ErrNoReply", err)
	}
	if keys, _ := rdb.Keys(context.Background(), "tring:ctl:*").Result(); len(keys) != 0 {
		t.Fatalf("queued %v for a request already out of time", keys)
	}
}

// clientWaits counts goroutines inside Client.askRaw: All's waits on
// gateways that had not answered.
func clientWaits() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Count(string(buf), "ctlq.(*Client).askRaw(")
}

// A 404 from one gateway does not hide another's answer, error or not.
func TestAllNotFoundDoesNotHideAnAnswer(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-a", answer(http.StatusNotFound, `{}`), yes)
	serve(t, rdb, "gw-b", answer(http.StatusConflict, `{"error":"busy"}`), yes)
	rep, err := NewClient(rdb).All(ctxFor(t, 5*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusConflict || string(rep.Body) != `{"error":"busy"}` {
		t.Fatalf("reply = %d %q, %v; want gw-b's 409", rep.Status, rep.Body, err)
	}
}

// A reply with no real status is no answer: with the other gateway at 404,
// the outcome is unknown.
func TestAllStatusZeroIsSilent(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-b", answer(http.StatusNotFound, `{}`), yes)
	go func() { // gw-a, by hand: answers with status 0
		res, err := rdb.BLPop(ctx, 3*time.Second, GatewayKey("gw-a")).Result()
		if err != nil {
			return
		}
		var j Job
		_ = json.Unmarshal([]byte(res[1]), &j)
		raw, _ := json.Marshal(Reply{Status: 0})
		rdb.RPush(ctx, replyKey(j.ID), raw)
	}()
	_, err := NewClient(rdb).All(ctxFor(t, 3*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
}

// A gateway whose job could not be queued counts as silent.
func TestAllPushErrorIsSilent(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-a", answer(http.StatusAccepted, `{}`), yes)
	serve(t, rdb, "gw-b", answer(http.StatusNotFound, `{}`), yes)
	h := &faultHook{refuseKey: GatewayKey("gw-a")}
	_, err := faultyClient(t, rdb, h).All(ctxFor(t, 3*time.Second), "/control/transfer", "tok", []byte(`{}`))
	if !errors.Is(err, ErrNoReply) {
		t.Fatalf("err = %v, want ErrNoReply", err)
	}
	if h.refusedPush.Load() != 1 {
		t.Fatalf("refused pushes = %d, want 1", h.refusedPush.Load())
	}
}

// With every gateway that takes calls at its phone limit, the request is
// refused at once and nothing is queued: the caller is not made to wait out
// the deadline for a slot the heartbeats say is not there.
func TestAnyEveryGatewayFull(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a", Phone: 4, Max: 4})
	beat(t, rdb, gwbeat.Info{ID: "gw-b", Phone: 5, Max: 4})
	beat(t, rdb, gwbeat.Info{ID: "gw-c", Draining: true, Max: 4}) // has room, takes nothing
	start := time.Now()
	_, err := NewClient(rdb).Any(ctxFor(t, 5*time.Second), "/control/call", "tok", []byte(`{}`))
	if !errors.Is(err, ErrFull) {
		t.Fatalf("err = %v, want ErrFull", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v: a full fleet must be refused at once", d)
	}
	if n, _ := rdb.LLen(context.Background(), CallsKey).Result(); n != 0 {
		t.Fatalf("LLEN %s = %d, want 0", CallsKey, n)
	}
}

// One gateway with a free slot, or one that announces no limit, is enough for
// the request to be queued.
func TestAnyQueuesWhenOneGatewayHasRoom(t *testing.T) {
	for name, free := range map[string]gwbeat.Info{
		"free slot": {ID: "gw-b", Phone: 3, Max: 4},
		"no limit":  {ID: "gw-b", Phone: 9},
	} {
		t.Run(name, func(t *testing.T) {
			rdb := testRedis(t)
			beat(t, rdb, gwbeat.Info{ID: "gw-a", Phone: 4, Max: 4})
			beat(t, rdb, free)
			// Nobody serves the queue, so a queued job ends as "no reply".
			_, err := NewClient(rdb).Any(ctxFor(t, 300*time.Millisecond), "/control/call", "tok", []byte(`{}`))
			if !errors.Is(err, ErrNoReply) {
				t.Fatalf("err = %v, want ErrNoReply (queued, unanswered)", err)
			}
		})
	}
}
