package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/gwbeat"
)

// TestRTCLocatorChoice: with Redis the relay follows the heartbeats; without
// it, only a process that is its own gateway has somewhere to relay to.
func TestRTCLocatorChoice(t *testing.T) {
	const advertise = "127.0.0.1:8087"
	// Nothing listens on port 1: a locator that asks Redis fails, one that
	// doesn't answers without it.
	deadRedis := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	t.Cleanup(func() { deadRedis.Close() })

	for _, tc := range []struct {
		name       string
		rdb        *redis.Client
		hasGateway bool
		want       string // "" = an error
	}{
		{"redis", deadRedis, true, ""},
		{"redis, api only", deadRedis, false, ""},
		{"no redis, both roles", nil, true, advertise},
		{"no redis, api only", nil, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc := rtcLocator(tc.rdb, tc.hasGateway, advertise)
			ctx := context.Background()
			room, rerr := loc.Room(ctx, "t/r")
			pres, perr := loc.Presence(ctx)
			if tc.want == "" {
				if rerr == nil || perr == nil {
					t.Fatalf("Room = %q, %v; Presence = %q, %v; want errors", room, rerr, pres, perr)
				}
				return
			}
			if rerr != nil || perr != nil || room != tc.want || pres != tc.want {
				t.Fatalf("Room = %q, %v; Presence = %q, %v; want %q", room, rerr, pres, perr, tc.want)
			}
		})
	}
}

// TestRTCLocatorFollowsHeartbeat: with Redis, the address relayed to is the
// one the gateway announced, not this process's gateway_rtc_advertise.
func TestRTCLocatorFollowsHeartbeat(t *testing.T) {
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

	loc := rtcLocator(rdb, true, "127.0.0.1:8087")
	if _, err := loc.Presence(ctx); !errors.Is(err, gwbeat.ErrNoGateway) {
		t.Fatalf("Presence with no gateway: err = %v, want ErrNoGateway", err)
	}

	room := uuid.NewString() + "/r"
	bctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		gwbeat.Run(bctx, rdb, func() gwbeat.Info {
			return gwbeat.Info{ID: "gw-a", RTC: "10.0.0.5:8087"}
		}, func() []string { return []string{room} })
	}()
	t.Cleanup(func() { stop(); <-done })

	var got string
	var err error
	for range 50 { // the first beat is written as Run starts
		if got, err = loc.Room(ctx, room); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || got != "10.0.0.5:8087" {
		t.Fatalf("Room = %q, %v; want the announced 10.0.0.5:8087", got, err)
	}
	if got, err := loc.Presence(ctx); err != nil || got != "10.0.0.5:8087" {
		t.Fatalf("Presence = %q, %v; want the announced 10.0.0.5:8087", got, err)
	}
}
