package metrics

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/gwbeat"
	"github.com/shridarpatil/tring/internal/inq"
)

func TestText(t *testing.T) {
	got := Capacity{Taking: 2, Draining: 1, Used: 7, Max: 40, Waiting: 3}.text()
	for _, want := range []string{
		"# TYPE tring_gateways gauge\n",
		"tring_gateways{state=\"taking\"} 2\n",
		"tring_gateways{state=\"draining\"} 1\n",
		"tring_phone_slots_used 7\n",
		"tring_phone_slots_max 40\n",
		"tring_inbound_queue_waiting 3\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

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

// A draining gateway is counted as draining and its slots left out; the
// others' slots add up, and a queued call shows as waiting.
func TestHandlerReadsHeartbeatsAndQueue(t *testing.T) {
	rdb := testRedis(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	for _, i := range []gwbeat.Info{
		{ID: "gw-a", Phone: 3, Max: 10},
		{ID: "gw-b", Phone: 4, Max: 10},
		{ID: "gw-c", Phone: 9, Max: 10, Draining: true},
	} {
		go gwbeat.Run(ctx, rdb, func() gwbeat.Info { return i }, func() []string { return nil })
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		live, _ := gwbeat.Live(ctx, rdb)
		if len(live) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateways listed: %d, want 3", len(live))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := inq.New(rdb).Enqueue(ctx, inq.Call{ID: "call-1", DID: "1000", From: "2000", Source: "phone", ParkedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	Handler(rdb, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	for _, want := range []string{
		"tring_gateways{state=\"taking\"} 2\n",
		"tring_gateways{state=\"draining\"} 1\n",
		"tring_phone_slots_used 7\n",
		"tring_phone_slots_max 20\n",
		"tring_inbound_queue_waiting 1\n",
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, rec.Body)
		}
	}
}

// A scrape that cannot read Redis fails: zeros would look like an idle fleet.
func TestHandlerRedisDown(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 100 * time.Millisecond, MaxRetries: -1})
	defer rdb.Close()
	rec := httptest.NewRecorder()
	Handler(rdb, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rec.Code)
	}
}
