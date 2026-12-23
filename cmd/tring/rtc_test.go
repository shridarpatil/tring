package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/agentsock"
	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/gwbeat"
	"github.com/shridarpatil/tring/internal/presence"
)

// TestRTCLocatorChoice: with Redis the relay follows the heartbeats; without
// it, only a process that is its own gateway has somewhere to relay a call
// socket to.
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
			room, err := loc.Room(ctx, "t/r")
			if tc.want == "" {
				if err == nil {
					t.Fatalf("Room = %q, %v; want an error", room, err)
				}
				return
			}
			if err != nil || room != tc.want {
				t.Fatalf("Room = %q, %v; want %q", room, err, tc.want)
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
	room := uuid.NewString() + "/r"
	if _, err := loc.Room(ctx, room); !errors.Is(err, gwbeat.ErrNoGateway) {
		t.Fatalf("Room with no gateway: err = %v, want ErrNoGateway", err)
	}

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
}

// nopAvailability and nopDirectory stand in for the api's database lookups.
type nopAvailability struct{}

func (nopAvailability) AgentAvailable(context.Context, uuid.UUID, string) (bool, error) {
	return true, nil
}

type nopDirectory struct{}

func (nopDirectory) AgentID(context.Context, uuid.UUID, string) (uuid.UUID, error) {
	return uuid.Nil, nil
}

func (nopDirectory) RecheckAgentID(context.Context, uuid.UUID, string) (uuid.UUID, error) {
	return uuid.Nil, nil
}

// TestAPIAgentsNeedBothLookups: an api serving presence sockets without the
// Away lookup or the agent directory is a startup error, not an api that
// shows agents Online and never rings them, or lets a deleted agent back in.
func TestAPIAgentsNeedBothLookups(t *testing.T) {
	d := &deps{log: slog.New(slog.DiscardHandler), presence: presence.NewMem()}
	if _, err := newAPIAgents(d, nil, nopDirectory{}); err == nil {
		t.Error("built without the Away lookup")
	}
	if _, err := newAPIAgents(d, nopAvailability{}, nil); err == nil {
		t.Error("built without the agent directory")
	}
	h, err := newAPIAgents(d, nopAvailability{}, nopDirectory{})
	if err != nil || h == nil {
		t.Fatalf("with both: %v, %v", h, err)
	}
	h.Close()
}

// TestAgentStatusPushReachesSocket: the api's agent.status event (a backend
// Away toggle) reaches the agent's presence socket on the api's holder.
func TestAgentStatusPushReachesSocket(t *testing.T) {
	h := agentsock.New(agentsock.Config{Presence: presence.NewMem(), Availability: nopAvailability{}})
	t.Cleanup(h.Close)
	tenant := uuid.New()
	srv, cli := net.Pipe()
	t.Cleanup(func() { _ = cli.Close() })
	go h.Serve(srv, tenant, "alice", "", false)
	read := func() wire.Msg {
		t.Helper()
		_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
		data, err := wsutil.ReadServerText(cli)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var m wire.Msg
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := read(); m.Type != wire.MsgReady {
		t.Fatalf("got %+v, want ready", m)
	}
	agentStatusPush(h)(tenant.String(), json.RawMessage(`{"sip_username":"alice","available_for_calls":false}`))
	for {
		if m := read(); m.Type == wire.MsgAvailability {
			if m.Available == nil || *m.Available {
				t.Fatalf("availability %+v, want away", m)
			}
			return
		}
	}
}
