package ctlq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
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

// serve runs Serve until the test ends, and waits for it to return so a
// leftover gateway can't take the next test's jobs.
func serve(t *testing.T, rdb *redis.Client, id string, h http.Handler, canTake func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Serve(ctx, rdb, id, h, canTake, quietLog()); close(done) }()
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
		time.Sleep(600 * time.Millisecond)
	}), yes)
	_, err := NewClient(rdb).Any(ctxFor(t, 200*time.Millisecond), "/control/call", "tok", []byte(`{}`))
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

func TestAllSilentGatewayButAnswerFound(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-b", answer(http.StatusAccepted, `{}`), yes)
	start := time.Now()
	rep, err := NewClient(rdb).All(ctxFor(t, 400*time.Millisecond), "/control/transfer", "tok", []byte(`{}`))
	if err != nil || rep.Status != http.StatusAccepted {
		t.Fatalf("reply = %+v, %v; want 202", rep, err)
	}
	if el := time.Since(start); el < 350*time.Millisecond {
		t.Fatalf("All returned after %v, before the deadline: it did not wait for the silent gateway", el)
	}
	if n, _ := rdb.LLen(context.Background(), GatewayKey("gw-a")).Result(); n != 0 {
		t.Fatalf("LLEN gw-a = %d, want 0: the unread job is still queued", n)
	}
}

func TestAllSilentGatewayNoAnswer(t *testing.T) {
	rdb := testRedis(t)
	beat(t, rdb, gwbeat.Info{ID: "gw-a"})
	beat(t, rdb, gwbeat.Info{ID: "gw-b"})
	serve(t, rdb, "gw-b", answer(http.StatusNotFound, `{}`), yes)
	_, err := NewClient(rdb).All(ctxFor(t, 400*time.Millisecond), "/control/transfer", "tok", []byte(`{}`))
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
