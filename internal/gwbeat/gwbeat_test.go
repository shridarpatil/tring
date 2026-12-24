package gwbeat

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		t.Skip("TRING_TEST_REDIS not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("TRING_TEST_REDIS_PASSWORD"), DB: 12})
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	rdb.FlushDB(ctx)
	t.Cleanup(func() { rdb.FlushDB(ctx); rdb.Close() })
	return rdb
}

// A running gateway is listed with what it announced; once it stops, its key
// and its ID are gone at once, leaving nothing in Redis.
func TestBeatAnnouncesThenCleansUp(t *testing.T) {
	rdb := testRedis(t)
	ctx, stop := context.WithCancel(context.Background())
	want := Info{ID: NewID(), Calls: 3, Max: 100, Draining: true}
	done := make(chan struct{})
	go func() { Run(ctx, rdb, func() Info { return want }, func() []string { return nil }); close(done) }()

	deadline := time.Now().Add(3 * time.Second)
	var live []Info
	for len(live) == 0 && time.Now().Before(deadline) {
		live, _ = Live(context.Background(), rdb)
		time.Sleep(20 * time.Millisecond)
	}
	if len(live) != 1 || live[0] != want {
		t.Fatalf("live = %+v, want %+v", live, want)
	}
	if ttl, _ := rdb.TTL(context.Background(), Key(want.ID)).Result(); ttl <= 0 || ttl > TTL {
		t.Fatalf("beat TTL = %v, want within %v", ttl, TTL)
	}
	stop()
	<-done
	if keys, _ := rdb.Keys(context.Background(), "*").Result(); len(keys) != 0 {
		t.Fatalf("keys left after the gateway stopped: %v", keys)
	}
}

// A gateway that died without cleaning up stops being listed when its beat
// expires, and its ID is dropped from the set.
func TestDeadGatewayDropsOut(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	rdb.SAdd(ctx, idsKey, "dead-gateway") // its key already expired
	live, err := Live(ctx, rdb)
	if err != nil || len(live) != 0 {
		t.Fatalf("live = %+v %v, want none", live, err)
	}
	if n, _ := rdb.SCard(ctx, idsKey).Result(); n != 0 {
		t.Fatalf("dead gateway's ID left in the set")
	}
}

func TestFull(t *testing.T) {
	for _, c := range []struct {
		i    Info
		want bool
	}{
		{Info{Phone: 3, Max: 4}, false},
		{Info{Phone: 4, Max: 4}, true},
		{Info{Phone: 5, Max: 4}, true},
		{Info{Phone: 9}, false}, // no limit known
	} {
		if got := c.i.Full(); got != c.want {
			t.Errorf("%+v.Full() = %v, want %v", c.i, got, c.want)
		}
	}
}
